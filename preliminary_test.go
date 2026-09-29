package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func viewOf(t *testing.T, e *engine, account, window string, now time.Time) windowView {
	t.Helper()
	for _, v := range e.windowViews(account, now, defaultConfig()) {
		if v.Window == window {
			return v
		}
	}
	t.Fatalf("no %s view for %s", window, account)
	return windowView{}
}

func unpriced(account string, at time.Time) usageEvent {
	return usageEvent{At: at, Account: account, Model: "claude-future-9", Success: true, Tokens: tokenCounts{Input: 1000}, PriceSource: "unknown"}
}

func wantPreliminary(t *testing.T, v windowView, full, remaining float64, n int) {
	t.Helper()
	if v.EstimateStage != stagePreliminary || v.Preliminary == nil {
		t.Fatalf("stage = %q (%s), preliminary = %+v", v.EstimateStage, v.StageReason, v.Preliminary)
	}
	p := v.Preliminary
	if !approx(p.FullCapacity, full, 1e-9) || !approx(p.Remaining, remaining, 1e-9) || p.Observations != n {
		t.Fatalf("preliminary = %+v, want full %v remaining %v n %d", p, full, remaining, n)
	}
	// Without recent formal history the (pooled) formal estimate must be empty;
	// with history it is unchanged and offered only as historical_reference.
	if (v.History == nil || !v.History.Available) && (v.Estimate.Status == statusEstimated || v.Estimate.FullCapacity != nil || v.Estimate.Remaining != nil) {
		t.Fatalf("formal estimate must not exist in the preliminary stage: %+v", v.Estimate)
	}
	if p.Label != preliminaryLabel || !strings.Contains(p.Label, "for reference only") {
		t.Fatalf("label = %q", p.Label)
	}
}

// P1: 20% -> 22% for $1 is one valid observation: full ≈ $50, and at 22%
// the remaining 78% ≈ $39. No formal estimate.
func TestP1_SingleObservationPreliminary(t *testing.T) {
	e := testEngine()
	reset := t0.Add(5 * 24 * time.Hour)
	e.observeQuota(sample("a", "7d", 20, reset, t0))
	e.recordUsage(priced("a", "claude-opus-4-6", 1, t0.Add(time.Minute)))
	e.observeQuota(sample("a", "7d", 22, reset, t0.Add(time.Hour)))
	v := viewOf(t, e, "a", "7d", t0.Add(time.Hour))
	wantPreliminary(t, v, 50, 39, 1)
	if !approx(v.Preliminary.SpanPct, 2, 1e-9) || !approx(v.Preliminary.CoveragePct, 100, 1e-9) || !approx(v.Preliminary.ObservedCost, 1, 1e-9) {
		t.Fatalf("basis = %+v", v.Preliminary)
	}
	// Wire format: formal fields stay null, the early number lives only in
	// preliminary_estimate.
	raw, _ := json.Marshal(v)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	est := m["estimate"].(map[string]any)
	if est["full_capacity_usd"] != nil || est["remaining_usd"] != nil || est["status"] != statusCollecting {
		t.Fatalf("formal estimate JSON changed: %v", est)
	}
	if m["estimate_stage"] != "preliminary" {
		t.Fatalf("estimate_stage = %v", m["estimate_stage"])
	}
	pe := m["preliminary_estimate"].(map[string]any)
	for _, k := range []string{"full_capacity_usd", "remaining_capacity_usd", "observation_count", "utilization_span_percent", "pricing_coverage_percent", "observed_api_equivalent_cost_usd", "label", "note", "warnings"} {
		if _, ok := pe[k]; !ok {
			t.Fatalf("preliminary_estimate lacks %s: %v", k, pe)
		}
	}
	if _, ok := pe["confidence"]; ok {
		t.Fatalf("preliminary must not carry a confidence level: %v", pe)
	}
}

