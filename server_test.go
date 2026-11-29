package main

// Tests for the server's safety invariants (see AGENTS.md), using the run/dump
// seams so no database or pg_dump is needed.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeBackend struct {
	mu       sync.Mutex
	runs     []string        // database names, in the order RunScript was called
	dumps    []string        // "db:kind"
	fail     map[string]bool // databases whose run fails
	dumpFail map[string]bool // databases whose dump fails
	block    chan struct{}   // if set, runs wait on it (to test the run lock)
	started  chan struct{}   // if set, signalled when a run starts
	opts     map[string]RunOptions
}

func newTestServer(t *testing.T, dbs ...DatabaseConfig) (*Server, *fakeBackend) {
	t.Helper()
	if len(dbs) == 0 {
		dbs = []DatabaseConfig{
			{Name: "dev", Driver: "postgres", DSN: "postgres://u@127.0.0.1:1/dev"},
			{Name: "test", Driver: "postgres", DSN: "postgres://u@127.0.0.1:1/test"},
			{Name: "production", Driver: "postgres", DSN: "postgres://u@127.0.0.1:1/prod", Protected: true},
		}
	}
	dir := t.TempDir()
	cfg := &Config{Listen: "127.0.0.1:8080", HistoryFile: filepath.Join(dir, "h.jsonl"), BackupDir: filepath.Join(dir, "b"), Databases: dbs}
	if err := cfg.finalize(); err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(cfg, ServerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)

	fb := &fakeBackend{fail: map[string]bool{}, dumpFail: map[string]bool{}, opts: map[string]RunOptions{}}
	s.run = func(ctx context.Context, db *sql.DB, dc DatabaseConfig, script string, opts RunOptions) DatabaseResult {
		if fb.started != nil {
			fb.started <- struct{}{}
		}
		if fb.block != nil {
			<-fb.block
		}
		fb.mu.Lock()
		fb.runs = append(fb.runs, dc.Name)
		fb.opts[dc.Name] = opts
		fb.mu.Unlock()
		res := newResult(dc, SplitStatements(script, dc.Dialect()))
		if fb.fail[dc.Name] {
			res.Status, res.Error = StatusFailed, "boom"
		} else {
			res.Status = StatusSuccess
		}
		return res
	}
	s.dump = func(ctx context.Context, dc DatabaseConfig, kind string, stamp time.Time) BackupResult {
		fb.mu.Lock()
		fb.dumps = append(fb.dumps, dc.Name+":"+kind)
		fb.mu.Unlock()
		if fb.dumpFail[dc.Name] {
			return BackupResult{Kind: kind, Error: "pg_dump failed: nope"}
		}
		return BackupResult{Kind: kind, File: "/tmp/" + dc.Name + "_" + kind}
	}
	return s, fb
}

// do sends a request through the full handler chain (including protect()).
func do(t *testing.T, s *Server, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Host = "127.0.0.1:8080"
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	s.Routes().ServeHTTP(rec, req)
	return rec
}

func execute(t *testing.T, s *Server, req map[string]any) ([]DatabaseResult, *httptest.ResponseRecorder) {
	t.Helper()
	rec := do(t, s, "POST", "/api/execute", req)
	var res []DatabaseResult
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatalf("decode: %v: %s", err, rec.Body)
		}
	}
	return res, rec
}

func statuses(res []DatabaseResult) string {
	var parts []string
	for _, r := range res {
		parts = append(parts, r.Database+"="+r.Status)
	}
	return strings.Join(parts, " ")
}

func TestExecuteRunsInConfigOrderNotRequestOrder(t *testing.T) {
	s, fb := newTestServer(t)
	res, rec := execute(t, s, map[string]any{"sql": "SELECT 1;", "databases": []string{"production", "dev", "test"}, "confirmations": []string{"production"}})
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if got := strings.Join(fb.runs, ","); got != "dev,test,production" {
		t.Errorf("run order = %s, want dev,test,production", got)
	}
	if got := statuses(res); got != "dev=success test=success production=success" {
		t.Errorf("results = %s", got)
	}
}

func TestExecuteStopsAfterFailure(t *testing.T) {
	s, fb := newTestServer(t)
	fb.fail["test"] = true
	res, _ := execute(t, s, map[string]any{"sql": "SELECT 1;", "databases": []string{"dev", "test", "production"}, "confirmations": []string{"production"}})
	if got := statuses(res); got != "dev=success test=failed production=skipped" {
		t.Errorf("results = %s", got)
	}
	if strings.Contains(strings.Join(fb.runs, ","), "production") {
		t.Error("production was run after test failed")
	}
	if !strings.Contains(res[2].Error, "test failed") {
		t.Errorf("skip reason = %q", res[2].Error)
	}
}

