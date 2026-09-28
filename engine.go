package main

import (
	"math"
	"sort"
	"strings"
	"sync"
	"time"
)

// The engine is pure state: it never performs I/O itself. Usage events and
// quota samples are fed in strictly in arrival order by a single worker, and
// persistence goes through the sink interface, whose failures never reach
// the engine.

const (
	scopeAll     = "all"
	scopeUnknown = "unknown"

	maxMilestonesPerCycle = 2000
	maxObservationsKept   = 5000
	earlyResetDropPoints  = 10.0
	earlyResetMinSpan     = time.Minute
	expiryGrace           = 10 * time.Minute
)

type counters struct {
	Cost     float64 `json:"cost_usd"`
	Requests int64   `json:"requests"`
	Unpriced int64   `json:"unpriced_requests"`
}

type milestone struct {
	At   time.Time
	Util float64
	C    counters
}

type cycle struct {
	ID           int64
	Account      string
	Window       string
	ResetsAt     time.Time
	Start        time.Time
	BaselineAt   time.Time
	BaselineUtil float64
	LastAt       time.Time
	LastUtil     float64
	MaxUtil      float64
	Anchor       milestone
	Milestones   []milestone

	ObservedCost float64
	Requests     int64
	Unpriced     int64
	Tokens       tokenCounts
	ModelCost    map[string]float64
	ModelTokens  map[string]int64

	Closed      bool
	ClosedAt    time.Time
	CloseReason string

	ImpliedCapacity *float64
	SimpleImplied   *float64
	Confidence      string
	ObsCount        int

	dropSince time.Time
	dropCount int
}

type observation struct {
	ID       int64
	Account  string
	Window   string
	CycleID  int64
	AAt      time.Time
	BAt      time.Time
	AUtil    float64
	BUtil    float64
	DUtil    float64
	DCost    float64
	Requests int64
	Coverage float64
	Capacity float64
	Valid    bool
	Reason   string
}

type usageEvent struct {
	At            time.Time
	ReqHash       string
	Account       string
	Model         string
	ResponseModel string
	PricedModel   string
	Family        string
	Tokens        tokenCounts
	Reasoning     int64
	Success       bool
	Status        int
	Cost          *float64
	PriceSource   string
	Stream        bool
}

type quotaSample struct {
	Account  string
	Window   string
	Util     float64 // percent, 0..100
	ResetsAt time.Time
	At       time.Time
	Source   string // "poll" | "header"
}

type sink interface {
	saveEvent(usageEvent)
	saveSample(s quotaSample, cycleID int64, c counters, isMilestone bool)
	saveCycle(c *cycle)
	saveObservation(o observation)
	saveCounters(account, scope string, c counters)
}

type nopSink struct{}

func (nopSink) saveEvent(usageEvent)                          {}
func (nopSink) saveSample(quotaSample, int64, counters, bool) {}
func (nopSink) saveCycle(*cycle)                              {}
func (nopSink) saveObservation(observation)                   {}
func (nopSink) saveCounters(string, string, counters)         {}

type windowKey struct {
	Account string
	Window  string
}

type windowState struct {
	cur       *cycle
	last      quotaSample
	hasSample bool
	bySource  map[string]quotaSample
	rejects   map[string]int
}

func (st *windowState) accept(s quotaSample) {
	st.last, st.hasSample = s, true
	if st.bySource == nil {
		st.bySource = map[string]quotaSample{}
	}
	st.bySource[s.Source] = s
}

func (st *windowState) reject(reason string) {
	if st.rejects == nil {
		st.rejects = map[string]int{}
	}
	st.rejects[reason]++
}

// scaleMismatchMaxAge bounds how old a sample of the other source may be to
// serve as a unit cross-check.
const scaleMismatchMaxAge = 30 * time.Minute

// noteReject records a sample rejected by a parser so the UI can show it.
func (e *engine) noteReject(r sampleReject) {
	if r.Account == "" || r.Window == "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	key := windowKey{r.Account, r.Window}
	st := e.windows[key]
	if st == nil {
		st = &windowState{}
		e.windows[key] = st
	}
	st.reject(r.Source + ":" + r.Reason)
}

