package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

// store persists engine state into an independent SQLite file. Writes are
// buffered and flushed in one transaction by the worker; a failing database
// drops the batch and increments an error counter, it never blocks callers.

const schemaSQL = `
CREATE TABLE IF NOT EXISTS meta (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS usage_events (
	id             INTEGER PRIMARY KEY AUTOINCREMENT,
	ts_ms          INTEGER NOT NULL,
	req_hash       TEXT NOT NULL,
	auth_index     TEXT NOT NULL,
	model          TEXT NOT NULL,
	response_model TEXT NOT NULL,
	priced_model   TEXT NOT NULL,
	family         TEXT NOT NULL,
	input_tokens   INTEGER NOT NULL,
	output_tokens  INTEGER NOT NULL,
	cache_read     INTEGER NOT NULL,
	cache_write    INTEGER NOT NULL,
	reasoning      INTEGER NOT NULL,
	success        INTEGER NOT NULL,
	status_code    INTEGER NOT NULL,
	cost_usd       REAL,
	price_unknown  INTEGER NOT NULL,
	price_source   TEXT NOT NULL,
	stream         INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_usage_account_ts ON usage_events(auth_index, ts_ms);
CREATE TABLE IF NOT EXISTS counters (
	auth_index TEXT NOT NULL,
	scope      TEXT NOT NULL,
	cost_usd   REAL NOT NULL,
	requests   INTEGER NOT NULL,
	unpriced   INTEGER NOT NULL,
	PRIMARY KEY (auth_index, scope)
);
CREATE TABLE IF NOT EXISTS quota_samples (
	id            INTEGER PRIMARY KEY AUTOINCREMENT,
	ts_ms         INTEGER NOT NULL,
	auth_index    TEXT NOT NULL,
	win        TEXT NOT NULL,
	utilization   REAL NOT NULL,
	resets_at_ms  INTEGER,
	source        TEXT NOT NULL,
	cycle_id      INTEGER NOT NULL,
	cost_cum      REAL NOT NULL,
	requests_cum  INTEGER NOT NULL,
	unpriced_cum  INTEGER NOT NULL,
	is_milestone  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_samples_cycle ON quota_samples(cycle_id, is_milestone, ts_ms);
CREATE INDEX IF NOT EXISTS idx_samples_ts ON quota_samples(ts_ms);
CREATE TABLE IF NOT EXISTS cycles (
	id               INTEGER PRIMARY KEY,
	auth_index       TEXT NOT NULL,
	win           TEXT NOT NULL,
	resets_at_ms     INTEGER NOT NULL,
	start_ms         INTEGER NOT NULL,
	baseline_ms      INTEGER NOT NULL,
	baseline_util    REAL NOT NULL,
	last_ms          INTEGER NOT NULL,
	last_util        REAL NOT NULL,
	max_util         REAL NOT NULL,
	anchor_ms        INTEGER NOT NULL,
	anchor_util      REAL NOT NULL,
	anchor_cost      REAL NOT NULL,
	anchor_requests  INTEGER NOT NULL,
	anchor_unpriced  INTEGER NOT NULL,
	observed_cost    REAL NOT NULL,
	requests         INTEGER NOT NULL,
	unpriced         INTEGER NOT NULL,
	input_tokens     INTEGER NOT NULL,
	output_tokens    INTEGER NOT NULL,
	cache_read       INTEGER NOT NULL,
	cache_write      INTEGER NOT NULL,
	model_cost_json  TEXT NOT NULL,
	model_tokens_json TEXT NOT NULL,
	closed           INTEGER NOT NULL,
	closed_ms        INTEGER,
	close_reason     TEXT NOT NULL,
	implied_capacity REAL,
	simple_implied   REAL,
	confidence       TEXT NOT NULL,
	obs_count        INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_cycles_key ON cycles(auth_index, win, resets_at_ms);
CREATE TABLE IF NOT EXISTS observations (
	id          INTEGER PRIMARY KEY,
	auth_index  TEXT NOT NULL,
	win      TEXT NOT NULL,
	cycle_id    INTEGER NOT NULL,
	a_ms        INTEGER NOT NULL,
	b_ms        INTEGER NOT NULL,
	a_util      REAL NOT NULL,
	b_util      REAL NOT NULL,
	d_util      REAL NOT NULL,
	d_cost      REAL NOT NULL,
	requests    INTEGER NOT NULL,
	coverage    REAL NOT NULL,
	capacity    REAL NOT NULL,
	valid       INTEGER NOT NULL,
	reason      TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_obs_key ON observations(auth_index, win, b_ms);
CREATE TABLE IF NOT EXISTS synced_prices (
	model       TEXT PRIMARY KEY,
	input       REAL NOT NULL,
	output      REAL NOT NULL,
	cache_read  REAL NOT NULL,
	cache_write REAL NOT NULL,
	fetched_ms  INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS quota_fetch_state (
	auth_index    TEXT PRIMARY KEY,
	last_attempt  INTEGER,
	last_success  INTEGER,
	next_allowed  INTEGER,
	failures      INTEGER NOT NULL,
	last_status   INTEGER NOT NULL,
	last_error    TEXT NOT NULL
);
`

