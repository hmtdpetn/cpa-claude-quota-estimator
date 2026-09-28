package main

import (
	"math"
	"testing"
	"time"
)

var t0 = time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)

func testEngine() *engine {
	cfg := engineConfigFrom(defaultConfig())
	return newEngine(cfg, nil)
}

func priced(account, model string, cost float64, at time.Time) usageEvent {
	c := cost
	return usageEvent{At: at, Account: account, Model: model, PricedModel: model, Family: modelFamily(model),
		Cost: &c, Success: true, Tokens: tokenCounts{Input: 1000}}
}

func sample(account, window string, util float64, resets, at time.Time) quotaSample {
	return quotaSample{Account: account, Window: window, Util: util, ResetsAt: resets, At: at, Source: "poll"}
}

func approx(a, b, tol float64) bool { return math.Abs(a-b) <= tol }

// Case A: 20% -> 40% with $0 -> $10 gives a full-capacity observation of $50.
func TestCaseA_BasicSlope(t *testing.T) {
	e := testEngine()
	reset := t0.Add(5 * 24 * time.Hour)
	if r := e.observeQuota(sample("a", "7d", 20, reset, t0)); r != sampleBaseline {
		t.Fatalf("first sample = %s, want baseline", r)
	}
	e.recordUsage(priced("a", "claude-opus-4-6", 10, t0.Add(time.Minute)))
	if r := e.observeQuota(sample("a", "7d", 40, reset, t0.Add(time.Hour))); r != sampleMilestone {
		t.Fatalf("second sample = %s, want milestone", r)
	}
	obs := e.obs[windowKey{"a", "7d"}]
	if len(obs) != 1 || !obs[0].Valid {
		t.Fatalf("observations = %+v", obs)
	}
	if !approx(obs[0].Capacity, 50, 1e-9) {
		t.Fatalf("capacity = %v, want 50", obs[0].Capacity)
	}
	if !approx(obs[0].DCost/obs[0].DUtil, 0.5, 1e-9) {
		t.Fatalf("usd per percent = %v", obs[0].DCost/obs[0].DUtil)
	}
}

// Case B: utilization unchanged while cost grows produces no observation.
func TestCaseB_NoUtilizationChange(t *testing.T) {
	e := testEngine()
	reset := t0.Add(5 * 24 * time.Hour)
	e.observeQuota(sample("a", "7d", 40, reset, t0))
	e.recordUsage(priced("a", "claude-opus-4-6", 10, t0.Add(time.Minute)))
	e.observeQuota(sample("a", "7d", 40, reset, t0.Add(time.Hour)))
	e.recordUsage(priced("a", "claude-opus-4-6", 2, t0.Add(61*time.Minute)))
	if r := e.observeQuota(sample("a", "7d", 40, reset, t0.Add(2*time.Hour))); r != sampleSame {
		t.Fatalf("sample = %s, want same", r)
	}
	if n := len(e.obs[windowKey{"a", "7d"}]); n != 0 {
		t.Fatalf("got %d observations, want 0", n)
	}
}

// Case C: 40% -> 5% with a new resets_at closes the old cycle, opens a new
// one, and never produces a negative slope.
func TestCaseC_ResetClosesCycle(t *testing.T) {
	e := testEngine()
	reset1 := t0.Add(2 * time.Hour)
	e.observeQuota(sample("a", "7d", 30, reset1, t0))
	e.recordUsage(priced("a", "claude-sonnet-4-6", 5, t0.Add(time.Minute)))
	e.observeQuota(sample("a", "7d", 40, reset1, t0.Add(time.Hour)))
	reset2 := reset1.Add(7 * 24 * time.Hour)
	e.recordUsage(priced("a", "claude-sonnet-4-6", 1, t0.Add(3*time.Hour)))
	if r := e.observeQuota(sample("a", "7d", 5, reset2, t0.Add(3*time.Hour))); r != sampleNewCycle {
		t.Fatalf("sample = %s, want new_cycle", r)
	}
	key := windowKey{"a", "7d"}
	if len(e.closed[key]) != 1 {
		t.Fatalf("closed cycles = %d, want 1", len(e.closed[key]))
	}
	old := e.closed[key][0]
	if !old.Closed || old.CloseReason != "reset" || old.MaxUtil != 40 {
		t.Fatalf("old cycle = %+v", old)
	}
	cur := e.windows[key].cur
	if cur == nil || cur.BaselineUtil != 5 || cur.ID == old.ID {
		t.Fatalf("new cycle = %+v", cur)
	}
	for _, o := range e.obs[key] {
		if o.DUtil <= 0 || o.DCost < 0 || o.Capacity < 0 {
			t.Fatalf("negative observation: %+v", o)
		}
	}
	// The new cycle starts from a baseline: no observation spans the reset.
	for _, o := range e.obs[key] {
		if o.CycleID == cur.ID {
			t.Fatalf("new cycle already has an observation: %+v", o)
		}
	}
}

