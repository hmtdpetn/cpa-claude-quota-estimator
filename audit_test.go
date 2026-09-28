package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	goruntime "runtime"
	"sort"
	"strings"
	"testing"
	"time"
)

// ---- 1. utilization units --------------------------------------------------

func TestHeaderUtilizationIsFraction(t *testing.T) {
	cases := []struct {
		raw    string
		want   float64
		reject string
	}{
		{"0.25", 25, ""},
		{"1.0", 100, ""},
		{"1", 100, ""},
		{"0", 0, ""},
		{"0.005", 0.5, ""},
		{"1.5", 0, "header_fraction_out_of_range"},
		{"25", 0, "header_fraction_out_of_range"},
		{"-0.1", 0, "negative"},
		{"NaN", 0, "not_finite"},
		{"abc", 0, "not_a_number"},
	}
	for _, c := range cases {
		h := http.Header{}
		h.Set("Anthropic-Ratelimit-Unified-7d-Utilization", c.raw)
		h.Set("Anthropic-Ratelimit-Unified-7d-Reset", "1791000000")
		samples, rejects := parseRateLimitHeaders("a", h, t0)
		if c.reject != "" {
			if len(samples) != 0 || len(rejects) != 1 || rejects[0].Reason != c.reject || rejects[0].Source != sourceHeader {
				t.Errorf("header %q: samples=%+v rejects=%+v, want reject %s", c.raw, samples, rejects, c.reject)
			}
			continue
		}
		if len(samples) != 1 || !approx(samples[0].Util, c.want, 1e-9) || samples[0].Source != sourceHeader {
			t.Errorf("header %q -> %+v, want %v%%", c.raw, samples, c.want)
		}
	}
}

func TestPollUtilizationIsPercent(t *testing.T) {
	cases := []struct {
		raw    string
		want   float64
		reject string
	}{
		{`25.0`, 25, ""},
		{`100.0`, 100, ""},
		{`100`, 100, ""},
		{`0.25`, 0.25, ""}, // a real 0.25%: never rescaled by magnitude
		{`"36.5"`, 36.5, ""},
		{`100.5`, 0, "poll_percent_out_of_range"},
		{`2500`, 0, "poll_percent_out_of_range"},
		{`-1`, 0, "negative"},
		{`true`, 0, "not_a_number"},
		{`"high"`, 0, "not_a_number"},
	}
	for _, c := range cases {
		body := `{"seven_day":{"utilization":` + c.raw + `,"resets_at":"2026-10-02T09:00:00+00:00"}}`
		samples, rejects, err := parseUsageResponse("a", []byte(body), t0)
		if err != nil {
			t.Fatalf("%s: %v", c.raw, err)
		}
		if c.reject != "" {
			if len(samples) != 0 || len(rejects) != 1 || rejects[0].Reason != c.reject || rejects[0].Source != sourcePoll {
				t.Errorf("poll %s: samples=%+v rejects=%+v, want reject %s", c.raw, samples, rejects, c.reject)
			}
			continue
		}
		if len(samples) != 1 || !approx(samples[0].Util, c.want, 1e-9) || samples[0].Source != sourcePoll {
			t.Errorf("poll %s -> %+v, want %v%%", c.raw, samples, c.want)
		}
	}
	// null utilization and non-window keys are skipped, not rejected.
	samples, rejects, err := parseUsageResponse("a", []byte(`{"five_hour":{"utilization":null},"seven_day":{"utilization":10,"resets_at":null},"extra_usage":{"is_enabled":false}}`), t0)
	if err != nil || len(samples) != 1 || len(rejects) != 0 {
		t.Fatalf("null handling: %+v %+v %v", samples, rejects, err)
	}
}

