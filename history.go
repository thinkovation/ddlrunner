package main

import (
	"bufio"
	"encoding/json"
	"os"
	"sync"
	"time"
)

// History kinds and events.
const (
	KindExecute     = "execute"
	KindClone       = "clone"
	KindCloneRemove = "clone_remove"
	KindDump        = "dump" // on-demand pg_dump, outside any DDL run

	EventStarted  = "started"
	EventFinished = "finished"
)

// HistoryEntry is one audited action. Long-running actions are written twice
// with the same ID: a "started" record before anything happens and a
// "finished" record at the end, so a crash or kill still leaves an audit
// trail. Recent() merges the pair; a lone "started" is reported as interrupted.
// Entries written before IDs existed have no ID/Kind/Event and are executions.
type HistoryEntry struct {
	ID          string            `json:"id,omitempty"`
	Kind        string            `json:"kind,omitempty"`
	Event       string            `json:"event,omitempty"`
	Time        time.Time         `json:"time"`
	RemoteAddr  string            `json:"remote_addr"`
	SQL         string            `json:"sql,omitempty"`
	DryRun      bool              `json:"dry_run,omitempty"`
	Transaction bool              `json:"transaction,omitempty"`
	Databases   []string          `json:"databases,omitempty"` // targets, recorded at start
	Results     []HistoryDBResult `json:"results,omitempty"`
	Clone       *HistoryClone     `json:"clone,omitempty"`
	DumpKind    string            `json:"dump_kind,omitempty"`   // KindDump: BackupSchema or BackupFull
	Interrupted bool              `json:"interrupted,omitempty"` // set by Recent(), never stored
}

// HistoryClone records a clone being created or removed.
type HistoryClone struct {
	Source    string `json:"source,omitempty"`
	Mode      string `json:"mode,omitempty"`
	Image     string `json:"image,omitempty"`
	Container string `json:"container,omitempty"`
	Status    string `json:"status,omitempty"`
	Error     string `json:"error,omitempty"`
}

// HistoryDBResult is the per-database summary stored in history.
type HistoryDBResult struct {
	Database string         `json:"database"`
	Status   string         `json:"status"`
	Error    string         `json:"error,omitempty"`
	Backups  []BackupResult `json:"backups,omitempty"`
}

// History is an append-only JSON-lines audit log.
type History struct {
	mu   sync.Mutex
	path string
}

func (h *History) Append(e HistoryEntry) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	f, err := os.OpenFile(h.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	return json.NewEncoder(f).Encode(e)
}

// Recent returns the newest n entries, newest first.
func (h *History) Recent(n int) ([]HistoryEntry, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	f, err := os.Open(h.path)
	if os.IsNotExist(err) {
		return []HistoryEntry{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var all []HistoryEntry
	byID := map[string]int{} // ID → index in all, for merging started/finished
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 64*1024*1024)
	for sc.Scan() {
		var e HistoryEntry
		if json.Unmarshal(sc.Bytes(), &e) != nil {
			continue
		}
		if e.Kind == "" {
			e.Kind = KindExecute
		}
		if e.ID != "" {
			if i, ok := byID[e.ID]; ok { // the finished record replaces the started one
				e.Time = all[i].Time
				all[i] = e
				continue
			}
			byID[e.ID] = len(all)
		}
		all = append(all, e)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	for i := range all {
		all[i].Interrupted = all[i].Event == EventStarted
	}
	if len(all) > n {
		all = all[len(all)-n:]
	}
	out := make([]HistoryEntry, len(all))
	for i, e := range all {
		out[len(all)-1-i] = e
	}
	return out, nil
}