type engineConfig struct {
	MinObservationDelta   float64
	MinFormalDelta        float64
	MinFormalObservations int
	MinPricingCoverage    float64
	Lookback5h            time.Duration
	Lookback7d            time.Duration
	HistoryCycles         int
}

func engineConfigFrom(cfg pluginConfig) engineConfig {
	return engineConfig{
		MinObservationDelta:   cfg.MinObservationDelta,
		MinFormalDelta:        cfg.MinFormalDelta,
		MinFormalObservations: cfg.MinFormalObservations,
		MinPricingCoverage:    cfg.MinPricingCoverage,
		Lookback5h:            cfg.Lookback5h,
		Lookback7d:            cfg.Lookback7d,
		HistoryCycles:         cfg.HistoryCycles,
	}
}

type engine struct {
	mu          sync.RWMutex
	cfg         engineConfig
	counters    map[string]map[string]*counters
	windows     map[windowKey]*windowState
	closed      map[windowKey][]*cycle
	obs         map[windowKey][]observation
	nextCycleID int64
	nextObsID   int64
	sink        sink
	now         func() time.Time
}

func newEngine(cfg engineConfig, s sink) *engine {
	if s == nil {
		s = nopSink{}
	}
	return &engine{
		cfg:         cfg,
		counters:    map[string]map[string]*counters{},
		windows:     map[windowKey]*windowState{},
		closed:      map[windowKey][]*cycle{},
		obs:         map[windowKey][]observation{},
		nextCycleID: 1,
		nextObsID:   1,
		sink:        s,
		now:         time.Now,
	}
}

func (e *engine) setConfig(cfg engineConfig) {
	e.mu.Lock()
	e.cfg = cfg
	e.mu.Unlock()
}

// ---- windows ---------------------------------------------------------------

// canonicalWindow maps /api/oauth/usage keys and header names to short ids.
func canonicalWindow(key string) string {
	k := strings.ToLower(strings.TrimSpace(key))
	switch k {
	case "five_hour", "5h":
		return "5h"
	case "seven_day", "7d":
		return "7d"
	}
	if strings.HasPrefix(k, "seven_day_") {
		return "7d_" + strings.TrimPrefix(k, "seven_day_")
	}
	if strings.HasPrefix(k, "five_hour_") {
		return "5h_" + strings.TrimPrefix(k, "five_hour_")
	}
	return k
}

func windowDuration(w string) time.Duration {
	switch {
	case w == "5h" || strings.HasPrefix(w, "5h_"):
		return 5 * time.Hour
	case w == "7d" || strings.HasPrefix(w, "7d_"):
		return 7 * 24 * time.Hour
	}
	return 0
}

// windowTolerance absorbs the sub-second and small drift jitter Anthropic
// returns in resets_at for the same window.
func windowTolerance(w string) time.Duration {
	if windowDuration(w) == 5*time.Hour {
		return 10 * time.Minute
	}
	return time.Hour
}

// windowScope says which requests consume a window: "all" for account-wide
// windows, a model family for model-scoped ones, or "unknown" when the scope
// cannot be derived. Capacity is never estimated for "unknown".
func windowScope(w string) string {
	if w == "5h" || w == "7d" {
		return scopeAll
	}
	for _, family := range []string{"opus", "sonnet", "haiku", "fable", "mythos"} {
		if strings.Contains(w, family) {
			return family
		}
	}
	return scopeUnknown
}

func (e *engine) lookback(w string) time.Duration {
	if windowDuration(w) == 5*time.Hour {
		return e.cfg.Lookback5h
	}
	return e.cfg.Lookback7d
}

// ---- counters --------------------------------------------------------------

func (e *engine) counterFor(account, scope string) *counters {
	m := e.counters[account]
	if m == nil {
		m = map[string]*counters{}
		e.counters[account] = m
	}
	c := m[scope]
	if c == nil {
		c = &counters{}
		m[scope] = c
	}
	return c
}

func (e *engine) scopeCounters(account, scope string) counters {
	if scope == scopeUnknown {
		return counters{}
	}
	return *e.counterFor(account, scope)
}

// ---- usage -----------------------------------------------------------------