func TestBothSourcesAgreeOnSameUtilization(t *testing.T) {
	h := http.Header{}
	h.Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.25")
	h.Set("Anthropic-Ratelimit-Unified-7d-Reset", "1791000000")
	hs, _ := parseRateLimitHeaders("a", h, t0)
	ps, _, _ := parseUsageResponse("a", []byte(`{"seven_day":{"utilization":25.0,"resets_at":"2026-10-02T09:00:00+00:00"}}`), t0)
	if hs[0].Util != ps[0].Util || hs[0].Util != 25 {
		t.Fatalf("header %v%% vs poll %v%%", hs[0].Util, ps[0].Util)
	}
}

func TestScaleMismatchNeverPollutes(t *testing.T) {
	e := testEngine()
	reset := t0.Add(3 * 24 * time.Hour)
	hdr := sample("a", "7d", 25, reset, t0)
	hdr.Source = sourceHeader
	e.observeQuota(hdr)
	e.recordUsage(priced("a", "claude-opus-4-6", 1, t0.Add(time.Minute)))
	// The endpoint silently switches to fractions: 0.25 (meaning 25%).
	for i := 0; i < 3; i++ {
		poll := sample("a", "7d", 0.25, reset, t0.Add(time.Duration(2+i*30)*time.Minute))
		if r := e.observeQuota(poll); r != sampleMismatch {
			t.Fatalf("fraction-looking poll #%d = %s, want scale_mismatch", i, r)
		}
	}
	key := windowKey{"a", "7d"}
	cy := e.windows[key].cur
	if cy.MaxUtil != 25 || len(e.closed[key]) != 0 || len(e.obs[key]) != 0 || cy.dropCount != 0 {
		t.Fatalf("mismatch polluted state: max=%v closed=%d obs=%d drops=%d", cy.MaxUtil, len(e.closed[key]), len(e.obs[key]), cy.dropCount)
	}
	v := e.windowViews("a", t0.Add(time.Hour), defaultConfig())[0]
	if v.Rejected["poll:scale_mismatch"] != 3 {
		t.Fatalf("rejected counters = %v", v.Rejected)
	}
	// Reverse direction: a poll of 0.5% followed by a header read of 50%.
	e2 := testEngine()
	e2.observeQuota(sample("b", "7d", 0.5, reset, t0))
	h := sample("b", "7d", 50, reset, t0.Add(time.Minute))
	h.Source = sourceHeader
	if r := e2.observeQuota(h); r != sampleMismatch {
		t.Fatalf("x100 header = %s, want scale_mismatch", r)
	}
}

func TestOutOfRangeInternalValueRejected(t *testing.T) {
	e := testEngine()
	if r := e.observeQuota(sample("a", "7d", 250, t0.Add(time.Hour), t0)); r != sampleRejected {
		t.Fatalf("250%% = %s", r)
	}
	if e.windows[windowKey{"a", "7d"}].cur != nil {
		t.Fatalf("out-of-range value opened a cycle")
	}
}

// ---- 2. thinking tokens --------------------------------------------------------

func TestThinkingTokensNotDoubleCharged(t *testing.T) {
	book := newPriceBook()
	rec := usageRecord{Provider: "claude", AuthIndex: "a", Model: "claude-opus-4-6", RequestedAt: t0,
		Detail: usageDetail{OutputTokens: 1000, ReasoningTokens: 300}}
	ev := buildUsageEvent(rec, book, t0)
	want := 1000 * 25.0 / 1e6 // 1000 billed output tokens, not 1300
	if ev.Cost == nil || !approx(*ev.Cost, want, 1e-12) {
		t.Fatalf("cost = %v, want %v (output 1000 incl. 300 thinking)", ev.Cost, want)
	}
	if ev.Tokens.Output != 1000 || ev.Reasoning != 300 {
		t.Fatalf("tokens = %+v reasoning = %d", ev.Tokens, ev.Reasoning)
	}
}

// ---- 3. price parity with CPA Key Billing -----------------------------------

