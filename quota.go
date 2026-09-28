package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	claudeUsageURL   = "https://api.anthropic.com/api/oauth/usage"
	backoffBase      = 5 * time.Minute
	backoffMax       = 6 * time.Hour
	fetchTimeout     = 90 * time.Second
	authListCacheTTL = 10 * time.Minute
	tokenExpirySkew  = time.Minute
	expiredRetry     = 5 * time.Minute
)

// hostClient is the subset of host callbacks the plugin uses. The cgo
// implementation lives in abi.go; tests use a fake.
type hostClient interface {
	listAuth() ([]hostAuthFileEntry, error)
	getAuthJSON(authIndex string) (json.RawMessage, error)
	doHTTP(req hostHTTPRequest) (hostHTTPResponse, error)
	log(level, message string, fields map[string]any)
}

type accountInfo struct {
	AuthIndex   string
	MaskedEmail string
	Label       string
	Disabled    bool
	Status      string
}

type fetchState struct {
	fetchStateRow
	InFlight   bool
	LastManual time.Time
	Forced     bool
}

type quotaPoller struct {
	mu        sync.Mutex
	host      hostClient
	cfg       pluginConfig
	started   time.Time
	accounts  map[string]accountInfo
	listedAt  time.Time
	listError string
	state     map[string]*fetchState
	deliver   func([]quotaSample)
	persist   func(account string, row fetchStateRow)
	now       func() time.Time
	trigger   chan struct{}
}

func newQuotaPoller(host hostClient, cfg pluginConfig, deliver func([]quotaSample), persist func(string, fetchStateRow)) *quotaPoller {
	return &quotaPoller{
		host:     host,
		cfg:      cfg,
		started:  time.Now(),
		accounts: map[string]accountInfo{},
		state:    map[string]*fetchState{},
		deliver:  deliver,
		persist:  persist,
		now:      time.Now,
		trigger:  make(chan struct{}, 1),
	}
}

func (p *quotaPoller) setConfig(cfg pluginConfig) {
	p.mu.Lock()
	p.cfg = cfg
	p.mu.Unlock()
}

func (p *quotaPoller) restore(rows map[string]fetchStateRow) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for account, row := range rows {
		p.state[account] = &fetchState{fetchStateRow: row}
	}
}

func maskEmail(email string) string {
	email = strings.TrimSpace(email)
	at := strings.LastIndex(email, "@")
	if at <= 0 {
		if email == "" {
			return ""
		}
		return "***"
	}
	local, domain := email[:at], email[at+1:]
	keep := 2
	if len(local) <= 2 {
		keep = 1
	}
	return local[:keep] + "***@" + domain
}

// refreshAccounts re-reads the Claude OAuth credential inventory. Raw auth
// JSON is never requested here; only runtime metadata.
func (p *quotaPoller) refreshAccounts(force bool) {
	p.mu.Lock()
	fresh := !force && !p.listedAt.IsZero() && p.now().Sub(p.listedAt) < authListCacheTTL
	p.mu.Unlock()
	if fresh || p.host == nil {
		return
	}
	entries, err := p.host.listAuth()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.listedAt = p.now()
	if err != nil {
		p.listError = sanitizeError(err)
		return
	}
	p.listError = ""
	next := map[string]accountInfo{}
	for _, e := range entries {
		if !isClaudeAuthEntry(e) || strings.TrimSpace(e.AuthIndex) == "" {
			continue
		}
		if strings.EqualFold(e.AccountType, "api_key") && !p.cfg.IncludeAPIKeyAccounts {
			continue
		}
		label := strings.TrimSpace(e.Note)
		if label == "" {
			label = strings.TrimSpace(e.Label)
		}
		if strings.Contains(label, "@") {
			label = maskEmail(label)
		}
		email := e.Email
		if email == "" && strings.Contains(e.Account, "@") {
			email = e.Account
		}
		next[e.AuthIndex] = accountInfo{
			AuthIndex:   e.AuthIndex,
			MaskedEmail: maskEmail(email),
			Label:       label,
			Disabled:    e.Disabled || e.Unavailable,
			Status:      e.Status,
		}
	}
	p.accounts = next
}

func isClaudeAuthEntry(e hostAuthFileEntry) bool {
	for _, v := range []string{e.Type, e.Provider} {
		if strings.EqualFold(strings.TrimSpace(v), "claude") || strings.EqualFold(strings.TrimSpace(v), "anthropic") {
			return true
		}
	}
	return false
}

func (p *quotaPoller) accountList() (map[string]accountInfo, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make(map[string]accountInfo, len(p.accounts))
	for k, v := range p.accounts {
		out[k] = v
	}
	return out, p.listError
}