// P2: two observations of $50 and $55 give the median $52.5.
func TestP2_TwoObservationsMedian(t *testing.T) {
	e := testEngine()
	reset := t0.Add(5 * 24 * time.Hour)
	e.observeQuota(sample("a", "7d", 10, reset, t0))
	e.recordUsage(priced("a", "claude-opus-4-6", 0.50, t0.Add(time.Minute)))
	e.observeQuota(sample("a", "7d", 11, reset, t0.Add(time.Hour)))
	e.recordUsage(priced("a", "claude-opus-4-6", 0.55, t0.Add(61*time.Minute)))
	e.observeQuota(sample("a", "7d", 12, reset, t0.Add(2*time.Hour)))
	v := viewOf(t, e, "a", "7d", t0.Add(2*time.Hour))
	wantPreliminary(t, v, 52.5, 52.5*0.88, 2)
	if got := strings.Join(v.Preliminary.Warnings, ","); got != "few_observations,small_utilization_span" {
		t.Fatalf("warnings = %s", got)
	}
}

// P3: three valid observations but only 4% of movement stay preliminary.
func TestP3_ThreeObservationsSmallSpanNotFormal(t *testing.T) {
	e := testEngine()
	reset := t0.Add(5 * 24 * time.Hour)
	e.observeQuota(sample("a", "7d", 10, reset, t0))
	for i, step := range []struct{ util, cost float64 }{{11, 0.5}, {12, 0.5}, {14, 1}} {
		at := t0.Add(time.Duration(i+1) * time.Hour)
		e.recordUsage(priced("a", "claude-opus-4-6", step.cost, at.Add(-time.Minute)))
		e.observeQuota(sample("a", "7d", step.util, reset, at))
	}
	v := viewOf(t, e, "a", "7d", t0.Add(3*time.Hour))
	wantPreliminary(t, v, 50, 50*0.86, 3)
	if !approx(v.Preliminary.SpanPct, 4, 1e-9) || v.Estimate.N != 3 {
		t.Fatalf("span = %v, formal n = %d", v.Preliminary.SpanPct, v.Estimate.N)
	}
}

// P4: three valid observations and 5% of movement reach the unchanged formal
// gates; the formal number is the existing robustEstimate result and no
// preliminary is shown.
func TestP4_FormalWhenGatesMet(t *testing.T) {
	e := testEngine()
	reset := t0.Add(5 * 24 * time.Hour)
	e.observeQuota(sample("a", "7d", 10, reset, t0))
	for i, step := range []struct{ util, cost float64 }{{12, 1}, {14, 1.1}, {15, 0.45}} {
		at := t0.Add(time.Duration(i+1) * time.Hour)
		e.recordUsage(priced("a", "claude-opus-4-6", step.cost, at.Add(-time.Minute)))
		e.observeQuota(sample("a", "7d", step.util, reset, at))
	}
	now := t0.Add(3 * time.Hour)
	v := viewOf(t, e, "a", "7d", now)
	if v.EstimateStage != stageFormal || v.Preliminary != nil || v.StageReason != "" {
		t.Fatalf("stage = %q preliminary = %+v", v.EstimateStage, v.Preliminary)
	}
	want := robustEstimate(e.pooledObservationsLocked(windowKey{"a", "7d"}, now), e.cfg)
	if v.Estimate.Status != statusEstimated || *v.Estimate.FullCapacity != *want.FullCapacity || v.Estimate.N != 3 || !approx(v.Estimate.SpanPct, 5, 1e-9) {
		t.Fatalf("formal = %+v, want %+v", v.Estimate, want)
	}
	if !approx(*v.Estimate.FullCapacity, 50, 1e-9) || !approx(*v.Estimate.Remaining, 42.5, 1e-9) {
		t.Fatalf("formal full/remaining = %v/%v", *v.Estimate.FullCapacity, *v.Estimate.Remaining)
	}
}