// Production fixture (desensitized): Key Billing v1.3.18 reported ~$0.0930.
// Key Billing displays input as uncached + cache read + cache write, so its
// "input 37021" is 2 uncached + 37019 cache-write tokens. CPA's UsageRecord
// carries the raw Anthropic fields: InputTokens=2, CacheCreationTokens=37019.
func TestKeyBillingParityFixture(t *testing.T) {
	book := newPriceBook()
	rec := usageRecord{Provider: "claude", AuthIndex: "a", Model: "claude-sonnet-5", RequestedAt: t0,
		Detail: usageDetail{InputTokens: 2, CacheCreationTokens: 37019, OutputTokens: 45}}
	ev := buildUsageEvent(rec, book, t0)
	if ev.Cost == nil || !approx(*ev.Cost, 0.0930, 0.00005) {
		t.Fatalf("sonnet-5 fixture cost = %v, want ~0.0930", ev.Cost)
	}
	if ev.Tokens.Input+ev.Tokens.CacheRead+ev.Tokens.CacheWrite != 37021 {
		t.Fatalf("input total = %d, want 37021 as displayed by Key Billing", ev.Tokens.Input+ev.Tokens.CacheWrite)
	}
	// Reading the displayed total as uncached input would bill 37021 input
	// tokens on top of the cache write, which is what must not happen.
	wrong := modelPrice{Input: 2, Output: 10, CacheRead: 0.2, CacheWrite: 2.5}.cost(tokenCounts{Input: 37021, CacheWrite: 37019, Output: 45})
	if approx(wrong, 0.0930, 0.001) {
		t.Fatalf("double-counting interpretation unexpectedly matches")
	}
}

func TestMixedTokenPricing(t *testing.T) {
	book := newPriceBook()
	cases := []struct {
		model string
		tok   usageDetail
		want  float64
	}{
		// in 1,000 x $5 + cache read 200,000 x $0.50 + cache write 10,000 x $6.25 + out 3,000 x $25
		{"claude-opus-4-6", usageDetail{InputTokens: 1000, CacheReadTokens: 200000, CacheCreationTokens: 10000, OutputTokens: 3000},
			(1000*5 + 200000*0.5 + 10000*6.25 + 3000*25) / 1e6},
		{"claude-sonnet-5", usageDetail{InputTokens: 500, CacheReadTokens: 80000, CacheCreationTokens: 4000, OutputTokens: 1200, ReasoningTokens: 700},
			(500*2 + 80000*0.2 + 4000*2.5 + 1200*10) / 1e6},
		{"claude-fable-5-1", usageDetail{InputTokens: 100, CacheReadTokens: 1000000, CacheCreationTokens: 0, OutputTokens: 500},
			(100*10 + 1000000*0.25 + 500*50) / 1e6},
		{"claude-haiku-4-5-20251001", usageDetail{InputTokens: 7, CacheReadTokens: 0, CacheCreationTokens: 9000, OutputTokens: 60},
			(7*1 + 9000*1.25 + 60*5) / 1e6},
	}
	for _, c := range cases {
		ev := buildUsageEvent(usageRecord{Provider: "claude", AuthIndex: "a", Model: c.model, RequestedAt: t0, Detail: c.tok}, book, t0)
		if ev.Cost == nil || !approx(*ev.Cost, c.want, 1e-12) {
			t.Errorf("%s cost = %v, want %v", c.model, ev.Cost, c.want)
		}
	}
}

// ---- 4. OAuth usage authentication ---------------------------------------------

func TestQuotaRequestHeaders(t *testing.T) {
	host := newFakeHost(200, usageBody, nil)
	p, _ := testPoller(host, defaultConfig())
	p.runOnce()
	req := host.requests[0]
	var names []string
	for k := range req.Headers {
		names = append(names, k)
	}
	sort.Strings(names)
	want := append([]string(nil), quotaRequestHeaderNames...)
	sort.Strings(want)
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("headers = %v, want %v", names, want)
	}
	if req.Headers["Authorization"][0] != "Bearer "+fakeToken || req.Headers["anthropic-beta"][0] != "oauth-2025-04-20" {
		t.Fatalf("auth headers wrong")
	}
}

