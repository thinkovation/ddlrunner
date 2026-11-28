//go:build integration

package main

// Integration tests against a real, disposable PostgreSQL.
//
//	DDLR_TEST_PG_DSN=postgres://postgres:secret@127.0.0.1:55432/postgres?sslmode=disable \
//	  go test -tags integration ./...
//
// The database must be a throwaway one: tests create and drop tables.

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"
)

func testDB(t *testing.T) (*sql.DB, DatabaseConfig) {
	t.Helper()
	dsn := os.Getenv("DDLR_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("DDLR_TEST_PG_DSN not set")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db, DatabaseConfig{Name: "itest", Driver: "postgres", DSN: dsn}
}

func tableExists(t *testing.T, db *sql.DB, name string) bool {
	t.Helper()
	var ok bool
	if err := db.QueryRow("SELECT to_regclass($1) IS NOT NULL", name).Scan(&ok); err != nil {
		t.Fatal(err)
	}
	return ok
}

func runIT(t *testing.T, db *sql.DB, dc DatabaseConfig, script string, opts RunOptions) DatabaseResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return RunScript(ctx, db, dc, script, opts)
}

func TestIntegrationTransactionRollsBack(t *testing.T) {
	db, dc := testDB(t)
	db.Exec("DROP TABLE IF EXISTS itest_a")
	res := runIT(t, db, dc, "CREATE TABLE itest_a(id int); ALTER TABLE no_such_table ADD c int;", RunOptions{Transaction: true})
	if res.Status != "failed" || tableExists(t, db, "itest_a") {
		t.Fatalf("status=%s, table exists=%v; want failed and rolled back", res.Status, tableExists(t, db, "itest_a"))
	}
}

func TestIntegrationDryRunRollsBack(t *testing.T) {
	db, dc := testDB(t)
	db.Exec("DROP TABLE IF EXISTS itest_b")
	res := runIT(t, db, dc, "CREATE TABLE itest_b(id int); CREATE INDEX ON itest_b(id);", RunOptions{DryRun: true})
	if res.Status != "rolled_back" || tableExists(t, db, "itest_b") {
		t.Fatalf("status=%s error=%s; want rolled_back and nothing created", res.Status, res.Error)
	}
}

func TestIntegrationTransactionCommits(t *testing.T) {
	db, dc := testDB(t)
	db.Exec("DROP TABLE IF EXISTS itest_c")
	t.Cleanup(func() { db.Exec("DROP TABLE IF EXISTS itest_c") })
	res := runIT(t, db, dc, "CREATE TABLE itest_c(id int); ALTER TABLE itest_c ADD c text;", RunOptions{Transaction: true})
	if res.Status != "success" || !tableExists(t, db, "itest_c") {
		t.Fatalf("status=%s error=%s; want success", res.Status, res.Error)
	}
}

// The server rejects transaction-control statements up front; this checks
// the runner's own backstop for when that check is bypassed or misses one.
func TestIntegrationBackstopStopsAfterCommit(t *testing.T) {
	db, dc := testDB(t)
	db.Exec("DROP TABLE IF EXISTS itest_d")
	db.Exec("DROP TABLE IF EXISTS itest_e")
	t.Cleanup(func() { db.Exec("DROP TABLE IF EXISTS itest_d"); db.Exec("DROP TABLE IF EXISTS itest_e") })

	res := runIT(t, db, dc, "CREATE TABLE itest_d(id int); COMMIT; CREATE TABLE itest_e(id int);", RunOptions{DryRun: true})
	if res.Status != "failed" || !strings.Contains(res.Error, "ended the transaction") {
		t.Fatalf("status=%s error=%q; want failed with 'ended the transaction'", res.Status, res.Error)
	}
	if tableExists(t, db, "itest_e") {
		t.Fatal("statement after COMMIT was executed")
	}
	if res.Statements[2].Status != "not_run" {
		t.Fatalf("statement 3 status = %s, want not_run", res.Statements[2].Status)
	}
	// The connection must be usable afterwards (no deadlock, no stuck transaction).
	if err := db.PingContext(context.Background()); err != nil {
		t.Fatal(err)
	}
}
