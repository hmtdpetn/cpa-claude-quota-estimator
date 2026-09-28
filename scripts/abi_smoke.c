// ABI smoke test: loads the plugin exactly like CPA v7.3.11 does
// (dlopen RTLD_NOW|RTLD_LOCAL, cliproxy_plugin_init) with a fake host table,
// drives the RPC methods, and reports resident memory. Local use only.
#include <dlfcn.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>
#include <unistd.h>

typedef struct { void* ptr; size_t len; } cliproxy_buffer;
typedef int (*host_call_fn)(void*, const char*, const uint8_t*, size_t, cliproxy_buffer*);
typedef void (*host_free_fn)(void*, size_t);
typedef struct { uint32_t abi_version; void* host_ctx; host_call_fn call; host_free_fn free_buffer; } cliproxy_host_api;
typedef int (*plugin_call_fn)(char*, uint8_t*, size_t, cliproxy_buffer*);
typedef void (*plugin_free_fn)(void*, size_t);
typedef void (*plugin_shutdown_fn)(void);
typedef struct { uint32_t abi_version; plugin_call_fn call; plugin_free_fn free_buffer; plugin_shutdown_fn shutdown; } cliproxy_plugin_api;
typedef int (*init_fn)(cliproxy_host_api*, cliproxy_plugin_api*);

static int host_calls = 0;

static int reply(cliproxy_buffer* out, const char* s) {
	out->len = strlen(s);
	out->ptr = malloc(out->len);
	memcpy(out->ptr, s, out->len);
	return 0;
}

static int host_call(void* ctx, const char* method, const uint8_t* req, size_t len, cliproxy_buffer* out) {
	(void)ctx; (void)req; (void)len;
	host_calls++;
	if (strcmp(method, "host.auth.list") == 0)
		return reply(out, "{\"ok\":true,\"result\":{\"files\":[{\"auth_index\":\"idx1\",\"name\":\"c.json\",\"type\":\"claude\",\"email\":\"someone@example.com\",\"account_type\":\"oauth\"}]}}");
	if (strcmp(method, "host.log") == 0)
		return reply(out, "{\"ok\":true,\"result\":{}}");
	/* host.auth.get / host.http.do are refused: no credential or network use. */
	return reply(out, "{\"ok\":false,\"error\":{\"code\":\"denied\",\"message\":\"smoke test\"}}");
}

static void host_free(void* p, size_t n) { (void)n; free(p); }

static long rss_kb(void) {
	FILE* f = fopen("/proc/self/status", "r");
	char line[256];
	long kb = -1;
	while (f && fgets(line, sizeof line, f))
		if (strncmp(line, "VmRSS:", 6) == 0) kb = strtol(line + 6, NULL, 10);
	if (f) fclose(f);
	return kb;
}

static cliproxy_plugin_api api;

static char* call(const char* method, const char* body, int* rc) {
	cliproxy_buffer out = {0};
	*rc = api.call((char*)method, (uint8_t*)body, strlen(body), &out);
	char* s = calloc(out.len + 1, 1);
	if (out.ptr) { memcpy(s, out.ptr, out.len); api.free_buffer(out.ptr, out.len); }
	return s;
}

static int expect(const char* what, int ok) {
	printf("%-58s %s\n", what, ok ? "OK" : "FAIL");
	return ok ? 0 : 1;
}

