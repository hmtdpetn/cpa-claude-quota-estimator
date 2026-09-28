package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

const fakeToken = "sk-ant-oat01-FAKE-TOKEN-VALUE-0123456789abcdefghijklmnop"

type fakeHost struct {
	mu       sync.Mutex
	entries  []hostAuthFileEntry
	auth     map[string]string
	respond  func(req hostHTTPRequest) (hostHTTPResponse, error)
	requests []hostHTTPRequest
	logs     []string
}

func (f *fakeHost) listAuth() ([]hostAuthFileEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]hostAuthFileEntry(nil), f.entries...), nil
}

func (f *fakeHost) getAuthJSON(authIndex string) (json.RawMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, ok := f.auth[authIndex]
	if !ok {
		return nil, errors.New("auth not found")
	}
	return json.RawMessage(raw), nil
}

func (f *fakeHost) doHTTP(req hostHTTPRequest) (hostHTTPResponse, error) {
	f.mu.Lock()
	f.requests = append(f.requests, req)
	respond := f.respond
	f.mu.Unlock()
	return respond(req)
}

func (f *fakeHost) log(level, message string, fields map[string]any) {
	raw, _ := json.Marshal(fields)
	f.mu.Lock()
	f.logs = append(f.logs, level+" "+message+" "+string(raw))
	f.mu.Unlock()
}

func (f *fakeHost) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func newFakeHost(status int, body string, headers http.Header) *fakeHost {
	return &fakeHost{
		entries: []hostAuthFileEntry{{AuthIndex: "idx1", Name: "claude-x.json", Type: "claude", Email: "someone@example.com", AccountType: "oauth"}},
		auth:    map[string]string{"idx1": `{"type":"claude","access_token":"` + fakeToken + `","refresh_token":"rt-secret","expired":"2099-01-01T00:00:00Z"}`},
		respond: func(hostHTTPRequest) (hostHTTPResponse, error) {
			return hostHTTPResponse{StatusCode: status, Headers: headers, Body: []byte(body)}, nil
		},
	}
}

const usageBody = `{
 "five_hour": {"utilization": 28.0, "resets_at": "2026-09-28T15:00:00.412345+00:00"},
 "seven_day": {"utilization": 36.0, "resets_at": "2026-10-02T09:00:00.901+00:00"},
 "seven_day_opus": {"utilization": 12.5, "resets_at": "2026-10-02T09:00:00+00:00"},
 "seven_day_oauth_apps": null,
 "extra_usage": {"is_enabled": false}
}`

func testPoller(host *fakeHost, cfg pluginConfig) (*quotaPoller, *[]quotaSample) {
	var got []quotaSample
	p := newQuotaPoller(host, cfg, func(b quotaBatch) { got = append(got, b.Samples...) }, nil)
	p.started = t0.Add(-time.Hour)
	p.now = func() time.Time { return t0 }
	return p, &got
}

func TestParseUsageResponse(t *testing.T) {
	samples, _, err := parseUsageResponse("a", []byte(usageBody), t0)
	if err != nil {
		t.Fatal(err)
	}
	byWin := map[string]quotaSample{}
	for _, s := range samples {
		byWin[s.Window] = s
	}
	if len(byWin) != 3 {
		t.Fatalf("windows = %v", byWin)
	}
	if byWin["5h"].Util != 28 || byWin["7d"].Util != 36 || byWin["7d_opus"].Util != 12.5 {
		t.Fatalf("utilization parsed wrong: %+v", byWin)
	}
	if byWin["5h"].ResetsAt.UTC().Hour() != 15 || byWin["5h"].Source != "poll" {
		t.Fatalf("reset parsed wrong: %+v", byWin["5h"])
	}
	if _, _, err := parseUsageResponse("a", []byte(`{"x":1}`), t0); err == nil {
		t.Fatalf("expected error for response without windows")
	}
	idle, _, err := parseUsageResponse("a", []byte(`{"five_hour":{"utilization":0,"resets_at":null}}`), t0)
	if err != nil || len(idle) != 1 || !idle[0].ResetsAt.IsZero() {
		t.Fatalf("idle window = %+v, %v", idle, err)
	}
}

func TestParseRateLimitHeaders(t *testing.T) {
	h := http.Header{}
	h.Set("Anthropic-Ratelimit-Unified-5h-Utilization", "0.42")
	h.Set("Anthropic-Ratelimit-Unified-5h-Reset", "1790600000")
	h.Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.305")
	h.Set("Anthropic-Ratelimit-Unified-7d-Reset", "1791000000")
	h.Set("Anthropic-Ratelimit-Unified-7d_oi-Utilization", "0.1")
	h.Set("Anthropic-Ratelimit-Unified-Status", "allowed")
	h.Set("Anthropic-Ratelimit-Unified-Nothing-Utilization", "0.5") // no reset: ignored
	h.Set("Set-Cookie", "session=secret")
	s, _ := parseRateLimitHeaders("a", h, t0)
	if len(s) != 2 {
		t.Fatalf("samples = %+v", s)
	}
	if s[0].Window != "5h" || !approx(s[0].Util, 42, 1e-9) || s[0].ResetsAt.Unix() != 1790600000 || s[0].Source != "header" {
		t.Fatalf("5h sample = %+v", s[0])
	}
	if s[1].Window != "7d" || !approx(s[1].Util, 30.5, 1e-9) {
		t.Fatalf("7d sample = %+v", s[1])
	}
}

