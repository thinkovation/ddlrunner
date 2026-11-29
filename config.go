package main

import (
	"fmt"
	"os"
	"path"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is the top-level structure of connections.yaml.
type Config struct {
	// Listen is the address the web server binds to. Defaults to 127.0.0.1:8970.
	// The PORT environment variable (e.g. from .env) overrides its port.
	Listen string `yaml:"listen"`
	// RunTimeout bounds running the whole script against one database (e.g. "5m").
	RunTimeout string `yaml:"run_timeout"`
	// StatementTimeout is the deprecated name of RunTimeout (it was confusing:
	// PostgreSQL's statement_timeout limits a single statement).
	StatementTimeout string `yaml:"statement_timeout"`
	// HistoryFile is where every execution is audited (JSON lines).
	HistoryFile string `yaml:"history_file"`
	// BackupDir is where pre-DDL pg_dump files are written. Defaults to "backups".
	BackupDir string `yaml:"backup_dir"`
	// PgDumpPath is the pg_dump executable. Defaults to "pg_dump" on PATH
	// (on Windows, the newest C:\Program Files\PostgreSQL\*\bin is also searched).
	PgDumpPath string `yaml:"pg_dump_path"`
	// DockerPath is the docker executable used for clones and dev mode.
	// Defaults to "docker" on PATH (on Windows, Docker Desktop's folder is also searched).
	DockerPath string `yaml:"docker_path"`
	// BackupTimeout bounds a single dump or restore (e.g. "30m").
	BackupTimeout string `yaml:"backup_timeout"`
	// AllowRemote permits listening on a non-loopback address. DDL Runner has
	// no authentication, so this is only for use behind an authenticating proxy.
	AllowRemote bool `yaml:"allow_remote"`
	// AllowedHosts are extra Host header values (besides localhost/127.0.0.1/::1)
	// accepted by the server: a DNS-rebinding defence. Needed with allow_remote.
	AllowedHosts []string `yaml:"allowed_hosts"`
	// CloneImages are extra Docker images (path.Match patterns, e.g.
	// "postgis/postgis:*") allowed for clones, besides official postgres images.
	CloneImages []string `yaml:"clone_images"`
	// Databases are listed in execution order: put production last.
	Databases []DatabaseConfig `yaml:"databases"`

	timeout       time.Duration
	backupTimeout time.Duration

	// Warnings are non-fatal problems found while loading (logged at startup).
	Warnings []string `yaml:"-"`
}

// DatabaseConfig describes one target database.
type DatabaseConfig struct {
	Name        string `yaml:"name" json:"name"`
	Driver      string `yaml:"driver" json:"driver"`
	DSN         string `yaml:"dsn" json:"-"`
	Protected   bool   `yaml:"protected" json:"protected"`
	Description string `yaml:"description" json:"description,omitempty"`
}

// envRef matches ${VAR} references. Only the braced form is expanded so that
// a literal '$' in a password is never mangled.
var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

func expandEnv(s string) (string, error) {
	var missing []string
	out := envRef.ReplaceAllStringFunc(s, func(m string) string {
		name := envRef.FindStringSubmatch(m)[1]
		markSecretEnv(name)
		v, ok := os.LookupEnv(name)
		if !ok {
			missing = append(missing, name)
		}
		return v
	})
	if len(missing) > 0 {
		return "", fmt.Errorf("environment variable(s) not set: %s", strings.Join(missing, ", "))
	}
	return out, nil
}

// LoadConfig reads and validates the YAML config file.
func LoadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	if err := cfg.finalize(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &cfg, nil
}

// finalize applies defaults, expands ${VAR} in DSNs and validates the config.
func (cfg *Config) finalize() (err error) {
	if cfg.Listen == "" {
		cfg.Listen = defaultListen
	}
	if cfg.HistoryFile == "" {
		cfg.HistoryFile = "ddl_history.jsonl"
	}
	if cfg.BackupDir == "" {
		cfg.BackupDir = "backups"
	}
	runTimeout, key := cfg.RunTimeout, "run_timeout"
	if cfg.StatementTimeout != "" {
		if cfg.RunTimeout != "" && cfg.RunTimeout != cfg.StatementTimeout {
			return fmt.Errorf("both run_timeout and statement_timeout are set; remove statement_timeout (deprecated)")
		}
		runTimeout, key = cfg.StatementTimeout, "statement_timeout"
		cfg.Warnings = append(cfg.Warnings, "statement_timeout is deprecated; rename it to run_timeout")
	}
	if cfg.timeout, err = parseDuration(key, runTimeout, 5*time.Minute); err != nil {
		return err
	}
	if cfg.backupTimeout, err = parseDuration("backup_timeout", cfg.BackupTimeout, 30*time.Minute); err != nil {
		return err
	}

	for _, p := range cfg.CloneImages {
		if _, err := path.Match(p, ""); err != nil {
			return fmt.Errorf("clone_images: bad pattern %q", p)
		}
	}
	if len(cfg.Databases) == 0 {
		return fmt.Errorf("no databases defined")
	}
	seen := map[string]bool{}
	derived := map[string]string{} // clone/backup names must not collide either
	for _, db := range cfg.Databases {
		key := cloneName(db.Name)
		if strings.HasSuffix(key, "-building") || strings.HasSuffix(key, "-old") {
			return fmt.Errorf("database %q: names ending in -building or -old are reserved", db.Name)
		}
		if other, ok := derived[key]; ok && other != db.Name {
			return fmt.Errorf("databases %q and %q map to the same clone/backup name %q; rename one", other, db.Name, key)
		}
		derived[key] = db.Name
	}
	for i := range cfg.Databases {
		db := &cfg.Databases[i]
		if db.Name == "" {
			return fmt.Errorf("database #%d: name is required", i+1)
		}
		if seen[db.Name] {
			return fmt.Errorf("database %q: duplicate name", db.Name)
		}
		seen[db.Name] = true
		if _, err := db.SQLDriver(); err != nil {
			return fmt.Errorf("database %q: %w", db.Name, err)
		}
		if db.DSN == "" {
			return fmt.Errorf("database %q: dsn is required", db.Name)
		}
		dsn, err := expandEnv(db.DSN)
		if err != nil {
			return fmt.Errorf("database %q: %w", db.Name, err)
		}
		db.DSN = dsn
	}
	return nil
}

func parseDuration(field, v string, def time.Duration) (time.Duration, error) {
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", field, err)
	}
	return d, nil
}

// SQLDriver maps the friendly driver name to the registered database/sql driver.
func (d DatabaseConfig) SQLDriver() (string, error) {
	switch strings.ToLower(d.Driver) {
	case "postgres", "postgresql", "pgx":
		return "pgx", nil
	case "mysql", "mariadb":
		return "mysql", nil
	case "sqlserver", "mssql":
		return "sqlserver", nil
	}
	return "", fmt.Errorf("unsupported driver %q (use postgres, mysql or sqlserver)", d.Driver)
}

// String returns the dialect's name as used in the API ("postgres", "mysql", "sqlserver").
func (d Dialect) String() string {
	switch d {
	case DialectMySQL:
		return "mysql"
	case DialectSQLServer:
		return "sqlserver"
	}
	return "postgres"
}

// Dialect returns the SQL dialect used for statement splitting.
func (d DatabaseConfig) Dialect() Dialect {
	drv, _ := d.SQLDriver()
	switch drv {
	case "mysql":
		return DialectMySQL
	case "sqlserver":
		return DialectSQLServer
	}
	return DialectPostgres
}
