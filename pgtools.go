package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// PostgreSQL client tools (pg_dump, pg_restore): discovery, versions and
// password-safe execution. Used by pre-DDL backups and by clones.

func findPgDump(configured string) (string, error) {
	if configured != "" {
		p, err := exec.LookPath(configured)
		if err != nil {
			return "", fmt.Errorf("pg_dump_path %q: %w", configured, err)
		}
		return p, nil
	}
	// Collect every candidate and use the newest: pg_dump refuses to dump a
	// server newer than itself, and an old version is often first on PATH.
	var candidates []string
	if p, err := exec.LookPath("pg_dump"); err == nil {
		candidates = append(candidates, p)
	}
	if runtime.GOOS == "windows" {
		// Default EDB installer location.
		matches, _ := filepath.Glob(filepath.Join(os.Getenv("ProgramFiles"), "PostgreSQL", "*", "bin", "pg_dump.exe"))
		candidates = append(candidates, matches...)
	}
	best, bestVer := "", pgVersion{-1, -1}
	for _, c := range candidates {
		if v := pgToolVersion(c); best == "" || v.newerThan(bestVer) {
			best, bestVer = c, v
		}
	}
	if best == "" {
		return "", fmt.Errorf("pg_dump not found on PATH; install the PostgreSQL client tools or set pg_dump_path in the config or pass -pg-dump")
	}
	return best, nil
}

type pgVersion struct{ major, minor int }

func (v pgVersion) newerThan(o pgVersion) bool {
	return v.major > o.major || (v.major == o.major && v.minor > o.minor)
}

func (v pgVersion) String() string {
	if v.major < 0 {
		return "unknown version"
	}
	return fmt.Sprintf("%d.%d", v.major, v.minor)
}

// pgToolVersion runs `<tool> --version`; unknown versions sort lowest.
func pgToolVersion(path string) pgVersion {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "--version").Output()
	if err != nil {
		return pgVersion{-1, -1}
	}
	return parsePgVersion(string(out))
}

var pgVersionRe = regexp.MustCompile(`\(PostgreSQL\)\s+(\d+)(?:\.(\d+))?`)

// parsePgVersion parses `--version` output such as "pg_dump (PostgreSQL) 17.12",
// "pg_dump (PostgreSQL) 18beta1" or "pg_dump (PostgreSQL) 17.7 (Ubuntu 17.7-0ubuntu0.25.04.1)".
func parsePgVersion(out string) pgVersion {
	m := pgVersionRe.FindStringSubmatch(out)
	if m == nil {
		return pgVersion{-1, -1}
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2]) // empty (e.g. "18beta1") → 0
	return pgVersion{major, minor}
}

// runPgTool runs a libpq client tool (pg_dump, pg_restore) against dsn.
// The password is passed via PGPASSWORD so it never appears in the process list.
func runPgTool(ctx context.Context, tool, dsn string, timeout time.Duration, args ...string) (string, error) {
	dsn, password, err := splitPassword(dsn)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, tool, append([]string{"--dbname=" + dsn}, args...)...)
	env := []string{"PGCONNECT_TIMEOUT=10"}
	if password != "" {
		env = append(env, "PGPASSWORD="+password)
	}
	cmd.Env = childEnv(env...) // no inherited secrets

	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err = cmd.Run()
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		err = fmt.Errorf("%w after %s", errToolTimeout, timeout)
	}
	return stderr.String(), err
}

// errToolTimeout marks a pg_dump / pg_restore run that hit its timeout.
var errToolTimeout = errors.New("timed out")

func pgToolError(stderr string, err error) string {
	msg := strings.TrimSpace(stderr)
	if errors.Is(err, errToolTimeout) {
		return strings.TrimSpace(err.Error() + ". " + msg)
	}
	if msg == "" {
		return err.Error()
	}
	return msg
}

// kvPassword matches password=... in a libpq keyword/value connection string.
var kvPassword = regexp.MustCompile(`(?:^|\s)password\s*=\s*('(?:[^'\\]|\\.)*'|\S+)`)

