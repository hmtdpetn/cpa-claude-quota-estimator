package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"
)

// The plugin runs its own Go runtime inside the CPA process. It inherits
// GOMEMLIMIT from the environment, which is sized for CPA itself, so the
// plugin sets a tighter soft limit of its own.
const pluginMemoryLimit = 96 << 20

// runtime owns every background goroutine. All entry points recover from
// panics: a Go panic inside a c-shared plugin would otherwise abort CPA.
type runtime struct {
	lifecycle sync.Mutex
	cfgMu     sync.RWMutex
	cfg       pluginConfig
	warnings  []string

	host    hostClient
	prices  *priceBook
	eng     *engine
	st      *store
	stErr   string
	poller  *quotaPoller
	started bool

	chMu     sync.RWMutex
	usageCh  chan []byte
	sampleCh chan quotaBatch
	stop     chan struct{}
	wg       sync.WaitGroup

	usage     usageStats
	panics    atomic.Int64
	lastPanic atomic.Value // string
	startedAt time.Time
	lastPrune time.Time
	lastSync  atomic.Int64 // unix nanoseconds of the last price sync attempt
	activity  atomic.Int64 // unix nanoseconds of the last usage, management or lifecycle call
}

var activeRuntime = newRuntime(nil)

func newRuntime(host hostClient) *runtime {
	return &runtime{cfg: defaultConfig(), host: host, prices: newPriceBook()}
}

func (r *runtime) config() pluginConfig {
	r.cfgMu.RLock()
	defer r.cfgMu.RUnlock()
	return r.cfg
}

func (r *runtime) usageChan() chan []byte {
	r.chMu.RLock()
	defer r.chMu.RUnlock()
	return r.usageCh
}

func (r *runtime) notePanic(where string, v any) {
	r.panics.Add(1)
	r.lastPanic.Store(fmt.Sprintf("%s: %v", where, v))
}

// guard runs fn and converts a panic into a counter increment.
func (r *runtime) guard(where string, fn func()) {
	defer func() {
		if v := recover(); v != nil {
			r.notePanic(where, v)
		}
	}()
	fn()
}

// applyConfig handles plugin.register and plugin.reconfigure.
func (r *runtime) applyConfig(raw []byte) error {
	cfg, warnings, err := parseConfig(raw)
	if err != nil {
		return err
	}
	r.lifecycle.Lock()
	defer r.lifecycle.Unlock()
	r.cfgMu.Lock()
	prevPath := r.cfg.DatabasePath
	r.cfg = cfg
	r.warnings = warnings
	r.cfgMu.Unlock()
	r.prices.configure(cfg)
	if !r.started {
		r.startLocked(cfg)
		return nil
	}
	r.eng.setConfig(engineConfigFrom(cfg))
	r.poller.setConfig(cfg)
	if prevPath != cfg.DatabasePath {
		r.cfgMu.Lock()
		r.warnings = append(r.warnings, "database-path changes take effect after CPA restarts")
		r.cfgMu.Unlock()
	}
	return nil
}

func (r *runtime) startLocked(cfg pluginConfig) {
	r.startedAt = time.Now()
	if current := debug.SetMemoryLimit(-1); current > pluginMemoryLimit {
		debug.SetMemoryLimit(pluginMemoryLimit)
	}
	st, err := openStore(cfg.DatabasePath)
	var sk sink = nopSink{}
	if err != nil {
		r.stErr = sanitizeError(err)
		r.st = nil
	} else {
		r.st = st
		sk = st
	}
	r.eng = newEngine(engineConfigFrom(cfg), sk)
	r.poller = newQuotaPoller(r.host, cfg, r.deliverBatch, func(account string, row fetchStateRow) {
		if r.st != nil {
			r.st.saveFetchState(account, row)
		}
	})
	r.poller.activity = func() time.Time {
		if v := r.activity.Load(); v != 0 {
			return time.Unix(0, v)
		}
		return r.startedAt
	}
	if r.st != nil {
		maxLookback := cfg.Lookback7d
		if cfg.Lookback5h > maxLookback {
			maxLookback = cfg.Lookback5h
		}
		state, err := r.st.load(time.Now(), time.Now().Add(-maxLookback-7*24*time.Hour), cfg.HistoryCycles)
		if err != nil {
			r.stErr = "restore failed: " + sanitizeError(err)
		} else {
			r.eng.restore(state)
			r.poller.restore(state.fetch)
			if len(state.prices) > 0 {
				r.prices.setSynced(state.prices, state.pricesAt)
				r.lastSync.Store(state.pricesAt.UnixNano())
			}
		}
	}
	r.chMu.Lock()
	r.usageCh = make(chan []byte, cfg.UsageQueueSize)
	r.sampleCh = make(chan quotaBatch, 64)
	r.stop = make(chan struct{})
	r.chMu.Unlock()
	r.started = true
	r.wg.Add(3)
	go r.workerLoop()
	go r.pollerLoop()
	go r.maintenanceLoop()
}

