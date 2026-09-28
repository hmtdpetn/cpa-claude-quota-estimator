package main

import (
	"fmt"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// pluginConfig is the subtree under plugins.configs.cpa-claude-quota-estimator.
// Every value is clamped to a safe range so a typo can never turn the quota
// poller into a high-frequency client.
type pluginConfig struct {
	DatabasePath string

	QuotaPollInterval     time.Duration
	QuotaManualCooldown   time.Duration
	QuotaStartupDelay     time.Duration
	QuotaIdleStop         time.Duration // pause scheduled polls after this long without usage or management activity
	Enabled               bool          // host-owned; false pauses all outbound polling
	QuotaUserAgent        string
	QuotaPollingEnabled   bool
	PassiveHeaderSamples  bool
	IncludeAPIKeyAccounts bool

	MinObservationDelta   float64 // utilization points (percent) per observation
	MinFormalDelta        float64 // cumulative utilization points before a formal estimate
	MinFormalObservations int
	MinPricingCoverage    float64 // fraction of requests in an interval that must be priced
	Lookback5h            time.Duration
	Lookback7d            time.Duration

	RetentionDays int
	HistoryCycles int

	CacheWriteTTL string // "5m" (1.25x input) or "1h" (2x input)

	PriceOverrides map[string]modelPrice

	ModelsDevSync         bool
	ModelsDevURL          string
	ModelsDevSyncInterval time.Duration

	UsageQueueSize int
}

type rawPrice struct {
	Input      *float64 `yaml:"input"`
	Output     *float64 `yaml:"output"`
	CacheRead  *float64 `yaml:"cache-read"`
	CacheWrite *float64 `yaml:"cache-write"`
}

type rawConfig struct {
	DatabasePath          string              `yaml:"database-path"`
	QuotaPollInterval     string              `yaml:"quota-poll-interval"`
	QuotaManualCooldown   string              `yaml:"quota-manual-cooldown"`
	QuotaStartupDelay     string              `yaml:"quota-startup-delay"`
	QuotaIdleStop         string              `yaml:"quota-poll-idle-stop"`
	Enabled               *bool               `yaml:"enabled"`
	QuotaUserAgent        string              `yaml:"quota-user-agent"`
	QuotaPollingEnabled   *bool               `yaml:"quota-polling-enabled"`
	PassiveHeaderSamples  *bool               `yaml:"passive-header-samples"`
	IncludeAPIKeyAccounts *bool               `yaml:"include-api-key-credentials"`
	MinObservationDelta   *float64            `yaml:"min-observation-delta"`
	MinFormalDelta        *float64            `yaml:"min-formal-delta"`
	MinFormalObservations *int                `yaml:"min-formal-observations"`
	MinPricingCoverage    *float64            `yaml:"min-pricing-coverage"`
	Lookback5h            string              `yaml:"lookback-5h"`
	Lookback7d            string              `yaml:"lookback-7d"`
	RetentionDays         *int                `yaml:"retention-days"`
	HistoryCycles         *int                `yaml:"history-cycles"`
	CacheWriteTTL         string              `yaml:"cache-write-ttl"`
	PriceOverrides        map[string]rawPrice `yaml:"price-overrides"`
	ModelsDevSync         *bool               `yaml:"models-dev-sync"`
	ModelsDevURL          string              `yaml:"models-dev-url"`
	ModelsDevSyncInterval string              `yaml:"models-dev-sync-interval"`
	UsageQueueSize        *int                `yaml:"usage-queue-size"`
}

const (
	minPollInterval     = 15 * time.Minute
	minManualCooldown   = 2 * time.Minute
	defaultModelsDevURL = "https://models.dev/catalog.json"
)

func defaultConfig() pluginConfig {
	return pluginConfig{
		DatabasePath:          "logs/plugins/cpa-claude-quota-estimator.sqlite",
		QuotaPollInterval:     30 * time.Minute,
		QuotaManualCooldown:   5 * time.Minute,
		QuotaStartupDelay:     2 * time.Minute,
		QuotaIdleStop:         2 * time.Hour,
		Enabled:               true,
		QuotaUserAgent:        "claude-code/2.1.0",
		QuotaPollingEnabled:   true,
		PassiveHeaderSamples:  true,
		MinObservationDelta:   1,
		MinFormalDelta:        5,
		MinFormalObservations: 3,
		MinPricingCoverage:    0.95,
		Lookback5h:            48 * time.Hour,
		Lookback7d:            21 * 24 * time.Hour,
		RetentionDays:         90,
		HistoryCycles:         50,
		CacheWriteTTL:         "5m",
		PriceOverrides:        map[string]modelPrice{},
		ModelsDevURL:          defaultModelsDevURL,
		ModelsDevSyncInterval: 24 * time.Hour,
		UsageQueueSize:        4096,
	}
}

func parseConfig(raw []byte) (pluginConfig, []string, error) {
	cfg := defaultConfig()
	var warnings []string
	if len(strings.TrimSpace(string(raw))) == 0 {
		return cfg, nil, nil
	}
	var rc rawConfig
	if err := yaml.Unmarshal(raw, &rc); err != nil {
		return cfg, nil, fmt.Errorf("parse plugin config: %w", err)
	}
	if v := strings.TrimSpace(rc.DatabasePath); v != "" {
		cfg.DatabasePath = v
	}
	dur := func(name, value string, target *time.Duration, min, max time.Duration) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		d, err := parseDuration(value)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("%s: %v; using %s", name, err, *target))
			return
		}
		if d < min {
			warnings = append(warnings, fmt.Sprintf("%s: %s is below the minimum %s; clamped", name, d, min))
			d = min
		}
		if max > 0 && d > max {
			warnings = append(warnings, fmt.Sprintf("%s: %s is above the maximum %s; clamped", name, d, max))
			d = max
		}
		*target = d
	}
	dur("quota-poll-interval", rc.QuotaPollInterval, &cfg.QuotaPollInterval, minPollInterval, 24*time.Hour)
	dur("quota-manual-cooldown", rc.QuotaManualCooldown, &cfg.QuotaManualCooldown, minManualCooldown, 24*time.Hour)
	dur("quota-startup-delay", rc.QuotaStartupDelay, &cfg.QuotaStartupDelay, 30*time.Second, time.Hour)
	dur("quota-poll-idle-stop", rc.QuotaIdleStop, &cfg.QuotaIdleStop, 30*time.Minute, 7*24*time.Hour)
	if rc.Enabled != nil {
		cfg.Enabled = *rc.Enabled
	}
	dur("lookback-5h", rc.Lookback5h, &cfg.Lookback5h, 5*time.Hour, 30*24*time.Hour)
	dur("lookback-7d", rc.Lookback7d, &cfg.Lookback7d, 7*24*time.Hour, 180*24*time.Hour)
	dur("models-dev-sync-interval", rc.ModelsDevSyncInterval, &cfg.ModelsDevSyncInterval, 6*time.Hour, 30*24*time.Hour)

	if v := strings.TrimSpace(rc.QuotaUserAgent); v != "" && len(v) <= 200 && !strings.ContainsAny(v, "\r\n") {
		cfg.QuotaUserAgent = v
	}
	if rc.QuotaPollingEnabled != nil {
		cfg.QuotaPollingEnabled = *rc.QuotaPollingEnabled
	}
	if rc.PassiveHeaderSamples != nil {
		cfg.PassiveHeaderSamples = *rc.PassiveHeaderSamples
	}
	if rc.IncludeAPIKeyAccounts != nil {
		cfg.IncludeAPIKeyAccounts = *rc.IncludeAPIKeyAccounts
	}
	if rc.MinObservationDelta != nil {
		cfg.MinObservationDelta = clampFloat(*rc.MinObservationDelta, 0.5, 20)
	}
	if rc.MinFormalDelta != nil {
		cfg.MinFormalDelta = clampFloat(*rc.MinFormalDelta, 1, 50)
	}
	if rc.MinFormalObservations != nil {
		cfg.MinFormalObservations = clampInt(*rc.MinFormalObservations, 2, 50)
	}
	if rc.MinPricingCoverage != nil {
		cfg.MinPricingCoverage = clampFloat(*rc.MinPricingCoverage, 0.5, 1)
	}
	if rc.RetentionDays != nil {
		cfg.RetentionDays = clampInt(*rc.RetentionDays, 14, 3650)
	}
	if rc.HistoryCycles != nil {
		cfg.HistoryCycles = clampInt(*rc.HistoryCycles, 20, 1000)
	}
	switch strings.ToLower(strings.TrimSpace(rc.CacheWriteTTL)) {
	case "":
	case "5m":
		cfg.CacheWriteTTL = "5m"
	case "1h":
		cfg.CacheWriteTTL = "1h"
	default:
		warnings = append(warnings, "cache-write-ttl: expected 5m or 1h; using 5m")
	}
	for model, p := range rc.PriceOverrides {
		key := normalizeModelID(model)
		if key == "" || p.Input == nil || p.Output == nil {
			warnings = append(warnings, fmt.Sprintf("price-overrides.%s: input and output are required; ignored", model))
			continue
		}
		mp := modelPrice{Input: *p.Input, Output: *p.Output, Source: sourceCustom}
		if p.CacheRead != nil {
			mp.CacheRead = *p.CacheRead
		} else {
			mp.CacheRead = mp.Input * 0.1
		}
		if p.CacheWrite != nil {
			mp.CacheWrite = *p.CacheWrite
		} else {
			mp.CacheWrite = mp.Input * 1.25
		}
		if !mp.valid() {
			warnings = append(warnings, fmt.Sprintf("price-overrides.%s: prices must be finite and non-negative; ignored", model))
			continue
		}
		cfg.PriceOverrides[key] = mp
	}
	if rc.ModelsDevSync != nil {
		cfg.ModelsDevSync = *rc.ModelsDevSync
	}
	if v := strings.TrimSpace(rc.ModelsDevURL); v != "" {
		if strings.HasPrefix(v, "https://") {
			cfg.ModelsDevURL = v
		} else {
			warnings = append(warnings, "models-dev-url: only https URLs are accepted; using default")
		}
	}
	if rc.UsageQueueSize != nil {
		cfg.UsageQueueSize = clampInt(*rc.UsageQueueSize, 64, 65536)
	}
	return cfg, warnings, nil
}