func (e *engine) recordUsage(ev usageEvent) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, scope := range []string{scopeAll, ev.Family} {
		c := e.counterFor(ev.Account, scope)
		c.Requests++
		if ev.Cost == nil {
			c.Unpriced++
		} else {
			c.Cost += *ev.Cost
		}
		e.sink.saveCounters(ev.Account, scope, *c)
	}
	for key, st := range e.windows {
		if key.Account != ev.Account || st.cur == nil || st.cur.Closed {
			continue
		}
		cy := st.cur
		scope := windowScope(key.Window)
		if scope == scopeUnknown || (scope != scopeAll && scope != ev.Family) {
			continue
		}
		if ev.At.Before(cy.BaselineAt) || !ev.At.Before(cy.ResetsAt) {
			continue
		}
		cy.Requests++
		if ev.Cost == nil {
			cy.Unpriced++
		} else {
			cy.ObservedCost += *ev.Cost
			cy.ModelCost[ev.PricedModel] += *ev.Cost
		}
		cy.Tokens.Input += ev.Tokens.Input
		cy.Tokens.Output += ev.Tokens.Output
		cy.Tokens.CacheRead += ev.Tokens.CacheRead
		cy.Tokens.CacheWrite += ev.Tokens.CacheWrite
		cy.ModelTokens[ev.PricedModel] += ev.Tokens.Input + ev.Tokens.Output + ev.Tokens.CacheRead + ev.Tokens.CacheWrite
		e.sink.saveCycle(cy)
	}
	e.sink.saveEvent(ev)
}

// ---- quota samples ---------------------------------------------------------

type sampleResult string

const (
	sampleRejected   sampleResult = "rejected"
	sampleIdle       sampleResult = "idle"
	sampleStale      sampleResult = "stale"
	sampleBaseline   sampleResult = "baseline"
	sampleNewCycle   sampleResult = "new_cycle"
	sampleSame       sampleResult = "same"
	sampleMilestone  sampleResult = "milestone"
	sampleDropIgnore sampleResult = "drop_ignored"
	sampleMismatch   sampleResult = "scale_mismatch"
)