// Case D: three normal slopes and one extreme outlier.
func TestCaseD_OutlierRejected(t *testing.T) {
	cfg := engineConfigFrom(defaultConfig())
	var obs []observation
	for i, perPct := range []float64{0.50, 0.52, 0.49, 5.00} {
		obs = append(obs, observation{Valid: true, Reason: "ok", DUtil: 2, DCost: perPct * 2, Capacity: perPct * 100,
			Requests: 10, Coverage: 1, BAt: t0.Add(time.Duration(i) * time.Hour)})
	}
	est := robustEstimate(obs, cfg)
	if est.Status != statusEstimated {
		t.Fatalf("status = %s (%v)", est.Status, est.Reasons)
	}
	if est.Outliers != 1 {
		t.Fatalf("outliers = %d, want 1", est.Outliers)
	}
	if *est.FullCapacity < 49 || *est.FullCapacity > 52 {
		t.Fatalf("estimate = %v, want about 50", *est.FullCapacity)
	}
	if est.Max > 52 {
		t.Fatalf("max inlier = %v, outlier leaked", est.Max)
	}
}

// Case D through the engine: the same slopes arrive as real samples.
func TestCaseD_EnginePath(t *testing.T) {
	e := testEngine()
	reset := t0.Add(6 * 24 * time.Hour)
	util := 10.0
	at := t0
	e.observeQuota(sample("a", "7d", util, reset, at))
	for _, perPct := range []float64{0.50, 0.52, 0.49, 5.00} {
		at = at.Add(time.Hour)
		e.recordUsage(priced("a", "claude-opus-4-6", perPct*2, at))
		util += 2
		e.observeQuota(sample("a", "7d", util, reset, at.Add(time.Minute)))
	}
	views := e.windowViews("a", at.Add(2*time.Minute), defaultConfig())
	if len(views) != 1 {
		t.Fatalf("views = %d", len(views))
	}
	est := views[0].Estimate
	if est.Status != statusEstimated || *est.FullCapacity > 52 || *est.FullCapacity < 49 {
		t.Fatalf("estimate = %+v", est)
	}
	wantRemaining := *est.FullCapacity * (100 - util) / 100
	if !approx(*est.Remaining, wantRemaining, 1e-9) {
		t.Fatalf("remaining = %v, want %v", *est.Remaining, wantRemaining)
	}
}

// Case E: the plugin starts at 70%; pre-install usage is never attributed.
func TestCaseE_MidCycleStart(t *testing.T) {
	e := testEngine()
	reset := t0.Add(3 * 24 * time.Hour)
	if r := e.observeQuota(sample("a", "7d", 70, reset, t0)); r != sampleBaseline {
		t.Fatalf("sample = %s", r)
	}
	key := windowKey{"a", "7d"}
	if len(e.obs[key]) != 0 {
		t.Fatalf("baseline created an observation")
	}
	v := e.windowViews("a", t0.Add(time.Minute), defaultConfig())[0]
	if v.Estimate.Status == statusEstimated || v.Estimate.FullCapacity != nil || v.Estimate.UsedEquivalent != nil {
		t.Fatalf("estimate from a single baseline: %+v", v.Estimate)
	}
	if v.Observed["api_equivalent_usd"].(float64) != 0 {
		t.Fatalf("observed cost should start at 0 after baseline")
	}
	if v.Observed["since_utilization"].(float64) != 70 {
		t.Fatalf("baseline utilization not reported")
	}
	// Usage then moves 70 -> 72: only the delta is used.
	e.recordUsage(priced("a", "claude-opus-4-6", 3, t0.Add(10*time.Minute)))
	e.observeQuota(sample("a", "7d", 72, reset, t0.Add(20*time.Minute)))
	o := e.obs[key][0]
	if !approx(o.Capacity, 150, 1e-9) || o.AUtil != 70 {
		t.Fatalf("observation = %+v, want $3 / 2%% = $150", o)
	}
}