func TestTokenReadFreshFromHostEachPoll(t *testing.T) {
	host := newFakeHost(200, usageBody, nil)
	p, _ := testPoller(host, defaultConfig())
	p.runOnce()
	const newToken = "sk-ant-oat01-ROTATED-BY-CPA-000000000000000000000000000"
	host.mu.Lock()
	host.auth["idx1"] = `{"access_token":"` + newToken + `","expired":"2099-01-01T00:00:00Z"}`
	host.mu.Unlock()
	p.now = func() time.Time { return t0.Add(31 * time.Minute) }
	p.runOnce()
	if host.requestCount() != 2 || host.requests[1].Headers["Authorization"][0] != "Bearer "+newToken {
		t.Fatalf("second poll did not use the token CPA refreshed")
	}
}

func testAuthRejection(t *testing.T, status int) {
	host := newFakeHost(200, usageBody, nil)
	host.entries[0].LastRefresh = t0.Add(-time.Hour)
	eng := newEngine(engineConfigFrom(defaultConfig()), nil)
	p, _ := testPoller(host, defaultConfig())
	p.deliver = func(b quotaBatch) {
		for _, s := range b.Samples {
			eng.observeQuota(s)
		}
	}
	p.runOnce()
	host.respond = func(hostHTTPRequest) (hostHTTPResponse, error) {
		return hostHTTPResponse{StatusCode: status, Body: []byte(`{"error":{"type":"authentication_error","message":"` + fakeToken + `"}}`)}, nil
	}
	now := t0.Add(31 * time.Minute)
	p.now = func() time.Time { return now }
	p.runOnce()
	st := p.state["idx1"]
	if st.AuthFailures != 1 || st.Failures != 0 || !st.NextAllowed.Equal(now.Add(30*time.Minute)) {
		t.Fatalf("%d: state = %+v auth=%d", status, st.fetchStateRow, st.AuthFailures)
	}
	// Last-known-good: utilization is still 36%, not 0 and not cleared.
	v := eng.windowViews("idx1", now, defaultConfig())
	if len(v) != 3 || v[1].Current["utilization"].(float64) != 36 {
		t.Fatalf("%d: last-known-good lost: %+v", status, v)
	}
	// Second rejection doubles the delay.
	now = st.NextAllowed
	p.runOnce()
	if st.AuthFailures != 2 || !st.NextAllowed.Equal(now.Add(time.Hour)) {
		t.Fatalf("%d: second backoff = %v", status, st.NextAllowed.Sub(now))
	}
	before := host.requestCount()
	now = now.Add(10 * time.Minute)
	p.runOnce()
	if host.requestCount() != before {
		t.Fatalf("%d: polled inside auth backoff", status)
	}
	// CPA refreshes the credential: retry immediately with the new token.
	host.mu.Lock()
	host.entries[0].LastRefresh = now
	host.respond = func(hostHTTPRequest) (hostHTTPResponse, error) {
		return hostHTTPResponse{StatusCode: 200, Body: []byte(usageBody)}, nil
	}
	host.mu.Unlock()
	p.refreshAccounts(true)
	now = now.Add(time.Minute)
	p.runOnce()
	if host.requestCount() != before+1 || st.AuthFailures != 0 || st.LastError != "" {
		t.Fatalf("%d: no early retry after CPA refresh (requests %d, state %+v)", status, host.requestCount()-before, st.fetchStateRow)
	}
	for _, s := range []string{st.LastError} {
		if strings.Contains(s, "sk-ant") {
			t.Fatalf("token in error: %s", s)
		}
	}
	for _, l := range host.logs {
		if strings.Contains(l, "sk-ant") || strings.Contains(l, "FAKE-TOKEN") {
			t.Fatalf("token in log: %s", l)
		}
	}
}

func TestAuth401KeepsLastKnownGood(t *testing.T) { testAuthRejection(t, 401) }
func TestAuth403KeepsLastKnownGood(t *testing.T) { testAuthRejection(t, 403) }