const schemaVersionValue = "1"
const maxPendingEvents = 20000

type sampleRow struct {
	s         quotaSample
	cycleID   int64
	c         counters
	milestone bool
}

type counterKey struct{ account, scope string }

type fetchStateRow struct {
	LastAttempt time.Time
	LastSuccess time.Time
	NextAllowed time.Time
	Failures    int
	LastStatus  int
	LastError   string
}

type store struct {
	path string
	db   *sql.DB

	mu       sync.Mutex
	events   []usageEvent
	samples  []sampleRow
	cycles   map[int64]cycle
	obs      []observation
	counters map[counterKey]counters
	fetch    map[string]fetchStateRow
	prices   map[string]modelPrice
	pricesAt time.Time

	statsMu      sync.Mutex
	writeErrors  int64
	dropped      int64
	lastError    string
	lastErrorAt  time.Time
	lastFlushAt  time.Time
	flushedTotal int64

	flushMu sync.Mutex  // serializes flush and close
	closed  atomic.Bool // set once; afterwards nothing is buffered or written
}

func openStore(path string) (*store, error) {
	if path == "" {
		return nil, errors.New("database path is empty")
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("create database directory: %w", err)
		}
	}
	dsn := "file:" + path + "?_busy_timeout=5000&_journal_mode=WAL&_synchronous=NORMAL"
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("initialize schema: %w", err)
	}
	if _, err := db.Exec(`INSERT INTO meta(key, value) VALUES('schema_version', ?) ON CONFLICT(key) DO NOTHING`, schemaVersionValue); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("write schema version: %w", err)
	}
	_ = os.Chmod(path, 0o600)
	return &store{
		path:     path,
		db:       db,
		cycles:   map[int64]cycle{},
		counters: map[counterKey]counters{},
		fetch:    map[string]fetchStateRow{},
	}, nil
}

// close flushes once, then closes the database. It is idempotent; after it
// returns no row is buffered or written again.
func (s *store) close() {
	if s == nil || s.db == nil {
		return
	}
	s.flushMu.Lock()
	defer s.flushMu.Unlock()
	if s.closed.Load() {
		return
	}
	s.flushLocked()
	s.closed.Store(true)
	s.mu.Lock()
	s.events, s.samples, s.obs = nil, nil, nil
	s.cycles, s.counters, s.fetch = map[int64]cycle{}, map[counterKey]counters{}, map[string]fetchStateRow{}
	s.prices = nil
	s.mu.Unlock()
	_ = s.db.Close()
}

func (s *store) isClosed() bool { return s != nil && s.closed.Load() }

// failing reports whether the most recent write attempt failed.
func (s *store) failing() (bool, string) {
	s.statsMu.Lock()
	defer s.statsMu.Unlock()
	if !s.lastErrorAt.IsZero() && s.lastErrorAt.After(s.lastFlushAt) {
		return true, s.lastError
	}
	return false, ""
}

// ---- sink ------------------------------------------------------------------

func (s *store) saveEvent(ev usageEvent) {
	if s.closed.Load() {
		return
	}
	s.mu.Lock()
	if len(s.events) >= maxPendingEvents {
		s.events = s.events[1:]
		s.noteDropped(1)
	}
	s.events = append(s.events, ev)
	s.mu.Unlock()
}