// Case F: an unknown model keeps its tokens but never counts as $0.
func TestCaseF_UnknownModel(t *testing.T) {
	book := newPriceBook()
	rec := usageRecord{Provider: "claude", AuthIndex: "a", Model: "claude-future-9", RequestedAt: t0,
		Detail: usageDetail{InputTokens: 1200, OutputTokens: 300, CacheReadTokens: 50, CacheCreationTokens: 7}}
	ev := buildUsageEvent(rec, book, t0)
	if ev.Cost != nil || ev.PriceSource != "unknown" {
		t.Fatalf("unknown model priced: %+v", ev)
	}
	if ev.Tokens.Input != 1200 || ev.Tokens.Output != 300 || ev.Tokens.CacheRead != 50 || ev.Tokens.CacheWrite != 7 {
		t.Fatalf("tokens lost: %+v", ev.Tokens)
	}
	e := testEngine()
	reset := t0.Add(4 * 24 * time.Hour)
	e.observeQuota(sample("a", "7d", 10, reset, t0))
	ev.At = t0.Add(time.Minute)
	e.recordUsage(ev)
	e.observeQuota(sample("a", "7d", 12, reset, t0.Add(time.Hour)))
	o := e.obs[windowKey{"a", "7d"}][0]
	if o.Valid {
		t.Fatalf("observation with only unpriced traffic must be invalid: %+v", o)
	}
	c := e.scopeCounters("a", scopeAll)
	if c.Requests != 1 || c.Unpriced != 1 || c.Cost != 0 {
		t.Fatalf("counters = %+v", c)
	}
	// Mixed interval below the coverage threshold is also excluded.
	e.recordUsage(priced("a", "claude-opus-4-6", 1, t0.Add(61*time.Minute)))
	ev.At = t0.Add(62 * time.Minute)
	e.recordUsage(ev)
	e.observeQuota(sample("a", "7d", 14, reset, t0.Add(2*time.Hour)))
	o2 := e.obs[windowKey{"a", "7d"}][1]
	if o2.Valid || o2.Reason != "low_pricing_coverage" {
		t.Fatalf("coverage 50%% interval = %+v", o2)
	}
}

func TestStaleSampleIgnored(t *testing.T) {
	e := testEngine()
	reset := t0.Add(24 * time.Hour)
	e.observeQuota(sample("a", "7d", 30, reset, t0))
	older := reset.Add(-7 * 24 * time.Hour)
	if r := e.observeQuota(sample("a", "7d", 90, older, t0.Add(time.Minute))); r != sampleStale {
		t.Fatalf("sample = %s, want stale", r)
	}
	if e.windows[windowKey{"a", "7d"}].cur.MaxUtil != 30 {
		t.Fatalf("stale sample changed utilization")
	}
}

func TestResetJitterIsSameWindow(t *testing.T) {
	e := testEngine()
	reset := t0.Add(24 * time.Hour)
	e.observeQuota(sample("a", "7d", 30, reset, t0))
	if r := e.observeQuota(sample("a", "7d", 31, reset.Add(700*time.Millisecond), t0.Add(time.Minute))); r != sampleMilestone {
		t.Fatalf("jittered reset = %s, want milestone", r)
	}
	if len(e.closed[windowKey{"a", "7d"}]) != 0 {
		t.Fatalf("jitter closed the cycle")
	}
}

func TestSingleLowSampleNotReset(t *testing.T) {
	e := testEngine()
	reset := t0.Add(24 * time.Hour)
	e.observeQuota(sample("a", "5h", 60, reset, t0))
	if r := e.observeQuota(sample("a", "5h", 20, reset, t0.Add(10*time.Second))); r != sampleDropIgnore {
		t.Fatalf("single drop = %s", r)
	}
	if r := e.observeQuota(sample("a", "5h", 61, reset, t0.Add(20*time.Second))); r != sampleMilestone {
		t.Fatalf("recovery = %s", r)
	}
	// Confirmed drop: two low samples at least a minute apart.
	e.observeQuota(sample("a", "5h", 2, reset, t0.Add(time.Minute)))
	if r := e.observeQuota(sample("a", "5h", 3, reset, t0.Add(3*time.Minute))); r != sampleNewCycle {
		t.Fatalf("confirmed drop = %s, want new_cycle", r)
	}
	if e.closed[windowKey{"a", "5h"}][0].CloseReason != "early_reset" {
		t.Fatalf("close reason = %s", e.closed[windowKey{"a", "5h"}][0].CloseReason)
	}
}