func (e *engine) observeQuota(s quotaSample) sampleResult {
	e.mu.Lock()
	defer e.mu.Unlock()
	if s.Account == "" || s.Window == "" || s.At.IsZero() {
		return sampleRejected
	}
	key := windowKey{s.Account, s.Window}
	st := e.windows[key]
	if st == nil {
		st = &windowState{}
		e.windows[key] = st
	}
	// Internal values are percent; parsers already enforce their source's
	// range, this is the last line of defence.
	if math.IsNaN(s.Util) || math.IsInf(s.Util, 0) || s.Util < 0 || s.Util > 100 {
		st.reject(s.Source + ":percent_out_of_range")
		return sampleRejected
	}
	if ref, ok := st.bySource[otherSource(s.Source)]; ok && isScaleMismatch(s, ref, scaleMismatchMaxAge) {
		st.reject(s.Source + ":scale_mismatch")
		return sampleMismatch
	}
	scope := windowScope(s.Window)
	snap := e.scopeCounters(s.Account, scope)

	if s.ResetsAt.IsZero() {
		// No active window (e.g. 5h idle). Close an expired cycle if any.
		if st.cur != nil && s.At.After(st.cur.ResetsAt) {
			e.closeCycleLocked(key, st, s.At, "expired")
		}
		st.accept(s)
		e.sink.saveSample(s, 0, snap, false)
		return sampleIdle
	}

	if st.cur == nil {
		e.openCycleLocked(key, st, s, snap)
		st.accept(s)
		e.sink.saveSample(s, st.cur.ID, snap, true)
		return sampleBaseline
	}

	cy := st.cur
	tol := windowTolerance(s.Window)
	diff := s.ResetsAt.Sub(cy.ResetsAt)
	switch {
	case diff < -tol:
		// A late sample from a window that has already been replaced.
		st.reject(s.Source + ":stale_window")
		e.sink.saveSample(s, 0, snap, false)
		return sampleStale
	case diff > tol:
		e.closeCycleLocked(key, st, s.At, "reset")
		e.openCycleLocked(key, st, s, snap)
		st.accept(s)
		e.sink.saveSample(s, st.cur.ID, snap, true)
		return sampleNewCycle
	}

	// Same window: a value <= 1 whose x100 reading is at or above the current
	// high-water mark is a fraction reported where a percent was expected.
	// It is rejected rather than treated as a drop, so a unit change can never
	// confirm a false early reset.
	if s.Util <= 1 && cy.MaxUtil >= 5 && s.Util*100 >= cy.MaxUtil-2 {
		st.reject(s.Source + ":scale_mismatch")
		return sampleMismatch
	}

	st.accept(s)
	cy.LastAt, cy.LastUtil = s.At, s.Util

	// Utilization never decreases inside one window. A large drop with the same
	// resets_at is only accepted as an early reset after it is confirmed by
	// consecutive samples spanning at least a minute; a single lower value is
	// usually a stale concurrent response.
	if s.Util < cy.MaxUtil-earlyResetDropPoints {
		if cy.dropCount == 0 {
			cy.dropSince = s.At
		}
		cy.dropCount++
		if cy.dropCount >= 2 && s.At.Sub(cy.dropSince) >= earlyResetMinSpan {
			e.closeCycleLocked(key, st, s.At, "early_reset")
			e.openCycleLocked(key, st, s, snap)
			e.sink.saveSample(s, st.cur.ID, snap, true)
			return sampleNewCycle
		}
		e.sink.saveSample(s, cy.ID, snap, false)
		e.sink.saveCycle(cy)
		return sampleDropIgnore
	}
	cy.dropCount = 0

	if s.Util <= cy.MaxUtil+1e-9 {
		e.sink.saveSample(s, cy.ID, snap, false)
		e.sink.saveCycle(cy)
		return sampleSame
	}

	// New high-water mark.
	m := milestone{At: s.At, Util: s.Util, C: snap}
	cy.MaxUtil = s.Util
	cy.Milestones = append(cy.Milestones, m)
	if len(cy.Milestones) > maxMilestonesPerCycle {
		cy.Milestones = cy.Milestones[len(cy.Milestones)-maxMilestonesPerCycle:]
	}
	if scope != scopeUnknown && s.Util-cy.Anchor.Util >= e.cfg.MinObservationDelta-1e-9 {
		o := e.makeObservationLocked(cy, cy.Anchor, m)
		e.addObservationLocked(key, o)
		cy.ObsCount++
		cy.Anchor = m
	}
	e.sink.saveSample(s, cy.ID, snap, true)
	e.sink.saveCycle(cy)
	return sampleMilestone
}

func (e *engine) openCycleLocked(key windowKey, st *windowState, s quotaSample, snap counters) {
	dur := windowDuration(key.Window)
	start := s.ResetsAt.Add(-dur)
	if dur == 0 {
		start = s.At
	}
	base := milestone{At: s.At, Util: s.Util, C: snap}
	cy := &cycle{
		ID:           e.nextCycleID,
		Account:      key.Account,
		Window:       key.Window,
		ResetsAt:     s.ResetsAt,
		Start:        start,
		BaselineAt:   s.At,
		BaselineUtil: s.Util,
		LastAt:       s.At,
		LastUtil:     s.Util,
		MaxUtil:      s.Util,
		Anchor:       base,
		Milestones:   []milestone{base},
		ModelCost:    map[string]float64{},
		ModelTokens:  map[string]int64{},
	}
	e.nextCycleID++
	st.cur = cy
	e.sink.saveCycle(cy)
}

func (e *engine) closeCycleLocked(key windowKey, st *windowState, at time.Time, reason string) {
	cy := st.cur
	if cy == nil {
		return
	}
	cy.Closed = true
	cy.ClosedAt = at
	cy.CloseReason = reason
	est := robustEstimate(e.cycleObservationsLocked(key, cy.ID), e.cfg)
	if est.Status == statusEstimated && est.FullCapacity != nil {
		v := *est.FullCapacity
		cy.ImpliedCapacity = &v
		cy.Confidence = est.Confidence
	} else {
		cy.Confidence = confInsufficient
	}
	span := cy.MaxUtil - cy.BaselineUtil
	coverage := 1.0
	if cy.Requests > 0 {
		coverage = 1 - float64(cy.Unpriced)/float64(cy.Requests)
	}
	if windowScope(key.Window) != scopeUnknown && span >= e.cfg.MinFormalDelta && cy.ObservedCost > 0 && coverage >= e.cfg.MinPricingCoverage {
		v := cy.ObservedCost / (span / 100)
		cy.SimpleImplied = &v
	}
	e.sink.saveCycle(cy)
	list := append(e.closed[key], cy)
	if limit := e.cfg.HistoryCycles; limit > 0 && len(list) > limit {
		list = list[len(list)-limit:]
	}
	e.closed[key] = list
	st.cur = nil
}