func TestTokenNeverPersistedOrExposed(t *testing.T) {
	dir := t.TempDir()
	host := newFakeHost(200, usageBody, nil)
	r := newRuntime(host)
	if err := r.applyConfig([]byte("database-path: " + filepath.Join(dir, "q.sqlite") + "\n")); err != nil {
		t.Fatal(err)
	}
	r.poller.requestRefresh("idx1")
	waitFor(t, func() bool { return host.requestCount() == 1 })
	waitFor(t, func() bool { return len(r.eng.windowViews("idx1", time.Now(), r.config())) == 3 })
	// A 401 whose body echoes the token must not leak it either.
	host.mu.Lock()
	host.respond = func(hostHTTPRequest) (hostHTTPResponse, error) {
		return hostHTTPResponse{StatusCode: 401, Body: []byte(fakeToken)}, nil
	}
	host.mu.Unlock()
	r.poller.fetchAccount("idx1")
	status, _ := json.Marshal(r.statusView(time.Now()))
	accounts, _ := json.Marshal(r.accountsView(time.Now()))
	r.st.flush()
	r.shutdown()
	var blob []byte
	for _, name := range []string{"q.sqlite", "q.sqlite-wal"} {
		if b, err := os.ReadFile(filepath.Join(dir, name)); err == nil {
			blob = append(blob, b...)
		}
	}
	for where, data := range map[string][]byte{"sqlite": blob, "status": status, "accounts": accounts, "ui": uiHTML} {
		for _, secret := range []string{fakeToken, "FAKE-TOKEN", "rt-secret"} {
			if containsBytes(data, secret) {
				t.Fatalf("%s contains %q", where, secret)
			}
		}
	}
	for _, l := range host.logs {
		if strings.Contains(l, "FAKE-TOKEN") {
			t.Fatalf("log contains token: %s", l)
		}
	}
}

// ---- 5. shutdown ---------------------------------------------------------------

func TestShutdownStopsEverything(t *testing.T) {
	baseline := goruntime.NumGoroutine()
	dir := t.TempDir()
	path := filepath.Join(dir, "q.sqlite")
	host := newFakeHost(200, usageBody, nil)
	r := newRuntime(host)
	req, _ := json.Marshal(lifecycleRequest{ConfigYAML: []byte("database-path: " + path + "\n")})
	if env := decodeEnvelope(t, r.handleMethod(methodPluginRegister, req), nil); !env.OK {
		t.Fatalf("register: %+v", env.Error)
	}
	r.poller.requestRefresh("idx1")
	waitFor(t, func() bool { return host.requestCount() == 1 })
	for i := 0; i < 10; i++ {
		r.handleMethod(methodUsageHandle, claudeRecordJSON(t, nil))
	}
	waitFor(t, func() bool { return r.usage.processed.Load() == 10 })

	// A fetch blocked inside the host must not delay shutdown.
	release := make(chan struct{})
	host.mu.Lock()
	host.respond = func(hostHTTPRequest) (hostHTTPResponse, error) {
		<-release
		return hostHTTPResponse{StatusCode: 200, Body: []byte(usageBody)}, nil
	}
	host.mu.Unlock()
	r.poller.mu.Lock()
	r.poller.stateFor("idx1").LastManual = time.Time{}
	r.poller.stateFor("idx1").NextAllowed = time.Time{}
	r.poller.mu.Unlock()
	r.poller.requestRefresh("idx1")
	waitFor(t, func() bool { return host.requestCount() == 2 })

	start := time.Now()
	if out := r.handleMethod(methodPluginShutdown, nil); string(out) != string(emptyOK) {
		t.Fatalf("shutdown = %s", out)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("shutdown took %v", time.Since(start))
	}
	close(release)
	requests := host.requestCount()
	rows := countRows(t, path)

	// Repeated shutdown and every callback after shutdown are safe no-ops.
	r.handleMethod(methodPluginShutdown, nil)
	r.shutdown()
	for i := 0; i < 100; i++ {
		if out := r.handleMethod(methodUsageHandle, claudeRecordJSON(t, nil)); string(out) != string(emptyOK) {
			t.Fatalf("usage.handle after shutdown = %s", out)
		}
	}
	raw, _ := json.Marshal(managementRequest{Method: "POST", Path: "/v0/management" + apiBase + "/refresh-quota"})
	var mresp managementResponse
	decodeEnvelope(t, r.handleMethod(methodManagementHandle, raw), &mresp)
	if mresp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("management after shutdown = %d", mresp.StatusCode)
	}
	r.poller.runOnce()
	r.poller.fetchAccount("idx1")
	if res := r.poller.requestRefresh("idx1"); res[0].Status != "stopped" {
		t.Fatalf("refresh after shutdown = %+v", res)
	}
	r.eng.recordUsage(priced("idx1", "claude-opus-4-6", 1, time.Now()))
	r.st.flush()
	time.Sleep(300 * time.Millisecond)

	if host.requestCount() != requests {
		t.Fatalf("host.http.do after shutdown: %d -> %d", requests, host.requestCount())
	}
	if !r.st.isClosed() {
		t.Fatalf("SQLite not closed")
	}
	if got := countRows(t, path); got != rows {
		t.Fatalf("database written after shutdown: %d -> %d rows", rows, got)
	}
	if r.usage.processed.Load() != 10 {
		t.Fatalf("usage processed after shutdown")
	}
	waitFor(t, func() bool { return goruntime.NumGoroutine() <= baseline })

	// The plugin can be registered again after a shutdown.
	r2req, _ := json.Marshal(lifecycleRequest{ConfigYAML: []byte("database-path: " + path + "\nquota-polling-enabled: false\n")})
	if env := decodeEnvelope(t, r.handleMethod(methodPluginRegister, r2req), nil); !env.OK {
		t.Fatalf("re-register: %+v", env.Error)
	}
	if c := r.eng.accountTotals("idx1"); c.Requests != 10 {
		t.Fatalf("state after re-register = %+v, want 10 restored requests", c)
	}
	r.shutdown()
	waitFor(t, func() bool { return goruntime.NumGoroutine() <= baseline })
}