func TestPollerFetchSuccessAndTokenHandling(t *testing.T) {
	host := newFakeHost(200, usageBody, nil)
	p, got := testPoller(host, defaultConfig())
	p.runOnce()
	if host.requestCount() != 1 || len(*got) != 3 {
		t.Fatalf("requests=%d samples=%d", host.requestCount(), len(*got))
	}
	req := host.requests[0]
	if req.URL != claudeUsageURL || req.Method != http.MethodGet {
		t.Fatalf("request = %+v", req)
	}
	if req.Headers["Authorization"][0] != "Bearer "+fakeToken || req.Headers["anthropic-beta"][0] != "oauth-2025-04-20" {
		t.Fatalf("headers = %v", req.Headers)
	}
	// Polled again immediately: interval not elapsed, no request.
	p.runOnce()
	if host.requestCount() != 1 {
		t.Fatalf("poller ignored its interval")
	}
	p.now = func() time.Time { return t0.Add(31 * time.Minute) }
	p.runOnce()
	if host.requestCount() != 2 {
		t.Fatalf("poller did not poll after interval")
	}
	snap, _ := json.Marshal(p.snapshot("idx1"))
	if strings.Contains(string(snap), "sk-ant") || strings.Contains(string(snap), "rt-secret") {
		t.Fatalf("snapshot leaks token: %s", snap)
	}
}

// Case H: 429 keeps last-known-good data and honours Retry-After.
func TestCaseH_RateLimitedKeepsLastKnownGood(t *testing.T) {
	host := newFakeHost(200, usageBody, nil)
	r := newRuntime(host)
	r.eng = newEngine(engineConfigFrom(defaultConfig()), nil)
	p, _ := testPoller(host, defaultConfig())
	p.deliver = func(b quotaBatch) {
		for _, x := range b.Samples {
			r.eng.observeQuota(x)
		}
	}
	p.runOnce()
	before := r.eng.windowViews("idx1", t0, defaultConfig())
	if len(before) != 3 {
		t.Fatalf("windows after first poll = %d", len(before))
	}

	hdr := http.Header{}
	hdr.Set("Retry-After", "7200")
	host.respond = func(hostHTTPRequest) (hostHTTPResponse, error) {
		return hostHTTPResponse{StatusCode: 429, Headers: hdr, Body: []byte(`{"error":"rate_limited"}`)}, nil
	}
	p.now = func() time.Time { return t0.Add(31 * time.Minute) }
	p.runOnce()
	if host.requestCount() != 2 {
		t.Fatalf("requests = %d", host.requestCount())
	}
	st := p.state["idx1"]
	wantNext := t0.Add(31*time.Minute + 2*time.Hour)
	if st.NextAllowed.Before(wantNext) || st.Failures != 1 || st.LastStatus != 429 {
		t.Fatalf("state after 429 = %+v", st.fetchStateRow)
	}
	after := r.eng.windowViews("idx1", t0.Add(31*time.Minute), defaultConfig())
	if len(after) != 3 || after[1].Current["utilization"].(float64) != 36 {
		t.Fatalf("last-known-good lost: %+v", after)
	}
	// Scheduled polls and manual refreshes both respect Retry-After.
	p.now = func() time.Time { return t0.Add(90 * time.Minute) }
	p.runOnce()
	if host.requestCount() != 2 {
		t.Fatalf("polled during Retry-After window")
	}
	res := p.requestRefresh("idx1")
	if len(res) != 1 || res[0].Status != "backoff" || res[0].RetryAt == nil {
		t.Fatalf("manual refresh during backoff = %+v", res)
	}
	// Model traffic is unaffected: usage still records.
	r.eng.recordUsage(priced("idx1", "claude-opus-4-6", 1, t0.Add(91*time.Minute)))
	if c := r.eng.scopeCounters("idx1", scopeAll); c.Requests != 1 {
		t.Fatalf("usage blocked by quota failure")
	}
	for _, l := range host.logs {
		if strings.Contains(l, "sk-ant") || strings.Contains(l, "rt-secret") {
			t.Fatalf("log leaks token: %s", l)
		}
	}
}

func TestBackoffGrowsAndCaps(t *testing.T) {
	host := newFakeHost(503, `oops`, nil)
	p, _ := testPoller(host, defaultConfig())
	now := t0
	var gaps []time.Duration
	for i := 0; i < 8; i++ {
		p.now = func() time.Time { return now }
		p.fetchAccount("idx1")
		gaps = append(gaps, p.state["idx1"].NextAllowed.Sub(now))
		now = p.state["idx1"].NextAllowed
	}
	if gaps[0] != 5*time.Minute || gaps[1] != 10*time.Minute || gaps[2] != 20*time.Minute {
		t.Fatalf("backoff = %v", gaps)
	}
	if gaps[7] != backoffMax {
		t.Fatalf("backoff not capped: %v", gaps)
	}
}