func TestSubThresholdDeltasAccumulate(t *testing.T) {
	e := testEngine()
	reset := t0.Add(24 * time.Hour)
	e.observeQuota(sample("a", "7d", 10, reset, t0))
	e.recordUsage(priced("a", "claude-opus-4-6", 1, t0.Add(time.Minute)))
	e.observeQuota(sample("a", "7d", 10.5, reset, t0.Add(2*time.Minute)))
	if len(e.obs[windowKey{"a", "7d"}]) != 0 {
		t.Fatalf("0.5 point delta produced an observation")
	}
	e.recordUsage(priced("a", "claude-opus-4-6", 1, t0.Add(3*time.Minute)))
	e.observeQuota(sample("a", "7d", 11, reset, t0.Add(4*time.Minute)))
	o := e.obs[windowKey{"a", "7d"}]
	if len(o) != 1 || !approx(o[0].DCost, 2, 1e-9) || !approx(o[0].DUtil, 1, 1e-9) {
		t.Fatalf("accumulated observation = %+v", o)
	}
}

func TestModelScopedWindowUsesFamilyCost(t *testing.T) {
	e := testEngine()
	reset := t0.Add(3 * 24 * time.Hour)
	e.observeQuota(sample("a", "7d_opus", 10, reset, t0))
	e.recordUsage(priced("a", "claude-sonnet-4-6", 100, t0.Add(time.Minute)))
	e.recordUsage(priced("a", "claude-opus-4-6", 4, t0.Add(2*time.Minute)))
	e.observeQuota(sample("a", "7d_opus", 12, reset, t0.Add(time.Hour)))
	o := e.obs[windowKey{"a", "7d_opus"}][0]
	if !approx(o.DCost, 4, 1e-9) || !approx(o.Capacity, 200, 1e-9) {
		t.Fatalf("model-scoped observation = %+v", o)
	}
}

func TestUnknownScopeNeverEstimates(t *testing.T) {
	e := testEngine()
	reset := t0.Add(3 * 24 * time.Hour)
	e.observeQuota(sample("a", "7d_oi", 10, reset, t0))
	e.recordUsage(priced("a", "claude-opus-4-6", 4, t0.Add(time.Minute)))
	e.observeQuota(sample("a", "7d_oi", 30, reset, t0.Add(time.Hour)))
	if len(e.obs[windowKey{"a", "7d_oi"}]) != 0 {
		t.Fatalf("unknown scope produced observations")
	}
	v := e.windowViews("a", t0.Add(time.Hour), defaultConfig())[0]
	if v.Estimate.Status != statusUnavailable || v.Current["utilization"].(float64) != 30 {
		t.Fatalf("view = %+v", v)
	}
}

func TestZeroCostIntervalExcluded(t *testing.T) {
	e := testEngine()
	reset := t0.Add(3 * 24 * time.Hour)
	e.observeQuota(sample("a", "7d", 10, reset, t0))
	e.observeQuota(sample("a", "7d", 15, reset, t0.Add(time.Hour)))
	o := e.obs[windowKey{"a", "7d"}][0]
	if o.Valid || o.Reason != "no_observed_cost" {
		t.Fatalf("observation = %+v", o)
	}
}

func TestInsufficientUntilGates(t *testing.T) {
	cfg := engineConfigFrom(defaultConfig())
	one := []observation{{Valid: true, Reason: "ok", DUtil: 1, DCost: 0.5, Capacity: 50, Requests: 3, Coverage: 1}}
	if est := robustEstimate(one, cfg); est.Status != statusCollecting || est.FullCapacity != nil {
		t.Fatalf("1%% span estimated: %+v", est)
	}
	three := append(one, one[0], one[0])
	if est := robustEstimate(three, cfg); est.Status != statusCollecting {
		t.Fatalf("3 obs but only 3%% span estimated: %+v", est)
	}
	five := append(three, one[0], one[0])
	if est := robustEstimate(five, cfg); est.Status != statusEstimated {
		t.Fatalf("5 obs / 5%% span not estimated: %+v", est)
	}
}

