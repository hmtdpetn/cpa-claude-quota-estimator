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
	"sync/atomic"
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

// quotaRequestHeaderNames lists every header sent to the quota endpoint.
// Values are built per request; the Authorization value is never stored.
var quotaRequestHeaderNames = []string{"Authorization", "Accept", "anthropic-beta", "User-Agent"}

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
	LastRefresh time.Time
}

type fetchState struct {
	fetchStateRow
	InFlight   bool
	LastManual time.Time
	Forced     bool

	// Auth rejections (401/403) back off separately and are retried as soon
	// as CPA reports a newer credential refresh than the rejected one.
	AuthFailures        int
	AuthRejectedRefresh time.Time
}

type quotaBatch struct {
	Samples []quotaSample
	Rejects []sampleReject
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
	deliver   func(quotaBatch)
	persist   func(account string, row fetchStateRow)
	now       func() time.Time
	trigger   chan struct{}
	stopped   atomic.Bool
	stopCh    chan struct{}
	activity  func() time.Time // last usage or management activity; nil disables idle gating
	stopOnce  sync.Once
}

func newQuotaPoller(host hostClient, cfg pluginConfig, deliver func(quotaBatch), persist func(string, fetchStateRow)) *quotaPoller {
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
		stopCh:   make(chan struct{}),
	}
}

// stop makes the poller inert: no further host callbacks are issued, even by
// a fetch that is already running.
func (p *quotaPoller) stop() {
	p.stopped.Store(true)
	p.stopOnce.Do(func() { close(p.stopCh) })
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
	if p.stopped.Load() {
		return
	}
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
			LastRefresh: e.LastRefresh,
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

// credentialRefreshedSinceRejection reports whether CPA refreshed the
// credential after it was rejected, so an early retry can use the new token.
func credentialRefreshedSinceRejection(st *fetchState, info accountInfo) bool {
	return st.AuthFailures > 0 && !info.LastRefresh.IsZero() && info.LastRefresh.After(st.AuthRejectedRefresh)
}

// idleLocked reports whether scheduled polling is paused for inactivity.
// CPA does not call shutdown or reconfigure when it disables a plugin; it
// only stops routing usage and management calls to it. Pausing after a period
// without either keeps a disabled plugin from polling Anthropic indefinitely.
func (p *quotaPoller) idleLocked(now time.Time) bool {
	if p.activity == nil {
		return false
	}
	last := p.activity()
	return last.IsZero() || now.Sub(last) > p.cfg.QuotaIdleStop
}

// pollingState summarizes why scheduled polls run or not.
func (p *quotaPoller) pollingState() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case p.stopped.Load():
		return "stopped"
	case !p.cfg.Enabled:
		return "disabled_by_config"
	case !p.cfg.QuotaPollingEnabled:
		return "polling_off"
	case p.idleLocked(p.now()):
		return "idle_paused"
	}
	return "active"
}

