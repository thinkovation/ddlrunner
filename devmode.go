package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	devContainer = "ddlrunner-dev"
	devLabel     = "ddlrunner.dev" // only containers carrying this label are ever removed
)

// devDatabases mirrors a typical dev → test → production setup.
var devDatabases = []struct {
	name, db  string
	protected bool
}{
	{"dev", "app_dev", false},
	{"test", "app_test", false},
	{"production", "app_prod", true},
}

// DevOptions configure -dev mode.
type DevOptions struct {
	Docker string // docker executable; found automatically if empty
	Image  string // postgres image, e.g. postgres:16-alpine
	Port   int    // host port, bound to 127.0.0.1 only
	Seed   string // optional .sql or pg_dump custom-format file loaded into every database
	Listen string
}

// DevEnv is a running scratch Postgres container.
type DevEnv struct {
	docker string
	opts   DevOptions
}

// Description is shown in the UI banner.
func (d *DevEnv) Description() string {
	s := fmt.Sprintf("Scratch databases in Docker container %q (%s) on 127.0.0.1:%d", devContainer, d.opts.Image, d.opts.Port)
	if d.opts.Seed != "" {
		s += ", seeded from " + filepath.Base(d.opts.Seed)
	}
	return s
}

// StartDevEnv starts a fresh scratch container and returns a Config pointing at it.
// On error, any container it started has already been removed.
func StartDevEnv(ctx context.Context, opts DevOptions) (env *DevEnv, cfg *Config, err error) {
	docker, err := findDocker(opts.Docker)
	if err != nil {
		return nil, nil, err
	}
	env = &DevEnv{docker: docker, opts: opts}

	if opts.Seed != "" {
		if _, err := os.Stat(opts.Seed); err != nil {
			return nil, nil, fmt.Errorf("-dev-seed: %w", err)
		}
	}
	if out, err := env.cmd(ctx, "info", "--format", "{{.ServerVersion}}").CombinedOutput(); err != nil {
		return nil, nil, fmt.Errorf("docker is not available (is Docker Desktop running?): %s", firstLine(out, err))
	}
	if err := env.removeStale(ctx); err != nil {
		return nil, nil, err
	}

	password := randomHex(16)
	log.Printf("dev mode: starting container %s from %s (the first run may need to download the image)…", devContainer, opts.Image)
	run := env.cmd(ctx, "run", "-d", "--rm",
		"--name", devContainer,
		"--label", devLabel+"=1",
		"-e", "POSTGRES_PASSWORD", // value comes from docker's environment, not the command line
		"-p", fmt.Sprintf("127.0.0.1:%d:5432", opts.Port),
		opts.Image)
	run.Env = childEnv("POSTGRES_PASSWORD=" + password)
	run.Stderr = os.Stderr // show image pull progress
	if out, err := run.Output(); err != nil {
		return nil, nil, fmt.Errorf("docker run failed: %s", firstLine(out, err))
	}
	defer func() {
		if err != nil {
			env.Stop()
		}
	}()

	dsn := func(db string) string {
		return fmt.Sprintf("postgres://postgres:%s@127.0.0.1:%d/%s?sslmode=disable", password, opts.Port, db)
	}
	if err := env.waitReady(ctx, dsn("postgres")); err != nil {
		return nil, nil, err
	}

	admin, err := sql.Open("pgx", dsn("postgres"))
	if err != nil {
		return nil, nil, err
	}
	defer admin.Close()
	for _, d := range devDatabases {
		if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+d.db); err != nil {
			return nil, nil, fmt.Errorf("creating %s: %w", d.db, err)
		}
		if opts.Seed != "" {
			if err := env.seed(ctx, d.db); err != nil {
				return nil, nil, err
			}
		}
	}

	cfg = &Config{
		Listen:      opts.Listen,
		HistoryFile: "ddl_history.dev.jsonl",
		BackupDir:   "backups-dev",
	}
	for _, d := range devDatabases {
		cfg.Databases = append(cfg.Databases, DatabaseConfig{
			Name: d.name, Driver: "postgres", DSN: dsn(d.db), Protected: d.protected,
			Description: "scratch " + d.db,
		})
	}
	if err := cfg.finalize(); err != nil {
		return nil, nil, err
	}
	log.Printf("dev mode: ready: %s", env.Description())
	return env, cfg, nil
}