func TestManualRefreshCooldownAndDedup(t *testing.T) {
	host := newFakeHost(200, usageBody, nil)
	p, _ := testPoller(host, defaultConfig())
	p.refreshAccounts(true)
	if r := p.requestRefresh(""); len(r) != 1 || r[0].Status != "scheduled" {
		t.Fatalf("first refresh = %+v", r)
	}
	if r := p.requestRefresh("idx1"); r[0].Status != "already_scheduled" {
		t.Fatalf("duplicate refresh = %+v", r)
	}
	p.runOnce()
	if host.requestCount() != 1 {
		t.Fatalf("requests = %d", host.requestCount())
	}
	p.now = func() time.Time { return t0.Add(time.Minute) }
	if r := p.requestRefresh("idx1"); r[0].Status != "cooldown" {
		t.Fatalf("refresh inside cooldown = %+v", r)
	}
	if r := p.requestRefresh("nope"); r[0].Status != "unknown_account" {
		t.Fatalf("unknown account = %+v", r)
	}
	// Concurrent refresh requests schedule exactly one fetch.
	p.now = func() time.Time { return t0.Add(40 * time.Minute) }
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); p.requestRefresh("idx1") }()
	}
	wg.Wait()
	p.runOnce()
	if host.requestCount() != 2 {
		t.Fatalf("concurrent refreshes produced %d requests", host.requestCount()-1)
	}
}

func TestExpiredTokenNotRefreshed(t *testing.T) {
	host := newFakeHost(200, usageBody, nil)
	host.auth["idx1"] = `{"access_token":"` + fakeToken + `","expired":"2026-09-28T11:00:00Z"}`
	p, _ := testPoller(host, defaultConfig())
	p.runOnce()
	if host.requestCount() != 0 {
		t.Fatalf("called endpoint with an expired token")
	}
	if p.state["idx1"].LastError != "token_expired_waiting_for_cpa_refresh" {
		t.Fatalf("state = %+v", p.state["idx1"].fetchStateRow)
	}
}

func TestStartupDelayAndDisabledAccounts(t *testing.T) {
	host := newFakeHost(200, usageBody, nil)
	host.entries = append(host.entries,
		hostAuthFileEntry{AuthIndex: "idx2", Type: "claude", Disabled: true},
		hostAuthFileEntry{AuthIndex: "idx3", Type: "codex"},
		hostAuthFileEntry{AuthIndex: "idx4", Type: "claude", AccountType: "api_key"})
	p, _ := testPoller(host, defaultConfig())
	p.started = t0
	p.runOnce()
	if host.requestCount() != 0 {
		t.Fatalf("polled during startup delay")
	}
	p.now = func() time.Time { return t0.Add(3 * time.Minute) }
	p.runOnce()
	if host.requestCount() != 1 {
		t.Fatalf("requests = %d, want 1 (only the enabled OAuth credential)", host.requestCount())
	}
	accounts, _ := p.accountList()
	if _, ok := accounts["idx3"]; ok {
		t.Fatalf("non-Claude credential listed")
	}
	if _, ok := accounts["idx4"]; ok {
		t.Fatalf("API-key credential listed")
	}
	if accounts["idx1"].MaskedEmail != "so***@example.com" {
		t.Fatalf("mask = %q", accounts["idx1"].MaskedEmail)
	}
}

func TestPollingDisabled(t *testing.T) {
	host := newFakeHost(200, usageBody, nil)
	cfg := defaultConfig()
	cfg.QuotaPollingEnabled = false
	p, _ := testPoller(host, cfg)
	p.runOnce()
	if host.requestCount() != 0 {
		t.Fatalf("polled while disabled")
	}
}

func TestRetryAfterParsing(t *testing.T) {
	if d := parseRetryAfter("120", t0); d != 2*time.Minute {
		t.Fatalf("seconds = %v", d)
	}
	if d := parseRetryAfter("0", t0); d != 0 {
		t.Fatalf("zero = %v", d)
	}
	if d := parseRetryAfter(t0.Add(time.Hour).Format(http.TimeFormat), t0); d != time.Hour {
		t.Fatalf("http date = %v", d)
	}
	if d := parseRetryAfter("99999999", t0); d != 24*time.Hour {
		t.Fatalf("cap = %v", d)
	}
}

func TestSanitizeError(t *testing.T) {
	msg := sanitizeError(errors.New("upstream said Bearer " + fakeToken + " is bad"))
	if strings.Contains(msg, "FAKE-TOKEN") || strings.Contains(msg, "sk-ant") {
		t.Fatalf("token leaked: %s", msg)
	}
}