func (s *store) saveSample(q quotaSample, cycleID int64, c counters, isMilestone bool) {
	if s.closed.Load() {
		return
	}
	s.mu.Lock()
	if len(s.samples) >= maxPendingEvents {
		s.samples = s.samples[1:]
		s.noteDropped(1)
	}
	s.samples = append(s.samples, sampleRow{q, cycleID, c, isMilestone})
	s.mu.Unlock()
}

// saveCycle stores a value copy; the latest snapshot per id wins.
func (s *store) saveCycle(c *cycle) {
	if s.closed.Load() {
		return
	}
	cp := *c
	cp.Milestones = nil
	cp.ModelCost = copyFloatMap(c.ModelCost)
	cp.ModelTokens = copyIntMap(c.ModelTokens)
	s.mu.Lock()
	s.cycles[c.ID] = cp
	s.mu.Unlock()
}

func (s *store) saveObservation(o observation) {
	if s.closed.Load() {
		return
	}
	s.mu.Lock()
	s.obs = append(s.obs, o)
	s.mu.Unlock()
}

func (s *store) saveCounters(account, scope string, c counters) {
	if s.closed.Load() {
		return
	}
	s.mu.Lock()
	s.counters[counterKey{account, scope}] = c
	s.mu.Unlock()
}

func (s *store) saveFetchState(account string, row fetchStateRow) {
	if s.closed.Load() {
		return
	}
	s.mu.Lock()
	s.fetch[account] = row
	s.mu.Unlock()
}

func (s *store) saveSyncedPrices(p map[string]modelPrice, at time.Time) {
	if s.closed.Load() {
		return
	}
	s.mu.Lock()
	s.prices = p
	s.pricesAt = at
	s.mu.Unlock()
}

func (s *store) noteDropped(n int64) {
	s.statsMu.Lock()
	s.dropped += n
	s.statsMu.Unlock()
}

func (s *store) noteError(err error) {
	s.statsMu.Lock()
	s.writeErrors++
	s.lastError = err.Error()
	s.lastErrorAt = time.Now()
	s.statsMu.Unlock()
}

// ---- flush -----------------------------------------------------------------

func (s *store) pendingCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.events) + len(s.samples) + len(s.cycles) + len(s.obs) + len(s.counters) + len(s.fetch)
}

func (s *store) flush() {
	if s == nil || s.db == nil {
		return
	}
	s.flushMu.Lock()
	defer s.flushMu.Unlock()
	if s.closed.Load() {
		return
	}
	s.flushLocked()
}

func (s *store) flushLocked() {
	s.mu.Lock()
	events, samples, obs := s.events, s.samples, s.obs
	cycles, ctrs, fetch := s.cycles, s.counters, s.fetch
	prices, pricesAt := s.prices, s.pricesAt
	s.events, s.samples, s.obs = nil, nil, nil
	s.cycles = map[int64]cycle{}
	s.counters = map[counterKey]counters{}
	s.fetch = map[string]fetchStateRow{}
	s.prices = nil
	s.mu.Unlock()
	n := len(events) + len(samples) + len(obs) + len(cycles) + len(ctrs) + len(fetch) + len(prices)
	if n == 0 {
		return
	}
	if err := s.write(events, samples, obs, cycles, ctrs, fetch, prices, pricesAt); err != nil {
		s.noteError(err)
		s.noteDropped(int64(n))
		return
	}
	s.statsMu.Lock()
	s.lastFlushAt = time.Now()
	s.flushedTotal += int64(n)
	s.statsMu.Unlock()
}

