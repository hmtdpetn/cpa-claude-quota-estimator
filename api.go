package main

import (
	_ "embed"
	"encoding/json"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"
)

//go:embed web/ui.html
var uiHTML []byte

const (
	apiBase      = "/plugins/" + pluginID + "/v1"
	mgmtPrefix   = "/v0/management"
	resourcePath = "/ui"
)

func managementRegistration() managementRegistrationResponse {
	r := func(method, path, desc string) managementRoute {
		return managementRoute{Method: method, Path: apiBase + path, Description: desc}
	}
	return managementRegistrationResponse{
		Routes: []managementRoute{
			r(http.MethodGet, "/status", "Plugin health, storage and collection statistics."),
			r(http.MethodGet, "/accounts", "Claude OAuth credentials with 5h/7d quota and API-equivalent capacity estimates."),
			r(http.MethodGet, "/windows", "Detailed windows for one credential (?account=<auth_index>)."),
			r(http.MethodGet, "/history", "Completed quota cycles (?account=<auth_index>&window=5h|7d)."),
			r(http.MethodGet, "/observations", "Raw capacity observations (?account=<auth_index>&window=5h|7d)."),
			r(http.MethodGet, "/prices", "Model price table and price source priority."),
			r(http.MethodPost, "/refresh-quota", "Request an early quota poll, subject to cooldown and Retry-After."),
			r(http.MethodPost, "/prices/sync", "Fetch reference prices from models.dev now."),
		},
		Resources: []resourceRoute{{
			Path:        resourcePath,
			Menu:        "Claude 额度估算",
			Description: "Claude 5h/7d quota and API-equivalent capacity estimates.",
		}},
	}
}

func jsonResponse(status int, v any) managementResponse {
	body, err := json.Marshal(v)
	if err != nil {
		status = http.StatusInternalServerError
		body = []byte(`{"error":"encode_failed"}`)
	}
	return managementResponse{
		StatusCode: status,
		Headers:    http.Header{"Content-Type": {"application/json; charset=utf-8"}, "Cache-Control": {"no-store"}},
		Body:       body,
	}
}

func errorResponse(status int, code, message string) managementResponse {
	return jsonResponse(status, map[string]string{"error": code, "message": message})
}

func (r *runtime) handleManagement(req managementRequest) managementResponse {
	path := strings.TrimRight(req.Path, "/")
	if strings.HasPrefix(path, "/v0/resource/plugins/"+pluginID) {
		if strings.HasSuffix(path, resourcePath) && strings.EqualFold(req.Method, http.MethodGet) {
			return managementResponse{
				StatusCode: http.StatusOK,
				Headers: http.Header{
					"Content-Type":            {"text/html; charset=utf-8"},
					"Cache-Control":           {"no-store"},
					"X-Content-Type-Options":  {"nosniff"},
					"Referrer-Policy":         {"no-referrer"},
					"Content-Security-Policy": {"default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; img-src data:; frame-ancestors 'self'; base-uri 'none'; form-action 'none'"},
				},
				Body: uiHTML,
			}
		}
		return errorResponse(http.StatusNotFound, "not_found", "unknown resource")
	}
	path = strings.TrimPrefix(path, mgmtPrefix)
	if !strings.HasPrefix(path, apiBase) {
		return errorResponse(http.StatusNotFound, "not_found", "unknown route")
	}
	route := strings.TrimPrefix(path, apiBase)
	q := func(name string) string {
		if v := req.Query[name]; len(v) > 0 {
			return strings.TrimSpace(v[0])
		}
		return ""
	}
	if !r.isStarted() {
		return errorResponse(http.StatusServiceUnavailable, "not_started", "plugin is not running")
	}
	now := time.Now()
	switch strings.ToUpper(req.Method) + " " + route {
	case "GET /status":
		return jsonResponse(http.StatusOK, r.statusView(now))
	case "GET /accounts":
		return jsonResponse(http.StatusOK, r.accountsView(now))
	case "GET /windows":
		account := q("account")
		if account == "" {
			return errorResponse(http.StatusBadRequest, "account_required", "query parameter account is required")
		}
		return jsonResponse(http.StatusOK, map[string]any{"account": account, "windows": r.eng.windowViews(account, now, r.config())})
	case "GET /history":
		account, window := q("account"), q("window")
		if account == "" {
			return errorResponse(http.StatusBadRequest, "account_required", "query parameter account is required")
		}
		return jsonResponse(http.StatusOK, map[string]any{"account": account, "window": window, "cycles": r.eng.historyView(account, window)})
	case "GET /observations":
		account, window := q("account"), q("window")
		if account == "" || window == "" {
			return errorResponse(http.StatusBadRequest, "params_required", "account and window are required")
		}
		return jsonResponse(http.StatusOK, map[string]any{"account": account, "window": window, "observations": r.eng.observationsView(account, window)})
	case "GET /prices":
		return jsonResponse(http.StatusOK, r.prices.snapshot())
	case "POST /refresh-quota":
		var body struct {
			Account string `json:"account"`
		}
		if len(req.Body) > 0 {
			if err := json.Unmarshal(req.Body, &body); err != nil {
				return errorResponse(http.StatusBadRequest, "invalid_body", "expected {\"account\": \"...\"}")
			}
		}
		return jsonResponse(http.StatusAccepted, map[string]any{"results": r.poller.requestRefresh(strings.TrimSpace(body.Account))})
	case "POST /prices/sync":
		if last := r.lastSync.Load(); last != 0 && now.Sub(time.Unix(0, last)) < 10*time.Minute {
			return errorResponse(http.StatusTooManyRequests, "cooldown", "price sync is limited to once per 10 minutes")
		}
		if err := r.syncPrices(); err != nil {
			return errorResponse(http.StatusBadGateway, "sync_failed", sanitizeError(err))
		}
		return jsonResponse(http.StatusOK, r.prices.snapshot())
	}
	return errorResponse(http.StatusNotFound, "not_found", "unknown route")
}