// splitPassword removes the password from a Postgres DSN (URL or keyword/value
// form) and returns it separately, so it can be passed via PGPASSWORD.
// It fails closed: if the password cannot be removed reliably, it returns an
// error rather than letting the password reach a command line.
func splitPassword(dsn string) (string, string, error) {
	stripped, pw, err := stripPassword(dsn)
	if err != nil {
		return "", "", err
	}
	// Belt and braces: make sure the password (as the driver understands it)
	// no longer appears anywhere in what will be passed as an argument.
	if cfg, perr := pgconn.ParseConfig(dsn); perr == nil && cfg.Password != "" && cfg.Password != pw {
		if strings.Contains(stripped, cfg.Password) {
			return "", "", errors.New("could not separate the password from the connection string; " +
				"use the keyword=value form or URL-encode special characters in the password")
		}
	}
	if pw != "" && strings.Contains(stripped, pw) {
		return "", "", errors.New("could not separate the password from the connection string")
	}
	return stripped, pw, nil
}

func stripPassword(dsn string) (string, string, error) {
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		if err != nil {
			return "", "", errors.New("connection string is not a valid URL; URL-encode special characters " +
				"in the password (e.g. # → %23, / → %2F, % → %25) or use the keyword=value form")
		}
		var pw string
		if u.User != nil {
			if p, ok := u.User.Password(); ok {
				pw = p
				u.User = url.User(u.User.Username())
			}
		}
		if q := u.Query(); q.Has("password") { // postgres://host/db?password=...
			if pw == "" {
				pw = q.Get("password")
			}
			q.Del("password")
			u.RawQuery = q.Encode()
		}
		return u.String(), pw, nil
	}
	m := kvPassword.FindStringSubmatchIndex(dsn)
	if m == nil {
		return dsn, "", nil
	}
	pw := dsn[m[2]:m[3]]
	if strings.HasPrefix(pw, "'") {
		pw = strings.NewReplacer(`\'`, `'`, `\\`, `\`).Replace(pw[1 : len(pw)-1])
	}
	return strings.TrimSpace(strings.TrimSpace(dsn[:m[0]]) + " " + strings.TrimSpace(dsn[m[1]:])), pw, nil
}

// PgTools are the located pg_dump / pg_restore executables. pg_restore is
// always taken from pg_dump's directory so the two versions match.
type PgTools struct {
	Dump    string    // pg_dump path; empty if unavailable
	Restore string    // pg_restore path; empty if unavailable
	Version pgVersion // pg_dump's version
	err     error     // why pg_dump is unavailable
}

// FindPgTools locates pg_dump (see findPgDump) and the pg_restore next to it.
func FindPgTools(configured string) *PgTools {
	t := &PgTools{}
	if t.Dump, t.err = findPgDump(configured); t.err != nil {
		return t
	}
	t.Version = pgToolVersion(t.Dump)
	log.Printf("backups/clones: using %s (%s)", t.Dump, t.Version)
	name := "pg_restore"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if p := filepath.Join(filepath.Dir(t.Dump), name); fileExists(p) {
		t.Restore = p
	}
	return t
}

// DumpAvailable returns nil if pg_dump was found.
func (t *PgTools) DumpAvailable() error { return t.err }

// RestoreAvailable returns nil if both pg_dump and pg_restore were found.
func (t *PgTools) RestoreAvailable() error {
	if t.err != nil {
		return t.err
	}
	if t.Restore == "" {
		return fmt.Errorf("pg_restore not found next to pg_dump (%s)", filepath.Dir(t.Dump))
	}
	return nil
}

// DumpFile runs pg_dump with args into file. On failure the file is removed,
// so a partial dump never looks valid.
func (t *PgTools) DumpFile(ctx context.Context, dsn, file string, timeout time.Duration, args ...string) error {
	if err := t.DumpAvailable(); err != nil {
		return err
	}
	stderr, err := runPgTool(ctx, t.Dump, dsn, timeout, append(args, "--file="+file)...)
	if err != nil {
		os.Remove(file)
		return fmt.Errorf("pg_dump failed: %s", pgToolError(stderr, err))
	}
	return nil
}

// RestoreFile runs pg_restore with args, restoring file into dsn. It returns
// pg_restore's stderr (which lists any errors it skipped over) and the error.
func (t *PgTools) RestoreFile(ctx context.Context, dsn, file string, timeout time.Duration, args ...string) (string, error) {
	if err := t.RestoreAvailable(); err != nil {
		return "", err
	}
	return runPgTool(ctx, t.Restore, dsn, timeout, append(args, file)...)
}

func fileExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir()
}