func (p *quotaPoller) stateFor(account string) *fetchState {
	st := p.state[account]
	if st == nil {
		st = &fetchState{}
		p.state[account] = st
	}
	return st
}

// dueAccounts lists accounts whose next poll time has passed. Must hold p.mu.
func (p *quotaPoller) dueAccountsLocked(now time.Time) []string {
	var due []string
	if now.Before(p.started.Add(p.cfg.QuotaStartupDelay)) {
		// Startup delay applies to scheduled polls only; forced manual
		// refreshes are still honoured.
		for account, st := range p.state {
			if st.Forced && !st.InFlight {
				if _, ok := p.accounts[account]; ok {
					due = append(due, account)
				}
			}
		}
		sort.Strings(due)
		return due
	}
	for account, info := range p.accounts {
		if info.Disabled {
			continue
		}
		st := p.stateFor(account)
		if st.InFlight {
			continue
		}
		if st.Forced {
			due = append(due, account)
			continue
		}
		if !p.cfg.QuotaPollingEnabled {
			continue
		}
		if now.Before(st.NextAllowed) {
			continue
		}
		if !st.LastAttempt.IsZero() && now.Sub(st.LastAttempt) < p.cfg.QuotaPollInterval {
			continue
		}
		due = append(due, account)
	}
	sort.Strings(due)
	return due
}

// runOnce polls every due account sequentially: never more than one request
// to the quota endpoint is outstanding.
func (p *quotaPoller) runOnce() {
	p.refreshAccounts(false)
	p.mu.Lock()
	due := p.dueAccountsLocked(p.now())
	p.mu.Unlock()
	for _, account := range due {
		p.fetchAccount(account)
	}
}

type refreshResult struct {
	Account string     `json:"account"`
	Status  string     `json:"status"`
	RetryAt *time.Time `json:"retry_at,omitempty"`
}

// requestRefresh marks accounts for an early poll, subject to the manual
// cooldown, any Retry-After/backoff window, and in-flight deduplication.
func (p *quotaPoller) requestRefresh(account string) []refreshResult {
	p.refreshAccounts(false)
	p.mu.Lock()
	now := p.now()
	var targets []string
	if account != "" {
		if _, ok := p.accounts[account]; ok {
			targets = []string{account}
		} else {
			p.mu.Unlock()
			return []refreshResult{{Account: account, Status: "unknown_account"}}
		}
	} else {
		for a, info := range p.accounts {
			if !info.Disabled {
				targets = append(targets, a)
			}
		}
		sort.Strings(targets)
	}
	var out []refreshResult
	scheduled := false
	for _, a := range targets {
		st := p.stateFor(a)
		switch {
		case st.InFlight:
			out = append(out, refreshResult{Account: a, Status: "in_progress"})
		case st.Forced:
			out = append(out, refreshResult{Account: a, Status: "already_scheduled"})
		case !st.LastManual.IsZero() && now.Sub(st.LastManual) < p.cfg.QuotaManualCooldown:
			t := st.LastManual.Add(p.cfg.QuotaManualCooldown)
			out = append(out, refreshResult{Account: a, Status: "cooldown", RetryAt: &t})
		case now.Before(st.NextAllowed):
			t := st.NextAllowed
			out = append(out, refreshResult{Account: a, Status: "backoff", RetryAt: &t})
		default:
			st.Forced = true
			st.LastManual = now
			scheduled = true
			out = append(out, refreshResult{Account: a, Status: "scheduled"})
		}
	}
	p.mu.Unlock()
	if scheduled {
		select {
		case p.trigger <- struct{}{}:
		default:
		}
	}
	return out
}

type authCredential struct {
	AccessToken string `json:"access_token"`
	Expired     string `json:"expired"`
	Disabled    bool   `json:"disabled"`
}