int main(int argc, char** argv) {
	int fails = 0, rc;
	long rss0 = rss_kb();
	void* h = dlopen(argv[1], RTLD_NOW | RTLD_LOCAL);
	if (!h) { printf("dlopen failed: %s\n", dlerror()); return 1; }
	init_fn init = (init_fn)dlsym(h, "cliproxy_plugin_init");
	fails += expect("dlsym cliproxy_plugin_init", init != NULL);
	cliproxy_host_api host = {1, NULL, host_call, host_free};
	fails += expect("cliproxy_plugin_init returns 0", init(&host, &api) == 0);
	fails += expect("plugin abi_version == 1", api.abi_version == 1);

	char cfg[512];
	snprintf(cfg, sizeof cfg, "{\"config_yaml\":\"ZGF0YWJhc2UtcGF0aDogL3RtcC9zbW9rZS9xLnNxbGl0ZQpxdW90YS1zdGFydHVwLWRlbGF5OiAzMHMK\",\"schema_version\":6}");
	char* s = call("plugin.register", cfg, &rc);
	fails += expect("plugin.register ok", rc == 0 && strstr(s, "\"ok\":true") != NULL);
	fails += expect("  metadata GitHubRepository non-empty (CPA validPlugin)", strstr(s, "\"GitHubRepository\":\"\"") == NULL);
	fails += expect("  usage_plugin=true", strstr(s, "\"usage_plugin\":true") != NULL);
	fails += expect("  management_api=true", strstr(s, "\"management_api\":true") != NULL);
	fails += expect("  scheduler/router/executor/interceptor all false",
		strstr(s, "\"scheduler\":false") && strstr(s, "\"model_router\":false") && strstr(s, "\"executor\":false") &&
		strstr(s, "\"request_interceptor\":false") && strstr(s, "\"response_interceptor\":false"));
	free(s);

	s = call("management.register", "{\"BasePath\":\"/v0/management\"}", &rc);
	fails += expect("management.register lists routes and /ui resource", rc == 0 && strstr(s, "/ui") && strstr(s, "/refresh-quota"));
	free(s);

	long rss1 = rss_kb();
	char rec[2048];
	struct timespec a, b;
	clock_gettime(CLOCK_MONOTONIC, &a);
	int n = 20000;
	for (int i = 0; i < n; i++) {
		snprintf(rec, sizeof rec,
			"{\"Provider\":\"claude\",\"ExecutorType\":\"claude\",\"Model\":\"claude-opus-4-6\",\"AuthIndex\":\"idx1\","
			"\"AuthType\":\"oauth\",\"RequestedAt\":\"2026-09-28T12:00:%02d.%06dZ\",\"Latency\":1000000000,"
			"\"Detail\":{\"InputTokens\":100,\"OutputTokens\":200,\"CacheReadTokens\":3000,\"CacheCreationTokens\":40},"
			"\"ResponseHeaders\":{\"Anthropic-Ratelimit-Unified-5h-Utilization\":[\"0.%02d\"],\"Anthropic-Ratelimit-Unified-5h-Reset\":[\"4102444800\"]}}",
			i % 60, i, (i / 400) % 100);
		s = call("usage.handle", rec, &rc);
		if (rc != 0 || strcmp(s, "{\"ok\":true,\"result\":{}}") != 0) { fails++; printf("usage.handle bad: %s\n", s); free(s); break; }
		free(s);
	}
	clock_gettime(CLOCK_MONOTONIC, &b);
	double us = ((b.tv_sec - a.tv_sec) * 1e9 + (b.tv_nsec - a.tv_nsec)) / 1e3 / n;
	printf("usage.handle average latency: %.1f us/call over %d calls\n", us, n);
	fails += expect("usage.handle acknowledges fast (< 200 us avg)", us < 200);

	sleep(4); /* let the worker drain and flush */
	s = call("management.handle", "{\"Method\":\"GET\",\"Path\":\"/v0/management/plugins/cpa-claude-quota-estimator/v1/status\"}", &rc);
	fails += expect("management.handle /status ok", rc == 0 && strstr(s, "\"StatusCode\":200"));
	free(s);
	s = call("management.handle", "{\"Method\":\"GET\",\"Path\":\"/v0/management/plugins/cpa-claude-quota-estimator/v1/accounts\"}", &rc);
	fails += expect("management.handle /accounts masks email", rc == 0 && !strstr(s, "someone@example.com"));
	free(s);
	s = call("management.handle", "{\"Method\":\"GET\",\"Path\":\"/v0/resource/plugins/cpa-claude-quota-estimator/ui\"}", &rc);
	fails += expect("resource /ui served", rc == 0 && strstr(s, "\"StatusCode\":200"));
	free(s);
	s = call("no.such.method", "{}", &rc);
	fails += expect("unknown method answered with error envelope", strstr(s, "unknown_method") != NULL);
	free(s);
	long rss2 = rss_kb();

	api.shutdown();
	s = call("usage.handle", "{}", &rc);
	fails += expect("usage.handle after shutdown still acknowledged", strcmp(s, "{\"ok\":true,\"result\":{}}") == 0);
	free(s);

	printf("RSS kB: before dlopen %ld, after register %ld, after %d events %ld\n", rss0, rss1, n, rss2);
	printf("host callbacks made: %d\n", host_calls);
	printf("%s\n", fails ? "SMOKE FAILED" : "SMOKE PASSED");
	return fails ? 1 : 0;
}
