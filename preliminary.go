package main

import "math"

// Estimate stages describe the data maturity of the current cycle only. The
// formal estimate (robustEstimate over the lookback pool, windowView.estimate)
// is never changed here: it keeps pooling recent cycles, and while the current
// cycle is not formal yet it is shown as a separate historical reference.
// Everything in this file is display-only: computed on demand when a
// management view is rendered, never persisted, and never used by polling,
// usage handling or anything CPA does with a request.
const (
	stageInsufficient = "insufficient"
	stagePreliminary  = "preliminary"
	stageFormal       = "formal"
	stageUnavailable  = "unavailable" // window scope unknown: utilization only

	stageReasonNoActiveWindow   = "no_active_window"
	stageReasonNoObservation    = "no_observation_yet"
	stageReasonNoValidCost      = "quota_moved_without_valid_cost"
	stageReasonUnknownScope     = "window_scope_unknown"
	stageReasonPreliminaryError = "preliminary_unavailable"

	historySource              = "recent_pooled_observations"
	historyReasonCurrentFormal = "current_cycle_formal"
	historyReasonNone          = "no_recent_formal_estimate"
	historyReasonUnknownScope  = "window_scope_unknown"

	preliminaryLabel = "Preliminary estimate · for reference only"
	preliminaryNote  = "Based on the currently observed workload, model mix, and cache behavior. Early estimates may vary substantially and are not an Anthropic-provided USD balance."
	historyLabel     = "Recent historical reference"
	historyNote      = "Based on recent historical observations. The current quota cycle has not yet accumulated enough data for a formal estimate."
)

type preliminaryEstimate struct {
	FullCapacity float64  `json:"full_capacity_usd"`
	Remaining    float64  `json:"remaining_capacity_usd"`
	Observations int      `json:"observation_count"`
	Outliers     int      `json:"outliers_excluded"`
	SpanPct      float64  `json:"utilization_span_percent"`
	CoveragePct  float64  `json:"pricing_coverage_percent"`
	ObservedCost float64  `json:"observed_api_equivalent_cost_usd"`
	Basis        string   `json:"basis"`
	Label        string   `json:"label"`
	Note         string   `json:"note"`
	Warnings     []string `json:"warnings"`
}

// historicalReference republishes the existing pooled formal estimate while
// the current cycle is not formal yet. It is a reference for the current
// cycle, never its formal estimate.
type historicalReference struct {
	Available     bool     `json:"available"`
	Reason        string   `json:"reason,omitempty"`
	FullCapacity  *float64 `json:"full_capacity_usd"`
	Confidence    string   `json:"confidence,omitempty"`
	Observations  int      `json:"observation_count"`
	SpanPct       float64  `json:"utilization_span_percent"`
	LookbackHours float64  `json:"lookback_hours"`
	Source        string   `json:"source"`
	Label         string   `json:"label"`
	Note          string   `json:"note"`
}

func (e *engine) historicalReferenceLocked(k windowKey, stage string, est estimate) *historicalReference {
	h := &historicalReference{Source: historySource, Label: historyLabel, Note: historyNote, LookbackHours: e.lookback(k.Window).Hours()}
	switch {
	case stage == stageUnavailable:
		h.Reason = historyReasonUnknownScope
	case stage == stageFormal:
		h.Reason = historyReasonCurrentFormal
	case est.Status != statusEstimated || est.FullCapacity == nil:
		h.Reason = historyReasonNone
	default:
		v := *est.FullCapacity
		h.Available = true
		h.FullCapacity = &v
		h.Confidence = est.Confidence
		h.Observations = est.N
		h.SpanPct = est.SpanPct
	}
	return h
}

// computePreliminary is a variable only so tests can make it fail.
var computePreliminary = preliminaryFromObservations

// preliminaryFromObservations reuses robustEstimate for validity filtering,
// the median and (from three observations on) MAD outlier rejection, and
// keeps only its point value and basis. It reports no confidence level.
func preliminaryFromObservations(obs []observation, cfg engineConfig, remainingPct, observedCost float64) *preliminaryEstimate {
	est := robustEstimate(obs, cfg)
	if est.N == 0 || !(est.Median > 0) || math.IsInf(est.Median, 0) {
		return nil
	}
	p := &preliminaryEstimate{
		FullCapacity: est.Median,
		Remaining:    est.Median * remainingPct / 100,
		Observations: est.N,
		Outliers:     est.Outliers,
		SpanPct:      est.SpanPct,
		CoveragePct:  est.Coverage * 100,
		ObservedCost: observedCost,
		Basis:        "current_cycle",
		Label:        preliminaryLabel,
		Note:         preliminaryNote,
		Warnings:     []string{},
	}
	switch {
	case est.N == 1:
		p.Warnings = append(p.Warnings, "single_observation")
	case est.N < cfg.MinFormalObservations:
		p.Warnings = append(p.Warnings, "few_observations")
	}
	if est.SpanPct < cfg.MinFormalDelta-1e-9 {
		p.Warnings = append(p.Warnings, "small_utilization_span")
	}
	return p
}

// stageLocked classifies the current cycle. It is formal only when the
// current cycle's own valid observations pass the unchanged formal gates
// (robustEstimate with the same configuration) and the existing formal
// estimate is available to display; a new cycle therefore starts again at
// insufficient even when recent cycles produced a formal estimate. Any
// failure is contained to the view being rendered.
func (e *engine) stageLocked(k windowKey, cy *cycle, est estimate, remainingPct float64) (stage, reason string, p *preliminaryEstimate) {
	switch {
	case windowScope(k.Window) == scopeUnknown:
		return stageUnavailable, stageReasonUnknownScope, nil
	case cy == nil:
		return stageInsufficient, stageReasonNoActiveWindow, nil
	}
	defer func() {
		if recover() != nil {
			stage, reason, p = stageInsufficient, stageReasonPreliminaryError, nil
		}
	}()
	obs := e.cycleObservationsLocked(k, cy.ID)
	if robustEstimate(obs, e.cfg).Status == statusEstimated && est.Status == statusEstimated {
		return stageFormal, "", nil
	}
	if p = computePreliminary(obs, e.cfg, remainingPct, cy.ObservedCost); p != nil {
		return stagePreliminary, "", p
	}
	if len(obs) > 0 {
		return stageInsufficient, stageReasonNoValidCost, nil
	}
	return stageInsufficient, stageReasonNoObservation, nil
}