func (s *store) write(events []usageEvent, samples []sampleRow, obs []observation, cycles map[int64]cycle,
	ctrs map[counterKey]counters, fetch map[string]fetchStateRow, prices map[string]modelPrice, pricesAt time.Time) (err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	for _, ev := range events {
		var cost any
		if ev.Cost != nil {
			cost = *ev.Cost
		}
		if _, err = tx.Exec(`INSERT INTO usage_events(ts_ms, req_hash, auth_index, model, response_model, priced_model, family,
			input_tokens, output_tokens, cache_read, cache_write, reasoning, success, status_code, cost_usd, price_unknown, price_source, stream)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			ev.At.UnixMilli(), ev.ReqHash, ev.Account, ev.Model, ev.ResponseModel, ev.PricedModel, ev.Family,
			ev.Tokens.Input, ev.Tokens.Output, ev.Tokens.CacheRead, ev.Tokens.CacheWrite, ev.Reasoning,
			boolInt(ev.Success), ev.Status, cost, boolInt(ev.Cost == nil), ev.PriceSource, boolInt(ev.Stream)); err != nil {
			return fmt.Errorf("insert usage: %w", err)
		}
	}
	for _, r := range samples {
		if _, err = tx.Exec(`INSERT INTO quota_samples(ts_ms, auth_index, win, utilization, resets_at_ms, source, cycle_id,
			cost_cum, requests_cum, unpriced_cum, is_milestone) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
			r.s.At.UnixMilli(), r.s.Account, r.s.Window, r.s.Util, nullableMs(r.s.ResetsAt), r.s.Source, r.cycleID,
			r.c.Cost, r.c.Requests, r.c.Unpriced, boolInt(r.milestone)); err != nil {
			return fmt.Errorf("insert sample: %w", err)
		}
	}
	for _, c := range cycles {
		mc, _ := json.Marshal(c.ModelCost)
		mt, _ := json.Marshal(c.ModelTokens)
		if _, err = tx.Exec(`INSERT INTO cycles(id, auth_index, win, resets_at_ms, start_ms, baseline_ms, baseline_util,
			last_ms, last_util, max_util, anchor_ms, anchor_util, anchor_cost, anchor_requests, anchor_unpriced,
			observed_cost, requests, unpriced, input_tokens, output_tokens, cache_read, cache_write,
			model_cost_json, model_tokens_json, closed, closed_ms, close_reason, implied_capacity, simple_implied, confidence, obs_count)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(id) DO UPDATE SET resets_at_ms=excluded.resets_at_ms, last_ms=excluded.last_ms, last_util=excluded.last_util,
			max_util=excluded.max_util, anchor_ms=excluded.anchor_ms, anchor_util=excluded.anchor_util, anchor_cost=excluded.anchor_cost,
			anchor_requests=excluded.anchor_requests, anchor_unpriced=excluded.anchor_unpriced, observed_cost=excluded.observed_cost,
			requests=excluded.requests, unpriced=excluded.unpriced, input_tokens=excluded.input_tokens, output_tokens=excluded.output_tokens,
			cache_read=excluded.cache_read, cache_write=excluded.cache_write, model_cost_json=excluded.model_cost_json,
			model_tokens_json=excluded.model_tokens_json, closed=excluded.closed, closed_ms=excluded.closed_ms,
			close_reason=excluded.close_reason, implied_capacity=excluded.implied_capacity, simple_implied=excluded.simple_implied,
			confidence=excluded.confidence, obs_count=excluded.obs_count`,
			c.ID, c.Account, c.Window, c.ResetsAt.UnixMilli(), c.Start.UnixMilli(), c.BaselineAt.UnixMilli(), c.BaselineUtil,
			c.LastAt.UnixMilli(), c.LastUtil, c.MaxUtil, c.Anchor.At.UnixMilli(), c.Anchor.Util, c.Anchor.C.Cost,
			c.Anchor.C.Requests, c.Anchor.C.Unpriced, c.ObservedCost, c.Requests, c.Unpriced,
			c.Tokens.Input, c.Tokens.Output, c.Tokens.CacheRead, c.Tokens.CacheWrite, string(mc), string(mt),
			boolInt(c.Closed), nullableMs(c.ClosedAt), c.CloseReason, nullableFloat(c.ImpliedCapacity), nullableFloat(c.SimpleImplied),
			c.Confidence, c.ObsCount); err != nil {
			return fmt.Errorf("upsert cycle: %w", err)
		}
	}
	for _, o := range obs {
		if _, err = tx.Exec(`INSERT OR REPLACE INTO observations(id, auth_index, win, cycle_id, a_ms, b_ms, a_util, b_util,
			d_util, d_cost, requests, coverage, capacity, valid, reason) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			o.ID, o.Account, o.Window, o.CycleID, o.AAt.UnixMilli(), o.BAt.UnixMilli(), o.AUtil, o.BUtil,
			o.DUtil, o.DCost, o.Requests, o.Coverage, o.Capacity, boolInt(o.Valid), o.Reason); err != nil {
			return fmt.Errorf("insert observation: %w", err)
		}
	}
	for k, c := range ctrs {
		if _, err = tx.Exec(`INSERT INTO counters(auth_index, scope, cost_usd, requests, unpriced) VALUES(?,?,?,?,?)
			ON CONFLICT(auth_index, scope) DO UPDATE SET cost_usd=excluded.cost_usd, requests=excluded.requests, unpriced=excluded.unpriced`,
			k.account, k.scope, c.Cost, c.Requests, c.Unpriced); err != nil {
			return fmt.Errorf("upsert counters: %w", err)
		}
	}
	for account, f := range fetch {
		if _, err = tx.Exec(`INSERT INTO quota_fetch_state(auth_index, last_attempt, last_success, next_allowed, failures, last_status, last_error)
			VALUES(?,?,?,?,?,?,?) ON CONFLICT(auth_index) DO UPDATE SET last_attempt=excluded.last_attempt, last_success=excluded.last_success,
			next_allowed=excluded.next_allowed, failures=excluded.failures, last_status=excluded.last_status, last_error=excluded.last_error`,
			account, nullableMs(f.LastAttempt), nullableMs(f.LastSuccess), nullableMs(f.NextAllowed), f.Failures, f.LastStatus, f.LastError); err != nil {
			return fmt.Errorf("upsert fetch state: %w", err)
		}
	}
	if prices != nil {
		if _, err = tx.Exec(`DELETE FROM synced_prices`); err != nil {
			return fmt.Errorf("clear synced prices: %w", err)
		}
		for model, p := range prices {
			if _, err = tx.Exec(`INSERT INTO synced_prices(model, input, output, cache_read, cache_write, fetched_ms) VALUES(?,?,?,?,?,?)`,
				model, p.Input, p.Output, p.CacheRead, p.CacheWrite, pricesAt.UnixMilli()); err != nil {
				return fmt.Errorf("insert synced price: %w", err)
			}
		}
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// ---- restore -----------------------------------------------------------------

type restoredState struct {
	counters     map[string]map[string]*counters
	open         []*cycle
	closed       []*cycle
	observations []observation
	fetch        map[string]fetchStateRow
	prices       map[string]modelPrice
	pricesAt     time.Time
	nextCycleID  int64
	nextObsID    int64
}

func (s *store) load(now time.Time, obsSince time.Time, historyCycles int) (*restoredState, error) {
	st := &restoredState{
		counters: map[string]map[string]*counters{},
		fetch:    map[string]fetchStateRow{},
		prices:   map[string]modelPrice{},
	}
	rows, err := s.db.Query(`SELECT auth_index, scope, cost_usd, requests, unpriced FROM counters`)
	if err != nil {
		return nil, fmt.Errorf("load counters: %w", err)
	}
	for rows.Next() {
		var account, scope string
		var c counters
		if err := rows.Scan(&account, &scope, &c.Cost, &c.Requests, &c.Unpriced); err != nil {
			rows.Close()
			return nil, err
		}
		if st.counters[account] == nil {
			st.counters[account] = map[string]*counters{}
		}
		cc := c
		st.counters[account][scope] = &cc
	}
	rows.Close()

	open, err := s.loadCycles(`WHERE closed = 0 ORDER BY id`)
	if err != nil {
		return nil, err
	}
	for _, c := range open {
		ms, err := s.loadMilestones(c.ID)
		if err != nil {
			return nil, err
		}
		c.Milestones = ms
		if len(c.Milestones) == 0 {
			c.Milestones = []milestone{c.Anchor}
		}
	}
	st.open = open

	closed, err := s.loadCycles(`WHERE closed = 1 ORDER BY resets_at_ms DESC LIMIT 5000`)
	if err != nil {
		return nil, err
	}
	perKey := map[windowKey]int{}
	for i := len(closed) - 1; i >= 0; i-- { // oldest first
		c := closed[i]
		k := windowKey{c.Account, c.Window}
		perKey[k]++
	}
	seen := map[windowKey]int{}
	for i := len(closed) - 1; i >= 0; i-- {
		c := closed[i]
		k := windowKey{c.Account, c.Window}
		seen[k]++
		if perKey[k]-seen[k] < historyCycles {
			st.closed = append(st.closed, c)
		}
	}

	orows, err := s.db.Query(`SELECT id, auth_index, win, cycle_id, a_ms, b_ms, a_util, b_util, d_util, d_cost, requests,
		coverage, capacity, valid, reason FROM observations WHERE b_ms >= ? ORDER BY b_ms, id`, obsSince.UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("load observations: %w", err)
	}
	for orows.Next() {
		var o observation
		var a, b int64
		var valid int
		if err := orows.Scan(&o.ID, &o.Account, &o.Window, &o.CycleID, &a, &b, &o.AUtil, &o.BUtil, &o.DUtil, &o.DCost,
			&o.Requests, &o.Coverage, &o.Capacity, &valid, &o.Reason); err != nil {
			orows.Close()
			return nil, err
		}
		o.AAt, o.BAt, o.Valid = time.UnixMilli(a), time.UnixMilli(b), valid == 1
		st.observations = append(st.observations, o)
	}
	orows.Close()

	frows, err := s.db.Query(`SELECT auth_index, last_attempt, last_success, next_allowed, failures, last_status, last_error FROM quota_fetch_state`)
	if err != nil {
		return nil, fmt.Errorf("load fetch state: %w", err)
	}
	for frows.Next() {
		var account string
		var la, ls, na sql.NullInt64
		var f fetchStateRow
		if err := frows.Scan(&account, &la, &ls, &na, &f.Failures, &f.LastStatus, &f.LastError); err != nil {
			frows.Close()
			return nil, err
		}
		f.LastAttempt, f.LastSuccess, f.NextAllowed = msOrZero(la), msOrZero(ls), msOrZero(na)
		st.fetch[account] = f
	}
	frows.Close()

	prows, err := s.db.Query(`SELECT model, input, output, cache_read, cache_write, fetched_ms FROM synced_prices`)
	if err != nil {
		return nil, fmt.Errorf("load prices: %w", err)
	}
	for prows.Next() {
		var model string
		var p modelPrice
		var at int64
		if err := prows.Scan(&model, &p.Input, &p.Output, &p.CacheRead, &p.CacheWrite, &at); err != nil {
			prows.Close()
			return nil, err
		}
		p.Source = sourceSynced
		st.prices[model] = p
		if t := time.UnixMilli(at); t.After(st.pricesAt) {
			st.pricesAt = t
		}
	}
	prows.Close()

	var maxCycle, maxObs sql.NullInt64
	_ = s.db.QueryRow(`SELECT MAX(id) FROM cycles`).Scan(&maxCycle)
	_ = s.db.QueryRow(`SELECT MAX(id) FROM observations`).Scan(&maxObs)
	st.nextCycleID = maxCycle.Int64 + 1
	st.nextObsID = maxObs.Int64 + 1
	return st, nil
}

func (s *store) loadCycles(where string) ([]*cycle, error) {
	rows, err := s.db.Query(`SELECT id, auth_index, win, resets_at_ms, start_ms, baseline_ms, baseline_util, last_ms, last_util,
		max_util, anchor_ms, anchor_util, anchor_cost, anchor_requests, anchor_unpriced, observed_cost, requests, unpriced,
		input_tokens, output_tokens, cache_read, cache_write, model_cost_json, model_tokens_json, closed, closed_ms, close_reason,
		implied_capacity, simple_implied, confidence, obs_count FROM cycles ` + where)
	if err != nil {
		return nil, fmt.Errorf("load cycles: %w", err)
	}
	defer rows.Close()
	var out []*cycle
	for rows.Next() {
		c := &cycle{}
		var resets, start, base, last, anchor int64
		var closedMs sql.NullInt64
		var closed int
		var mc, mt string
		var implied, simple sql.NullFloat64
		if err := rows.Scan(&c.ID, &c.Account, &c.Window, &resets, &start, &base, &c.BaselineUtil, &last, &c.LastUtil,
			&c.MaxUtil, &anchor, &c.Anchor.Util, &c.Anchor.C.Cost, &c.Anchor.C.Requests, &c.Anchor.C.Unpriced,
			&c.ObservedCost, &c.Requests, &c.Unpriced, &c.Tokens.Input, &c.Tokens.Output, &c.Tokens.CacheRead, &c.Tokens.CacheWrite,
			&mc, &mt, &closed, &closedMs, &c.CloseReason, &implied, &simple, &c.Confidence, &c.ObsCount); err != nil {
			return nil, err
		}
		c.ResetsAt, c.Start, c.BaselineAt, c.LastAt = time.UnixMilli(resets), time.UnixMilli(start), time.UnixMilli(base), time.UnixMilli(last)
		c.Anchor.At = time.UnixMilli(anchor)
		c.Closed = closed == 1
		c.ClosedAt = msOrZero(closedMs)
		c.ModelCost, c.ModelTokens = map[string]float64{}, map[string]int64{}
		_ = json.Unmarshal([]byte(mc), &c.ModelCost)
		_ = json.Unmarshal([]byte(mt), &c.ModelTokens)
		if implied.Valid {
			v := implied.Float64
			c.ImpliedCapacity = &v
		}
		if simple.Valid {
			v := simple.Float64
			c.SimpleImplied = &v
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *store) loadMilestones(cycleID int64) ([]milestone, error) {
	rows, err := s.db.Query(`SELECT ts_ms, utilization, cost_cum, requests_cum, unpriced_cum FROM quota_samples
		WHERE cycle_id = ? AND is_milestone = 1 ORDER BY ts_ms DESC, id DESC LIMIT ?`, cycleID, maxMilestonesPerCycle)
	if err != nil {
		return nil, fmt.Errorf("load milestones: %w", err)
	}
	defer rows.Close()
	var out []milestone
	for rows.Next() {
		var m milestone
		var ts int64
		if err := rows.Scan(&ts, &m.Util, &m.C.Cost, &m.C.Requests, &m.C.Unpriced); err != nil {
			return nil, err
		}
		m.At = time.UnixMilli(ts)
		out = append(out, m)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, rows.Err()
}

// prune removes rows beyond retention and cycles beyond the history limit.
func (s *store) prune(now time.Time, retentionDays, historyCycles int) error {
	cutoff := now.Add(-time.Duration(retentionDays) * 24 * time.Hour).UnixMilli()
	for _, q := range []string{
		`DELETE FROM usage_events WHERE ts_ms < ?`,
		`DELETE FROM quota_samples WHERE ts_ms < ? AND cycle_id NOT IN (SELECT id FROM cycles WHERE closed = 0)`,
		`DELETE FROM observations WHERE b_ms < ?`,
	} {
		if _, err := s.db.Exec(q, cutoff); err != nil {
			return fmt.Errorf("prune: %w", err)
		}
	}
	_, err := s.db.Exec(`DELETE FROM cycles WHERE closed = 1 AND id IN (
		SELECT id FROM (
			SELECT id, ROW_NUMBER() OVER (PARTITION BY auth_index, win ORDER BY resets_at_ms DESC) AS rn
			FROM cycles WHERE closed = 1
		) WHERE rn > ?)`, historyCycles)
	if err != nil {
		return fmt.Errorf("prune cycles: %w", err)
	}
	return nil
}

func (s *store) stats() map[string]any {
	s.statsMu.Lock()
	defer s.statsMu.Unlock()
	var lastErrAt, lastFlush any
	if !s.lastErrorAt.IsZero() {
		lastErrAt = s.lastErrorAt.UTC().Format(time.RFC3339)
	}
	if !s.lastFlushAt.IsZero() {
		lastFlush = s.lastFlushAt.UTC().Format(time.RFC3339)
	}
	return map[string]any{
		"write_errors":   s.writeErrors,
		"dropped_rows":   s.dropped,
		"last_error":     s.lastError,
		"last_error_at":  lastErrAt,
		"last_flush_at":  lastFlush,
		"flushed_rows":   s.flushedTotal,
		"pending_writes": s.pendingCount(),
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nullableMs(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UnixMilli()
}

func nullableFloat(v *float64) any {
	if v == nil {
		return nil
	}
	return *v
}

func msOrZero(v sql.NullInt64) time.Time {
	if !v.Valid {
		return time.Time{}
	}
	return time.UnixMilli(v.Int64)
}

func copyFloatMap(m map[string]float64) map[string]float64 {
	out := make(map[string]float64, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func copyIntMap(m map[string]int64) map[string]int64 {
	out := make(map[string]int64, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
