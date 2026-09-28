package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	sourceCustom  = "custom"
	sourceSynced  = "models.dev"
	sourceBundled = "bundled"
)

// modelPrice is USD per 1M tokens.
type modelPrice struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cache_read"`
	CacheWrite float64 `json:"cache_write"`
	Source     string  `json:"source"`
}

func (p modelPrice) valid() bool {
	for _, v := range []float64{p.Input, p.Output, p.CacheRead, p.CacheWrite} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return false
		}
	}
	return p.Input > 0 || p.Output > 0
}

// bundledPrices is the fallback snapshot: Anthropic first-party API list prices
// in USD per 1M tokens, taken from the Claude API reference cached 2026-06-24.
// cache_write is the 5-minute TTL price (1.25x input); the 1h TTL (2x input) is
// selected with cache-write-ttl. Cache reads are 0.1x input except where the
// reference lists a different rate (Fable 5.1 and Opus 5.5).
// Legacy Opus 4/4.1 entries use the historical $15/$75 list price.
var bundledPrices = map[string]modelPrice{
	"claude-fable-5-1":  {Input: 10, Output: 50, CacheRead: 0.25, CacheWrite: 12.5},
	"claude-mythos-5-1": {Input: 10, Output: 50, CacheRead: 0.25, CacheWrite: 12.5},
	"claude-fable-5":    {Input: 10, Output: 50, CacheRead: 1.00, CacheWrite: 12.5},
	"claude-mythos-5":   {Input: 10, Output: 50, CacheRead: 1.00, CacheWrite: 12.5},
	"claude-opus-5-5":   {Input: 4, Output: 20, CacheRead: 0.20, CacheWrite: 5},
	"claude-opus-5":     {Input: 5, Output: 25, CacheRead: 0.50, CacheWrite: 6.25},
	"claude-opus-4-8":   {Input: 5, Output: 25, CacheRead: 0.50, CacheWrite: 6.25},
	"claude-opus-4-7":   {Input: 5, Output: 25, CacheRead: 0.50, CacheWrite: 6.25},
	"claude-opus-4-6":   {Input: 5, Output: 25, CacheRead: 0.50, CacheWrite: 6.25},
	"claude-opus-4-5":   {Input: 5, Output: 25, CacheRead: 0.50, CacheWrite: 6.25},
	"claude-opus-4-1":   {Input: 15, Output: 75, CacheRead: 1.50, CacheWrite: 18.75},
	"claude-opus-4-0":   {Input: 15, Output: 75, CacheRead: 1.50, CacheWrite: 18.75},
	"claude-sonnet-5":   {Input: 2, Output: 10, CacheRead: 0.20, CacheWrite: 2.5},
	"claude-sonnet-4-6": {Input: 3, Output: 15, CacheRead: 0.30, CacheWrite: 3.75},
	"claude-sonnet-4-5": {Input: 3, Output: 15, CacheRead: 0.30, CacheWrite: 3.75},
	"claude-sonnet-4-0": {Input: 3, Output: 15, CacheRead: 0.30, CacheWrite: 3.75},
	"claude-haiku-4-5":  {Input: 1, Output: 5, CacheRead: 0.10, CacheWrite: 1.25},
}

const bundledPricesDate = "2026-06-24"

var (
	dateSuffix     = regexp.MustCompile(`-\d{8}$`)
	vertexSuffix   = regexp.MustCompile(`@\d{8}$`)
	bracketSuffix  = regexp.MustCompile(`\[[^\]]*\]$`)
	dottedVersion  = regexp.MustCompile(`(\d)\.(\d)`)
	legacyMajorEnd = regexp.MustCompile(`^claude-(opus|sonnet)-4$`)
)

// normalizeModelID maps the many spellings CPA and clients use onto the
// canonical API id: provider prefixes, date snapshots, "[1m]" context markers,
// "-thinking" style suffixes and dotted versions are removed or rewritten.
func normalizeModelID(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return ""
	}
	if i := strings.LastIndex(m, "/"); i >= 0 {
		m = m[i+1:]
	}
	m = strings.TrimPrefix(m, "anthropic.")
	m = strings.TrimPrefix(m, "us.anthropic.")
	m = bracketSuffix.ReplaceAllString(m, "")
	m = vertexSuffix.ReplaceAllString(m, "")
	m = strings.TrimSuffix(m, "-v1:0")
	for _, suffix := range []string{"-thinking", "-fast", "-latest"} {
		m = strings.TrimSuffix(m, suffix)
	}
	m = dateSuffix.ReplaceAllString(m, "")
	m = dottedVersion.ReplaceAllString(m, "$1-$2")
	if legacyMajorEnd.MatchString(m) {
		m += "-0"
	}
	return m
}

// modelFamily classifies a model for model-scoped quota windows.
func modelFamily(model string) string {
	m := normalizeModelID(model)
	for _, family := range []string{"opus", "sonnet", "haiku", "fable", "mythos"} {
		if strings.Contains(m, family) {
			return family
		}
	}
	return "other"
}

type priceBook struct {
	mu        sync.RWMutex
	custom    map[string]modelPrice
	synced    map[string]modelPrice
	syncedAt  time.Time
	syncError string
	cacheTTL  string
}

func newPriceBook() *priceBook {
	return &priceBook{custom: map[string]modelPrice{}, synced: map[string]modelPrice{}, cacheTTL: "5m"}
}

