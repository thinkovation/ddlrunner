package main

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

// Database result statuses.
const (
	StatusSuccess    = "success"     // all statements ran and (if applicable) committed
	StatusFailed     = "failed"      // a statement, connection, commit or backup failed
	StatusRolledBack = "rolled_back" // dry run: everything succeeded and was rolled back
	StatusSkipped    = "skipped"     // not attempted
)

// Statement statuses.
const (
	StmtOK     = "ok"
	StmtError  = "error"
	StmtNotRun = "not_run"
)

// RunOptions control how a script is applied to each database.
type RunOptions struct {
	Transaction bool // wrap all statements in a single transaction
	DryRun      bool // run in a transaction and always roll back
}

// StatementResult is the outcome of a single statement.
type StatementResult struct {
	SQL          string `json:"sql"`
	Status       string `json:"status"` // ok | error | not_run
	RowsAffected int64  `json:"rows_affected,omitempty"`
	Error        string `json:"error,omitempty"`
	DurationMs   int64  `json:"duration_ms"`
}

// DatabaseResult is the outcome of running the script on one database.
type DatabaseResult struct {
	Database   string            `json:"database"`
	Driver     string            `json:"driver"`
	Status     string            `json:"status"` // success | failed | rolled_back | skipped
	Error      string            `json:"error,omitempty"`
	Notes      []string          `json:"notes,omitempty"`
	Statements []StatementResult `json:"statements"`
	Backups    []BackupResult    `json:"backups,omitempty"`
	DurationMs int64             `json:"duration_ms"`
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func newResult(dc DatabaseConfig, stmts []string) DatabaseResult {
	res := DatabaseResult{Database: dc.Name, Driver: dc.Driver, Statements: make([]StatementResult, len(stmts))}
	for i, s := range stmts {
		res.Statements[i] = StatementResult{SQL: s, Status: StmtNotRun}
	}
	return res
}

// skippedResult builds a result for a database that was not touched.
func skippedResult(dc DatabaseConfig, script, reason string) DatabaseResult {
	res := newResult(dc, SplitStatements(script, dc.Dialect()))
	res.Status = StatusSkipped
	res.Error = reason
	return res
}

// RunScript executes the script against one database, stopping at the first error.
func RunScript(ctx context.Context, db *sql.DB, dc DatabaseConfig, script string, opts RunOptions) (res DatabaseResult) {
	start := time.Now()
	stmts := SplitStatements(script, dc.Dialect())
	res = newResult(dc, stmts)
	defer func() { res.DurationMs = time.Since(start).Milliseconds() }()

	isMySQL := dc.Dialect() == DialectMySQL
	if opts.DryRun && isMySQL {
		res.Status = StatusSkipped
		res.Error = "dry run is not supported on MySQL: DDL statements commit implicitly and cannot be rolled back"
		return res
	}
	useTx := opts.Transaction || opts.DryRun
	if useTx && isMySQL {
		res.Notes = append(res.Notes, "MySQL commits DDL implicitly, so earlier statements will NOT be rolled back if a later one fails")
	}

	conn, err := db.Conn(ctx) // one dedicated session so SET/USE statements carry across statements
	if err != nil {
		res.Status = StatusFailed
		res.Error = "connect: " + err.Error()
		return res
	}
	defer conn.Close()

	var ex execer = conn
	var tx *sql.Tx
	if useTx {
		if tx, err = conn.BeginTx(ctx, nil); err != nil {
			res.Status = StatusFailed
			res.Error = "begin transaction: " + err.Error()
			return res
		}
		ex = tx
	}

	failed := false
	for i, stmt := range stmts {
		t0 := time.Now()
		r, err := ex.ExecContext(ctx, stmt)
		sr := &res.Statements[i]
		sr.DurationMs = time.Since(t0).Milliseconds()
		if err != nil {
			sr.Status = StmtError
			sr.Error = err.Error()
			res.Error = "statement " + strconv.Itoa(i+1) + " failed: " + err.Error()
			failed = true
			break
		}
		sr.Status = StmtOK
		if n, err := r.RowsAffected(); err == nil {
			sr.RowsAffected = n
		}
		// Backstop for the server's static check: if a statement ended our
		// transaction (e.g. a COMMIT we failed to recognise), everything after
		// it would autocommit and a dry run would no longer be a dry run.
		if tx != nil {
			if open, err := txStillOpen(ctx, conn, tx, dc.Dialect()); err == nil && !open {
				res.Error = "statement " + strconv.Itoa(i+1) + " ended the transaction; the remaining statements were not run " +
					"and changes up to this point may have been committed"
				res.Notes = append(res.Notes, "remove transaction-control statements (BEGIN/COMMIT/ROLLBACK) when using Transaction or Dry run")
				tx.Rollback() // releases database/sql's hold on the connection; the server just warns "no transaction"
				res.Status = StatusFailed
				return res
			}
		}
	}

	switch {
	case tx == nil && failed:
		res.Status = StatusFailed
		if i := countOK(res.Statements); i > 0 {
			res.Notes = append(res.Notes, strconv.Itoa(i)+" statement(s) before the failure were already applied (autocommit mode)")
		}
	case tx == nil:
		res.Status = StatusSuccess
	case failed || opts.DryRun:
		if err := tx.Rollback(); err != nil {
			if !errors.Is(err, sql.ErrTxDone) { // already rolled back, e.g. by a timeout
				res.Notes = append(res.Notes, "rollback error: "+err.Error())
			}
		}
		if failed {
			res.Status = StatusFailed
			res.Notes = append(res.Notes, "transaction rolled back")
		} else {
			res.Status = StatusRolledBack
			res.Notes = append(res.Notes, "dry run: all statements succeeded and were rolled back")
		}
	default:
		if err := tx.Commit(); err != nil {
			res.Status = StatusFailed
			res.Error = "commit: " + err.Error()
		} else {
			res.Status = StatusSuccess
		}
	}
	return res
}

// txStillOpen reports whether the connection is still inside a transaction.
func txStillOpen(ctx context.Context, conn *sql.Conn, tx *sql.Tx, d Dialect) (bool, error) {
	switch d {
	case DialectPostgres:
		var status byte
		err := conn.Raw(func(driverConn any) error {
			c, ok := driverConn.(interface{ Conn() *pgx.Conn })
			if !ok {
				return errors.New("not a pgx connection")
			}
			status = c.Conn().PgConn().TxStatus()
			return nil
		})
		// 'T' = in transaction, 'E' = in a failed transaction, 'I' = idle (no transaction)
		return status == 'T' || status == 'E', err
	case DialectSQLServer:
		var n int
		err := tx.QueryRowContext(ctx, "SELECT @@TRANCOUNT").Scan(&n)
		return n > 0, err
	}
	return true, nil // MySQL: DDL commits implicitly anyway (warned about separately)
}

func countOK(s []StatementResult) int {
	n := 0
	for _, r := range s {
		if r.Status == StmtOK {
			n++
		}
	}
	return n
}
