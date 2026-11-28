package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Backup kinds.
const (
	BackupSchema = "schema" // plain SQL, schema only (readable / diffable)
	BackupFull   = "full"   // pg_dump custom format, schema + data (restore with pg_restore)
)

// BackupResult describes one pg_dump run.
type BackupResult struct {
	Kind       string `json:"kind"`
	File       string `json:"file,omitempty"`
	SizeBytes  int64  `json:"size_bytes,omitempty"`
	DurationMs int64  `json:"duration_ms"`
	Error      string `json:"error,omitempty"`
}

// Backuper writes pre-DDL backups with pg_dump.
type Backuper struct {
	tools   *PgTools
	dir     string
	timeout time.Duration
}

func NewBackuper(cfg *Config, tools *PgTools) *Backuper {
	return &Backuper{tools: tools, dir: cfg.BackupDir, timeout: cfg.backupTimeout}
}

// Available returns nil if pg_dump was found.
func (b *Backuper) Available() error { return b.tools.DumpAvailable() }

// Dump writes a backup of one database. stamp groups files from the same run.
func (b *Backuper) Dump(ctx context.Context, dc DatabaseConfig, kind string, stamp time.Time) (res BackupResult) {
	res.Kind = kind
	start := time.Now()
	defer func() { res.DurationMs = time.Since(start).Milliseconds() }()

	if err := b.Available(); err != nil {
		res.Error = err.Error()
		return res
	}
	if dc.Dialect() != DialectPostgres {
		res.Error = "backups are only supported for postgres databases"
		return res
	}

	dir := filepath.Join(b.dir, safeFileName(dc.Name))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		res.Error = err.Error()
		return res
	}
	warnIfOpenDir(dir)
	base := stamp.Format("20060102-150405") + "_" + safeFileName(dc.Name)
	var args []string
	var file string
	switch kind {
	case BackupSchema:
		file = filepath.Join(dir, base+"_schema.sql")
		args = []string{"--schema-only", "--format=plain"}
	case BackupFull:
		file = filepath.Join(dir, base+"_full.dump")
		args = []string{"--format=custom"}
	default:
		res.Error = "unknown backup kind " + kind
		return res
	}

	file = uniquePath(file) // never overwrite (or, on failure, delete) an earlier backup
	if err := b.tools.DumpFile(ctx, dc.DSN, file, b.timeout, args...); err != nil {
		res.Error = err.Error()
		return res
	}
	os.Chmod(file, 0o600) // dumps can contain production data

	if abs, err := filepath.Abs(file); err == nil {
		file = abs
	}
	res.File = file
	if fi, err := os.Stat(file); err == nil {
		res.SizeBytes = fi.Size()
	}
	return res
}

// uniquePath returns path, or path with "-2", "-3", … before the extension if
// a file of that name already exists.
func uniquePath(path string) string {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return path
	}
	ext := filepath.Ext(path)
	stem := strings.TrimSuffix(path, ext)
	for i := 2; ; i++ {
		p := fmt.Sprintf("%s-%d%s", stem, i, ext)
		if _, err := os.Stat(p); os.IsNotExist(err) {
			return p
		}
	}
}

var unsafeChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func safeFileName(s string) string { return unsafeChars.ReplaceAllString(s, "_") }

var warnedDirs sync.Map

// warnIfOpenDir logs (once per directory) if other users can read backups.
func warnIfOpenDir(dir string) {
	if runtime.GOOS == "windows" {
		return // permission bits don't reflect Windows ACLs
	}
	if fi, err := os.Stat(dir); err == nil && fi.Mode().Perm()&0o077 != 0 {
		if _, seen := warnedDirs.LoadOrStore(dir, true); !seen {
			log.Printf("WARNING: backup directory %s is accessible to other users (mode %v); consider chmod 700", dir, fi.Mode().Perm())
		}
	}
}