func TestConfidenceLevels(t *testing.T) {
	cfg := engineConfigFrom(defaultConfig())
	mk := func(n int, dutil float64, spread float64) []observation {
		var out []observation
		for i := 0; i < n; i++ {
			c := 100 + spread*float64(i%3-1)
			out = append(out, observation{Valid: true, Reason: "ok", DUtil: dutil, DCost: c * dutil / 100, Capacity: c, Requests: 5, Coverage: 1})
		}
		return out
	}
	if est := robustEstimate(mk(3, 2, 1), cfg); est.Confidence != confLow {
		t.Fatalf("3 obs = %s, want low", est.Confidence)
	}
	if est := robustEstimate(mk(6, 2, 1), cfg); est.Confidence != confMedium {
		t.Fatalf("6 obs / 12%% = %s, want medium", est.Confidence)
	}
	if est := robustEstimate(mk(10, 3, 1), cfg); est.Confidence != confHigh {
		t.Fatalf("10 obs / 30%% = %s, want high", est.Confidence)
	}
	est := robustEstimate(mk(10, 3, 1), cfg)
	applyFreshness(&est, "7d", 30*time.Hour)
	if est.Confidence != confLow {
		t.Fatalf("stale sample confidence = %s, want low", est.Confidence)
	}
}

func TestBurnRateProjection(t *testing.T) {
	e := testEngine()
	reset := t0.Add(3*24*time.Hour + 4*time.Hour)
	e.observeQuota(sample("a", "7d", 50, reset, t0))
	for i := 1; i <= 12; i++ {
		at := t0.Add(time.Duration(i) * time.Hour)
		e.recordUsage(priced("a", "claude-opus-4-6", 1, at))
		e.observeQuota(sample("a", "7d", 50+float64(i), reset, at))
	}
	now := t0.Add(12 * time.Hour)
	v := e.windowViews("a", now, defaultConfig())[0]
	b := v.Burn
	if !b.Available || !approx(b.PctPerHour, 1, 1e-6) || !approx(b.USDPerHour, 1, 1e-6) {
		t.Fatalf("burn = %+v", b)
	}
	if !b.WillExhaustBeforeReset || b.ExhaustAt == nil || !b.ExhaustAt.Equal(now.Add(38*time.Hour)) {
		t.Fatalf("exhaust = %+v", b)
	}
	// Idle time lowers the rate instead of freezing it.
	later := now.Add(12 * time.Hour)
	b2 := e.windowViews("a", later, defaultConfig())[0].Burn
	if b2.PctPerHour >= b.PctPerHour {
		t.Fatalf("idle rate %v not below active rate %v", b2.PctPerHour, b.PctPerHour)
	}
}

func TestExpiredCycleClosedOnTick(t *testing.T) {
	e := testEngine()
	reset := t0.Add(time.Hour)
	e.observeQuota(sample("a", "5h", 40, reset, t0))
	e.tick(reset.Add(expiryGrace + time.Minute))
	key := windowKey{"a", "5h"}
	if e.windows[key].cur != nil || len(e.closed[key]) != 1 || e.closed[key][0].CloseReason != "expired" {
		t.Fatalf("expired cycle not closed")
	}
}

func TestHistoryKeepsAtLeastTwentyCycles(t *testing.T) {
	cfg := defaultConfig()
	cfg.HistoryCycles = 20
	e := newEngine(engineConfigFrom(cfg), nil)
	reset := t0
	for i := 0; i < 30; i++ {
		reset = reset.Add(5 * time.Hour)
		e.observeQuota(sample("a", "5h", float64(i%50), reset, reset.Add(-4*time.Hour)))
	}
	e.tick(reset.Add(time.Hour))
	if n := len(e.closed[windowKey{"a", "5h"}]); n != 20 {
		t.Fatalf("closed cycles kept = %d, want 20", n)
	}
	if n := len(e.historyView("a", "5h")); n != 20 {
		t.Fatalf("history view = %d, want 20", n)
	}
}