// P5: quota moves but the price is unknown (or coverage is below the
// observation threshold): no dollar number, and unknown is never $0.
func TestP5_UnknownPriceNoDollarEstimate(t *testing.T) {
	e := testEngine()
	reset := t0.Add(5 * 24 * time.Hour)
	e.observeQuota(sample("a", "7d", 16, reset, t0))
	e.recordUsage(unpriced("a", t0.Add(time.Minute)))
	e.observeQuota(sample("a", "7d", 18, reset, t0.Add(time.Hour)))
	v := viewOf(t, e, "a", "7d", t0.Add(time.Hour))
	if v.EstimateStage != stageInsufficient || v.StageReason != stageReasonNoValidCost || v.Preliminary != nil {
		t.Fatalf("unknown price: stage %q (%s) preliminary %+v", v.EstimateStage, v.StageReason, v.Preliminary)
	}
	// 50% priced interval: below min-pricing-coverage, still no number.
	e.recordUsage(priced("a", "claude-opus-4-6", 1, t0.Add(61*time.Minute)))
	e.recordUsage(unpriced("a", t0.Add(62*time.Minute)))
	e.observeQuota(sample("a", "7d", 20, reset, t0.Add(2*time.Hour)))
	v = viewOf(t, e, "a", "7d", t0.Add(2*time.Hour))
	if v.EstimateStage != stageInsufficient || v.StageReason != stageReasonNoValidCost || v.Preliminary != nil {
		t.Fatalf("low coverage: stage %q (%s) preliminary %+v", v.EstimateStage, v.StageReason, v.Preliminary)
	}
}

// P6: a new cycle starts from zero. The previous cycle's observations are
// kept in history but never feed the new cycle's preliminary number.
func TestP6_ResetRestartsPreliminary(t *testing.T) {
	e := testEngine()
	reset1 := t0.Add(2 * time.Hour)
	e.observeQuota(sample("a", "5h", 10, reset1, t0))
	e.recordUsage(priced("a", "claude-opus-4-6", 0.5, t0.Add(time.Minute)))
	e.observeQuota(sample("a", "5h", 11, reset1, t0.Add(30*time.Minute)))
	e.recordUsage(priced("a", "claude-opus-4-6", 0.55, t0.Add(31*time.Minute)))
	e.observeQuota(sample("a", "5h", 12, reset1, t0.Add(time.Hour)))
	wantPreliminary(t, viewOf(t, e, "a", "5h", t0.Add(time.Hour)), 52.5, 52.5*0.88, 2)

	at := reset1.Add(5 * time.Minute)
	if r := e.observeQuota(sample("a", "5h", 3, reset1.Add(5*time.Hour), at)); r != sampleNewCycle {
		t.Fatalf("sample = %s, want new_cycle", r)
	}
	v := viewOf(t, e, "a", "5h", at)
	if v.EstimateStage != stageInsufficient || v.StageReason != stageReasonNoObservation || v.Preliminary != nil {
		t.Fatalf("new cycle: stage %q (%s) preliminary %+v", v.EstimateStage, v.StageReason, v.Preliminary)
	}
	if n := len(e.closed[windowKey{"a", "5h"}]); n != 1 {
		t.Fatalf("closed cycles kept = %d, want 1", n)
	}
	// The first valid observation of the new cycle stands alone.
	e.recordUsage(priced("a", "claude-opus-4-6", 2, at.Add(time.Minute)))
	e.observeQuota(sample("a", "5h", 4, reset1.Add(5*time.Hour), at.Add(30*time.Minute)))
	wantPreliminary(t, viewOf(t, e, "a", "5h", at.Add(30*time.Minute)), 200, 192, 1)
}

// P7: one extreme observation is shown, but only as a single-sample early
// estimate with no confidence level.
func TestP7_SingleExtremeObservation(t *testing.T) {
	e := testEngine()
	reset := t0.Add(5 * 24 * time.Hour)
	e.observeQuota(sample("a", "7d", 10, reset, t0))
	e.recordUsage(priced("a", "claude-opus-4-6", 500, t0.Add(time.Minute)))
	e.observeQuota(sample("a", "7d", 11, reset, t0.Add(time.Hour)))
	v := viewOf(t, e, "a", "7d", t0.Add(time.Hour))
	wantPreliminary(t, v, 50000, 50000*0.89, 1)
	if got := strings.Join(v.Preliminary.Warnings, ","); got != "single_observation,small_utilization_span" {
		t.Fatalf("warnings = %s", got)
	}
	if v.Estimate.Confidence != confInsufficient {
		t.Fatalf("confidence = %s, must stay insufficient", v.Estimate.Confidence)
	}
}

