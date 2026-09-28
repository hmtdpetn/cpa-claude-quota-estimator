package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

type usageStats struct {
	accepted       atomic.Int64
	dropped        atomic.Int64
	ignored        atomic.Int64
	decodeErrors   atomic.Int64
	processed      atomic.Int64
	headerSample   atomic.Int64
	headerRejected atomic.Int64
	unpriced       atomic.Int64
}

// enqueueUsage runs on the host's shared usage dispatcher thread. It must
// never block: the payload is handed to the worker or dropped.
func (r *runtime) enqueueUsage(raw []byte) {
	ch := r.usageChan()
	if ch == nil {
		r.usage.dropped.Add(1)
		return
	}
	select {
	case ch <- raw:
		r.usage.accepted.Add(1)
	default:
		r.usage.dropped.Add(1)
	}
}

func isClaudeRecord(rec usageRecord) bool {
	p := strings.ToLower(strings.TrimSpace(rec.Provider))
	x := strings.ToLower(strings.TrimSpace(rec.ExecutorType))
	return p == "claude" || p == "anthropic" || strings.Contains(x, "claude")
}

func isAPIKeyAuth(authType string) bool {
	t := strings.ToLower(strings.TrimSpace(authType))
	return t == "apikey" || t == "api_key" || t == "api-key"
}

// requestHash is a stable, non-reversible identifier for one usage record.
// The host does not expose a request id; the session id is only hashed.
func requestHash(rec usageRecord) string {
	h := sha256.New()
	h.Write([]byte(rec.AuthIndex))
	h.Write([]byte{0})
	h.Write([]byte(strconv.FormatInt(rec.RequestedAt.UnixNano(), 10)))
	h.Write([]byte{0})
	h.Write([]byte(rec.Model))
	h.Write([]byte{0})
	h.Write([]byte(rec.SessionID))
	h.Write([]byte{0})
	h.Write([]byte(strconv.FormatInt(int64(rec.Latency), 10)))
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// buildUsageEvent converts a host record into the stored event. Nothing that
// could contain secrets or content (API key, failure body, headers) is kept.
func buildUsageEvent(rec usageRecord, prices *priceBook, now time.Time) usageEvent {
	at := rec.RequestedAt
	if at.IsZero() || at.After(now.Add(time.Hour)) {
		at = now
	}
	if rec.Latency > 0 && rec.Latency < 2*time.Hour {
		at = at.Add(rec.Latency)
	}
	priced := strings.TrimSpace(rec.ResponseModel)
	if priced == "" {
		priced = strings.TrimSpace(rec.Model)
	}
	tokens := tokenCounts{
		Input:      nonNegative(rec.Detail.InputTokens),
		Output:     nonNegative(rec.Detail.OutputTokens),
		CacheRead:  nonNegative(rec.Detail.CacheReadTokens),
		CacheWrite: nonNegative(rec.Detail.CacheCreationTokens),
	}
	ev := usageEvent{
		At:            at,
		ReqHash:       requestHash(rec),
		Account:       rec.AuthIndex,
		Model:         truncate(rec.Model, 120),
		ResponseModel: truncate(rec.ResponseModel, 120),
		PricedModel:   truncate(normalizeModelID(priced), 120),
		Family:        modelFamily(priced),
		Tokens:        tokens,
		Reasoning:     nonNegative(rec.Detail.ReasoningTokens),
		Success:       !rec.Failed,
		Status:        rec.Failure.StatusCode,
		Stream:        rec.Stream,
	}
	if ev.Success && ev.Status == 0 {
		ev.Status = 200
	}
	if p, ok := prices.lookup(priced); ok {
		c := p.cost(tokens)
		ev.Cost = &c
		ev.PriceSource = p.Source
	} else {
		ev.PriceSource = "unknown"
	}
	return ev
}

func (r *runtime) processUsage(raw []byte) {
	var rec usageRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		r.usage.decodeErrors.Add(1)
		return
	}
	cfg := r.config()
	if !isClaudeRecord(rec) || strings.TrimSpace(rec.AuthIndex) == "" {
		r.usage.ignored.Add(1)
		return
	}
	if isAPIKeyAuth(rec.AuthType) && !cfg.IncludeAPIKeyAccounts {
		r.usage.ignored.Add(1)
		return
	}
	ev := buildUsageEvent(rec, r.prices, time.Now())
	if ev.Cost == nil {
		r.usage.unpriced.Add(1)
	}
	// Header samples describe the credential state when this response
	// started, so they are applied before this request's own cost.
	if cfg.PassiveHeaderSamples {
		samples, rejects := parseRateLimitHeaders(rec.AuthIndex, rec.ResponseHeaders, ev.At)
		for _, s := range samples {
			r.eng.observeQuota(s)
			r.usage.headerSample.Add(1)
		}
		for _, rj := range rejects {
			r.eng.noteReject(rj)
			r.usage.headerRejected.Add(1)
		}
	}
	r.eng.recordUsage(ev)
	r.usage.processed.Add(1)
}

func nonNegative(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n]
	}
	return s
}
