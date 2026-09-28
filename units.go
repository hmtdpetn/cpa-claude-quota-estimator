package main

import (
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Utilization arrives from two sources with different units. Each source has
// its own parser and its own valid range; nothing guesses the unit from the
// magnitude of a value. Internally utilization is always a percentage 0..100.
//
//   Source A, response headers ("header"):
//     anthropic-ratelimit-unified-<w>-utilization is a FRACTION 0..1
//     (CPA v7.3.11 treats < 1.0 as healthy). Internal value = fraction * 100.
//     Valid range [0, 1]; anything else is rejected.
//
//   Source B, GET /api/oauth/usage ("poll"):
//     <window>.utilization is a PERCENT 0..100. Internal value = value.
//     Valid range [0, 100]; anything else is rejected. Numeric strings are
//     accepted because the endpoint is undocumented; any other type is
//     rejected.
//
// Rejected values never reach the engine. The engine additionally rejects a
// sample whose value is ~100x (or ~1/100x) of a recent sample from the other
// source for the same window ("scale_mismatch"), so a silent unit change in
// the undocumented endpoint cannot pollute estimates.

const (
	sourceHeader = "header"
	sourcePoll   = "poll"

	headerMaxFraction = 1.0
	pollMaxPercent    = 100.0
)

var unifiedUtilHeader = regexp.MustCompile(`^anthropic-ratelimit-unified-([a-z0-9_]+)-utilization$`)

type sampleReject struct {
	Account string
	Window  string
	Source  string
	Reason  string
}

// headerUtilizationToPercent converts a header fraction to percent.
func headerUtilizationToPercent(raw string) (float64, string) {
	u, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	switch {
	case err != nil:
		return 0, "not_a_number"
	case math.IsNaN(u) || math.IsInf(u, 0):
		return 0, "not_finite"
	case u < 0:
		return 0, "negative"
	case u > headerMaxFraction:
		return 0, "header_fraction_out_of_range"
	}
	// Round away binary noise (0.15*100 = 15.000000000000002); header values
	// carry at most a few decimals.
	return math.Round(u*100*1e6) / 1e6, ""
}

// pollUtilizationToPercent validates an /api/oauth/usage percent value.
func pollUtilizationToPercent(raw json.RawMessage) (float64, string) {
	var u float64
	if err := json.Unmarshal(raw, &u); err != nil {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return 0, "not_a_number"
		}
		v, perr := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if perr != nil {
			return 0, "not_a_number"
		}
		u = v
	}
	switch {
	case math.IsNaN(u) || math.IsInf(u, 0):
		return 0, "not_finite"
	case u < 0:
		return 0, "negative"
	case u > pollMaxPercent:
		return 0, "poll_percent_out_of_range"
	}
	return u, ""
}

// parseUsageResponse parses GET /api/oauth/usage. Keys whose value is null or
// has no "utilization" are not windows and are skipped silently.
func parseUsageResponse(account string, body []byte, now time.Time) ([]quotaSample, []sampleReject, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil {
		return nil, nil, errors.New("quota response is not a JSON object")
	}
	keys := make([]string, 0, len(root))
	for k := range root {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []quotaSample
	var rejects []sampleReject
	for _, key := range keys {
		var w map[string]json.RawMessage
		if json.Unmarshal(root[key], &w) != nil || w == nil {
			continue
		}
		rawUtil, ok := w["utilization"]
		if !ok || string(rawUtil) == "null" {
			continue
		}
		window := canonicalWindow(key)
		util, reason := pollUtilizationToPercent(rawUtil)
		if reason != "" {
			rejects = append(rejects, sampleReject{account, window, sourcePoll, reason})
			continue
		}
		s := quotaSample{Account: account, Window: window, Util: util, At: now, Source: sourcePoll}
		if rawReset, ok := w["resets_at"]; ok && string(rawReset) != "null" {
			var str string
			if json.Unmarshal(rawReset, &str) != nil {
				rejects = append(rejects, sampleReject{account, window, sourcePoll, "bad_resets_at"})
				continue
			}
			if str = strings.TrimSpace(str); str != "" {
				t, err := time.Parse(time.RFC3339Nano, str)
				if err != nil {
					rejects = append(rejects, sampleReject{account, window, sourcePoll, "bad_resets_at"})
					continue
				}
				s.ResetsAt = t
			}
		}
		out = append(out, s)
	}
	if len(out) == 0 && len(rejects) == 0 {
		return nil, nil, errors.New("quota response contains no utilization windows")
	}
	return out, rejects, nil
}

// parseRateLimitHeaders extracts passive samples from the headers CPA hands
// to usage.handle. A window without a valid reset time is rejected.
func parseRateLimitHeaders(account string, h map[string][]string, at time.Time) ([]quotaSample, []sampleReject) {
	if len(h) == 0 {
		return nil, nil
	}
	lower := make(map[string]string, len(h))
	for k, v := range h {
		if len(v) > 0 {
			lower[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v[len(v)-1])
		}
	}
	var out []quotaSample
	var rejects []sampleReject
	for name, value := range lower {
		m := unifiedUtilHeader.FindStringSubmatch(name)
		if m == nil {
			continue
		}
		claim := m[1]
		window := canonicalWindow(claim)
		util, reason := headerUtilizationToPercent(value)
		if reason != "" {
			rejects = append(rejects, sampleReject{account, window, sourceHeader, reason})
			continue
		}
		sec, err := strconv.ParseFloat(lower["anthropic-ratelimit-unified-"+claim+"-reset"], 64)
		if err != nil || sec <= 0 || math.IsNaN(sec) || math.IsInf(sec, 0) {
			rejects = append(rejects, sampleReject{account, window, sourceHeader, "missing_reset"})
			continue
		}
		out = append(out, quotaSample{
			Account:  account,
			Window:   window,
			Util:     util,
			ResetsAt: time.Unix(int64(sec), 0),
			At:       at,
			Source:   sourceHeader,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Window < out[j].Window })
	sort.Slice(rejects, func(i, j int) bool { return rejects[i].Window < rejects[j].Window })
	return out, rejects
}

func otherSource(source string) string {
	if source == sourceHeader {
		return sourcePoll
	}
	return sourceHeader
}

// isScaleMismatch reports whether a sample looks like the same quantity in the
// other unit (x100 or /100) compared with a recent sample of the other source.
func isScaleMismatch(s quotaSample, ref quotaSample, maxAge time.Duration) bool {
	if ref.Source == "" || ref.Source == s.Source || s.At.Sub(ref.At) > maxAge || ref.At.Sub(s.At) > maxAge {
		return false
	}
	near := func(a, b float64) bool { return math.Abs(a-b) <= math.Max(2, 0.05*math.Max(a, b)) }
	diff := math.Abs(s.Util - ref.Util)
	if diff < 20 {
		return false
	}
	return (s.Util <= 1 && near(s.Util*100, ref.Util)) || (ref.Util <= 1 && near(ref.Util*100, s.Util))
}