// P8: a failing preliminary computation is contained to the view; the
// management API still answers and usage.handle keeps working.
func TestP8_PreliminaryFailureIsContained(t *testing.T) {
	orig := computePreliminary
	computePreliminary = func([]observation, engineConfig, float64, float64) *preliminaryEstimate { panic("simulated") }
	defer func() { computePreliminary = orig }()

	r := startedRuntime(t, nil)
	reset := time.Now().Add(3 * time.Hour).Unix()
	mk := func(util string) []byte {
		return claudeRecordJSON(t, map[string]any{"ResponseHeaders": map[string][]string{
			"Anthropic-Ratelimit-Unified-5h-Utilization": {util},
			"Anthropic-Ratelimit-Unified-5h-Reset":       {itoa(reset)},
		}})
	}
	r.processUsage(mk("0.10"))
	r.processUsage(mk("0.12"))
	if obs := r.eng.obs[windowKey{"idx1", "5h"}]; len(obs) != 1 || !obs[0].Valid {
		t.Fatalf("observations = %+v", obs)
	}

	resp := manage(t, r, "GET", "/v0/management/plugins/cpa-claude-quota-estimator/v1/accounts", "", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("accounts = %d %s", resp.StatusCode, resp.Body)
	}
	var body struct {
		Accounts []struct {
			Windows []windowView `json:"windows"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal(resp.Body, &body); err != nil || len(body.Accounts) != 1 || len(body.Accounts[0].Windows) != 1 {
		t.Fatalf("accounts body: %v %s", err, resp.Body)
	}
	w := body.Accounts[0].Windows[0]
	if w.EstimateStage != stageInsufficient || w.StageReason != stageReasonPreliminaryError || w.Preliminary != nil {
		t.Fatalf("window = %+v", w)
	}

	before := r.usage.processed.Load()
	if out := r.handleMethod(methodUsageHandle, mk("0.13")); string(out) != string(emptyOK) {
		t.Fatalf("usage.handle = %s", out)
	}
	deadline := time.Now().Add(3 * time.Second)
	for r.usage.processed.Load() == before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if r.usage.processed.Load() != before+1 || r.panics.Load() != 0 {
		t.Fatalf("usage after failure: processed %d -> %d, panics %d", before, r.usage.processed.Load(), r.panics.Load())
	}
}

// P9: 5h and 7d share the request cost but keep their own observations and
// estimates.
func TestP9_WindowsAreIndependent(t *testing.T) {
	e := testEngine()
	r5, r7 := t0.Add(4*time.Hour), t0.Add(5*24*time.Hour)
	e.observeQuota(sample("a", "5h", 10, r5, t0))
	e.observeQuota(sample("a", "7d", 30, r7, t0))
	e.recordUsage(priced("a", "claude-opus-4-6", 1, t0.Add(time.Minute)))
	e.observeQuota(sample("a", "5h", 12, r5, t0.Add(30*time.Minute)))
	e.observeQuota(sample("a", "7d", 31, r7, t0.Add(30*time.Minute)))
	e.recordUsage(priced("a", "claude-opus-4-6", 1, t0.Add(31*time.Minute)))
	e.observeQuota(sample("a", "5h", 13, r5, t0.Add(time.Hour)))
	e.observeQuota(sample("a", "7d", 31, r7, t0.Add(time.Hour)))
	now := t0.Add(time.Hour)
	wantPreliminary(t, viewOf(t, e, "a", "5h", now), 75, 75*0.87, 2) // $50 and $100
	wantPreliminary(t, viewOf(t, e, "a", "7d", now), 100, 69, 1)
}

// P10: model-scoped weekly windows follow the same stage semantics and use
// their family's cost; unknown-scope windows never show a dollar value.
func TestP10_ModelScopedWindowStages(t *testing.T) {
	e := testEngine()
	reset := t0.Add(3 * 24 * time.Hour)
	e.observeQuota(sample("a", "7d_opus", 10, reset, t0))
	e.observeQuota(sample("a", "7d_oi", 10, reset, t0))
	if v := viewOf(t, e, "a", "7d_opus", t0); v.EstimateStage != stageInsufficient || v.StageReason != stageReasonNoObservation {
		t.Fatalf("baseline only: %q (%s)", v.EstimateStage, v.StageReason)
	}
	e.recordUsage(priced("a", "claude-sonnet-4-6", 100, t0.Add(time.Minute)))
	e.recordUsage(priced("a", "claude-opus-4-6", 4, t0.Add(2*time.Minute)))
	e.observeQuota(sample("a", "7d_opus", 12, reset, t0.Add(time.Hour)))
	e.observeQuota(sample("a", "7d_oi", 30, reset, t0.Add(time.Hour)))
	wantPreliminary(t, viewOf(t, e, "a", "7d_opus", t0.Add(time.Hour)), 200, 176, 1)
	if v := viewOf(t, e, "a", "7d_oi", t0.Add(time.Hour)); v.EstimateStage != stageUnavailable || v.Preliminary != nil {
		t.Fatalf("unknown scope: %q %+v", v.EstimateStage, v.Preliminary)
	}
}

// Test fixture shaped like the first production samples (5h 4% -> 12%,
// 7d 16% -> 18%). The costs are invented test data, not production costs.
func TestPreliminaryProductionShapedFixture(t *testing.T) {
	e := testEngine()
	r5, r7 := t0.Add(4*time.Hour), t0.Add(5*24*time.Hour)
	e.observeQuota(sample("p", "5h", 4, r5, t0))
	e.observeQuota(sample("p", "7d", 16, r7, t0))
	if v := viewOf(t, e, "p", "5h", t0); v.EstimateStage != stageInsufficient || v.StageReason != stageReasonNoObservation {
		t.Fatalf("baseline: %q (%s)", v.EstimateStage, v.StageReason)
	}
	e.recordUsage(priced("p", "claude-opus-5-5", 1.84, t0.Add(time.Minute))) // TEST DATA
	e.observeQuota(sample("p", "5h", 12, r5, t0.Add(30*time.Minute)))
	e.observeQuota(sample("p", "7d", 18, r7, t0.Add(30*time.Minute)))
	now := t0.Add(30 * time.Minute)
	v5 := viewOf(t, e, "p", "5h", now)
	wantPreliminary(t, v5, 23, 23*0.88, 1) // ≈ $23 full, ≈ $20 remaining
	if !approx(v5.Preliminary.SpanPct, 8, 1e-9) || !approx(v5.Preliminary.ObservedCost, 1.84, 1e-9) {
		t.Fatalf("5h basis = %+v", v5.Preliminary)
	}
	v7 := viewOf(t, e, "p", "7d", now)
	wantPreliminary(t, v7, 92, 92*0.82, 1)
	if got := strings.Join(v7.Preliminary.Warnings, ","); got != "single_observation,small_utilization_span" {
		t.Fatalf("7d warnings = %s", got)
	}
}

// climb records n one-point increases in window w, each costing usd, starting
// one step after at; it returns the time of the last sample.
func climb(e *engine, w string, from float64, n int, usd float64, reset, at time.Time, step time.Duration) time.Time {
	for i := 1; i <= n; i++ {
		e.recordUsage(priced("a", "claude-opus-4-6", usd, at.Add(time.Duration(i)*step-time.Minute)))
		e.observeQuota(sample("a", w, from+float64(i), reset, at.Add(time.Duration(i)*step)))
	}
	return at.Add(time.Duration(n) * step)
}

func wantHistory(t *testing.T, v windowView, available bool, full float64, reason string) {
	t.Helper()
	h := v.History
	if h == nil || h.Available != available || h.Reason != reason || h.Source != historySource {
		t.Fatalf("historical_reference = %+v, want available=%v reason=%q", h, available, reason)
	}
	if available && (h.FullCapacity == nil || !approx(*h.FullCapacity, full, 1e-9) || h.Label != historyLabel) {
		t.Fatalf("historical_reference = %+v, want full %v", h, full)
	}
	if !available && h.FullCapacity != nil {
		t.Fatalf("unavailable reference carries a number: %+v", h)
	}
}

// formalCycle builds a 5h cycle that reaches the formal gates ($50 per 100%)
// and then resets; it returns the new cycle's reset time and baseline time.
func formalCycle(t *testing.T, e *engine) (time.Time, time.Time) {
	t.Helper()
	reset1 := t0.Add(4 * time.Hour)
	e.observeQuota(sample("a", "5h", 10, reset1, t0))
	end := climb(e, "5h", 10, 5, 0.5, reset1, t0, 20*time.Minute)
	v := viewOf(t, e, "a", "5h", end)
	if v.EstimateStage != stageFormal {
		t.Fatalf("setup: old cycle stage = %s", v.EstimateStage)
	}
	wantHistory(t, v, false, 0, historyReasonCurrentFormal)
	reset2 := reset1.Add(5 * time.Hour)
	at := reset1.Add(5 * time.Minute)
	if r := e.observeQuota(sample("a", "5h", 2, reset2, at)); r != sampleNewCycle {
		t.Fatalf("setup: sample = %s, want new_cycle", r)
	}
	return reset2, at
}

// R1: after a reset the current cycle has no observation, so the stage is
// insufficient although the pooled formal estimate still exists; that
// estimate is unchanged and offered only as a historical reference.
func TestR1_ResetAfterFormalIsInsufficient(t *testing.T) {
	e := testEngine()
	_, at := formalCycle(t, e)
	v := viewOf(t, e, "a", "5h", at)
	if v.EstimateStage != stageInsufficient || v.StageReason != stageReasonNoObservation || v.Preliminary != nil {
		t.Fatalf("new cycle: stage %q (%s) preliminary %+v", v.EstimateStage, v.StageReason, v.Preliminary)
	}
	want := robustEstimate(e.pooledObservationsLocked(windowKey{"a", "5h"}, at), e.cfg)
	if v.Estimate.Status != statusEstimated || *v.Estimate.FullCapacity != *want.FullCapacity || !approx(*v.Estimate.FullCapacity, 50, 1e-9) {
		t.Fatalf("pooled formal estimate changed: %+v", v.Estimate)
	}
	wantHistory(t, v, true, 50, "")
	if v.History.Observations != 5 || v.History.Confidence != v.Estimate.Confidence || v.History.LookbackHours != 48 {
		t.Fatalf("historical_reference = %+v", v.History)
	}
}

// R2: the first valid observation of the new cycle is a current-cycle
// preliminary estimate, shown next to (never averaged with) the reference.
func TestR2_PreliminaryWithHistoricalReference(t *testing.T) {
	e := testEngine()
	reset2, at := formalCycle(t, e)
	now := climb(e, "5h", 2, 1, 0.6, reset2, at, 20*time.Minute) // 1% for $0.60 -> $60
	v := viewOf(t, e, "a", "5h", now)
	wantPreliminary(t, v, 60, 60*0.97, 1)
	// The pooled estimate rejects the $60 interval as an outlier and stays $50.
	wantHistory(t, v, true, 50, "")
	if *v.Estimate.FullCapacity != 50 || v.Estimate.Outliers != 1 {
		t.Fatalf("pooled formal estimate = %+v", v.Estimate)
	}
}

// R3: once the new cycle itself passes the formal gates, the stage is formal,
// the number is the existing formal estimator's, and the reference is hidden.
func TestR3_NewCycleReachesFormal(t *testing.T) {
	e := testEngine()
	reset2, at := formalCycle(t, e)
	now := climb(e, "5h", 2, 2, 0.5, reset2, at, 20*time.Minute)
	if v := viewOf(t, e, "a", "5h", now); v.EstimateStage != stagePreliminary {
		t.Fatalf("2 obs / 2%%: stage %s", v.EstimateStage)
	}
	e.recordUsage(priced("a", "claude-opus-4-6", 1.5, now.Add(time.Minute)))
	now = now.Add(20 * time.Minute)
	e.observeQuota(sample("a", "5h", 7, reset2, now)) // +3% for $1.50 -> $50; 3 obs, 5% span
	v := viewOf(t, e, "a", "5h", now)
	if v.EstimateStage != stageFormal || v.Preliminary != nil || v.StageReason != "" {
		t.Fatalf("stage %q preliminary %+v", v.EstimateStage, v.Preliminary)
	}
	want := robustEstimate(e.pooledObservationsLocked(windowKey{"a", "5h"}, now), e.cfg)
	if v.Estimate.Status != statusEstimated || *v.Estimate.FullCapacity != *want.FullCapacity || v.Estimate.N != want.N {
		t.Fatalf("formal = %+v, want %+v", v.Estimate, want)
	}
	wantHistory(t, v, false, 0, historyReasonCurrentFormal)
}

// R4: without a recent formal estimate there is nothing to reference.
func TestR4_ResetWithoutHistory(t *testing.T) {
	e := testEngine()
	reset1 := t0.Add(2 * time.Hour)
	e.observeQuota(sample("a", "5h", 10, reset1, t0))
	end := climb(e, "5h", 10, 2, 0.5, reset1, t0, 20*time.Minute)
	v := viewOf(t, e, "a", "5h", end)
	wantPreliminary(t, v, 50, 44, 2)
	wantHistory(t, v, false, 0, historyReasonNone)
	at := reset1.Add(5 * time.Minute)
	e.observeQuota(sample("a", "5h", 1, reset1.Add(5*time.Hour), at))
	v = viewOf(t, e, "a", "5h", at)
	if v.EstimateStage != stageInsufficient || v.Preliminary != nil || v.Estimate.Status == statusEstimated {
		t.Fatalf("stage %q preliminary %+v estimate %+v", v.EstimateStage, v.Preliminary, v.Estimate)
	}
	wantHistory(t, v, false, 0, historyReasonNone)
}

// R5: a 5h reset does not touch the 7d window.
func TestR5_WindowsResetIndependently(t *testing.T) {
	e := testEngine()
	r5, r7 := t0.Add(4*time.Hour), t0.Add(5*24*time.Hour)
	e.observeQuota(sample("a", "5h", 10, r5, t0))
	e.observeQuota(sample("a", "7d", 30, r7, t0))
	at := t0
	for i := 1; i <= 5; i++ {
		e.recordUsage(priced("a", "claude-opus-4-6", 0.5, at.Add(time.Minute)))
		at = at.Add(20 * time.Minute)
		e.observeQuota(sample("a", "5h", 10+float64(i), r5, at))
		e.observeQuota(sample("a", "7d", 30+float64(i), r7, at))
	}
	for _, w := range []string{"5h", "7d"} {
		if v := viewOf(t, e, "a", w, at); v.EstimateStage != stageFormal {
			t.Fatalf("%s before reset: %s", w, v.EstimateStage)
		}
	}
	at = r5.Add(5 * time.Minute)
	e.observeQuota(sample("a", "5h", 1, r5.Add(5*time.Hour), at))
	e.observeQuota(sample("a", "7d", 35, r7, at))
	v5, v7 := viewOf(t, e, "a", "5h", at), viewOf(t, e, "a", "7d", at)
	if v5.EstimateStage != stageInsufficient || v7.EstimateStage != stageFormal {
		t.Fatalf("after 5h reset: 5h=%s 7d=%s", v5.EstimateStage, v7.EstimateStage)
	}
	wantHistory(t, v5, true, 50, "")
	wantHistory(t, v7, false, 0, historyReasonCurrentFormal)
	if !approx(*v7.Estimate.FullCapacity, 50, 1e-9) || v7.Estimate.N != 5 {
		t.Fatalf("7d formal = %+v, want $50 from its own 5 observations", v7.Estimate)
	}
}