// parseDuration accepts Go durations plus a trailing "d" for days.
func parseDuration(value string) (time.Duration, error) {
	if strings.HasSuffix(value, "d") {
		var days float64
		if _, err := fmt.Sscanf(strings.TrimSuffix(value, "d"), "%g", &days); err != nil || days <= 0 {
			return 0, fmt.Errorf("invalid duration %q", value)
		}
		return time.Duration(days * float64(24*time.Hour)), nil
	}
	d, err := time.ParseDuration(value)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("invalid duration %q", value)
	}
	return d, nil
}

func clampFloat(v, lo, hi float64) float64 {
	if v != v { // NaN
		return lo
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func configFields() []configField {
	return []configField{
		{Name: "database-path", Type: "string", Description: "Independent SQLite file. Default logs/plugins/cpa-claude-quota-estimator.sqlite (relative to the CPA working directory)."},
		{Name: "quota-polling-enabled", Type: "boolean", Description: "Poll https://api.anthropic.com/api/oauth/usage for each Claude OAuth credential. Default true."},
		{Name: "quota-poll-interval", Type: "string", Description: "Per-credential quota poll interval. Default 30m, minimum 15m."},
		{Name: "quota-manual-cooldown", Type: "string", Description: "Minimum gap between manual refreshes of one credential. Default 5m, minimum 2m."},
		{Name: "quota-startup-delay", Type: "string", Description: "Delay before the first poll after CPA starts. Default 2m."},
		{Name: "quota-poll-idle-stop", Type: "string", Description: "Pause scheduled quota polls after this long without usage events or management requests (CPA does not notify plugins it disables). Default 2h, minimum 30m."},
		{Name: "quota-user-agent", Type: "string", Description: "User-Agent sent to the quota endpoint. Default claude-code/2.1.0."},
		{Name: "passive-header-samples", Type: "boolean", Description: "Use anthropic-ratelimit-unified-* headers already present on real Claude responses as free quota samples. Default true."},
		{Name: "include-api-key-credentials", Type: "boolean", Description: "Also record Claude API-key credentials (they have no subscription quota). Default false."},
		{Name: "min-observation-delta", Type: "number", Description: "Minimum utilization increase (percentage points) per capacity observation. Default 1."},
		{Name: "min-formal-delta", Type: "number", Description: "Cumulative utilization increase required before showing a formal estimate. Default 5."},
		{Name: "min-formal-observations", Type: "integer", Description: "Valid observations required before showing a formal estimate. Default 3."},
		{Name: "min-pricing-coverage", Type: "number", Description: "Fraction of requests in an interval that must have a known price. Default 0.95."},
		{Name: "lookback-5h", Type: "string", Description: "How far back 5h observations are pooled. Default 48h."},
		{Name: "lookback-7d", Type: "string", Description: "How far back 7d observations are pooled. Default 21d."},
		{Name: "retention-days", Type: "integer", Description: "Retention for per-request rows, samples and observations. Default 90."},
		{Name: "history-cycles", Type: "integer", Description: "Completed cycles kept per credential and window. Default 50, minimum 20."},
		{Name: "cache-write-ttl", Type: "enum", EnumValues: []string{"5m", "1h"}, Description: "Cache-write price when no explicit price exists: 5m = 1.25x input, 1h = 2x input. Default 5m."},
		{Name: "price-overrides", Type: "object", Description: "Per-model USD per 1M tokens: {model: {input, output, cache-read, cache-write}}. Highest priority."},
		{Name: "models-dev-sync", Type: "boolean", Description: "Periodically fetch reference prices from models.dev. Default false."},
		{Name: "models-dev-url", Type: "string", Description: "models.dev catalog URL (https only)."},
		{Name: "models-dev-sync-interval", Type: "string", Description: "models.dev sync interval. Default 24h, minimum 6h."},
		{Name: "usage-queue-size", Type: "integer", Description: "In-memory usage queue; events are dropped (never blocked) when full. Default 4096."},
	}
}