func TestExecuteContinueOnError(t *testing.T) {
	s, fb := newTestServer(t)
	fb.fail["dev"] = true
	res, _ := execute(t, s, map[string]any{"sql": "SELECT 1;", "databases": []string{"dev", "test"}, "continue_on_error": true})
	if got := statuses(res); got != "dev=failed test=success" {
		t.Errorf("results = %s", got)
	}
}

func TestProtectedDatabaseNeedsConfirmation(t *testing.T) {
	s, fb := newTestServer(t)
	for _, conf := range [][]string{nil, {"prod"}, {"dev"}} {
		_, rec := execute(t, s, map[string]any{"sql": "SELECT 1;", "databases": []string{"dev", "production"}, "confirmations": conf})
		if rec.Code != 400 || !strings.Contains(rec.Body.String(), "confirmation required") {
			t.Errorf("confirmations=%v: status %d %s, want 400", conf, rec.Code, rec.Body)
		}
	}
	if len(fb.runs) != 0 {
		t.Errorf("nothing should have run, got %v", fb.runs)
	}
	// Dry runs change nothing, so they don't need confirmation.
	if _, rec := execute(t, s, map[string]any{"sql": "SELECT 1;", "databases": []string{"production"}, "dry_run": true}); rec.Code != 200 {
		t.Errorf("dry run on protected: status %d %s", rec.Code, rec.Body)
	}
}

func TestFailedBackupBlocksDDL(t *testing.T) {
	s, fb := newTestServer(t)
	fb.dumpFail["test"] = true
	res, _ := execute(t, s, map[string]any{"sql": "SELECT 1;", "databases": []string{"dev", "test", "production"},
		"backup_schema": true, "backup_full": true, "confirmations": []string{"production"}})
	if got := statuses(res); got != "dev=success test=failed production=skipped" {
		t.Errorf("results = %s", got)
	}
	if got := strings.Join(fb.runs, ","); got != "dev" {
		t.Errorf("runs = %s, want only dev (test's DDL must not run after its backup failed)", got)
	}
	if !strings.Contains(res[1].Error, "backup failed, DDL not run") {
		t.Errorf("test error = %q", res[1].Error)
	}
	if got := strings.Join(fb.dumps, ","); got != "dev:schema,dev:full,test:schema" {
		t.Errorf("dumps = %s (should stop at the first failed dump)", got)
	}
}

func TestDryRunSkipsBackups(t *testing.T) {
	s, fb := newTestServer(t)
	execute(t, s, map[string]any{"sql": "SELECT 1;", "databases": []string{"dev"}, "dry_run": true, "backup_full": true})
	if len(fb.dumps) != 0 {
		t.Errorf("dumps during dry run: %v", fb.dumps)
	}
	if !fb.opts["dev"].DryRun {
		t.Error("dry_run not passed to the runner")
	}
}

func TestTransactionControlRejected(t *testing.T) {
	s, fb := newTestServer(t)
	for _, mode := range []string{"transaction", "dry_run"} {
		_, rec := execute(t, s, map[string]any{"sql": "ALTER TABLE t ADD c int; COMMIT;", "databases": []string{"dev"}, mode: true})
		if rec.Code != 400 || !strings.Contains(rec.Body.String(), "COMMIT") {
			t.Errorf("%s: status %d %s, want 400 mentioning COMMIT", mode, rec.Code, rec.Body)
		}
	}
	if len(fb.runs) != 0 {
		t.Errorf("nothing should have run, got %v", fb.runs)
	}
	// Autocommit runs the script exactly as written.
	if _, rec := execute(t, s, map[string]any{"sql": "COMMIT;", "databases": []string{"dev"}}); rec.Code != 200 {
		t.Errorf("autocommit: status %d %s", rec.Code, rec.Body)
	}
}

func TestExecuteRejectsBadInput(t *testing.T) {
	s, _ := newTestServer(t)
	for name, req := range map[string]map[string]any{
		"no databases":  {"sql": "SELECT 1;"},
		"unknown db":    {"sql": "SELECT 1;", "databases": []string{"nope"}},
		"blank sql":     {"sql": "   ", "databases": []string{"dev"}},
		"comments only": {"sql": "-- hi\n/* there */", "databases": []string{"dev"}},
	} {
		if _, rec := execute(t, s, req); rec.Code != 400 {
			t.Errorf("%s: status %d, want 400", name, rec.Code)
		}
	}
}