func (e *engine) makeObservationLocked(cy *cycle, a, b milestone) observation {
	o := observation{
		ID:      e.nextObsID,
		Account: cy.Account,
		Window:  cy.Window,
		CycleID: cy.ID,
		AAt:     a.At,
		BAt:     b.At,
		AUtil:   a.Util,
		BUtil:   b.Util,
		DUtil:   b.Util - a.Util,
		DCost:   b.C.Cost - a.C.Cost,
	}
	e.nextObsID++
	o.Requests = b.C.Requests - a.C.Requests
	unpriced := b.C.Unpriced - a.C.Unpriced
	o.Coverage = 1
	if o.Requests > 0 {
		o.Coverage = 1 - float64(unpriced)/float64(o.Requests)
	}
	switch {
	case o.DUtil <= 0:
		o.Reason = "no_increase"
	case b.At.Before(a.At):
		o.Reason = "clock_order"
	case o.DCost < 0:
		o.Reason = "negative_cost"
	case o.Requests <= 0 || o.DCost == 0:
		// Utilization moved but CPA saw no priced traffic: the credential was
		// used outside CPA, or usage arrived after the sample.
		o.Reason = "no_observed_cost"
	case o.Coverage < e.cfg.MinPricingCoverage:
		o.Reason = "low_pricing_coverage"
	default:
		o.Valid = true
		o.Reason = "ok"
		o.Capacity = o.DCost / (o.DUtil / 100)
	}
	return o
}

func (e *engine) addObservationLocked(key windowKey, o observation) {
	list := append(e.obs[key], o)
	if len(list) > maxObservationsKept {
		list = list[len(list)-maxObservationsKept:]
	}
	e.obs[key] = list
	e.sink.saveObservation(o)
}

func (e *engine) cycleObservationsLocked(key windowKey, cycleID int64) []observation {
	var out []observation
	for _, o := range e.obs[key] {
		if o.CycleID == cycleID {
			out = append(out, o)
		}
	}
	return out
}

// pooledObservationsLocked returns observations of the current cycle plus
// closed cycles that ended inside the lookback period.
func (e *engine) pooledObservationsLocked(key windowKey, now time.Time) []observation {
	cutoff := now.Add(-e.lookback(key.Window))
	var out []observation
	for _, o := range e.obs[key] {
		if o.BAt.After(cutoff) {
			out = append(out, o)
		}
	}
	return out
}

// tick closes cycles whose reset time has passed without a new sample and
// trims observations older than the longest lookback.
func (e *engine) tick(now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for key, st := range e.windows {
		if st.cur != nil && now.After(st.cur.ResetsAt.Add(expiryGrace)) {
			e.closeCycleLocked(key, st, now, "expired")
		}
	}
	for key, list := range e.obs {
		cutoff := now.Add(-e.lookback(key.Window) - 7*24*time.Hour)
		i := 0
		for i < len(list) && list[i].BAt.Before(cutoff) {
			i++
		}
		if i > 0 {
			e.obs[key] = append([]observation(nil), list[i:]...)
		}
	}
}

// ---- estimation --------------------------------------------------------------

const (
	statusCollecting  = "collecting"
	statusEstimated   = "estimated"
	statusUnavailable = "unavailable"

	confInsufficient = "insufficient"
	confLow          = "low"
	confMedium       = "medium"
	confHigh         = "high"
)