func (p *quotaPoller) fetchAccount(account string) {
	p.mu.Lock()
	st := p.stateFor(account)
	if st.InFlight {
		p.mu.Unlock()
		return
	}
	st.InFlight = true
	st.Forced = false
	cfg := p.cfg
	p.mu.Unlock()

	type outcome struct {
		samples []quotaSample
		status  int
		retry   time.Duration
		err     error
		kind    string
	}
	done := make(chan outcome, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- outcome{err: fmt.Errorf("panic: %v", r), kind: "internal"}
			}
		}()
		samples, status, retry, kind, err := p.fetchOnce(account, cfg)
		done <- outcome{samples, status, retry, err, kind}
	}()

	var out outcome
	select {
	case out = <-done:
	case <-time.After(fetchTimeout):
		out = outcome{err: errors.New("quota request timed out"), kind: "timeout"}
		// The host call cannot be cancelled; keep InFlight until it returns so
		// no second request is started for this account.
		go func() {
			<-done
			p.mu.Lock()
			p.stateFor(account).InFlight = false
			p.mu.Unlock()
		}()
	}

	now := p.now()
	p.mu.Lock()
	st = p.stateFor(account)
	if out.kind != "timeout" {
		st.InFlight = false
	}
	st.LastAttempt = now
	st.LastStatus = out.status
	switch {
	case out.err == nil:
		st.Failures = 0
		st.LastSuccess = now
		st.LastError = ""
		st.NextAllowed = now.Add(cfg.QuotaPollInterval)
	case out.kind == "token_expired":
		st.LastError = "token_expired_waiting_for_cpa_refresh"
		st.NextAllowed = now.Add(minDuration(expiredRetry, cfg.QuotaPollInterval))
	case out.kind == "auth_rejected" || out.kind == "credential":
		// Not a rate signal: retry at the normal cadence, no escalation.
		st.LastError = sanitizeError(out.err)
		st.NextAllowed = now.Add(cfg.QuotaPollInterval)
	default:
		st.Failures++
		backoff := backoffBase * time.Duration(1<<uint(minInt(st.Failures-1, 10)))
		if backoff > backoffMax {
			backoff = backoffMax
		}
		if out.retry > backoff {
			backoff = out.retry
		}
		st.LastError = sanitizeError(out.err)
		st.NextAllowed = now.Add(backoff)
	}
	row := st.fetchStateRow
	p.mu.Unlock()

	if p.persist != nil {
		p.persist(account, row)
	}
	if len(out.samples) > 0 && p.deliver != nil {
		p.deliver(out.samples)
	}
	if out.err != nil && p.host != nil {
		p.host.log("warn", "claude quota fetch failed", map[string]any{
			"plugin": pluginID, "auth_index": account, "status": out.status, "error": sanitizeError(out.err),
		})
	}
}

// fetchOnce reads the credential through the host, calls the quota endpoint
// through host.http.do, and parses the windows. The access token only lives
// in local variables of this function.
func (p *quotaPoller) fetchOnce(account string, cfg pluginConfig) ([]quotaSample, int, time.Duration, string, error) {
	raw, err := p.host.getAuthJSON(account)
	if err != nil {
		return nil, 0, 0, "credential", fmt.Errorf("read credential: %s", sanitizeError(err))
	}
	var cred authCredential
	if err := json.Unmarshal(raw, &cred); err != nil {
		return nil, 0, 0, "credential", errors.New("credential JSON is not an object")
	}
	if strings.TrimSpace(cred.AccessToken) == "" {
		return nil, 0, 0, "credential", errors.New("credential has no access_token")
	}
	if exp := strings.TrimSpace(cred.Expired); exp != "" {
		if t, err := time.Parse(time.RFC3339, exp); err == nil && p.now().Add(tokenExpirySkew).After(t) {
			// CPA refreshes tokens itself; this plugin must never rotate them.
			return nil, 0, 0, "token_expired", errors.New("access token expired")
		}
	}
	resp, err := p.host.doHTTP(hostHTTPRequest{
		Method: http.MethodGet,
		URL:    claudeUsageURL,
		Headers: map[string][]string{
			"Authorization":  {"Bearer " + cred.AccessToken},
			"Accept":         {"application/json"},
			"anthropic-beta": {"oauth-2025-04-20"},
			"User-Agent":     {cfg.QuotaUserAgent},
		},
	})
	cred.AccessToken = ""
	if err != nil {
		return nil, 0, 0, "transport", fmt.Errorf("request failed: %s", sanitizeError(err))
	}
	now := p.now()
	switch {
	case resp.StatusCode == http.StatusOK:
		samples, perr := parseUsageResponse(account, resp.Body, now)
		if perr != nil {
			return nil, resp.StatusCode, 0, "parse", perr
		}
		return samples, resp.StatusCode, 0, "", nil
	case resp.StatusCode == http.StatusTooManyRequests:
		return nil, resp.StatusCode, parseRetryAfter(resp.Headers.Get("Retry-After"), now), "rate_limited", errors.New("quota endpoint rate limited (429)")
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, resp.StatusCode, 0, "auth_rejected", fmt.Errorf("quota endpoint rejected credential (%d)", resp.StatusCode)
	default:
		return nil, resp.StatusCode, parseRetryAfter(resp.Headers.Get("Retry-After"), now), "http", fmt.Errorf("quota endpoint returned %d", resp.StatusCode)
	}
}

