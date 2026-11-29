package main

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

//go:embed web
var webFS embed.FS

// Server holds the database pools and HTTP handlers.
type Server struct {
	cfg     *Config
	dbs     map[string]*sql.DB
	history *History
	tools   *PgTools
	backup  *Backuper
	clones  *Cloner
	devMode string     // non-empty in -dev mode: description shown as a UI banner
	runMu   sync.Mutex // only one DDL run at a time
	dumpMu  sync.Mutex // only one on-demand dump at a time

	// Seams for tests; default to the real implementations.
	run  func(ctx context.Context, db *sql.DB, dc DatabaseConfig, script string, opts RunOptions) DatabaseResult
	dump func(ctx context.Context, dc DatabaseConfig, kind string, stamp time.Time) BackupResult
}

// ServerOptions are optional NewServer settings.
type ServerOptions struct {
	DevMode string // description of the dev-mode environment, shown as a UI banner
}

func NewServer(cfg *Config, opts ServerOptions) (*Server, error) {
	tools := FindPgTools(cfg.PgDumpPath)
	s := &Server{cfg: cfg, dbs: map[string]*sql.DB{}, history: &History{path: cfg.HistoryFile},
		tools: tools, backup: NewBackuper(cfg, tools), devMode: opts.DevMode, run: RunScript}
	s.dump = s.backup.Dump
	for _, dc := range cfg.Databases {
		drv, _ := dc.SQLDriver()
		db, err := sql.Open(drv, dc.DSN) // lazy: does not connect yet
		if err != nil {
			return nil, err
		}
		db.SetMaxOpenConns(4)
		db.SetConnMaxIdleTime(5 * time.Minute)
		s.dbs[dc.Name] = db
	}
	s.clones = NewCloner(cfg, tools, s.history, s.lookup)
	return s, nil
}

// Busy reports whether a DDL execution or a clone build is in progress.
func (s *Server) Busy() bool {
	if !s.runMu.TryLock() {
		return true
	}
	s.runMu.Unlock()
	if !s.dumpMu.TryLock() {
		return true
	}
	s.dumpMu.Unlock()
	return s.clones.Busy()
}

// lookup returns a configured database and its pool.
func (s *Server) lookup(name string) (DatabaseConfig, *sql.DB, bool) {
	for _, dc := range s.cfg.Databases {
		if dc.Name == name {
			return dc, s.dbs[name], true
		}
	}
	return DatabaseConfig{}, nil, false
}

func (s *Server) Close() {
	for _, db := range s.dbs {
		db.Close()
	}
}

func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(webFS, "web")
	mux.Handle("GET /", http.FileServerFS(static))
	mux.HandleFunc("GET /api/info", s.handleInfo)
	mux.HandleFunc("GET /api/databases", s.handleDatabases)
	mux.HandleFunc("GET /api/databases/{name}/ping", s.handlePing)
	mux.HandleFunc("POST /api/split", s.handleSplit)
	mux.HandleFunc("POST /api/execute", s.handleExecute)
	mux.HandleFunc("POST /api/dumps", s.handleDump)
	mux.HandleFunc("GET /api/history", s.handleHistory)
	mux.HandleFunc("GET /api/clones", s.handleClones)
	mux.HandleFunc("POST /api/clones", s.handleCloneCreate)
	mux.HandleFunc("DELETE /api/clones/{name}", s.handleCloneDelete)
	return s.protect(mux)
}

func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	info := map[string]any{"version": appVersion(), "backup_tool": s.tools.Dump, "dev_mode": s.devMode, "clone_images": s.cfg.CloneImages}
	backupErr, cloneErr := s.backup.Available(), s.clones.Available()
	info["backup_available"], info["clone_available"] = backupErr == nil, cloneErr == nil
	if backupErr != nil {
		info["backup_error"] = backupErr.Error()
	}
	if cloneErr != nil {
		info["clone_error"] = cloneErr.Error()
	}
	if abs, err := filepath.Abs(s.cfg.BackupDir); err == nil {
		info["backup_dir"] = abs
	}
	writeJSON(w, http.StatusOK, info)
}