func (r *runtime) shutdown() {
	r.lifecycle.Lock()
	defer r.lifecycle.Unlock()
	if !r.started {
		return
	}
	r.started = false
	// Order matters: stop issuing host callbacks first, then stop accepting
	// usage, then let the worker drain and flush, then close SQLite.
	r.poller.stop()
	r.chMu.Lock()
	close(r.stop)
	r.usageCh = nil
	r.sampleCh = nil
	r.chMu.Unlock()
	done := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
	if r.st != nil {
		r.guard("store.close", r.st.close)
	}
}

func (r *runtime) deliverBatch(batch quotaBatch) {
	r.chMu.RLock()
	ch, stop := r.sampleCh, r.stop
	r.chMu.RUnlock()
	if ch == nil {
		return
	}
	select {
	case ch <- batch:
	case <-stop:
	case <-time.After(5 * time.Second):
	}
}

func (r *runtime) workerLoop() {
	defer r.wg.Done()
	r.chMu.RLock()
	usageCh, sampleCh, stop := r.usageCh, r.sampleCh, r.stop
	r.chMu.RUnlock()
	flush := time.NewTicker(2 * time.Second)
	tick := time.NewTicker(time.Minute)
	defer flush.Stop()
	defer tick.Stop()
	for {
		select {
		case <-stop:
			// Drain what is already queued so a clean shutdown loses nothing.
			for {
				select {
				case raw := <-usageCh:
					r.guard("usage", func() { r.processUsage(raw) })
				default:
					if r.st != nil {
						r.guard("flush", r.st.flush)
					}
					return
				}
			}
		case raw := <-usageCh:
			r.guard("usage", func() { r.processUsage(raw) })
		case batch := <-sampleCh:
			r.guard("samples", func() {
				for _, s := range batch.Samples {
					r.eng.observeQuota(s)
				}
				for _, rj := range batch.Rejects {
					r.eng.noteReject(rj)
				}
			})
		case <-flush.C:
			if r.st != nil {
				r.guard("flush", r.st.flush)
			}
		case now := <-tick.C:
			r.guard("tick", func() { r.eng.tick(now) })
		}
	}
}

func (r *runtime) pollerLoop() {
	defer r.wg.Done()
	r.chMu.RLock()
	stop := r.stop
	r.chMu.RUnlock()
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		case <-r.poller.trigger:
		}
		r.guard("poller", r.poller.runOnce)
	}
}

func (r *runtime) maintenanceLoop() {
	defer r.wg.Done()
	r.chMu.RLock()
	stop := r.stop
	r.chMu.RUnlock()
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		cfg := r.config()
		now := time.Now()
		if r.st != nil && now.Sub(r.lastPrune) > 24*time.Hour {
			r.guard("prune", func() {
				if err := r.st.prune(now, cfg.RetentionDays, cfg.HistoryCycles); err != nil {
					r.st.noteError(err)
				}
			})
			r.lastPrune = now
		}
		if cfg.ModelsDevSync && now.Sub(time.Unix(0, r.lastSync.Load())) > cfg.ModelsDevSyncInterval {
			r.guard("price_sync", func() { _ = r.syncPrices() })
		}
	}
}