func countRows(t *testing.T, path string) int {
	t.Helper()
	st, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { st.closed.Store(true); _ = st.db.Close() }()
	var total int
	for _, table := range []string{"usage_events", "quota_samples", "cycles", "observations", "counters", "quota_fetch_state"} {
		var n int
		if err := st.db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		total += n
	}
	var sum float64
	_ = st.db.QueryRow(`SELECT COALESCE(SUM(requests),0) FROM counters`).Scan(&sum)
	return total*1000000 + int(sum)
}

// ---- 6. degraded persistence ---------------------------------------------------

func TestDegradedPersistenceIsVisible(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "file")
	_ = os.WriteFile(blocker, []byte("x"), 0o600)
	r := newRuntime(nil)
	if err := r.applyConfig([]byte("database-path: " + filepath.Join(blocker, "q.sqlite") + "\n")); err != nil {
		t.Fatal(err)
	}
	defer r.shutdown()
	for _, view := range []map[string]any{r.statusView(time.Now()), r.accountsView(time.Now())} {
		p := view["persistence"].(map[string]any)
		if p["state"] != "degraded" || p["mode"] != "memory-only" || !strings.Contains(p["warning"].(string), "重启后") {
			t.Fatalf("persistence = %v", p)
		}
	}
	if !strings.Contains(string(uiHTML), `id="persistence"`) || !strings.Contains(string(uiHTML), "showPersistence(data.persistence)") {
		t.Fatalf("UI does not render the persistence banner")
	}

	// Healthy store that starts failing at runtime.
	r2 := newRuntime(nil)
	if err := r2.applyConfig([]byte("database-path: " + filepath.Join(dir, "ok.sqlite") + "\nquota-polling-enabled: false\n")); err != nil {
		t.Fatal(err)
	}
	defer r2.shutdown()
	if p := r2.persistenceView(); p["state"] != "ok" || p["mode"] != "sqlite" {
		t.Fatalf("healthy persistence = %v", p)
	}
	_ = r2.st.db.Close()
	r2.eng.recordUsage(priced("x", "claude-opus-4-6", 1, time.Now()))
	r2.st.flush()
	if p := r2.persistenceView(); p["state"] != "degraded" || p["mode"] != "memory-only" {
		t.Fatalf("write failure not surfaced: %v", p)
	}
}