func TestOnlyOneRunAtATime(t *testing.T) {
	s, fb := newTestServer(t)
	fb.block, fb.started = make(chan struct{}), make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		execute(t, s, map[string]any{"sql": "SELECT 1;", "databases": []string{"dev"}})
		close(done)
	}()
	<-fb.started
	if !s.Busy() {
		t.Error("Busy() = false during a run")
	}
	if _, rec := execute(t, s, map[string]any{"sql": "SELECT 1;", "databases": []string{"dev"}}); rec.Code != 409 {
		t.Errorf("concurrent run: status %d, want 409", rec.Code)
	}
	close(fb.block)
	<-done
}

func TestExecuteWritesStartedAndFinishedHistory(t *testing.T) {
	s, fb := newTestServer(t)
	fb.fail["test"] = true
	execute(t, s, map[string]any{"sql": "ALTER TABLE t ADD c int;", "databases": []string{"dev", "test"}, "transaction": true})

	raw := readFile(t, s.cfg.HistoryFile)
	if n := strings.Count(raw, "\n"); n != 2 {
		t.Fatalf("history has %d records, want 2 (started + finished):\n%s", n, raw)
	}
	entries, err := s.history.Recent(10)
	if err != nil || len(entries) != 1 {
		t.Fatalf("Recent: %v, %d entries", err, len(entries))
	}
	e := entries[0]
	if e.Event != EventFinished || e.Interrupted || e.Kind != KindExecute || !e.Transaction ||
		len(e.Results) != 2 || e.Results[1].Status != StatusFailed || e.SQL != "ALTER TABLE t ADD c int;" {
		t.Errorf("merged entry = %+v", e)
	}
}

func TestSplitPreviewUsesEachDialect(t *testing.T) {
	s, _ := newTestServer(t,
		DatabaseConfig{Name: "pg", Driver: "postgres", DSN: "postgres://u@127.0.0.1:1/x"},
		DatabaseConfig{Name: "ms", Driver: "sqlserver", DSN: "sqlserver://u@127.0.0.1:1"},
	)
	rec := do(t, s, "POST", "/api/split", map[string]any{"sql": "SELECT 1; SELECT 2;", "databases": []string{"ms", "pg"}})
	var got []struct {
		Database   string   `json:"database"`
		Statements []string `json:"statements"`
	}
	json.Unmarshal(rec.Body.Bytes(), &got)
	if len(got) != 2 || got[0].Database != "pg" || len(got[0].Statements) != 2 || len(got[1].Statements) != 1 {
		t.Errorf("split = %+v", got)
	}
}

func TestDatabasesNeverExposeDSN(t *testing.T) {
	s, _ := newTestServer(t)
	rec := do(t, s, "GET", "/api/databases", nil)
	if strings.Contains(rec.Body.String(), "127.0.0.1:1") || strings.Contains(strings.ToLower(rec.Body.String()), "dsn") {
		t.Errorf("DSN leaked: %s", rec.Body)
	}
	if !strings.Contains(rec.Body.String(), `"dialect":"postgres"`) {
		t.Errorf("missing dialect: %s", rec.Body)
	}
}

