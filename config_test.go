package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeConfig(t *testing.T, yaml string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "connections.yaml")
	if err := os.WriteFile(p, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadConfigDefaults(t *testing.T) {
	cfg, err := LoadConfig(writeConfig(t, "databases:\n  - {name: dev, driver: postgres, dsn: 'postgres://u@h/d'}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != "127.0.0.1:8080" || cfg.HistoryFile != "ddl_history.jsonl" || cfg.BackupDir != "backups" ||
		cfg.timeout != 5*time.Minute || cfg.backupTimeout != 30*time.Minute {
		t.Errorf("defaults = %+v", cfg)
	}
}

func TestLoadConfigExpandsEnv(t *testing.T) {
	t.Setenv("DDLR_TEST_PW", "pa$word")
	cfg, err := LoadConfig(writeConfig(t, "databases:\n  - {name: dev, driver: postgres, dsn: 'postgres://u:${DDLR_TEST_PW}@h/d?x=$NOT_EXPANDED'}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Databases[0].DSN; got != "postgres://u:pa$word@h/d?x=$NOT_EXPANDED" {
		t.Errorf("dsn = %q", got)
	}
}

func TestLoadConfigRunTimeoutAlias(t *testing.T) {
	db := "databases:\n  - {name: dev, driver: postgres, dsn: 'postgres://u@h/d'}\n"
	cfg, err := LoadConfig(writeConfig(t, "run_timeout: 90s\n"+db))
	if err != nil || cfg.timeout != 90*time.Second || len(cfg.Warnings) != 0 {
		t.Errorf("run_timeout: %v %v %v", err, cfg.timeout, cfg.Warnings)
	}
	cfg, err = LoadConfig(writeConfig(t, "statement_timeout: 2m\n"+db))
	if err != nil || cfg.timeout != 2*time.Minute || len(cfg.Warnings) != 1 {
		t.Errorf("statement_timeout alias: %v %v %v", err, cfg.timeout, cfg.Warnings)
	}
	if _, err = LoadConfig(writeConfig(t, "run_timeout: 1m\nstatement_timeout: 2m\n"+db)); err == nil {
		t.Error("conflicting run_timeout/statement_timeout should fail")
	}
}

func TestLoadConfigErrors(t *testing.T) {
	for name, c := range map[string]struct{ yaml, want string }{
		"no databases":    {"listen: 127.0.0.1:1\n", "no databases"},
		"missing name":    {"databases:\n  - {driver: postgres, dsn: x}\n", "name is required"},
		"duplicate":       {"databases:\n  - {name: a, driver: postgres, dsn: x}\n  - {name: a, driver: postgres, dsn: y}\n", "duplicate"},
		"bad driver":      {"databases:\n  - {name: a, driver: oracle, dsn: x}\n", "unsupported driver"},
		"empty dsn":       {"databases:\n  - {name: a, driver: postgres}\n", "dsn is required"},
		"missing env var": {"databases:\n  - {name: a, driver: postgres, dsn: '${DDLR_DEFINITELY_UNSET}'}\n", "DDLR_DEFINITELY_UNSET"},
		"case collision":  {"databases:\n  - {name: Prod, driver: postgres, dsn: x}\n  - {name: prod, driver: postgres, dsn: y}\n", "same clone/backup name"},
		"reserved suffix": {"databases:\n  - {name: app-old, driver: postgres, dsn: x}\n", "reserved"},
		"bad duration":    {"run_timeout: soon\ndatabases:\n  - {name: a, driver: postgres, dsn: x}\n", "run_timeout"},
		"bad image glob":  {"clone_images: ['[']\ndatabases:\n  - {name: a, driver: postgres, dsn: x}\n", "clone_images"},
	} {
		_, err := LoadConfig(writeConfig(t, c.yaml))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want it to mention %q", name, err, c.want)
		}
	}
}