// databaseView is a database as exposed by the API (never the DSN).
type databaseView struct {
	Name        string `json:"name"`
	Driver      string `json:"driver"`  // as written in the config
	Dialect     string `json:"dialect"` // normalised: postgres | mysql | sqlserver
	Protected   bool   `json:"protected"`
	Description string `json:"description,omitempty"`
}

func (s *Server) handleDatabases(w http.ResponseWriter, r *http.Request) {
	out := make([]databaseView, 0, len(s.cfg.Databases))
	for _, dc := range s.cfg.Databases {
		out = append(out, databaseView{dc.Name, dc.Driver, dc.Dialect().String(), dc.Protected, dc.Description})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handlePing(w http.ResponseWriter, r *http.Request) {
	db, ok := s.dbs[r.PathValue("name")]
	if !ok {
		writeError(w, http.StatusNotFound, "unknown database")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	start := time.Now()
	err := db.PingContext(ctx)
	resp := map[string]any{"ok": err == nil, "latency_ms": time.Since(start).Milliseconds()}
	if err != nil {
		resp["error"] = err.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

type scriptRequest struct {
	SQL             string   `json:"sql"`
	Databases       []string `json:"databases"`
	Transaction     bool     `json:"transaction"`
	DryRun          bool     `json:"dry_run"`
	ContinueOnError bool     `json:"continue_on_error"`
	BackupSchema    bool     `json:"backup_schema"` // pg_dump --schema-only before DDL
	BackupFull      bool     `json:"backup_full"`   // full pg_dump before DDL
	// Confirmations must contain the name of every selected protected
	// database (typed by the user) for a non-dry run.
	Confirmations []string `json:"confirmations"`
}

func (s *Server) decode(w http.ResponseWriter, r *http.Request) (*scriptRequest, bool) {
	var req scriptRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 10<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request: "+err.Error())
		return nil, false
	}
	if len(req.Databases) == 0 {
		writeError(w, http.StatusBadRequest, "select at least one database")
		return nil, false
	}
	for _, name := range req.Databases {
		if _, ok := s.dbs[name]; !ok {
			writeError(w, http.StatusBadRequest, "unknown database: "+name)
			return nil, false
		}
	}
	return &req, true
}

// selected returns the chosen databases in config order (dev → test → prod).
func (s *Server) selected(req *scriptRequest) []DatabaseConfig {
	var out []DatabaseConfig
	for _, dc := range s.cfg.Databases {
		if slices.Contains(req.Databases, dc.Name) {
			out = append(out, dc)
		}
	}
	return out
}

func (s *Server) handleSplit(w http.ResponseWriter, r *http.Request) {
	req, ok := s.decode(w, r)
	if !ok {
		return
	}
	type preview struct {
		Database   string   `json:"database"`
		Statements []string `json:"statements"`
	}
	out := []preview{}
	for _, dc := range s.selected(req) {
		stmts := SplitStatements(req.SQL, dc.Dialect())
		if stmts == nil {
			stmts = []string{}
		}
		out = append(out, preview{dc.Name, stmts})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleExecute(w http.ResponseWriter, r *http.Request) {
	req, ok := s.decode(w, r)
	if !ok {
		return
	}
	if strings.TrimSpace(req.SQL) == "" {
		writeError(w, http.StatusBadRequest, "no SQL statements to run")
		return
	}
	targets := s.selected(req)
	for _, dc := range targets {
		if len(SplitStatements(req.SQL, dc.Dialect())) == 0 {
			writeError(w, http.StatusBadRequest, "the script contains no SQL statements (only comments or whitespace)")
			return
		}
	}
	if req.Transaction || req.DryRun {
		for _, dc := range targets {
			for i, stmt := range SplitStatements(req.SQL, dc.Dialect()) {
				if tc := TransactionControl(stmt, dc.Dialect()); tc != "" {
					mode := "Transaction"
					if req.DryRun {
						mode = "Dry run"
					}
					writeError(w, http.StatusBadRequest, fmt.Sprintf(
						"statement %d contains %s, which would interfere with DDL Runner's own transaction, so it can't be used with %s. "+
							"Remove it, or untick Transaction (and Dry run) to run the script exactly as written.", i+1, tc, mode))
					return
				}
			}
		}
	}
	if !req.DryRun {
		for _, dc := range targets {
			if dc.Protected && !slices.Contains(req.Confirmations, dc.Name) {
				writeError(w, http.StatusBadRequest, "database "+dc.Name+" is protected: confirmation required")
				return
			}
		}
	}
	if !s.runMu.TryLock() {
		writeError(w, http.StatusConflict, "another execution is already in progress")
		return
	}
	defer s.runMu.Unlock()

	// Detach from the request so a closed browser tab can't abort DDL midway.
	base := context.WithoutCancel(r.Context())
	opts := RunOptions{Transaction: req.Transaction, DryRun: req.DryRun}
	var backupKinds []string
	if !req.DryRun { // a dry run changes nothing, so there's nothing to protect
		if req.BackupSchema {
			backupKinds = append(backupKinds, BackupSchema)
		}
		if req.BackupFull {
			backupKinds = append(backupKinds, BackupFull)
		}
	}
	stamp := time.Now()

	// Audit before touching anything, so even a crash leaves a record.
	historyID := randomHex(8)
	targetNames := make([]string, len(targets))
	for i, dc := range targets {
		targetNames[i] = dc.Name
	}
	entry := HistoryEntry{
		ID: historyID, Kind: KindExecute, Event: EventStarted, Time: stamp.UTC(), RemoteAddr: r.RemoteAddr,
		SQL: req.SQL, DryRun: req.DryRun, Transaction: req.Transaction, Databases: targetNames,
	}
	if err := s.history.Append(entry); err != nil {
		log.Printf("WARNING: could not write history: %v", err)
	}

	results := make([]DatabaseResult, 0, len(targets))
	var halted string
	for _, dc := range targets {
		if halted != "" {
			results = append(results, skippedResult(dc, req.SQL, "not run because "+halted+" failed"))
			continue
		}
		backups, backupErr := s.runBackups(base, dc, backupKinds, stamp)
		var res DatabaseResult
		if backupErr != "" {
			res = skippedResult(dc, req.SQL, "backup failed, DDL not run: "+backupErr)
			res.Status = StatusFailed
		} else {
			ctx, cancel := context.WithTimeout(base, s.cfg.timeout)
			res = s.run(ctx, s.dbs[dc.Name], dc, req.SQL, opts)
			cancel()
		}
		res.Backups = backups
		results = append(results, res)
		log.Printf("execute db=%s status=%s dry_run=%v err=%q", dc.Name, res.Status, req.DryRun, res.Error)
		if res.Status == StatusFailed && !req.ContinueOnError {
			halted = dc.Name
		}
	}

	entry.Event, entry.Time = EventFinished, time.Now().UTC()
	for _, res := range results {
		entry.Results = append(entry.Results, HistoryDBResult{res.Database, res.Status, res.Error, res.Backups})
	}
	if err := s.history.Append(entry); err != nil {
		log.Printf("WARNING: could not write history: %v", err)
	}
	writeJSON(w, http.StatusOK, results)
}

// runBackups dumps one database; it stops at the first failed dump.
func (s *Server) runBackups(ctx context.Context, dc DatabaseConfig, kinds []string, stamp time.Time) ([]BackupResult, string) {
	var out []BackupResult
	for _, kind := range kinds {
		br := s.dump(ctx, dc, kind, stamp)
		out = append(out, br)
		log.Printf("backup db=%s kind=%s file=%q bytes=%d err=%q", dc.Name, kind, br.File, br.SizeBytes, br.Error)
		if br.Error != "" {
			return out, kind + " dump: " + br.Error
		}
	}
	return out, ""
}

type dumpRequest struct {
	Database string `json:"database"`
	Kind     string `json:"kind"` // BackupSchema or BackupFull
	// Confirmation must be the database's name (typed by the user) if it is protected.
	Confirmation string `json:"confirmation"`
}

// DumpResult is the response to POST /api/dumps.
type DumpResult struct {
	Database string `json:"database"`
	BackupResult
}

// handleDump runs pg_dump on one database on demand, with no DDL involved.
// The file goes to backup_dir, named like a pre-DDL backup.
func (s *Server) handleDump(w http.ResponseWriter, r *http.Request) {
	var req dumpRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request: "+err.Error())
		return
	}
	dc, _, ok := s.lookup(req.Database)
	if !ok {
		writeError(w, http.StatusBadRequest, "unknown database: "+req.Database)
		return
	}
	if req.Kind != BackupSchema && req.Kind != BackupFull {
		writeError(w, http.StatusBadRequest, `kind must be "schema" or "full"`)
		return
	}
	if dc.Dialect() != DialectPostgres {
		writeError(w, http.StatusBadRequest, "dumps are only supported for postgres databases")
		return
	}
	// Same rule as clones: copying a protected database off its server needs a typed confirmation.
	if dc.Protected && req.Confirmation != dc.Name {
		writeError(w, http.StatusBadRequest, "database "+dc.Name+" is protected: confirmation required")
		return
	}
	if !s.dumpMu.TryLock() {
		writeError(w, http.StatusConflict, "another dump is already in progress")
		return
	}
	defer s.dumpMu.Unlock()

	stamp := time.Now()
	entry := HistoryEntry{
		ID: randomHex(8), Kind: KindDump, Event: EventStarted, Time: stamp.UTC(), RemoteAddr: r.RemoteAddr,
		Databases: []string{dc.Name}, DumpKind: req.Kind,
	}
	if err := s.history.Append(entry); err != nil {
		log.Printf("WARNING: could not write history: %v", err)
	}

	// Detached from the request: a closed tab shouldn't leave a half-written dump.
	// Bounded by backup_timeout inside the dump.
	br := s.dump(context.WithoutCancel(r.Context()), dc, req.Kind, stamp)
	log.Printf("dump db=%s kind=%s file=%q bytes=%d err=%q", dc.Name, req.Kind, br.File, br.SizeBytes, br.Error)

	status := StatusSuccess
	if br.Error != "" {
		status = StatusFailed
	}
	entry.Event, entry.Time = EventFinished, time.Now().UTC()
	entry.Results = []HistoryDBResult{{Database: dc.Name, Status: status, Error: br.Error, Backups: []BackupResult{br}}}
	if err := s.history.Append(entry); err != nil {
		log.Printf("WARNING: could not write history: %v", err)
	}
	writeJSON(w, http.StatusOK, DumpResult{Database: dc.Name, BackupResult: br})
}

func (s *Server) handleHistory(w http.ResponseWriter, r *http.Request) {
	entries, err := s.history.Recent(100)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, entries)
}

func (s *Server) handleClones(w http.ResponseWriter, r *http.Request) {
	clones, err := s.clones.List(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, clones)
}

func (s *Server) handleCloneCreate(w http.ResponseWriter, r *http.Request) {
	var req CloneRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request: "+err.Error())
		return
	}
	info, err := s.clones.Start(req, r.RemoteAddr)
	if err != nil {
		writeErr(w, err)
		return
	}
	log.Printf("clone requested: source=%s mode=%s replace=%v from %s", req.Source, req.Mode, req.Replace, r.RemoteAddr)
	writeJSON(w, http.StatusAccepted, info)
}

func (s *Server) handleCloneDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.clones.Remove(r.Context(), r.PathValue("name"), r.RemoteAddr); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// writeErr writes a domain error with its status code (see statusFor).
func writeErr(w http.ResponseWriter, err error) {
	body := map[string]any{"error": err.Error()}
	var ue *userError
	if errors.As(err, &ue) && ue.exists {
		body["exists"] = true
	}
	writeJSON(w, statusFor(err), body)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
