package main

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"
)

// Accelerated version of the real CPA v7.3.11 lifecycle test. Production
// defaults are used unchanged (30m poll interval, 2h quota-poll-idle-stop);
// only the clock is simulated.
//
// CPA "disable" (config enabled:false or PATCH /enabled) sends the plugin no
// call at all, so in this model it is simply the moment activity stops.
func TestDisabledPluginIdleStopWithDefaults(t *testing.T) {
	cfg := defaultConfig()
	if cfg.QuotaPollInterval != 30*time.Minute || cfg.QuotaIdleStop != 2*time.Hour {
		t.Fatalf("production defaults changed: interval=%v idle=%v", cfg.QuotaPollInterval, cfg.QuotaIdleStop)
	}
	path := filepath.Join(t.TempDir(), "q.sqlite")
	st, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	eng := newEngine(engineConfigFrom(cfg), st)
	host := newFakeHost(200, usageBody, nil)

	T0 := t0
	now := T0
	var polls []time.Duration
	host.respond = func(hostHTTPRequest) (hostHTTPResponse, error) {
		polls = append(polls, now.Sub(T0))
		return hostHTTPResponse{StatusCode: 200, Body: []byte(usageBody)}, nil
	}
	p := newQuotaPoller(host, cfg, func(b quotaBatch) {
		for _, s := range b.Samples {
			eng.observeQuota(s)
		}
	}, st.saveFetchState)
	p.started = T0.Add(-time.Hour)
	p.now = func() time.Time { return now }
	lastActivity := T0 // last usage/management call; CPA disables the plugin right after
	p.activity = func() time.Time { return lastActivity }

	step := func(to time.Duration) {
		for now.Before(T0.Add(to)) {
			now = now.Add(time.Minute)
			p.runOnce()
		}
	}

	p.runOnce() // T0: polling active
	if len(polls) != 1 || p.pollingState() != "active" {
		t.Fatalf("T0: polls=%v state=%s", polls, p.pollingState())
	}

	step(15 * time.Minute)
	if p.pollingState() != "active" || len(polls) != 1 {
		t.Fatalf("+15m: state=%s polls=%v (disable must not stop the poller; next poll is due at +30m)", p.pollingState(), polls)
	}
	step(119 * time.Minute) // +1h59m
	if p.pollingState() != "active" {
		t.Fatalf("+1h59m: idle-stop fired early: %s", p.pollingState())
	}
	if got := durations(polls); got != "0s,30m0s,1h0m0s,1h30m0s" {
		t.Fatalf("+1h59m: polls at %s", got)
	}
	step(121 * time.Minute) // +2h01m
	if p.pollingState() != "idle_paused" {
		t.Fatalf("+2h01m: state=%s, want idle_paused", p.pollingState())
	}
	// The poll due at exactly +2h00m still runs (idle is "> 2h"); nothing after it.
	if got := durations(polls); got != "0s,30m0s,1h0m0s,1h30m0s,2h0m0s" {
		t.Fatalf("+2h01m: polls at %s", got)
	}
	before := host.requestCount()
	step(6 * time.Hour)
	if host.requestCount() != before || p.pollingState() != "idle_paused" {
		t.Fatalf("+6h: new host.http.do while idle: %d -> %d", before, host.requestCount())
	}

	// Stored state survives the idle period.
	st.flush()
	if failing, msg := st.failing(); failing {
		t.Fatalf("store failing: %s", msg)
	}
	restored, err := st.load(now, now.Add(-30*24*time.Hour), cfg.HistoryCycles)
	if err != nil {
		t.Fatal(err)
	}
	fs := restored.fetch["idx1"]
	if !fs.LastSuccess.Equal(T0.Add(2*time.Hour)) || fs.Failures != 0 {
		t.Fatalf("persisted fetch state = %+v", fs)
	}
	if len(restored.open) != 3 {
		t.Fatalf("persisted open windows = %d, want 3", len(restored.open))
	}
	var samples int
	_ = st.db.QueryRow(`SELECT COUNT(*) FROM quota_samples`).Scan(&samples)
	if samples != 5*3 {
		t.Fatalf("quota samples persisted = %d, want 15 (5 polls x 3 windows)", samples)
	}

	// CPA re-enable sends plugin.reconfigure, i.e. new activity: polling resumes
	// on the next poller tick.
	lastActivity = now
	now = now.Add(30 * time.Second)
	p.runOnce()
	if p.pollingState() != "active" || host.requestCount() != before+1 {
		t.Fatalf("after re-enable: state=%s requests %d -> %d", p.pollingState(), before, host.requestCount())
	}
	st.close()
}

// DELETE /v0/management/plugins/<id> makes CPA call the plugin's shutdown export
// synchronously. Pending writes buffered by the store must be drained and
// flushed before SQLite is closed.
func TestShutdownDrainsPendingWritesBeforeClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "q.sqlite")
	r := newRuntime(nil)
	req, _ := json.Marshal(lifecycleRequest{ConfigYAML: []byte("database-path: " + path + "\nquota-polling-enabled: false\n")})
	if env := decodeEnvelope(t, r.handleMethod(methodPluginRegister, req), nil); !env.OK {
		t.Fatalf("register: %+v", env.Error)
	}
	const n = 25
	for i := 0; i < n; i++ {
		r.handleMethod(methodUsageHandle, claudeRecordJSON(t, nil))
	}
	// Shut down immediately: usage may still be queued and the store's 2s flush
	// ticker has not fired.
	cliShutdown := func() { r.shutdown() } // what cliproxyPluginShutdown calls
	cliShutdown()
	if !r.st.isClosed() {
		t.Fatalf("SQLite not closed by shutdown")
	}
	st, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	var events int
	_ = st.db.QueryRow(`SELECT COUNT(*) FROM usage_events`).Scan(&events)
	if events != n {
		t.Fatalf("usage_events after shutdown = %d, want %d (queue drained and flushed)", events, n)
	}
	if out := r.handleMethod(methodUsageHandle, claudeRecordJSON(t, nil)); string(out) != string(emptyOK) {
		t.Fatalf("usage.handle after shutdown = %s", out)
	}
}

func durations(ds []time.Duration) string {
	out := ""
	for i, d := range ds {
		if i > 0 {
			out += ","
		}
		out += d.String()
	}
	return out
}