func (r *runtime) isStarted() bool {
	r.lifecycle.Lock()
	defer r.lifecycle.Unlock()
	return r.started
}

const degradedWarning = "SQLite 不可用，插件以纯内存模式运行：CPA 重启后本插件的历史数据会丢失。模型请求不受影响。"

// persistenceView makes storage degradation explicit instead of silent.
func (r *runtime) persistenceView() map[string]any {
	switch {
	case r.st == nil:
		return map[string]any{"state": "degraded", "mode": "memory-only", "reason": "open failed: " + r.stErr, "warning": degradedWarning}
	case r.st.isClosed():
		return map[string]any{"state": "closed", "mode": "none", "reason": "plugin shut down"}
	}
	if failing, msg := r.st.failing(); failing {
		return map[string]any{"state": "degraded", "mode": "memory-only", "reason": "writes failing: " + sanitizeError(errString(msg)), "warning": degradedWarning}
	}
	if r.stErr != "" {
		return map[string]any{"state": "degraded", "mode": "sqlite", "reason": r.stErr,
			"warning": "历史数据未能从 SQLite 恢复；新数据仍在写入。"}
	}
	return map[string]any{"state": "ok", "mode": "sqlite"}
}

type errString string

func (e errString) Error() string { return string(e) }

func (r *runtime) statusView(now time.Time) map[string]any {
	cfg := r.config()
	r.cfgMu.RLock()
	warnings := append([]string(nil), r.warnings...)
	r.cfgMu.RUnlock()
	storage := map[string]any{"available": r.st != nil, "error": r.stErr, "path": cfg.DatabasePath}
	if r.st != nil {
		for k, v := range r.st.stats() {
			storage[k] = v
		}
	}
	accounts, listErr := r.poller.accountList()
	lastPanic, _ := r.lastPanic.Load().(string)
	totals := r.eng.totals()
	return map[string]any{
		"plugin":        pluginID,
		"version":       pluginVersion,
		"started_at":    r.startedAt.UTC().Format(time.RFC3339),
		"observer_only": true,
		"capabilities":  []string{"usage_plugin", "management_api"},
		"config": map[string]any{
			"quota_polling_enabled":   cfg.QuotaPollingEnabled,
			"quota_poll_idle_stop":    cfg.QuotaIdleStop.String(),
			"quota_poll_interval":     cfg.QuotaPollInterval.String(),
			"quota_manual_cooldown":   cfg.QuotaManualCooldown.String(),
			"passive_header_samples":  cfg.PassiveHeaderSamples,
			"min_observation_delta":   cfg.MinObservationDelta,
			"min_formal_delta":        cfg.MinFormalDelta,
			"min_formal_observations": cfg.MinFormalObservations,
			"min_pricing_coverage":    cfg.MinPricingCoverage,
			"lookback_5h":             cfg.Lookback5h.String(),
			"lookback_7d":             cfg.Lookback7d.String(),
			"retention_days":          cfg.RetentionDays,
			"history_cycles":          cfg.HistoryCycles,
			"cache_write_ttl":         cfg.CacheWriteTTL,
			"models_dev_sync":         cfg.ModelsDevSync,
		},
		"warnings":    warnings,
		"persistence": r.persistenceView(),
		"polling":     r.poller.pollingState(),
		"storage":     storage,
		"usage": map[string]any{
			"accepted":                r.usage.accepted.Load(),
			"dropped_queue_full":      r.usage.dropped.Load(),
			"ignored_non_claude":      r.usage.ignored.Load(),
			"decode_errors":           r.usage.decodeErrors.Load(),
			"processed":               r.usage.processed.Load(),
			"unpriced":                r.usage.unpriced.Load(),
			"header_quota_samples":    r.usage.headerSample.Load(),
			"header_samples_rejected": r.usage.headerRejected.Load(),
		},
		"pricing_coverage": totals,
		"accounts_known":   len(accounts),
		"auth_list_error":  listErr,
		"panics_recovered": r.panics.Load(),
		"last_panic":       lastPanic,
	}
}

