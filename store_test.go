package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStoreRoundTripRestoresEngine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "q.sqlite")
	st, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg := engineConfigFrom(defaultConfig())
	e := newEngine(cfg, st)
	reset := t0.Add(6 * 24 * time.Hour)
	e.observeQuota(sample("a", "7d", 10, reset, t0))
	for i := 1; i <= 4; i++ {
		at := t0.Add(time.Duration(i) * time.Hour)
		e.recordUsage(priced("a", "claude-opus-4-6", 1, at))
		e.observeQuota(sample("a", "7d", 10+2*float64(i), reset, at.Add(time.Minute)))
	}
	st.flush()
	if st.writeErrors != 0 {
		t.Fatalf("write errors: %s", st.lastError)
	}
	st.close()

	st2, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.close()
	state, err := st2.load(t0, t0.Add(-30*24*time.Hour), 50)
	if err != nil {
		t.Fatal(err)
	}
	e2 := newEngine(cfg, st2)
	e2.restore(state)
	now := t0.Add(5 * time.Hour)
	a := e.windowViews("a", now, defaultConfig())[0]
	b := e2.windowViews("a", now, defaultConfig())[0]
	if a.Estimate.Status != statusEstimated || b.Estimate.Status != statusEstimated ||
		*a.Estimate.FullCapacity != *b.Estimate.FullCapacity || a.Current["utilization"] != b.Current["utilization"] {
		t.Fatalf("restored view differs:\n%+v\n%+v", a.Estimate, b.Estimate)
	}
	if b.Observed["api_equivalent_usd"].(float64) != 4 {
		t.Fatalf("restored observed cost = %v", b.Observed["api_equivalent_usd"])
	}
	// Collection continues from the restored anchor and counters.
	e2.recordUsage(priced("a", "claude-opus-4-6", 1, t0.Add(5*time.Hour)))
	e2.observeQuota(sample("a", "7d", 20, reset, t0.Add(5*time.Hour+time.Minute)))
	obs := e2.obs[windowKey{"a", "7d"}]
	last := obs[len(obs)-1]
	if !last.Valid || !approx(last.Capacity, 50, 1e-9) || last.ID <= obs[len(obs)-2].ID {
		t.Fatalf("post-restore observation = %+v", last)
	}
}

func TestStoreDoesNotPersistSecrets(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "q.sqlite")
	r := newRuntime(nil)
	if err := r.applyConfig([]byte("database-path: " + path + "\nquota-polling-enabled: false\n")); err != nil {
		t.Fatal(err)
	}
	rec := claudeRecordJSON(t, map[string]any{
		"APIKey":    "sk-downstream-SECRET-KEY",
		"SessionID": "session-raw-id-123",
		"Failure":   map[string]any{"StatusCode": 0, "Body": "PROMPT-BODY-TEXT"},
		"ResponseHeaders": map[string][]string{
			"Set-Cookie": {"__cf_bm=COOKIE-VALUE"},
			"Anthropic-Ratelimit-Unified-5h-Utilization": {"0.2"},
			"Anthropic-Ratelimit-Unified-5h-Reset":       {"1790600000"},
		},
	})
	r.processUsage(rec)
	r.st.flush()
	r.shutdown()
	var blob []byte
	for _, name := range []string{"q.sqlite", "q.sqlite-wal"} {
		if b, err := os.ReadFile(filepath.Join(dir, name)); err == nil {
			blob = append(blob, b...)
		}
	}
	if len(blob) == 0 {
		t.Fatalf("database not written")
	}
	for _, secret := range []string{"sk-downstream-SECRET-KEY", "session-raw-id-123", "PROMPT-BODY-TEXT", "COOKIE-VALUE"} {
		if containsBytes(blob, secret) {
			t.Fatalf("database contains %q", secret)
		}
	}
}

// Case G: SQLite cannot be opened. The plugin degrades to memory-only and
// usage.handle keeps acknowledging immediately.
func TestCaseG_SQLiteUnavailable(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := newRuntime(nil)
	if err := r.applyConfig([]byte("database-path: " + filepath.Join(blocker, "db.sqlite") + "\n")); err != nil {
		t.Fatalf("config must still apply: %v", err)
	}
	defer r.shutdown()
	if r.st != nil || r.stErr == "" {
		t.Fatalf("expected degraded storage, st=%v err=%q", r.st, r.stErr)
	}
	start := time.Now()
	for i := 0; i < 100; i++ {
		out := r.handleMethod(methodUsageHandle, claudeRecordJSON(t, nil))
		if string(out) != string(emptyOK) {
			t.Fatalf("usage.handle = %s", out)
		}
	}
	if time.Since(start) > time.Second {
		t.Fatalf("usage.handle slow while storage is down")
	}
	waitFor(t, func() bool { return r.usage.processed.Load() == 100 })
	if c := r.eng.accountTotals("idx1"); c.Requests != 100 {
		t.Fatalf("in-memory accounting = %+v", c)
	}
	status := r.statusView(time.Now())
	if status["storage"].(map[string]any)["available"] != false {
		t.Fatalf("status does not report storage failure")
	}
}

// Case G, second form: the database breaks after startup.
func TestCaseG_WriteFailureIsContained(t *testing.T) {
	path := filepath.Join(t.TempDir(), "q.sqlite")
	st, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	e := newEngine(engineConfigFrom(defaultConfig()), st)
	_ = st.db.Close() // simulate a broken database handle
	e.observeQuota(sample("a", "7d", 10, t0.Add(time.Hour), t0))
	e.recordUsage(priced("a", "claude-opus-4-6", 1, t0.Add(time.Minute)))
	st.flush()
	if st.writeErrors == 0 || st.dropped == 0 {
		t.Fatalf("write failure not recorded: errors=%d dropped=%d", st.writeErrors, st.dropped)
	}
	e.recordUsage(priced("a", "claude-opus-4-6", 1, t0.Add(2*time.Minute)))
	if c := e.accountTotals("a"); c.Requests != 2 {
		t.Fatalf("engine stopped after write failure: %+v", c)
	}
}

func TestPruneKeepsHistoryLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "q.sqlite")
	st, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	cfg := defaultConfig()
	cfg.HistoryCycles = 20
	e := newEngine(engineConfigFrom(cfg), st)
	reset := t0
	for i := 0; i < 30; i++ {
		reset = reset.Add(5 * time.Hour)
		e.observeQuota(sample("a", "5h", 10, reset, reset.Add(-4*time.Hour)))
	}
	st.flush()
	if err := st.prune(reset, 90, 20); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM cycles WHERE closed = 1`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 20 {
		t.Fatalf("closed cycles after prune = %d, want 20", n)
	}
}

func containsBytes(haystack []byte, needle string) bool {
	n := []byte(needle)
	for i := 0; i+len(n) <= len(haystack); i++ {
		match := true
		for j := range n {
			if haystack[i+j] != n[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("condition not reached")
}