func TestRequestProtection(t *testing.T) {
	s, fb := newTestServer(t)
	h := s.Routes()
	send := func(method, host, ctype, sfs string) int {
		req := httptest.NewRequest(method, "/api/execute", strings.NewReader(`{"sql":"SELECT 1;","databases":["dev"]}`))
		req.Host = host
		if ctype != "" {
			req.Header.Set("Content-Type", ctype)
		}
		if sfs != "" {
			req.Header.Set("Sec-Fetch-Site", sfs)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	for name, c := range map[string]struct {
		host, ctype, sfs string
		want             int
	}{
		"rebinding host":     {"evil.example:8080", "application/json", "", 403},
		"text/plain (CSRF)":  {"127.0.0.1:8080", "text/plain", "", 415},
		"cross-site":         {"127.0.0.1:8080", "application/json", "cross-site", 403},
		"same-origin":        {"127.0.0.1:8080", "application/json", "same-origin", 200},
		"localhost, no hint": {"localhost:8080", "application/json", "", 200},
	} {
		if got := send("POST", c.host, c.ctype, c.sfs); got != c.want {
			t.Errorf("%s: status %d, want %d", name, got, c.want)
		}
	}
	if len(fb.runs) != 2 {
		t.Errorf("runs = %v, want exactly the 2 allowed requests", fb.runs)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/", nil)
	req.Host = "127.0.0.1:8080"
	h.ServeHTTP(rec, req)
	if rec.Header().Get("X-Frame-Options") != "DENY" || !strings.Contains(rec.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Errorf("missing security headers: %v", rec.Header())
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func dumpReq(t *testing.T, s *Server, body map[string]any) (DumpResult, *httptest.ResponseRecorder) {
	t.Helper()
	rec := do(t, s, "POST", "/api/dumps", body)
	var res DumpResult
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatalf("decode: %v: %s", err, rec.Body)
		}
	}
	return res, rec
}

func TestDumpOnDemand(t *testing.T) {
	s, fb := newTestServer(t)
	res, rec := dumpReq(t, s, map[string]any{"database": "dev", "kind": "full"})
	if rec.Code != http.StatusOK || res.Database != "dev" || res.Kind != BackupFull || res.File == "" || res.Error != "" {
		t.Fatalf("got %d %+v: %s", rec.Code, res, rec.Body)
	}
	if strings.Join(fb.dumps, ",") != "dev:full" {
		t.Errorf("dumps = %v", fb.dumps)
	}
	entries, err := s.history.Recent(10)
	if err != nil || len(entries) != 1 {
		t.Fatalf("history: %v %+v", err, entries)
	}
	e := entries[0]
	if e.Kind != KindDump || e.DumpKind != BackupFull || e.Interrupted || len(e.Results) != 1 ||
		e.Results[0].Status != StatusSuccess || len(e.Results[0].Backups) != 1 {
		t.Errorf("history entry = %+v", e)
	}
}

func TestDumpFailureIsRecorded(t *testing.T) {
	s, fb := newTestServer(t)
	fb.dumpFail["test"] = true
	res, rec := dumpReq(t, s, map[string]any{"database": "test", "kind": "schema"})
	if rec.Code != http.StatusOK || res.Error == "" {
		t.Fatalf("got %d %+v", rec.Code, res)
	}
	entries, _ := s.history.Recent(10)
	if len(entries) != 1 || entries[0].Results[0].Status != StatusFailed {
		t.Errorf("history = %+v", entries)
	}
}

func TestDumpValidation(t *testing.T) {
	dbs := []DatabaseConfig{
		{Name: "dev", Driver: "postgres", DSN: "postgres://u@127.0.0.1:1/dev"},
		{Name: "production", Driver: "postgres", DSN: "postgres://u@127.0.0.1:1/prod", Protected: true},
		{Name: "my", Driver: "mysql", DSN: "u:p@tcp(127.0.0.1:1)/x"},
	}
	cases := map[string]struct {
		body map[string]any
		code int
	}{
		"unknown db":             {map[string]any{"database": "nope", "kind": "schema"}, 400},
		"bad kind":               {map[string]any{"database": "dev", "kind": "data"}, 400},
		"mysql":                  {map[string]any{"database": "my", "kind": "schema"}, 400},
		"protected, no confirm":  {map[string]any{"database": "production", "kind": "schema"}, 400},
		"protected, wrong name":  {map[string]any{"database": "production", "kind": "full", "confirmation": "dev"}, 400},
		"protected, confirmed":   {map[string]any{"database": "production", "kind": "full", "confirmation": "production"}, 200},
		"unprotected, no prompt": {map[string]any{"database": "dev", "kind": "schema"}, 200},
	}
	for name, c := range cases {
		s, fb := newTestServer(t, dbs...)
		_, rec := dumpReq(t, s, c.body)
		if rec.Code != c.code {
			t.Errorf("%s: got %d, want %d: %s", name, rec.Code, c.code, rec.Body)
		}
		if c.code != 200 && len(fb.dumps) != 0 {
			t.Errorf("%s: dump ran despite rejection: %v", name, fb.dumps)
		}
	}
}

func TestDumpOneAtATime(t *testing.T) {
	s, _ := newTestServer(t)
	s.dumpMu.Lock()
	if !s.Busy() {
		t.Error("Busy() should be true while a dump is running")
	}
	_, rec := dumpReq(t, s, map[string]any{"database": "dev", "kind": "schema"})
	s.dumpMu.Unlock()
	if rec.Code != http.StatusConflict {
		t.Errorf("got %d, want 409", rec.Code)
	}
}
