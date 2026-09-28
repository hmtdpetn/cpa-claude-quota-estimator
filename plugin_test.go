package main

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func claudeRecordJSON(t *testing.T, extra map[string]any) []byte {
	t.Helper()
	rec := map[string]any{
		"Provider":     "claude",
		"ExecutorType": "claude",
		"Model":        "claude-opus-4-6",
		"AuthID":       "claude-user@example.com.json",
		"AuthIndex":    "idx1",
		"AuthType":     "oauth",
		"RequestedAt":  time.Now().UTC().Format(time.RFC3339Nano),
		"Latency":      int64(2 * time.Second),
		"Detail":       map[string]any{"InputTokens": 100, "OutputTokens": 200, "CacheReadTokens": 1000, "CacheCreationTokens": 50},
	}
	for k, v := range extra {
		rec[k] = v
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func decodeEnvelope(t *testing.T, raw []byte, v any) envelope {
	t.Helper()
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("envelope: %v (%s)", err, raw)
	}
	if v != nil && env.OK {
		if err := json.Unmarshal(env.Result, v); err != nil {
			t.Fatalf("result: %v", err)
		}
	}
	return env
}

func startedRuntime(t *testing.T, host hostClient) *runtime {
	t.Helper()
	r := newRuntime(host)
	cfg := "database-path: " + filepath.Join(t.TempDir(), "q.sqlite") + "\n"
	req, _ := json.Marshal(lifecycleRequest{ConfigYAML: []byte(cfg), SchemaVersion: schemaVersion})
	env := decodeEnvelope(t, r.handleMethod(methodPluginRegister, req), nil)
	if !env.OK {
		t.Fatalf("register failed: %+v", env.Error)
	}
	t.Cleanup(r.shutdown)
	return r
}

func TestRegistrationIsObserverOnly(t *testing.T) {
	r := startedRuntime(t, nil)
	var reg map[string]any
	req, _ := json.Marshal(lifecycleRequest{})
	decodeEnvelope(t, r.handleMethod(methodPluginReconfigure, req), &reg)
	caps := reg["capabilities"].(map[string]any)
	for name, v := range caps {
		want := name == "usage_plugin" || name == "management_api"
		if v.(bool) != want {
			t.Errorf("capability %s = %v, want %v", name, v, want)
		}
	}
	for _, forbidden := range []string{"scheduler", "model_router", "executor", "request_interceptor", "auth_provider", "model_provider",
		"response_interceptor", "response_stream_interceptor", "frontend_auth_provider", "quota_provider"} {
		if v, ok := caps[forbidden]; !ok || v.(bool) {
			t.Errorf("capability %s must be present and false", forbidden)
		}
	}
	if reg["schema_version"].(float64) != float64(schemaVersion) {
		t.Fatalf("schema = %v", reg["schema_version"])
	}
	md := reg["metadata"].(map[string]any)
	if md["Name"] != pluginName || md["Version"] != pluginVersion {
		t.Fatalf("metadata = %v", md)
	}
}

func TestManagementRegistration(t *testing.T) {
	r := startedRuntime(t, nil)
	var reg managementRegistrationResponse
	decodeEnvelope(t, r.handleMethod(methodManagementRegister, []byte(`{}`)), &reg)
	if len(reg.Routes) != 8 || len(reg.Resources) != 1 || reg.Resources[0].Path != "/ui" {
		t.Fatalf("registration = %+v", reg)
	}
	for _, route := range reg.Routes {
		if !strings.HasPrefix(route.Path, "/plugins/cpa-claude-quota-estimator/v1/") || strings.ContainsAny(route.Path, ":*") {
			t.Errorf("route %s outside plugin namespace or not exact", route.Path)
		}
	}
}

func manage(t *testing.T, r *runtime, method, path, query string, body string) managementResponse {
	t.Helper()
	req := managementRequest{Method: method, Path: path, Query: map[string][]string{}, Body: []byte(body)}
	for _, kv := range strings.Split(query, "&") {
		if kv == "" {
			continue
		}
		parts := strings.SplitN(kv, "=", 2)
		req.Query[parts[0]] = []string{parts[1]}
	}
	raw, _ := json.Marshal(req)
	var resp managementResponse
	env := decodeEnvelope(t, r.handleMethod(methodManagementHandle, raw), &resp)
	if !env.OK {
		t.Fatalf("management.handle error: %+v", env.Error)
	}
	return resp
}

func TestManagementRoutes(t *testing.T) {
	host := newFakeHost(200, usageBody, nil)
	r := startedRuntime(t, host)
	base := "/v0/management/plugins/cpa-claude-quota-estimator/v1"

	ui := manage(t, r, http.MethodGet, "/v0/resource/plugins/cpa-claude-quota-estimator/ui", "", "")
	if ui.StatusCode != 200 || !strings.Contains(ui.Headers.Get("Content-Type"), "text/html") ||
		!strings.Contains(ui.Headers.Get("Content-Security-Policy"), "frame-ancestors 'self'") {
		t.Fatalf("ui = %d %v", ui.StatusCode, ui.Headers)
	}
	if strings.Contains(string(ui.Body), "example.com") || strings.Contains(string(ui.Body), "idx1") {
		t.Fatalf("unauthenticated resource contains data")
	}

	status := manage(t, r, http.MethodGet, base+"/status", "", "")
	var sv map[string]any
	_ = json.Unmarshal(status.Body, &sv)
	if status.StatusCode != 200 || sv["observer_only"] != true {
		t.Fatalf("status = %d %s", status.StatusCode, status.Body)
	}

	r.processUsage(claudeRecordJSON(t, nil))
	accounts := manage(t, r, http.MethodGet, base+"/accounts", "", "")
	if accounts.StatusCode != 200 || !strings.Contains(string(accounts.Body), `"so***@example.com"`) {
		t.Fatalf("accounts = %s", accounts.Body)
	}
	if strings.Contains(string(accounts.Body), "someone@example.com") || strings.Contains(string(accounts.Body), fakeToken) {
		t.Fatalf("accounts leak identity or token: %s", accounts.Body)
	}

	if resp := manage(t, r, http.MethodGet, base+"/windows", "", ""); resp.StatusCode != 400 {
		t.Fatalf("windows without account = %d", resp.StatusCode)
	}
	if resp := manage(t, r, http.MethodGet, base+"/history", "account=idx1&window=7d", ""); resp.StatusCode != 200 {
		t.Fatalf("history = %d", resp.StatusCode)
	}
	if resp := manage(t, r, http.MethodGet, base+"/prices", "", ""); resp.StatusCode != 200 || !strings.Contains(string(resp.Body), "claude-opus-4-6") {
		t.Fatalf("prices = %d", resp.StatusCode)
	}
	if resp := manage(t, r, http.MethodGet, base+"/nope", "", ""); resp.StatusCode != 404 {
		t.Fatalf("unknown route = %d", resp.StatusCode)
	}
	if resp := manage(t, r, http.MethodGet, "/v0/management/plugins/other/v1/status", "", ""); resp.StatusCode != 404 {
		t.Fatalf("foreign route = %d", resp.StatusCode)
	}
	refresh := manage(t, r, http.MethodPost, base+"/refresh-quota", "", `{"account":"idx1"}`)
	if refresh.StatusCode != 202 || !strings.Contains(string(refresh.Body), `"scheduled"`) {
		t.Fatalf("refresh = %d %s", refresh.StatusCode, refresh.Body)
	}
	again := manage(t, r, http.MethodPost, base+"/refresh-quota", "", `{"account":"idx1"}`)
	if !strings.Contains(string(again.Body), `"already_scheduled"`) && !strings.Contains(string(again.Body), `"in_progress"`) &&
		!strings.Contains(string(again.Body), `"cooldown"`) {
		t.Fatalf("second refresh not limited: %s", again.Body)
	}
}

func TestUsageHandleNeverBlocks(t *testing.T) {
	r := newRuntime(nil)
	r.usageCh = make(chan []byte, 64) // no worker draining it
	start := time.Now()
	for i := 0; i < 10000; i++ {
		if out := r.handleMethod(methodUsageHandle, []byte(`{}`)); string(out) != string(emptyOK) {
			t.Fatalf("usage.handle = %s", out)
		}
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("usage.handle blocked")
	}
	if r.usage.accepted.Load() != 64 || r.usage.dropped.Load() != 10000-64 {
		t.Fatalf("accepted=%d dropped=%d", r.usage.accepted.Load(), r.usage.dropped.Load())
	}
	// Not started at all: still acknowledged.
	r2 := newRuntime(nil)
	if out := r2.handleMethod(methodUsageHandle, []byte(`garbage`)); string(out) != string(emptyOK) {
		t.Fatalf("usage.handle before start = %s", out)
	}
}

func TestUsageFiltering(t *testing.T) {
	r := startedRuntime(t, nil)
	r.processUsage([]byte(`not json`))
	r.processUsage(claudeRecordJSON(t, map[string]any{"Provider": "codex", "ExecutorType": "codex"}))
	r.processUsage(claudeRecordJSON(t, map[string]any{"AuthType": "apikey"}))
	r.processUsage(claudeRecordJSON(t, map[string]any{"AuthIndex": ""}))
	r.processUsage(claudeRecordJSON(t, nil))
	if r.usage.decodeErrors.Load() != 1 || r.usage.ignored.Load() != 3 || r.usage.processed.Load() != 1 {
		t.Fatalf("decode=%d ignored=%d processed=%d", r.usage.decodeErrors.Load(), r.usage.ignored.Load(), r.usage.processed.Load())
	}
}

func TestPassiveHeaderSamplesFeedEngine(t *testing.T) {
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
	views := r.eng.windowViews("idx1", time.Now(), r.config())
	if len(views) != 1 || views[0].Window != "5h" || views[0].Current["utilization"].(float64) != 12 {
		t.Fatalf("views = %+v", views)
	}
	obs := r.eng.obs[windowKey{"idx1", "5h"}]
	if len(obs) != 1 || !obs[0].Valid {
		t.Fatalf("observation = %+v", obs)
	}
	// Each header sample is applied before its own request's cost, so the
	// observation spans exactly one record (the first request), not zero or two.
	one := buildUsageEvent(usageRecord{Model: "claude-opus-4-6", Detail: usageDetail{InputTokens: 100, OutputTokens: 200, CacheReadTokens: 1000, CacheCreationTokens: 50}}, r.prices, time.Now())
	if !approx(obs[0].DCost, *one.Cost, 1e-12) {
		t.Fatalf("delta cost = %v, want %v", obs[0].DCost, *one.Cost)
	}
	if r.usage.headerSample.Load() != 2 {
		t.Fatalf("header samples = %d", r.usage.headerSample.Load())
	}
}

func TestPanicRecovered(t *testing.T) {
	r := newRuntime(nil)
	// management.handle before start dereferences nothing unsafe but the
	// runtime is not started; must answer, not panic.
	raw, _ := json.Marshal(managementRequest{Method: "GET", Path: "/v0/management" + apiBase + "/status"})
	env := decodeEnvelope(t, r.handleMethod(methodManagementHandle, raw), nil)
	if !env.OK {
		t.Fatalf("envelope = %+v", env)
	}
	r.guard("test", func() { panic("boom") })
	if r.panics.Load() != 1 {
		t.Fatalf("panic not counted")
	}
	if out := r.handleMethod("no.such.method", nil); !strings.Contains(string(out), "unknown_method") {
		t.Fatalf("unknown method = %s", out)
	}
}

func itoa(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}
