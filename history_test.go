package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestHistoryRecentMergesAndOrders(t *testing.T) {
	path := filepath.Join(t.TempDir(), "h.jsonl")
	legacy := `{"time":"2026-01-01T00:00:00Z","remote_addr":"x","sql":"OLD","results":[{"database":"dev","status":"success"}]}` + "\n"
	os.WriteFile(path, []byte(legacy+"this line is not json\n"), 0o600)
	h := &History{path: path}

	h.Append(HistoryEntry{ID: "a", Kind: KindExecute, Event: EventStarted, SQL: "A", Databases: []string{"dev"}})
	h.Append(HistoryEntry{ID: "b", Kind: KindClone, Event: EventStarted, Clone: &HistoryClone{Source: "prod"}})
	h.Append(HistoryEntry{ID: "a", Kind: KindExecute, Event: EventFinished, SQL: "A", Results: []HistoryDBResult{{Database: "dev", Status: StatusSuccess}}})

	got, err := h.Recent(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d entries, want 3 (legacy, a merged, b): %+v", len(got), got)
	}
	// Newest first, ordered by when each action started: b, a, legacy.
	if got[0].ID != "b" || !got[0].Interrupted {
		t.Errorf("entry 0 = %+v, want b, interrupted (never finished)", got[0])
	}
	if got[1].ID != "a" || got[1].Interrupted || got[1].Event != EventFinished || len(got[1].Results) != 1 {
		t.Errorf("entry 1 = %+v, want a, finished", got[1])
	}
	if got[2].SQL != "OLD" || got[2].Kind != KindExecute || got[2].Interrupted {
		t.Errorf("entry 2 = %+v, want the legacy execution", got[2])
	}

	if lim, _ := h.Recent(1); len(lim) != 1 || lim[0].ID != "b" {
		t.Errorf("Recent(1) = %+v", lim)
	}
}

func TestHistoryRecentMissingFile(t *testing.T) {
	h := &History{path: filepath.Join(t.TempDir(), "none.jsonl")}
	if got, err := h.Recent(10); err != nil || len(got) != 0 {
		t.Errorf("got %v, %v", got, err)
	}
}

func TestHistoryFileIsPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "h.jsonl")
	(&History{path: path}).Append(HistoryEntry{Kind: KindExecute})
	if fi, err := os.Stat(path); err != nil || (fi.Mode().Perm()&0o077 != 0 && !isWindows()) {
		t.Errorf("mode = %v, err = %v", fi.Mode().Perm(), err)
	}
}

func isWindows() bool { return runtime.GOOS == "windows" }