type estimate struct {
	Status           string         `json:"status"`
	FullCapacity     *float64       `json:"full_capacity_usd"`
	Remaining        *float64       `json:"remaining_usd"`
	UsedEquivalent   *float64       `json:"used_equivalent_usd"`
	Median           float64        `json:"median_capacity_usd"`
	Min              float64        `json:"min_capacity_usd"`
	Max              float64        `json:"max_capacity_usd"`
	P25              float64        `json:"p25_capacity_usd"`
	P75              float64        `json:"p75_capacity_usd"`
	Pooled           float64        `json:"pooled_ratio_capacity_usd"`
	RobustCV         float64        `json:"robust_cv"`
	N                int            `json:"observations"`
	Outliers         int            `json:"outliers"`
	Excluded         int            `json:"excluded_invalid"`
	SpanPct          float64        `json:"observed_utilization_span_pct"`
	Coverage         float64        `json:"pricing_coverage"`
	Confidence       string         `json:"confidence"`
	Reasons          []string       `json:"reasons"`
	ExcludedByReason map[string]int `json:"excluded_by_reason,omitempty"`
}

// robustEstimate turns per-interval full-capacity observations into one
// estimate: median as the point value, MAD-based rejection of outliers, and
// explicit gating so tiny utilization movements never produce a number.
func robustEstimate(obs []observation, cfg engineConfig) estimate {
	est := estimate{Status: statusCollecting, Confidence: confInsufficient, Reasons: []string{}}
	var caps []float64
	var valid []observation
	for _, o := range obs {
		if o.Valid && o.Capacity > 0 && !math.IsInf(o.Capacity, 0) && !math.IsNaN(o.Capacity) {
			valid = append(valid, o)
			caps = append(caps, o.Capacity)
		} else {
			est.Excluded++
			if est.ExcludedByReason == nil {
				est.ExcludedByReason = map[string]int{}
			}
			est.ExcludedByReason[o.Reason]++
		}
	}
	if len(caps) == 0 {
		est.Reasons = append(est.Reasons, "no valid observation yet")
		return est
	}
	m := median(caps)
	dev := make([]float64, len(caps))
	for i, c := range caps {
		dev[i] = math.Abs(c - m)
	}
	sigma := 1.4826 * median(dev)
	threshold := math.Max(3.5*sigma, 0.10*m)
	var inCaps []float64
	var span, dCost, dUtil float64
	var reqs, unpricedWeighted float64
	for i, o := range valid {
		if math.Abs(caps[i]-m) > threshold {
			est.Outliers++
			continue
		}
		inCaps = append(inCaps, caps[i])
		span += o.DUtil
		dCost += o.DCost
		dUtil += o.DUtil
		reqs += float64(o.Requests)
		unpricedWeighted += float64(o.Requests) * (1 - o.Coverage)
	}
	est.N = len(inCaps)
	est.SpanPct = span
	sort.Float64s(inCaps)
	est.Median = median(inCaps)
	est.Min = inCaps[0]
	est.Max = inCaps[len(inCaps)-1]
	est.P25 = quantile(inCaps, 0.25)
	est.P75 = quantile(inCaps, 0.75)
	if dUtil > 0 {
		est.Pooled = dCost / (dUtil / 100)
	}
	est.Coverage = 1
	if reqs > 0 {
		est.Coverage = 1 - unpricedWeighted/reqs
	}
	inDev := make([]float64, len(inCaps))
	for i, c := range inCaps {
		inDev[i] = math.Abs(c - est.Median)
	}
	if est.Median > 0 {
		est.RobustCV = 1.4826 * median(inDev) / est.Median
	}
	if est.N < cfg.MinFormalObservations || span < cfg.MinFormalDelta-1e-9 {
		if est.N < cfg.MinFormalObservations {
			est.Reasons = append(est.Reasons, "need more valid observations")
		}
		if span < cfg.MinFormalDelta-1e-9 {
			est.Reasons = append(est.Reasons, "need more quota movement")
		}
		return est
	}
	est.Status = statusEstimated
	v := est.Median
	est.FullCapacity = &v
	est.Confidence = baseConfidence(est, &est.Reasons)
	return est
}

