// Command ddlrunner serves a web UI for applying DDL scripts to several
// databases (e.g. dev, test, production) so their schemas stay in sync.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "github.com/microsoft/go-mssqldb"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	cfgPath := flag.String("config", "connections.yaml", "path to the connections config file")
	addr := flag.String("addr", "", "exact listen address (overrides 'listen' and PORT; no fallback to the next port)")
	dev := flag.Bool("dev", false, "dev mode: ignore the config and run against scratch Postgres databases in a Docker container")
	devImage := flag.String("dev-image", "postgres:16-alpine", "dev mode: Postgres image (match your production major version)")
	devPort := flag.Int("dev-port", 55432, "dev mode: host port for the container (bound to 127.0.0.1)")
	devSeed := flag.String("dev-seed", "", "dev mode: .sql file or pg_dump .dump file to load into each scratch database")
	pgDump := flag.String("pg-dump", "", "path to pg_dump for pre-DDL backups (overrides 'pg_dump_path' in the config)")
	docker := flag.String("docker", "", "path to the docker executable for clones and dev mode (overrides 'docker_path'; default: found automatically)")
	showVersion := flag.Bool("version", false, "print the version and exit")
	envFile := flag.String("env-file", "", "file of KEY=value lines loaded into the environment (default: .env next to the config file; existing env vars win)")
	flag.Parse()
	if *showVersion {
		fmt.Println("ddlrunner", appVersion())
		return nil
	}

	// Load .env before the config so ${VAR} references can use it.
	envPath, envRequired := *envFile, *envFile != ""
	if envPath == "" {
		envPath = filepath.Join(filepath.Dir(*cfgPath), ".env")
	}
	if n, err := LoadDotEnv(envPath, envRequired); err != nil {
		return fmt.Errorf("env file: %w", err)
	} else if n > 0 {
		log.Printf("loaded %d variable(s) from %s", n, envPath)
	}

	// Ctrl+C during startup (e.g. a slow image pull) cancels cleanly too.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var cfg *Config
	var devEnv *DevEnv
	if *dev {
		listen := *addr
		if listen == "" {
			var err error
			if listen, err = applyPortEnv(defaultListen); err != nil {
				return err
			}
		}
		var err error
		devEnv, cfg, err = StartDevEnv(ctx, DevOptions{
			Docker: *docker, Image: *devImage, Port: *devPort, Seed: *devSeed, Listen: listen,
		})
		if err != nil {
			return err
		}
		defer devEnv.Stop()
	} else {
		var err error
		if cfg, err = LoadConfig(*cfgPath); err != nil {
			return err
		}
		if *addr != "" {
			cfg.Listen = *addr
		} else if cfg.Listen, err = applyPortEnv(cfg.Listen); err != nil {
			return err
		}
	}

	for _, w := range cfg.Warnings {
		log.Printf("config: WARNING: %s", w)
	}
	warning, err := checkListen(cfg)
	if err != nil {
		return err
	}
	if warning != "" {
		log.Print(warning)
	}

	// Bind now, before the server is built, so cfg.Listen (used by the Host
	// allowlist) reflects the port actually in use. An explicit -addr is exact;
	// otherwise a busy port falls back to the next one, up to portFallbacks times.
	fallbacks := portFallbacks
	if *addr != "" {
		fallbacks = 0
	}
	ln, err := listenWithFallback(cfg.Listen, fallbacks)
	if err != nil {
		return err
	}
	defer ln.Close()
	if host, _, err := net.SplitHostPort(cfg.Listen); err == nil {
		cfg.Listen = net.JoinHostPort(host, strconv.Itoa(ln.Addr().(*net.TCPAddr).Port))
	}

	if *pgDump != "" {
		cfg.PgDumpPath = *pgDump
	}
	if *docker != "" {
		cfg.DockerPath = *docker
	}
	var opts ServerOptions
	if devEnv != nil {
		opts.DevMode = devEnv.Description()
	}
	srv, err := NewServer(cfg, opts)
	if err != nil {
		return err
	}
	defer srv.Close()

	httpSrv := &http.Server{Addr: cfg.Listen, Handler: srv.Routes(), ReadHeaderTimeout: 10 * time.Second}
	serveErr := make(chan error, 1)
	go func() {
		log.Printf("ddlrunner %s listening on http://%s (%d databases configured)", appVersion(), cfg.Listen, len(cfg.Databases))
		serveErr <- httpSrv.Serve(ln)
	}()

	select {
	case err := <-serveErr:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
		// Restore default signal handling: a second Ctrl+C now kills the
		// process immediately, which is the escape hatch for a stuck run.
		stop()
		if srv.Busy() {
			log.Print("shutting down: waiting for the running DDL execution / clone builds to finish " +
				"(press Ctrl+C again to force quit; history will show them as interrupted)")
		} else {
			log.Print("shutting down")
		}
		// No deadline: cutting a DDL run off part-way is worse than waiting for it.
		// Each database is still bounded by statement_timeout, each dump/restore by backup_timeout.
		if err := httpSrv.Shutdown(context.Background()); err != nil {
			log.Printf("shutdown: %v", err)
		}
		srv.clones.Wait()
	}
	return nil
}