// dueAccountsLocked lists accounts whose next poll time has passed.
func (p *quotaPoller) dueAccountsLocked(now time.Time) []string {
	var due []string
	if !p.cfg.Enabled {
		return nil
	}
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
		if !p.cfg.QuotaPollingEnabled || p.idleLocked(now) {
			continue
		}
		if credentialRefreshedSinceRejection(st, info) {
			due = append(due, account)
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
	if p.stopped.Load() {
		return
	}
	p.refreshAccounts(false)
	p.mu.Lock()
	due := p.dueAccountsLocked(p.now())
	p.mu.Unlock()
	for _, account := range due {
		if p.stopped.Load() {
			return
		}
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
	if p.stopped.Load() {
		return []refreshResult{{Account: account, Status: "stopped"}}
	}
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
}

type fetchOutcome struct {
	batch  quotaBatch
	status int
	retry  time.Duration
	err    error
	kind   string
}

func (p *quotaPoller) fetchAccount(account string) {
	p.mu.Lock()
	st := p.stateFor(account)
	if st.InFlight || p.stopped.Load() {
		p.mu.Unlock()
		return
	}
	st.InFlight = true
	st.Forced = false
	cfg := p.cfg
	refreshSeen := p.accounts[account].LastRefresh
	p.mu.Unlock()

	done := make(chan fetchOutcome, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- fetchOutcome{err: fmt.Errorf("panic: %v", r), kind: "internal"}
			}
		}()
		done <- p.fetchOnce(account, cfg)
	}()

	var out fetchOutcome
	select {
	case <-p.stopCh:
		// Shutdown does not wait for a host call that is already running; its
		// result is discarded and no further callback follows it.
		return
	case out = <-done:
	case <-time.After(fetchTimeout):
		out = fetchOutcome{err: errors.New("quota request timed out"), kind: "timeout"}
		// The host call cannot be cancelled; keep InFlight until it returns so
		// no second request is started for this account.
		go func() {
			defer func() { _ = recover() }()
			<-done
			p.mu.Lock()
			p.stateFor(account).InFlight = false
			p.mu.Unlock()
		}()
	}
	if out.kind == "stopped" {
		p.mu.Lock()
		p.stateFor(account).InFlight = false
		p.mu.Unlock()
		return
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
		st.AuthFailures = 0
		st.LastSuccess = now
		st.LastError = ""
		st.NextAllowed = now.Add(cfg.QuotaPollInterval)
	case out.kind == "token_expired":
		st.LastError = "token_expired_waiting_for_cpa_refresh"
		st.NextAllowed = now.Add(minDuration(expiredRetry, cfg.QuotaPollInterval))
	case out.kind == "auth_rejected":
		// 401/403: the credential, not the endpoint, is the problem. Back off
		// from the poll interval doubling to 6h, but retry immediately once CPA
		// refreshes the credential. Last-known-good samples are untouched.
		st.AuthFailures++
		st.AuthRejectedRefresh = refreshSeen
		delay := cfg.QuotaPollInterval * time.Duration(1<<uint(minInt(st.AuthFailures-1, 10)))
		if delay > backoffMax {
			delay = backoffMax
		}
		st.LastError = sanitizeError(out.err)
		st.NextAllowed = now.Add(delay)
	case out.kind == "credential":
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

	if p.stopped.Load() {
		return
	}
	if p.persist != nil {
		p.persist(account, row)
	}
	if (len(out.batch.Samples) > 0 || len(out.batch.Rejects) > 0) && p.deliver != nil {
		p.deliver(out.batch)
	}
	if out.err != nil && p.host != nil {
		p.host.log("warn", "claude quota fetch failed", map[string]any{
			"plugin": pluginID, "auth_index": account, "status": out.status, "error": sanitizeError(out.err),
		})
	}
}

// fetchOnce reads the current credential from the host (so a token CPA just
// refreshed is picked up), calls the quota endpoint through host.http.do,
// and parses the windows. The access token only lives in local variables.
func (p *quotaPoller) fetchOnce(account string, cfg pluginConfig) fetchOutcome {
	if p.stopped.Load() {
		return fetchOutcome{kind: "stopped"}
	}
	raw, err := p.host.getAuthJSON(account)
	if err != nil {
		return fetchOutcome{kind: "credential", err: fmt.Errorf("read credential: %s", sanitizeError(err))}
	}
	var cred authCredential
	if err := json.Unmarshal(raw, &cred); err != nil {
		return fetchOutcome{kind: "credential", err: errors.New("credential JSON is not an object")}
	}
	if strings.TrimSpace(cred.AccessToken) == "" {
		return fetchOutcome{kind: "credential", err: errors.New("credential has no access_token")}
	}
	if exp := strings.TrimSpace(cred.Expired); exp != "" {
		if t, err := time.Parse(time.RFC3339, exp); err == nil && p.now().Add(tokenExpirySkew).After(t) {
			// CPA refreshes tokens itself; this plugin must never rotate them.
			return fetchOutcome{kind: "token_expired", err: errors.New("access token expired")}
		}
	}
	if p.stopped.Load() {
		return fetchOutcome{kind: "stopped"}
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
		return fetchOutcome{kind: "transport", err: fmt.Errorf("request failed: %s", sanitizeError(err))}
	}
	now := p.now()
	switch {
	case resp.StatusCode == http.StatusOK:
		samples, rejects, perr := parseUsageResponse(account, resp.Body, now)
		if perr != nil {
			return fetchOutcome{status: resp.StatusCode, kind: "parse", err: perr}
		}
		return fetchOutcome{status: resp.StatusCode, batch: quotaBatch{samples, rejects}}
	case resp.StatusCode == http.StatusTooManyRequests:
		return fetchOutcome{status: resp.StatusCode, retry: parseRetryAfter(resp.Headers.Get("Retry-After"), now),
			kind: "rate_limited", err: errors.New("quota endpoint rate limited (429)")}
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return fetchOutcome{status: resp.StatusCode, kind: "auth_rejected",
			err: fmt.Errorf("quota endpoint rejected credential (%d)", resp.StatusCode)}
	default:
		return fetchOutcome{status: resp.StatusCode, retry: parseRetryAfter(resp.Headers.Get("Retry-After"), now),
			kind: "http", err: fmt.Errorf("quota endpoint returned %d", resp.StatusCode)}
	}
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
		"in_flight":     st.InFlight,
		"scheduled":     st.Forced,
		"failures":      st.Failures,
		"auth_failures": st.AuthFailures,
		"last_status":   st.LastStatus,
		"last_error":    st.LastError,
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
