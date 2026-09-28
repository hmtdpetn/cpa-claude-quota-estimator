package main

import (
	"strings"
	"testing"
	"time"
)

func TestNormalizeModelID(t *testing.T) {
	cases := map[string]string{
		"claude-opus-4-6":                            "claude-opus-4-6",
		"claude-haiku-4-5-20251001":                  "claude-haiku-4-5",
		"claude-opus-4-20250514":                     "claude-opus-4-0",
		"claude-sonnet-4-20250514":                   "claude-sonnet-4-0",
		"anthropic/claude-sonnet-4.5":                "claude-sonnet-4-5",
		"claude-opus-4-6[1m]":                        "claude-opus-4-6",
		"claude-opus-4-6-thinking":                   "claude-opus-4-6",
		"us.anthropic.claude-opus-4-1-20250805-v1:0": "claude-opus-4-1",
		"claude-opus-4-5@20251101":                   "claude-opus-4-5",
		"  Claude-Opus-5  ":                          "claude-opus-5",
	}
	for in, want := range cases {
		if got := normalizeModelID(in); got != want {
			t.Errorf("normalizeModelID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCostComputation(t *testing.T) {
	book := newPriceBook()
	p, ok := book.lookup("claude-opus-4-6-20260101")
	if !ok || p.Source != sourceBundled {
		t.Fatalf("lookup = %+v %v", p, ok)
	}
	// 1M each of input/output/cache read/cache write at $5/$25/$0.50/$6.25.
	got := p.cost(tokenCounts{Input: 1_000_000, Output: 1_000_000, CacheRead: 1_000_000, CacheWrite: 1_000_000})
	if !approx(got, 36.75, 1e-9) {
		t.Fatalf("cost = %v, want 36.75", got)
	}
	ev := buildUsageEvent(usageRecord{Provider: "claude", AuthIndex: "a", Model: "claude-haiku-4-5", RequestedAt: t0,
		Detail: usageDetail{InputTokens: 100, OutputTokens: 1000, ReasoningTokens: 400, CacheReadTokens: 10000, CacheCreationTokens: 2000}}, book, t0)
	// Thinking is already part of output: 100*1 + 1000*5 + 10000*0.1 + 2000*1.25 per 1M.
	want := (100*1.0 + 1000*5.0 + 10000*0.1 + 2000*1.25) / 1e6
	if ev.Cost == nil || !approx(*ev.Cost, want, 1e-12) {
		t.Fatalf("event cost = %v, want %v", ev.Cost, want)
	}
}

func TestResponseModelPreferredForPricing(t *testing.T) {
	book := newPriceBook()
	ev := buildUsageEvent(usageRecord{Provider: "claude", AuthIndex: "a", Model: "my-alias", ResponseModel: "claude-sonnet-4-6",
		RequestedAt: t0, Detail: usageDetail{InputTokens: 1_000_000}}, book, t0)
	if ev.Cost == nil || !approx(*ev.Cost, 3, 1e-9) || ev.Family != "sonnet" {
		t.Fatalf("event = %+v", ev)
	}
}

func TestPricePriority(t *testing.T) {
	cfg, _, err := parseConfig([]byte(`
price-overrides:
  claude-opus-4-6:
    input: 1
    output: 2
`))
	if err != nil {
		t.Fatal(err)
	}
	book := newPriceBook()
	book.configure(cfg)
	book.setSynced(map[string]modelPrice{
		"claude-opus-4-6":   {Input: 9, Output: 9, CacheRead: 9, CacheWrite: 9, Source: sourceSynced},
		"claude-sonnet-4-6": {Input: 7, Output: 7, CacheRead: 7, CacheWrite: 7, Source: sourceSynced},
	}, t0)
	if p, _ := book.lookup("claude-opus-4-6"); p.Source != sourceCustom || p.Input != 1 || !approx(p.CacheRead, 0.1, 1e-12) || !approx(p.CacheWrite, 1.25, 1e-12) {
		t.Fatalf("custom = %+v", p)
	}
	if p, _ := book.lookup("claude-sonnet-4-6"); p.Source != sourceSynced || p.Input != 7 {
		t.Fatalf("synced = %+v", p)
	}
	if p, _ := book.lookup("claude-haiku-4-5"); p.Source != sourceBundled {
		t.Fatalf("bundled = %+v", p)
	}
	if _, ok := book.lookup("gpt-5"); ok {
		t.Fatalf("non-Claude model priced")
	}
}

func TestCacheWriteTTL(t *testing.T) {
	cfg, _, _ := parseConfig([]byte("cache-write-ttl: 1h\n"))
	book := newPriceBook()
	book.configure(cfg)
	p, _ := book.lookup("claude-opus-4-6")
	if p.CacheWrite != 10 {
		t.Fatalf("1h cache write = %v, want 10", p.CacheWrite)
	}
}

func TestDecodeModelsDev(t *testing.T) {
	body := `{"providers":{"openai":{"models":{"gpt-5":{"cost":{"input":1,"output":2}}}},
	"anthropic":{"models":{"claude-opus-4-6":{"cost":{"input":5,"output":25,"cache_read":0.5,"cache_write":6.25}},
	"claude-new-1":{"cost":{"input":2,"output":8}},"claude-bad":{"cost":{"input":-1,"output":2}}}}}}`
	prices, err := decodeModelsDevCatalog(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if len(prices) != 2 || prices["claude-new-1"].CacheRead != 0.2 || prices["claude-new-1"].CacheWrite != 2.5 {
		t.Fatalf("prices = %+v", prices)
	}
	if _, err := decodeModelsDevCatalog(strings.NewReader(`{"providers":{}}`)); err == nil {
		t.Fatalf("expected error without anthropic provider")
	}
}

func TestConfigClampsPollInterval(t *testing.T) {
	cfg, warnings, err := parseConfig([]byte(`
quota-poll-interval: 10s
quota-manual-cooldown: 1s
history-cycles: 3
min-pricing-coverage: 0.1
lookback-7d: 30d
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.QuotaPollInterval != minPollInterval || cfg.QuotaManualCooldown != minManualCooldown {
		t.Fatalf("clamps: %v %v", cfg.QuotaPollInterval, cfg.QuotaManualCooldown)
	}
	if cfg.HistoryCycles != 20 || cfg.MinPricingCoverage != 0.5 || cfg.Lookback7d != 30*24*time.Hour {
		t.Fatalf("cfg = %+v", cfg)
	}
	if len(warnings) < 2 {
		t.Fatalf("warnings = %v", warnings)
	}
	d := defaultConfig()
	if d.QuotaPollInterval != 30*time.Minute || !d.QuotaPollingEnabled || d.ModelsDevSync {
		t.Fatalf("defaults = %+v", d)
	}
	if _, _, err := parseConfig([]byte("enabled: true\npriority: 3\n")); err != nil {
		t.Fatalf("host-owned keys must be accepted: %v", err)
	}
}