func baseConfidence(est estimate, reasons *[]string) string {
	level := confLow
	switch {
	case est.N >= 8 && est.SpanPct >= 20 && est.RobustCV <= 0.25 && est.Coverage >= 0.98:
		level = confHigh
	case est.N >= 5 && est.SpanPct >= 10 && est.RobustCV <= 0.5 && est.Coverage >= 0.95:
		level = confMedium
	}
	if est.N < 5 {
		*reasons = append(*reasons, "few observations")
	}
	if est.SpanPct < 10 {
		*reasons = append(*reasons, "small utilization span")
	}
	if est.RobustCV > 0.25 {
		*reasons = append(*reasons, "observations disagree")
	}
	if est.Coverage < 0.98 {
		*reasons = append(*reasons, "some requests have unknown prices")
	}
	if est.Outliers*2 > est.N {
		*reasons = append(*reasons, "many outliers")
		level = downgrade(level)
	}
	return level
}

func downgrade(level string) string {
	switch level {
	case confHigh:
		return confMedium
	case confMedium:
		return confLow
	}
	return level
}

// applyFreshness lowers confidence when the newest quota sample is old
// relative to the window length.
func applyFreshness(est *estimate, window string, age time.Duration) {
	if est.Status != statusEstimated {
		return
	}
	fresh, stale := 2*time.Hour, 24*time.Hour
	if windowDuration(window) == 5*time.Hour {
		fresh, stale = 45*time.Minute, 3*time.Hour
	}
	switch {
	case age > stale:
		est.Confidence = confLow
		est.Reasons = append(est.Reasons, "quota sample is stale")
	case age > fresh:
		est.Confidence = downgrade(est.Confidence)
		est.Reasons = append(est.Reasons, "quota sample is not fresh")
	}
}

func median(values []float64) float64 { return quantile(values, 0.5) }

func quantile(values []float64, q float64) float64 {
	if len(values) == 0 {
		return 0
	}
	x := append([]float64(nil), values...)
	sort.Float64s(x)
	pos := q * float64(len(x)-1)
	lo, hi := int(math.Floor(pos)), int(math.Ceil(pos))
	if lo == hi {
		return x[lo]
	}
	return x[lo] + (x[hi]-x[lo])*(pos-float64(lo))
}

// ---- burn rate ---------------------------------------------------------------

type burnRate struct {
	Available              bool       `json:"available"`
	Basis                  string     `json:"basis"`
	HorizonMinutes         float64    `json:"horizon_minutes"`
	PctPerHour             float64    `json:"utilization_pct_per_hour"`
	USDPerHour             float64    `json:"usd_per_hour"`
	HoursToReset           float64    `json:"hours_to_reset"`
	ProjectedAtReset       float64    `json:"projected_utilization_at_reset"`
	WillExhaustBeforeReset bool       `json:"will_exhaust_before_reset"`
	ExhaustAt              *time.Time `json:"projected_exhaust_at"`
}

// computeBurn measures the rate from the milestone at the start of a recent
// horizon up to now, so idle time lowers the rate instead of being ignored.
func computeBurn(cy *cycle, current counters, now time.Time) burnRate {
	b := burnRate{Basis: "projection"}
	if cy == nil || len(cy.Milestones) == 0 {
		return b
	}
	horizon := 24 * time.Hour
	if windowDuration(cy.Window) == 5*time.Hour {
		horizon = 90 * time.Minute
	}
	cutoff := now.Add(-horizon)
	anchor := cy.Milestones[0]
	for _, m := range cy.Milestones {
		if m.At.After(cutoff) {
			break
		}
		anchor = m
	}
	elapsed := now.Sub(anchor.At)
	if elapsed < 10*time.Minute {
		return b
	}
	hours := elapsed.Hours()
	b.Available = true
	b.HorizonMinutes = elapsed.Minutes()
	b.PctPerHour = math.Max(0, cy.MaxUtil-anchor.Util) / hours
	if windowScope(cy.Window) != scopeUnknown {
		b.USDPerHour = math.Max(0, current.Cost-anchor.C.Cost) / hours
	}
	left := cy.ResetsAt.Sub(now)
	if left < 0 {
		left = 0
	}
	b.HoursToReset = left.Hours()
	b.ProjectedAtReset = cy.MaxUtil + b.PctPerHour*b.HoursToReset
	if b.PctPerHour > 0 && cy.MaxUtil < 100 {
		t := now.Add(time.Duration((100 - cy.MaxUtil) / b.PctPerHour * float64(time.Hour)))
		if t.Before(cy.ResetsAt) {
			b.WillExhaustBeforeReset = true
			b.ExhaustAt = &t
		}
	}
	return b
}