func (r *runtime) accountsView(now time.Time) map[string]any {
	r.poller.refreshAccounts(false)
	infos, listErr := r.poller.accountList()
	seen := map[string]bool{}
	var ids []string
	for id := range infos {
		ids = append(ids, id)
		seen[id] = true
	}
	for _, id := range r.eng.accountIDs() {
		if !seen[id] {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	cfg := r.config()
	var out []map[string]any
	for _, id := range ids {
		info, known := infos[id]
		out = append(out, map[string]any{
			"id":            id,
			"masked_email":  info.MaskedEmail,
			"label":         info.Label,
			"plan":          nil,
			"disabled":      info.Disabled,
			"in_cpa":        known,
			"quota_fetch":   r.poller.snapshot(id),
			"usage_totals":  r.eng.accountTotals(id),
			"windows":       r.eng.windowViews(id, now, cfg),
			"estimate_note": "API-equivalent capacity estimate based on the current/recent workload mix; not an official Anthropic balance.",
		})
	}
	return map[string]any{"accounts": out, "auth_list_error": listErr, "persistence": r.persistenceView(), "generated_at": now.UTC().Format(time.RFC3339)}
}

// ---- engine views ------------------------------------------------------------

func (e *engine) accountIDs() []string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	seen := map[string]bool{}
	for a := range e.counters {
		seen[a] = true
	}
	for k := range e.windows {
		seen[k.Account] = true
	}
	var out []string
	for a := range seen {
		out = append(out, a)
	}
	sort.Strings(out)
	return out
}

func (e *engine) totals() map[string]any {
	e.mu.RLock()
	defer e.mu.RUnlock()
	var req, unpriced int64
	var cost float64
	for _, m := range e.counters {
		if c := m[scopeAll]; c != nil {
			req += c.Requests
			unpriced += c.Unpriced
			cost += c.Cost
		}
	}
	coverage := 1.0
	if req > 0 {
		coverage = 1 - float64(unpriced)/float64(req)
	}
	return map[string]any{"requests": req, "unpriced_requests": unpriced, "coverage": coverage, "priced_cost_usd": cost}
}

func (e *engine) accountTotals(account string) counters {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if m := e.counters[account]; m != nil && m[scopeAll] != nil {
		return *m[scopeAll]
	}
	return counters{}
}

type windowView struct {
	Window        string         `json:"window"`
	Scope         string         `json:"scope"`
	DurationHours float64        `json:"duration_hours"`
	Active        bool           `json:"active"`
	Current       map[string]any `json:"current"`
	Observed      map[string]any `json:"observed"`
	Estimate      estimate       `json:"estimate"`
	// Stage, preliminary_estimate and historical_reference are additive:
	// estimate keeps its meaning and only ever carries the formal number.
	EstimateStage string               `json:"estimate_stage"`
	StageReason   string               `json:"estimate_stage_reason,omitempty"`
	Preliminary   *preliminaryEstimate `json:"preliminary_estimate"`
	History       *historicalReference `json:"historical_reference"`
	Burn          burnRate             `json:"burn"`
	Labels        []string             `json:"labels"`
	Rejected      map[string]int       `json:"rejected_samples"`
}

var windowOrder = map[string]int{"5h": 0, "7d": 1}

func (e *engine) windowViews(account string, now time.Time, cfg pluginConfig) []windowView {
	e.mu.RLock()
	defer e.mu.RUnlock()
	var keys []windowKey
	seen := map[windowKey]bool{}
	for k := range e.windows {
		if k.Account == account {
			keys = append(keys, k)
			seen[k] = true
		}
	}
	for k := range e.closed {
		if k.Account == account && !seen[k] {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		oi, iok := windowOrder[keys[i].Window]
		oj, jok := windowOrder[keys[j].Window]
		if iok != jok {
			return iok
		}
		if iok && jok {
			return oi < oj
		}
		return keys[i].Window < keys[j].Window
	})
	var out []windowView
	for _, k := range keys {
		out = append(out, e.windowViewLocked(k, now))
	}
	return out
}

func (e *engine) windowViewLocked(k windowKey, now time.Time) windowView {
	scope := windowScope(k.Window)
	v := windowView{
		Window:        k.Window,
		Scope:         scope,
		DurationHours: windowDuration(k.Window).Hours(),
		Labels:        []string{"API-equivalent capacity estimate", "projection values are forecasts"},
	}
	st := e.windows[k]
	var cy *cycle
	v.Rejected = map[string]int{}
	if st != nil {
		cy = st.cur
		for reason, n := range st.rejects {
			v.Rejected[reason] = n
		}
	}
	est := robustEstimate(e.pooledObservationsLocked(k, now), e.cfg)
	if scope == scopeUnknown {
		est.Status = statusUnavailable
		est.Confidence = confInsufficient
		est.FullCapacity = nil
		est.Reasons = append(est.Reasons, "window scope unknown: utilization only")
	}
	if cy == nil {
		v.Current = map[string]any{"utilization": nil, "remaining_pct": nil, "note": "no active window"}
		if list := e.closed[k]; len(list) > 0 {
			last := list[len(list)-1]
			v.Current["last_reset_at"] = last.ResetsAt.UTC().Format(time.RFC3339)
		}
		v.Estimate = est
		v.EstimateStage, v.StageReason, _ = e.stageLocked(k, nil, est, 0)
		v.History = e.historicalReferenceLocked(k, v.EstimateStage, est)
		v.Observed = map[string]any{}
		return v
	}
	v.Active = true
	lastAt := cy.LastAt
	source := ""
	if st.hasSample {
		lastAt = st.last.At
		source = st.last.Source
	}
	age := now.Sub(lastAt)
	util := cy.MaxUtil
	remainingPct := math.Max(0, 100-util)
	v.Current = map[string]any{
		"utilization":        util,
		"remaining_pct":      remainingPct,
		"resets_at":          cy.ResetsAt.UTC().Format(time.RFC3339),
		"reset_in_seconds":   math.Max(0, cy.ResetsAt.Sub(now).Seconds()),
		"cycle_start":        cy.Start.UTC().Format(time.RFC3339),
		"baseline_util":      cy.BaselineUtil,
		"baseline_at":        cy.BaselineAt.UTC().Format(time.RFC3339),
		"last_sample_at":     lastAt.UTC().Format(time.RFC3339),
		"last_sample_source": source,
		"sample_age_seconds": age.Seconds(),
	}
	coverage := 1.0
	if cy.Requests > 0 {
		coverage = 1 - float64(cy.Unpriced)/float64(cy.Requests)
	}
	v.Observed = map[string]any{
		"since":                cy.BaselineAt.UTC().Format(time.RFC3339),
		"since_utilization":    cy.BaselineUtil,
		"api_equivalent_usd":   cy.ObservedCost,
		"requests":             cy.Requests,
		"unpriced_requests":    cy.Unpriced,
		"pricing_coverage":     coverage,
		"tokens":               cy.Tokens,
		"cache_read_ratio":     cacheReadRatio(cy.Tokens),
		"utilization_observed": math.Max(0, cy.MaxUtil-cy.BaselineUtil),
		"note":                 "Only traffic observed by this plugin since its first sample in this window; usage before that is unknown.",
	}
	applyFreshness(&est, k.Window, age)
	if est.Status == statusEstimated && est.FullCapacity != nil {
		full := *est.FullCapacity
		rem := full * remainingPct / 100
		used := full * math.Min(100, util) / 100
		est.Remaining = &rem
		est.UsedEquivalent = &used
	}
	v.Estimate = est
	v.EstimateStage, v.StageReason, v.Preliminary = e.stageLocked(k, cy, est, remainingPct)
	v.History = e.historicalReferenceLocked(k, v.EstimateStage, est)
	v.Burn = computeBurn(cy, e.scopeCountersLocked(k.Account, scope), now)
	return v
}

// scopeCountersLocked is scopeCounters for callers holding only the read lock.
func (e *engine) scopeCountersLocked(account, scope string) counters {
	if scope == scopeUnknown {
		return counters{}
	}
	if m := e.counters[account]; m != nil && m[scope] != nil {
		return *m[scope]
	}
	return counters{}
}

func cacheReadRatio(t tokenCounts) float64 {
	den := t.Input + t.CacheRead + t.CacheWrite
	if den == 0 {
		return 0
	}
	return float64(t.CacheRead) / float64(den)
}

type modelShare struct {
	Model   string  `json:"model"`
	CostUSD float64 `json:"cost_usd"`
	Share   float64 `json:"share"`
	Tokens  int64   `json:"tokens"`
}

func cycleSummary(c *cycle, inProgress bool) map[string]any {
	var mix []modelShare
	for m, cost := range c.ModelCost {
		share := 0.0
		if c.ObservedCost > 0 {
			share = cost / c.ObservedCost
		}
		mix = append(mix, modelShare{Model: m, CostUSD: cost, Share: share, Tokens: c.ModelTokens[m]})
	}
	for m, tok := range c.ModelTokens {
		if _, ok := c.ModelCost[m]; !ok {
			mix = append(mix, modelShare{Model: m, Tokens: tok})
		}
	}
	sort.Slice(mix, func(i, j int) bool { return mix[i].CostUSD > mix[j].CostUSD })
	coverage := 1.0
	if c.Requests > 0 {
		coverage = 1 - float64(c.Unpriced)/float64(c.Requests)
	}
	var closedAt any
	if !c.ClosedAt.IsZero() {
		closedAt = c.ClosedAt.UTC().Format(time.RFC3339)
	}
	return map[string]any{
		"id":                      c.ID,
		"window":                  c.Window,
		"in_progress":             inProgress,
		"cycle_start":             c.Start.UTC().Format(time.RFC3339),
		"cycle_reset":             c.ResetsAt.UTC().Format(time.RFC3339),
		"closed_at":               closedAt,
		"close_reason":            c.CloseReason,
		"first_seen_at":           c.BaselineAt.UTC().Format(time.RFC3339),
		"first_seen_utilization":  c.BaselineUtil,
		"final_utilization":       c.MaxUtil,
		"observed_utilization":    math.Max(0, c.MaxUtil-c.BaselineUtil),
		"observed_api_equivalent": c.ObservedCost,
		"requests":                c.Requests,
		"unpriced_requests":       c.Unpriced,
		"pricing_coverage":        coverage,
		"implied_100pct_capacity": c.ImpliedCapacity,
		"simple_implied_capacity": c.SimpleImplied,
		"confidence":              c.Confidence,
		"observations":            c.ObsCount,
		"model_mix":               mix,
		"tokens":                  c.Tokens,
		"cache_read_ratio":        cacheReadRatio(c.Tokens),
	}
}

func (e *engine) historyView(account, window string) []map[string]any {
	e.mu.RLock()
	defer e.mu.RUnlock()
	var out []map[string]any
	for k, st := range e.windows {
		if k.Account == account && (window == "" || k.Window == window) && st.cur != nil {
			out = append(out, cycleSummary(st.cur, true))
		}
	}
	for k, list := range e.closed {
		if k.Account != account || (window != "" && k.Window != window) {
			continue
		}
		for i := len(list) - 1; i >= 0; i-- {
			out = append(out, cycleSummary(list[i], false))
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i]["cycle_reset"].(string) > out[j]["cycle_reset"].(string)
	})
	return out
}

func (e *engine) observationsView(account, window string) []map[string]any {
	e.mu.RLock()
	defer e.mu.RUnlock()
	list := e.obs[windowKey{account, window}]
	out := make([]map[string]any, 0, len(list))
	for i := len(list) - 1; i >= 0 && len(out) < 500; i-- {
		o := list[i]
		out = append(out, map[string]any{
			"cycle_id": o.CycleID, "from": o.AAt.UTC().Format(time.RFC3339), "to": o.BAt.UTC().Format(time.RFC3339),
			"from_util": o.AUtil, "to_util": o.BUtil, "delta_util": o.DUtil, "delta_cost_usd": o.DCost,
			"usd_per_percent": safeDiv(o.DCost, o.DUtil), "full_capacity_usd": o.Capacity,
			"requests": o.Requests, "pricing_coverage": o.Coverage, "valid": o.Valid, "reason": o.Reason,
		})
	}
	return out
}

func safeDiv(a, b float64) float64 {
	if b == 0 {
		return 0
	}
	return a / b
}
