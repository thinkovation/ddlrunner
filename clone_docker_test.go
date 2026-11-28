package main

// Clone tests against a fake docker CLI. The test binary doubles as the fake:
// when DDLR_FAKE_DOCKER is set, TestMain runs fakeDockerMain instead of the
// tests. Its state (containers) lives in a JSON file and every command is
// appended to a log, so tests can assert exactly what was run.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

type fakeContainer struct {
	ID       string            `json:"id"`
	Name     string            `json:"name"`
	Labels   map[string]string `json:"labels"`
	Running  bool              `json:"running"`
	Port     string            `json:"port"`
	Password string            `json:"password"`
	Image    string            `json:"image"`
}

type fakeDockerState struct {
	Containers     []fakeContainer `json:"containers"`
	FailRenameTo   string          `json:"fail_rename_to"`   // make `docker rename X <this>` fail
	FailRenameFrom string          `json:"fail_rename_from"` // make `docker rename <this> Y` fail
}

func TestMain(m *testing.M) {
	if state := os.Getenv("DDLR_FAKE_DOCKER"); state != "" {
		os.Exit(fakeDockerMain(state, os.Args[1:]))
	}
	os.Exit(m.Run())
}

func fakeDockerMain(statePath string, args []string) int {
	raw, _ := os.ReadFile(statePath)
	var st fakeDockerState
	json.Unmarshal(raw, &st)
	f, _ := os.OpenFile(statePath+".log", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	fmt.Fprintln(f, strings.Join(args, " "))
	f.Close()
	save := func() { b, _ := json.Marshal(st); os.WriteFile(statePath, b, 0o600) }
	find := func(ref string) int {
		for i, c := range st.Containers {
			if c.ID == ref || c.Name == ref {
				return i
			}
		}
		return -1
	}

	switch args[0] {
	case "ps": // ps -a --filter F --format {{.ID}}
		filter := args[3]
		for _, c := range st.Containers {
			match := false
			if k, ok := strings.CutPrefix(filter, "label="); ok {
				_, match = c.Labels[k]
			} else if pat, ok := strings.CutPrefix(filter, "name="); ok {
				match = regexp.MustCompile(pat).MatchString("/" + c.Name)
			}
			if match {
				fmt.Println(c.ID)
			}
		}
	case "inspect":
		var out []map[string]any
		for _, ref := range args[1:] {
			i := find(ref)
			if i < 0 {
				fmt.Fprintln(os.Stderr, "Error: No such object: "+ref)
				return 1
			}
			c := st.Containers[i]
			ports := map[string]any{}
			if c.Running {
				ports["5432/tcp"] = []map[string]string{{"HostIp": "127.0.0.1", "HostPort": c.Port}}
			}
			out = append(out, map[string]any{
				"Id": c.ID, "Name": "/" + c.Name, "Created": "2026-01-01T00:00:00Z",
				"State":           map[string]any{"Running": c.Running},
				"Config":          map[string]any{"Image": c.Image, "Labels": c.Labels, "Env": []string{"POSTGRES_PASSWORD=" + c.Password}},
				"NetworkSettings": map[string]any{"Ports": ports},
			})
		}
		json.NewEncoder(os.Stdout).Encode(out)
	case "rm": // rm -f -v ID
		i := find(args[len(args)-1])
		if i < 0 {
			fmt.Fprintln(os.Stderr, "Error: No such container")
			return 1
		}
		st.Containers = append(st.Containers[:i], st.Containers[i+1:]...)
		save()
	case "rename":
		from, to := args[1], args[2]
		if to == st.FailRenameTo || from == st.FailRenameFrom {
			fmt.Fprintln(os.Stderr, "Error response from daemon: simulated rename failure")
			return 1
		}
		i := find(from)
		if i < 0 {
			fmt.Fprintln(os.Stderr, "Error: No such container: "+from)
			return 1
		}
		st.Containers[i].Name = to
		save()
	default:
		fmt.Fprintln(os.Stderr, "fake docker: unsupported command "+args[0])
		return 2
	}
	return 0
}

// fakeCloner returns a Cloner wired to the fake docker with the given state.
func fakeCloner(t *testing.T, st fakeDockerState, dbs ...DatabaseConfig) (*Cloner, func() fakeDockerState, func() string) {
	t.Helper()
	dir := t.TempDir()
	statePath := filepath.Join(dir, "docker.json")
	b, _ := json.Marshal(st)
	os.WriteFile(statePath, b, 0o600)
	t.Setenv("DDLR_FAKE_DOCKER", statePath)

	c := &Cloner{
		docker:  dockerCLI(os.Args[0]),
		tools:   &PgTools{},
		history: &History{path: filepath.Join(dir, "h.jsonl")},
		jobs:    map[string]*CloneInfo{},
		lookup: func(name string) (DatabaseConfig, *sql.DB, bool) {
			for _, dc := range dbs {
				if dc.Name == name {
					return dc, nil, true
				}
			}
			return DatabaseConfig{}, nil, false
		},
	}
	state := func() fakeDockerState {
		var s fakeDockerState
		b, _ := os.ReadFile(statePath)
		json.Unmarshal(b, &s)
		return s
	}
	log := func() string { b, _ := os.ReadFile(statePath + ".log"); return string(b) }
	return c, state, log
}

func labelled(id, name, source string, running bool) fakeContainer {
	return fakeContainer{ID: id, Name: name, Running: running, Port: "40001", Password: "pw" + id, Image: "postgres:17-alpine",
		Labels: map[string]string{cloneLabel: source, cloneModeLabel: "schema", cloneDBLabel: "app"}}
}

func names(cs []fakeContainer) string {
	var n []string
	for _, c := range cs {
		n = append(n, c.ID+"="+c.Name)
	}
	return strings.Join(n, " ")
}

func TestCloneListMergesContainersAndJobs(t *testing.T) {
	c, _, _ := fakeCloner(t, fakeDockerState{Containers: []fakeContainer{
		labelled("A", "ddlrunner-clone-prod", "prod", true),               // ready
		labelled("B", "ddlrunner-clone-dev-building", "dev", true),        // leftover build, no job → interrupted
		labelled("C", "ddlrunner-clone-test-old", "test", true),           // leftover swap → interrupted
		labelled("D", "ddlrunner-clone-stage", "stage", false),            // stopped
		labelled("E", "ddlrunner-clone-qa-building", "qa", true),          // being built → shown via its job
		{ID: "F", Name: "unrelated", Labels: map[string]string{"x": "y"}}, // not ours: not listed
	}})
	c.jobs["ddlrunner-clone-qa"] = &CloneInfo{Name: "ddlrunner-clone-qa-building", Source: "qa", Status: CloneCreating, Step: "dumping qa"}
	c.jobs["ddlrunner-clone-uat"] = &CloneInfo{Name: "ddlrunner-clone-uat-building", Source: "uat", Status: CloneFailed, Error: "pg_dump failed"}

	list, err := c.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, ci := range list {
		got[ci.Name] = ci.Status
	}
	want := map[string]string{
		"ddlrunner-clone-prod":         CloneReady,
		"ddlrunner-clone-dev-building": CloneInterrupted,
		"ddlrunner-clone-test-old":     CloneInterrupted,
		"ddlrunner-clone-stage":        CloneStopped,
		"ddlrunner-clone-qa-building":  CloneCreating,
		"ddlrunner-clone-uat-building": CloneFailed,
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("statuses:\n got  %v\n want %v", got, want)
	}
	for _, ci := range list {
		if ci.Name == "ddlrunner-clone-prod" && (ci.Port != "40001" || ci.Password != "pwA" || !strings.Contains(ci.DSN, "127.0.0.1:40001/app")) {
			t.Errorf("ready clone connection details = %+v", ci)
		}
	}
}

func TestCloneRemoveRefusesUnlabelledContainer(t *testing.T) {
	c, state, log := fakeCloner(t, fakeDockerState{Containers: []fakeContainer{{ID: "X", Name: "ddlrunner-clone-prod"}}})
	err := c.Remove(t.Context(), "ddlrunner-clone-prod", "test")
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
	if strings.Contains(log(), "rm ") || len(state().Containers) != 1 {
		t.Error("unlabelled container was removed")
	}
}

func TestCloneRemoveLabelledContainer(t *testing.T) {
	c, state, log := fakeCloner(t, fakeDockerState{Containers: []fakeContainer{labelled("A", "ddlrunner-clone-prod", "prod", true)}})
	if err := c.Remove(t.Context(), "ddlrunner-clone-prod", "127.0.0.1:1"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log(), "rm -f -v A") || len(state().Containers) != 0 {
		t.Errorf("expected `rm -f -v A`; log:\n%s", log())
	}
	h, _ := c.history.Recent(5)
	if len(h) != 1 || h[0].Kind != KindCloneRemove || h[0].Clone.Source != "prod" {
		t.Errorf("history = %+v", h)
	}
}

func TestCloneRemoveValidatesName(t *testing.T) {
	c, _, log := fakeCloner(t, fakeDockerState{})
	for _, name := range []string{"ddlrunner-pg", "ddlrunner-clone-.*", "ddlrunner-clone-A", "../x"} {
		if err := c.Remove(t.Context(), name, ""); !errors.Is(err, ErrInvalid) {
			t.Errorf("Remove(%q) err = %v, want ErrInvalid", name, err)
		}
	}
	if log() != "" {
		t.Errorf("docker was called: %s", log())
	}
}

func TestCloneStartValidation(t *testing.T) {
	pg := DatabaseConfig{Name: "dev", Driver: "postgres", DSN: "postgres://u@h/d"}
	prod := DatabaseConfig{Name: "production", Driver: "postgres", DSN: "postgres://u@h/p", Protected: true}
	my := DatabaseConfig{Name: "legacy", Driver: "mysql", DSN: "u@tcp(h)/d"}
	c, _, _ := fakeCloner(t, fakeDockerState{Containers: []fakeContainer{
		labelled("A", "ddlrunner-clone-dev", "dev", true),
		{ID: "Z", Name: "ddlrunner-clone-production"}, // foreign container with our name
	}}, pg, prod, my)

	cases := []struct {
		name   string
		req    CloneRequest
		kind   error
		exists bool
	}{
		{"unknown source", CloneRequest{Source: "nope", Mode: "schema"}, ErrInvalid, false},
		{"not postgres", CloneRequest{Source: "legacy", Mode: "schema"}, ErrInvalid, false},
		{"bad mode", CloneRequest{Source: "dev", Mode: "everything"}, ErrInvalid, false},
		{"image not allowed", CloneRequest{Source: "dev", Mode: "schema", Image: "evil/pg"}, ErrInvalid, false},
		{"protected, no confirmation", CloneRequest{Source: "production", Mode: "full"}, ErrInvalid, false},
		{"existing clone", CloneRequest{Source: "dev", Mode: "schema"}, ErrConflict, true},
		{"foreign container", CloneRequest{Source: "production", Mode: "full", Confirmation: "production", Replace: true}, ErrConflict, false},
	}
	for _, tc := range cases {
		_, err := c.Start(tc.req, "test")
		var ue *userError
		if !errors.Is(err, tc.kind) || (errors.As(err, &ue) && ue.exists != tc.exists) {
			t.Errorf("%s: err = %v (exists=%v), want %v exists=%v", tc.name, err, ue != nil && ue.exists, tc.kind, tc.exists)
		}
	}
	if len(c.jobs) != 0 {
		t.Errorf("rejected requests left jobs behind: %v", c.jobs)
	}
}

func TestCloneSwapInReplacesSafely(t *testing.T) {
	c, state, log := fakeCloner(t, fakeDockerState{Containers: []fakeContainer{
		labelled("OLD", "ddlrunner-clone-dev", "dev", true),
		labelled("NEW", "ddlrunner-clone-dev-building", "dev", true),
	}})
	if err := c.swapIn(t.Context(), "ddlrunner-clone-dev-building", "ddlrunner-clone-dev"); err != nil {
		t.Fatal(err)
	}
	if got := names(state().Containers); got != "NEW=ddlrunner-clone-dev" {
		t.Errorf("containers = %s, want only NEW as ddlrunner-clone-dev", got)
	}
	l := log()
	aside, swap, rm := strings.Index(l, "rename ddlrunner-clone-dev ddlrunner-clone-dev-old"),
		strings.Index(l, "rename ddlrunner-clone-dev-building ddlrunner-clone-dev"), strings.Index(l, "rm -f -v OLD")
	if aside < 0 || swap < aside || rm < swap {
		t.Errorf("want: move old aside → rename new into place → remove old; log:\n%s", l)
	}
}

func TestCloneSwapInRestoresOldOnFailure(t *testing.T) {
	c, state, log := fakeCloner(t, fakeDockerState{
		FailRenameFrom: "ddlrunner-clone-dev-building", // the new clone can't be renamed into place
		Containers: []fakeContainer{
			labelled("OLD", "ddlrunner-clone-dev", "dev", true),
			labelled("NEW", "ddlrunner-clone-dev-building", "dev", true),
		},
	})
	if err := c.swapIn(t.Context(), "ddlrunner-clone-dev-building", "ddlrunner-clone-dev"); err == nil {
		t.Fatal("expected an error")
	}
	got := names(state().Containers)
	if !strings.Contains(got, "OLD=ddlrunner-clone-dev ") && !strings.HasSuffix(got, "OLD=ddlrunner-clone-dev") {
		t.Errorf("containers = %s; the old clone must be back under its name", got)
	}
	if !strings.Contains(got, "NEW=ddlrunner-clone-dev-building") || strings.Contains(log(), "rm ") {
		t.Errorf("containers = %s; nothing may be deleted. log:\n%s", got, log())
	}
}

func TestCloneSwapInReportsWhenRestoreAlsoFails(t *testing.T) {
	c, state, log := fakeCloner(t, fakeDockerState{
		FailRenameTo: "ddlrunner-clone-dev", // both the swap and the restore fail
		Containers: []fakeContainer{
			labelled("OLD", "ddlrunner-clone-dev", "dev", true),
			labelled("NEW", "ddlrunner-clone-dev-building", "dev", true),
		},
	})
	err := c.swapIn(t.Context(), "ddlrunner-clone-dev-building", "ddlrunner-clone-dev")
	if err == nil || !strings.Contains(err.Error(), "still available as ddlrunner-clone-dev-old") {
		t.Fatalf("err = %v; want it to say where the old clone is", err)
	}
	got := names(state().Containers)
	if !strings.Contains(got, "OLD=ddlrunner-clone-dev-old") || !strings.Contains(got, "NEW=ddlrunner-clone-dev-building") || strings.Contains(log(), "rm ") {
		t.Errorf("containers = %s; neither clone may be deleted. log:\n%s", got, log())
	}
}