// parseUsageResponse accepts any top-level object that carries a numeric
// "utilization" (percent) and an optional "resets_at" (RFC 3339 or null).
func parseUsageResponse(account string, body []byte, now time.Time) ([]quotaSample, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil {
		return nil, errors.New("quota response is not a JSON object")
	}
	var out []quotaSample
	keys := make([]string, 0, len(root))
	for k := range root {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		var w struct {
			Utilization *float64 `json:"utilization"`
			ResetsAt    *string  `json:"resets_at"`
		}
		if json.Unmarshal(root[key], &w) != nil || w.Utilization == nil {
			continue
		}
		u := *w.Utilization
		if math.IsNaN(u) || math.IsInf(u, 0) || u < 0 {
			continue
		}
		s := quotaSample{Account: account, Window: canonicalWindow(key), Util: u, At: now, Source: "poll"}
		if w.ResetsAt != nil && strings.TrimSpace(*w.ResetsAt) != "" {
			t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(*w.ResetsAt))
			if err != nil {
				continue
			}
			s.ResetsAt = t
		}
		out = append(out, s)
	}
	if len(out) == 0 {
		return nil, errors.New("quota response contains no utilization windows")
	}
	return out, nil
}

var unifiedUtilHeader = regexp.MustCompile(`^anthropic-ratelimit-unified-([a-z0-9_]+)-utilization$`)

// parseRateLimitHeaders extracts passive samples from the headers CPA hands
// to usage.handle. Header utilization is a 0..1 fraction; resets are unix
// seconds. A window without a valid reset time is ignored.
func parseRateLimitHeaders(account string, h map[string][]string, at time.Time) []quotaSample {
	if len(h) == 0 {
		return nil
	}
	lower := make(map[string]string, len(h))
	for k, v := range h {
		if len(v) > 0 {
			lower[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v[len(v)-1])
		}
	}
	var out []quotaSample
	for name, value := range lower {
		m := unifiedUtilHeader.FindStringSubmatch(name)
		if m == nil {
			continue
		}
		claim := m[1]
		u, err := strconv.ParseFloat(value, 64)
		if err != nil || math.IsNaN(u) || math.IsInf(u, 0) || u < 0 || u > 10 {
			continue
		}
		resetRaw := lower["anthropic-ratelimit-unified-"+claim+"-reset"]
		sec, err := strconv.ParseFloat(resetRaw, 64)
		if err != nil || sec <= 0 {
			continue
		}
		out = append(out, quotaSample{
			Account:  account,
			Window:   canonicalWindow(claim),
			Util:     u * 100,
			ResetsAt: time.Unix(int64(sec), 0),
			At:       at,
			Source:   "header",
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Window < out[j].Window })
	return out
}

func parseRetryAfter(raw string, now time.Time) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if sec, err := strconv.ParseFloat(raw, 64); err == nil {
		if sec <= 0 || math.IsNaN(sec) || math.IsInf(sec, 0) {
			return 0
		}
		d := time.Duration(sec * float64(time.Second))
		if d > 24*time.Hour {
			d = 24 * time.Hour
		}
		return d
	}
	if t, err := http.ParseTime(raw); err == nil && t.After(now) {
		d := t.Sub(now)
		if d > 24*time.Hour {
			d = 24 * time.Hour
		}
		return d
	}
	return 0
}

var secretPattern = regexp.MustCompile(`(?i)(bearer\s+)?(sk-ant-[a-z0-9_\-]+|[a-z0-9_\-]{40,})`)

// sanitizeError keeps error text short and strips anything token-shaped.
func sanitizeError(err error) string {
	if err == nil {
		return ""
	}
	msg := secretPattern.ReplaceAllString(err.Error(), "[redacted]")
	if len(msg) > 200 {
		msg = msg[:200]
	}
	return msg
}

func (p *quotaPoller) snapshot(account string) map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.state[account]
	if st == nil {
		return map[string]any{"status": "never_polled"}
	}
	out := map[string]any{
		"in_flight":   st.InFlight,
		"scheduled":   st.Forced,
		"failures":    st.Failures,
		"last_status": st.LastStatus,
		"last_error":  st.LastError,
	}
	for k, t := range map[string]time.Time{"last_attempt": st.LastAttempt, "last_success": st.LastSuccess, "next_allowed": st.NextAllowed, "last_manual": st.LastManual} {
		if t.IsZero() {
			out[k] = nil
		} else {
			out[k] = t.UTC().Format(time.RFC3339)
		}
	}
	return out
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
