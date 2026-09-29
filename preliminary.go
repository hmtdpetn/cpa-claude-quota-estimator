package main

import "math"

// Estimate stages shown per window. "formal" is exactly the gated estimate
// robustEstimate produces over the lookback pool; this file never changes it.
// A preliminary estimate is display-only: it is computed on demand when a
// management view is rendered, is never persisted, and never feeds the formal
// estimate, polling, usage handling or anything CPA does with a request.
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

	preliminaryLabel = "Preliminary estimate · for reference only"
	preliminaryNote  = "Based on the currently observed workload, model mix, and cache behavior. Early estimates may vary substantially and are not an Anthropic-provided USD balance."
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

// safePreliminary contains any failure of the preliminary computation to the
// view being rendered.
func safePreliminary(obs []observation, cfg engineConfig, remainingPct, observedCost float64) (p *preliminaryEstimate, failed bool) {
	defer func() {
		if recover() != nil {
			p, failed = nil, true
		}
	}()
	return computePreliminary(obs, cfg, remainingPct, observedCost), false
}

// stageLocked classifies one window. A formal estimate always wins; otherwise
// only valid observations of the current cycle count, so a new cycle starts
// from zero and never inherits the previous cycle's early number.
func (e *engine) stageLocked(k windowKey, cy *cycle, est estimate, remainingPct float64) (string, string, *preliminaryEstimate) {
	switch {
	case windowScope(k.Window) == scopeUnknown:
		return stageUnavailable, stageReasonUnknownScope, nil
	case est.Status == statusEstimated:
		return stageFormal, "", nil
	case cy == nil:
		return stageInsufficient, stageReasonNoActiveWindow, nil
	}
	obs := e.cycleObservationsLocked(k, cy.ID)
	p, failed := safePreliminary(obs, e.cfg, remainingPct, cy.ObservedCost)
	switch {
	case failed:
		return stageInsufficient, stageReasonPreliminaryError, nil
	case p != nil:
		return stagePreliminary, "", p
	case len(obs) > 0:
		return stageInsufficient, stageReasonNoValidCost, nil
	}
	return stageInsufficient, stageReasonNoObservation, nil
}