// Stop removes the container (it was started with --rm, so stopping removes it).
func (d *DevEnv) Stop() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if out, err := d.cmd(ctx, "stop", "-t", "5", devContainer).CombinedOutput(); err != nil {
		log.Printf("dev mode: WARNING: could not stop container %s: %s", devContainer, firstLine(out, err))
		return
	}
	log.Printf("dev mode: container %s stopped and removed", devContainer)
}

func (d *DevEnv) cmd(ctx context.Context, args ...string) *exec.Cmd {
	return dockerCLI(d.docker).cmd(ctx, args...)
}

// removeStale deletes a container left over from a previous dev-mode run
// (e.g. after a crash), but refuses to touch one it did not create.
func (d *DevEnv) removeStale(ctx context.Context) error {
	out, err := d.cmd(ctx, "ps", "-a", "--filter", "name=^/"+devContainer+"$",
		"--format", `{{.ID}} {{.Label "`+devLabel+`"}}`).Output()
	if err != nil {
		return fmt.Errorf("docker ps: %s", firstLine(out, err))
	}
	line := strings.TrimSpace(string(out))
	if line == "" {
		return nil
	}
	if fields := strings.Fields(line); len(fields) < 2 || fields[1] != "1" {
		return fmt.Errorf("a container named %q already exists that was not created by ddlrunner; "+
			"remove or rename it, ddlrunner will not delete it", devContainer)
	}
	log.Printf("dev mode: removing leftover container %s from a previous run", devContainer)
	if out, err := d.cmd(ctx, "rm", "-f", devContainer).CombinedOutput(); err != nil {
		return fmt.Errorf("removing leftover container: %s", firstLine(out, err))
	}
	return nil
}

// waitReady waits for the dev container's Postgres to accept connections.
func (d *DevEnv) waitReady(ctx context.Context, dsn string) error {
	return dockerCLI(d.docker).waitPostgres(ctx, devContainer, dsn)
}

// seed loads the seed file into one database using the container's own
// psql/pg_restore, so pg_dump output (including psql meta-commands) works.
// Errors such as missing roles are reported as warnings, not fatal.
func (d *DevEnv) seed(ctx context.Context, db string) error {
	f, err := os.Open(d.opts.Seed)
	if err != nil {
		return err
	}
	defer f.Close()
	br := bufio.NewReader(f)
	magic, _ := br.Peek(5)

	var args []string
	if string(magic) == "PGDMP" { // pg_dump custom format
		args = []string{"exec", "-i", devContainer, "pg_restore", "--no-owner", "--no-privileges", "-U", "postgres", "-d", db}
	} else {
		args = []string{"exec", "-i", devContainer, "psql", "-q", "-v", "ON_ERROR_STOP=0", "-U", "postgres", "-d", db}
	}
	cmd := d.cmd(ctx, args...)
	cmd.Stdin = br
	var stderr bytes.Buffer
	cmd.Stdout = io.Discard
	cmd.Stderr = &stderr
	runErr := cmd.Run()

	var errLines []string
	for _, l := range strings.Split(stderr.String(), "\n") {
		if strings.Contains(l, "ERROR") || strings.Contains(l, "error:") {
			errLines = append(errLines, strings.TrimSpace(l))
		}
	}
	switch {
	case len(errLines) > 0:
		log.Printf("dev mode: seeded %s with %d error(s), first: %s", db, len(errLines), errLines[0])
	case runErr != nil:
		return fmt.Errorf("seeding %s: %s", db, firstLine(stderr.Bytes(), runErr))
	default:
		log.Printf("dev mode: seeded %s from %s", db, filepath.Base(d.opts.Seed))
	}
	return nil
}
