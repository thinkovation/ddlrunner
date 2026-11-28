package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// A minimal database/sql driver that records what RunScript does. Each DSN
// gets its own log, so tests can run independently.

type fakeLog struct {
	mu                         sync.Mutex
	execs                      []string
	begins, commits, rollbacks int
	failOn                     string // ExecContext fails for statements containing this
	commitErr                  error
}

var (
	fakeLogsMu sync.Mutex
	fakeLogs   = map[string]*fakeLog{}
)

func init() { sql.Register("ddlrfake", fakeDriver{}) }

type fakeDriver struct{}

func (fakeDriver) Open(dsn string) (driver.Conn, error) {
	fakeLogsMu.Lock()
	defer fakeLogsMu.Unlock()
	return &fakeConn{log: fakeLogs[dsn]}, nil
}

type fakeConn struct{ log *fakeLog }

func (c *fakeConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not supported") }
func (c *fakeConn) Close() error                        { return nil }
func (c *fakeConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *fakeConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	c.log.mu.Lock()
	defer c.log.mu.Unlock()
	c.log.begins++
	return &fakeTx{c.log}, nil
}

func (c *fakeConn) ExecContext(ctx context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.log.mu.Lock()
	c.log.execs = append(c.log.execs, query)
	failOn := c.log.failOn
	c.log.mu.Unlock()
	if strings.Contains(query, "SLEEP") {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if failOn != "" && strings.Contains(query, failOn) {
		return nil, errors.New("syntax error near " + failOn)
	}
	return driver.RowsAffected(0), nil
}

type fakeTx struct{ log *fakeLog }

func (t *fakeTx) Commit() error {
	t.log.mu.Lock()
	defer t.log.mu.Unlock()
	t.log.commits++
	return t.log.commitErr
}

func (t *fakeTx) Rollback() error {
	t.log.mu.Lock()
	defer t.log.mu.Unlock()
	t.log.rollbacks++
	return nil
}

func fakeDB(t *testing.T, driverName string) (*sql.DB, DatabaseConfig, *fakeLog) {
	t.Helper()
	dsn := t.Name()
	log := &fakeLog{}
	fakeLogsMu.Lock()
	fakeLogs[dsn] = log
	fakeLogsMu.Unlock()
	db, err := sql.Open("ddlrfake", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db, DatabaseConfig{Name: "db", Driver: driverName, DSN: dsn}, log
}

const threeStatements = "CREATE TABLE a(id int); ALTER TABLE BROKEN; CREATE TABLE c(id int);"

func runFake(db *sql.DB, dc DatabaseConfig, script string, opts RunOptions) DatabaseResult {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return RunScript(ctx, db, dc, script, opts)
}

func stmtStatuses(r DatabaseResult) string {
	var s []string
	for _, st := range r.Statements {
		s = append(s, st.Status)
	}
	return strings.Join(s, ",")
}

func TestRunAutocommitPartialFailure(t *testing.T) {
	db, dc, log := fakeDB(t, "postgres")
	log.failOn = "BROKEN"
	res := runFake(db, dc, threeStatements, RunOptions{})
	if res.Status != StatusFailed || stmtStatuses(res) != "ok,error,not_run" {
		t.Fatalf("status=%s statements=%s", res.Status, stmtStatuses(res))
	}
	if log.begins != 0 {
		t.Error("autocommit mode must not open a transaction")
	}
	if !strings.Contains(strings.Join(res.Notes, " "), "1 statement(s) before the failure were already applied") {
		t.Errorf("notes = %v", res.Notes)
	}
	if !strings.HasPrefix(res.Error, "statement 2 failed") {
		t.Errorf("error = %q", res.Error)
	}
}

func TestRunTransactionRollsBackOnFailure(t *testing.T) {
	db, dc, log := fakeDB(t, "postgres")
	log.failOn = "BROKEN"
	res := runFake(db, dc, threeStatements, RunOptions{Transaction: true})
	if res.Status != StatusFailed || log.begins != 1 || log.rollbacks != 1 || log.commits != 0 {
		t.Fatalf("status=%s begins=%d commits=%d rollbacks=%d", res.Status, log.begins, log.commits, log.rollbacks)
	}
	if !strings.Contains(strings.Join(res.Notes, " "), "transaction rolled back") {
		t.Errorf("notes = %v", res.Notes)
	}
}

func TestRunTransactionCommits(t *testing.T) {
	db, dc, log := fakeDB(t, "postgres")
	res := runFake(db, dc, "CREATE TABLE a(id int); CREATE TABLE b(id int);", RunOptions{Transaction: true})
	if res.Status != StatusSuccess || log.commits != 1 || log.rollbacks != 0 || stmtStatuses(res) != "ok,ok" {
		t.Fatalf("status=%s commits=%d rollbacks=%d statements=%s", res.Status, log.commits, log.rollbacks, stmtStatuses(res))
	}
}

func TestRunDryRunAlwaysRollsBack(t *testing.T) {
	db, dc, log := fakeDB(t, "postgres")
	res := runFake(db, dc, "CREATE TABLE a(id int);", RunOptions{DryRun: true})
	if res.Status != StatusRolledBack || log.commits != 0 || log.rollbacks != 1 {
		t.Fatalf("status=%s commits=%d rollbacks=%d", res.Status, log.commits, log.rollbacks)
	}
}

func TestRunCommitFailure(t *testing.T) {
	db, dc, log := fakeDB(t, "postgres")
	log.commitErr = errors.New("serialization failure")
	res := runFake(db, dc, "CREATE TABLE a(id int);", RunOptions{Transaction: true})
	if res.Status != StatusFailed || !strings.Contains(res.Error, "commit: serialization failure") {
		t.Fatalf("status=%s error=%q", res.Status, res.Error)
	}
}

func TestRunMySQLDryRunRefused(t *testing.T) {
	db, dc, log := fakeDB(t, "mysql")
	res := runFake(db, dc, "CREATE TABLE a(id int);", RunOptions{DryRun: true})
	if res.Status != StatusSkipped || len(log.execs) != 0 {
		t.Fatalf("status=%s execs=%v; want skipped with nothing executed", res.Status, log.execs)
	}
}

func TestRunMySQLTransactionWarns(t *testing.T) {
	db, dc, _ := fakeDB(t, "mysql")
	res := runFake(db, dc, "CREATE TABLE a(id int);", RunOptions{Transaction: true})
	if !strings.Contains(strings.Join(res.Notes, " "), "implicitly") {
		t.Errorf("notes = %v, want the implicit-commit warning", res.Notes)
	}
}

func TestRunTimeoutHasNoMisleadingRollbackNote(t *testing.T) {
	db, dc, _ := fakeDB(t, "postgres")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	res := RunScript(ctx, db, dc, "SELECT SLEEP;", RunOptions{Transaction: true})
	if res.Status != StatusFailed {
		t.Fatalf("status = %s", res.Status)
	}
	for _, n := range res.Notes {
		if strings.Contains(n, "rollback error") {
			t.Errorf("unexpected note %q after a timeout", n)
		}
	}
}

func TestRunSplitsPerDialect(t *testing.T) {
	db, dc, log := fakeDB(t, "sqlserver")
	runFake(db, dc, "SELECT 1; SELECT 2;\nGO\nSELECT 3;", RunOptions{})
	if len(log.execs) != 2 {
		t.Errorf("sqlserver batches executed = %q, want 2 (split on GO only)", log.execs)
	}
}