// syncPrices fetches the models.dev catalog through the host HTTP client.
func (r *runtime) syncPrices() error {
	cfg := r.config()
	r.lastSync.Store(time.Now().UnixNano())
	if r.host == nil {
		return fmt.Errorf("host unavailable")
	}
	resp, err := r.host.doHTTP(hostHTTPRequest{Method: http.MethodGet, URL: cfg.ModelsDevURL, Headers: map[string][]string{"Accept": {"application/json"}}})
	if err != nil {
		r.prices.setSyncError(sanitizeError(err))
		return err
	}
	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("models.dev returned %d", resp.StatusCode)
		r.prices.setSyncError(err.Error())
		return err
	}
	prices, err := decodeModelsDevCatalog(bytes.NewReader(resp.Body))
	if err != nil {
		r.prices.setSyncError(sanitizeError(err))
		return err
	}
	now := time.Now()
	r.prices.setSynced(prices, now)
	if r.st != nil {
		r.st.saveSyncedPrices(prices, now)
	}
	return nil
}

// handleMethod dispatches one ABI call. usage.handle is acknowledged before
// any parsing so the host's usage dispatcher is never delayed.
func (r *runtime) handleMethod(method string, request []byte) (out []byte) {
	defer func() {
		if v := recover(); v != nil {
			r.notePanic(method, v)
			if method == methodUsageHandle {
				out = emptyOK
			} else {
				out = errorEnvelope("plugin_panic", "internal error")
			}
		}
	}()
	switch method {
	case methodUsageHandle, methodManagementHandle, methodPluginRegister, methodPluginReconfigure:
		r.activity.Store(time.Now().UnixNano())
	}
	switch method {
	case methodUsageHandle:
		r.enqueueUsage(request)
		return emptyOK
	case methodPluginRegister, methodPluginReconfigure:
		var req lifecycleRequest
		if len(request) > 0 {
			if err := json.Unmarshal(request, &req); err != nil {
				return errorEnvelope("invalid_request", "decode lifecycle request")
			}
		}
		if err := r.applyConfig(req.ConfigYAML); err != nil {
			return errorEnvelope("invalid_config", sanitizeError(err))
		}
		return okEnvelope(pluginRegistration())
	case methodManagementRegister:
		return okEnvelope(managementRegistration())
	case methodManagementHandle:
		var req managementRequest
		if err := json.Unmarshal(request, &req); err != nil {
			return errorEnvelope("invalid_request", "decode management request")
		}
		return okEnvelope(r.handleManagement(req))
	case methodPluginShutdown:
		r.shutdown()
		return emptyOK
	default:
		return errorEnvelope("unknown_method", "unsupported method")
	}
}

func pluginRegistration() registration {
	return registration{
		SchemaVersion: schemaVersion,
		Metadata: metadata{
			Name:             pluginName,
			Version:          pluginVersion,
			Author: "local",
			// CPA v7.3.11 rejects a registration whose Name, Version, Author or
			// GitHubRepository is empty (pluginhost.validPlugin). The field is
			// display-only; this build has no public repository.
			GitHubRepository: "local-build (unpublished)",
			ConfigFields:     configFields(),
		},
		Capabilities: capabilities{UsagePlugin: true, ManagementAPI: true},
	}
}

// restore loads persisted state into a fresh engine.
func (e *engine) restore(st *restoredState) {
	if st == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.counters = st.counters
	if e.counters == nil {
		e.counters = map[string]map[string]*counters{}
	}
	for _, c := range st.open {
		key := windowKey{c.Account, c.Window}
		e.windows[key] = &windowState{cur: c}
	}
	for _, c := range st.closed {
		key := windowKey{c.Account, c.Window}
		e.closed[key] = append(e.closed[key], c)
	}
	for _, o := range st.observations {
		key := windowKey{o.Account, o.Window}
		e.obs[key] = append(e.obs[key], o)
	}
	if st.nextCycleID > e.nextCycleID {
		e.nextCycleID = st.nextCycleID
	}
	if st.nextObsID > e.nextObsID {
		e.nextObsID = st.nextObsID
	}
}