func (b *priceBook) configure(cfg pluginConfig) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.custom = make(map[string]modelPrice, len(cfg.PriceOverrides))
	for k, v := range cfg.PriceOverrides {
		b.custom[k] = v
	}
	b.cacheTTL = cfg.CacheWriteTTL
}

func (b *priceBook) setSynced(prices map[string]modelPrice, at time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.synced = prices
	b.syncedAt = at
	b.syncError = ""
}

func (b *priceBook) setSyncError(msg string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.syncError = msg
}

// lookup applies the priority custom > synced > bundled. ok=false means the
// price is unknown and the request must not be counted as $0.
func (b *priceBook) lookup(model string) (modelPrice, bool) {
	key := normalizeModelID(model)
	if key == "" {
		return modelPrice{}, false
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if p, ok := b.custom[key]; ok {
		return p, true
	}
	if p, ok := b.synced[key]; ok {
		return p, true
	}
	if p, ok := bundledPrices[key]; ok {
		p.Source = sourceBundled
		if b.cacheTTL == "1h" {
			p.CacheWrite = p.Input * 2
		}
		return p, true
	}
	return modelPrice{}, false
}

type tokenCounts struct {
	Input      int64
	Output     int64
	CacheRead  int64
	CacheWrite int64
}

// cost uses Anthropic's additive semantics: input excludes cache tokens and
// output already contains thinking tokens, so nothing is double-counted.
func (p modelPrice) cost(t tokenCounts) float64 {
	const perM = 1_000_000.0
	return float64(t.Input)*p.Input/perM +
		float64(t.Output)*p.Output/perM +
		float64(t.CacheRead)*p.CacheRead/perM +
		float64(t.CacheWrite)*p.CacheWrite/perM
}

type priceRow struct {
	Model string `json:"model"`
	modelPrice
}

func (b *priceBook) snapshot() map[string]any {
	b.mu.RLock()
	defer b.mu.RUnlock()
	rows := func(m map[string]modelPrice, source string) []priceRow {
		out := make([]priceRow, 0, len(m))
		for k, v := range m {
			if source != "" {
				v.Source = source
			}
			out = append(out, priceRow{Model: k, modelPrice: v})
		}
		sortPriceRows(out)
		return out
	}
	var syncedAt any
	if !b.syncedAt.IsZero() {
		syncedAt = b.syncedAt.UTC().Format(time.RFC3339)
	}
	return map[string]any{
		"priority":        []string{sourceCustom, sourceSynced, sourceBundled},
		"cache_write_ttl": b.cacheTTL,
		"custom":          rows(b.custom, sourceCustom),
		"synced":          rows(b.synced, sourceSynced),
		"synced_at":       syncedAt,
		"sync_error":      b.syncError,
		"bundled":         rows(bundledPrices, sourceBundled),
		"bundled_date":    bundledPricesDate,
	}
}

func sortPriceRows(rows []priceRow) {
	for i := 1; i < len(rows); i++ {
		for j := i; j > 0 && rows[j].Model < rows[j-1].Model; j-- {
			rows[j], rows[j-1] = rows[j-1], rows[j]
		}
	}
}

// decodeModelsDevCatalog reads the Anthropic provider from a models.dev
// catalog ({"providers":{"anthropic":{"models":{id:{"cost":{...}}}}}}).
func decodeModelsDevCatalog(r io.Reader) (map[string]modelPrice, error) {
	var root struct {
		Providers map[string]struct {
			Models map[string]struct {
				Cost struct {
					Input      *float64 `json:"input"`
					Output     *float64 `json:"output"`
					CacheRead  *float64 `json:"cache_read"`
					CacheWrite *float64 `json:"cache_write"`
				} `json:"cost"`
			} `json:"models"`
		} `json:"providers"`
	}
	if err := json.NewDecoder(io.LimitReader(r, 64<<20)).Decode(&root); err != nil {
		return nil, fmt.Errorf("decode models.dev catalog: %w", err)
	}
	var provider *struct {
		Models map[string]struct {
			Cost struct {
				Input      *float64 `json:"input"`
				Output     *float64 `json:"output"`
				CacheRead  *float64 `json:"cache_read"`
				CacheWrite *float64 `json:"cache_write"`
			} `json:"cost"`
		} `json:"models"`
	}
	for id, p := range root.Providers {
		if strings.EqualFold(id, "anthropic") {
			p := p
			provider = &p
			break
		}
	}
	if provider == nil {
		return nil, fmt.Errorf("models.dev catalog has no anthropic provider")
	}
	out := map[string]modelPrice{}
	for id, entry := range provider.Models {
		key := normalizeModelID(id)
		if !strings.HasPrefix(key, "claude-") || entry.Cost.Input == nil || entry.Cost.Output == nil {
			continue
		}
		p := modelPrice{Input: *entry.Cost.Input, Output: *entry.Cost.Output, Source: sourceSynced}
		// A missing cache rate falls back to Anthropic's standard multipliers
		// rather than to zero, which would silently undercount.
		if entry.Cost.CacheRead != nil {
			p.CacheRead = *entry.Cost.CacheRead
		} else {
			p.CacheRead = p.Input * 0.1
		}
		if entry.Cost.CacheWrite != nil {
			p.CacheWrite = *entry.Cost.CacheWrite
		} else {
			p.CacheWrite = p.Input * 1.25
		}
		if p.valid() {
			out[key] = p
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("models.dev catalog has no usable Claude prices")
	}
	return out, nil
}