// ---- 7. registration JSON ------------------------------------------------------

// Mirrors CLIProxyAPI v7.3.11 internal/pluginhost/host.go validPlugin: all four
// metadata fields must be non-empty or the host ignores the plugin. This was
// found by the real-CPA integration test, not by the C harness.
func TestRegistrationPassesHostValidation(t *testing.T) {
	md := pluginRegistration().Metadata
	for name, v := range map[string]string{"Name": md.Name, "Version": md.Version, "Author": md.Author, "GitHubRepository": md.GitHubRepository} {
		if strings.TrimSpace(v) == "" {
			t.Errorf("metadata %s is empty; CPA would reject the plugin", name)
		}
	}
	if strings.HasPrefix(md.Version, "v") {
		t.Errorf("version %q must not start with v", md.Version)
	}
}

func TestRegistrationCapabilityJSON(t *testing.T) {
	raw, err := json.Marshal(pluginRegistration().Capabilities)
	if err != nil {
		t.Fatal(err)
	}
	var caps map[string]bool
	_ = json.Unmarshal(raw, &caps)
	var trueCaps []string
	for k, v := range caps {
		if v {
			trueCaps = append(trueCaps, k)
		}
	}
	sort.Strings(trueCaps)
	if strings.Join(trueCaps, ",") != "management_api,usage_plugin" {
		t.Fatalf("true capabilities = %v", trueCaps)
	}
	t.Logf("capabilities JSON: %s", raw)
}

// ---- CPA disable without shutdown ---------------------------------------------

// CPA v7.3.11 does not call shutdown or reconfigure when a plugin is disabled
// in config; it only stops routing calls to it. Scheduled polling therefore
// pauses after quota-poll-idle-stop without usage or management activity.
func TestPollingPausesWhenCPAStopsCallingPlugin(t *testing.T) {
	host := newFakeHost(200, usageBody, nil)
	p, _ := testPoller(host, defaultConfig())
	last := t0
	p.activity = func() time.Time { return last }
	p.runOnce()
	if host.requestCount() != 1 || p.pollingState() != "active" {
		t.Fatalf("active polling: requests=%d state=%s", host.requestCount(), p.pollingState())
	}
	now := t0.Add(31 * time.Minute)
	p.now = func() time.Time { return now }
	p.runOnce()
	if host.requestCount() != 2 {
		t.Fatalf("poll within idle window skipped")
	}
	// No usage or management calls for 3 hours: the plugin was disabled.
	now = t0.Add(3 * time.Hour)
	p.runOnce()
	if host.requestCount() != 2 || p.pollingState() != "idle_paused" {
		t.Fatalf("idle plugin kept polling: requests=%d state=%s", host.requestCount(), p.pollingState())
	}
	// Re-enabled: activity resumes and so does polling.
	last = now
	p.runOnce()
	if host.requestCount() != 3 {
		t.Fatalf("polling did not resume after activity")
	}
}

func TestEnabledFalseStopsAllPolling(t *testing.T) {
	cfg, _, err := parseConfig([]byte("enabled: false\n"))
	if err != nil || cfg.Enabled {
		t.Fatalf("enabled:false not parsed: %+v %v", cfg.Enabled, err)
	}
	host := newFakeHost(200, usageBody, nil)
	p, _ := testPoller(host, cfg)
	p.refreshAccounts(true)
	p.requestRefresh("idx1")
	p.runOnce()
	if host.requestCount() != 0 || p.pollingState() != "disabled_by_config" {
		t.Fatalf("disabled plugin polled: %d %s", host.requestCount(), p.pollingState())
	}
	if d, _, _ := parseConfig(nil); !d.Enabled || d.QuotaIdleStop != 2*time.Hour {
		t.Fatalf("defaults: enabled=%v idle=%v", d.Enabled, d.QuotaIdleStop)
	}
}
