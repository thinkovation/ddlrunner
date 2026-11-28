package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Shared helpers for driving the docker CLI (used by dev mode and clones).

// dockerCLI runs docker commands.
type dockerCLI string

func (d dockerCLI) cmd(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, string(d), args...)
}

// waitPostgres polls over TCP. The image's init phase only listens on a unix
// socket, so a successful TCP connection means the real server is up.
func (d dockerCLI) waitPostgres(ctx context.Context, container, dsn string) error {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	deadline := time.Now().Add(90 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		lastErr = db.PingContext(pctx)
		cancel()
		if lastErr == nil {
			return nil
		}
		if running, _ := d.cmd(ctx, "inspect", "-f", "{{.State.Running}}", container).Output(); strings.TrimSpace(string(running)) != "true" {
			logs, _ := d.cmd(ctx, "logs", "--tail", "20", container).CombinedOutput()
			return fmt.Errorf("container exited during startup:\n%s", logs)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return fmt.Errorf("postgres in container did not become ready within 90s: %v", lastErr)
}

func findDocker(configured string) (string, error) {
	if configured != "" {
		return exec.LookPath(configured)
	}
	if p, err := exec.LookPath("docker"); err == nil {
		return p, nil
	}
	if runtime.GOOS == "windows" {
		p := filepath.Join(os.Getenv("ProgramFiles"), "Docker", "Docker", "resources", "bin", "docker.exe")
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("docker not found on PATH (install Docker Desktop, or pass -docker <path>)")
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func firstLine(out []byte, err error) string {
	s := strings.TrimSpace(string(out))
	if s == "" {
		return err.Error()
	}
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return s
}

// parseDockerPort extracts the host port from `docker port` output ("127.0.0.1:49153").
func parseDockerPort(out string) string {
	line := strings.TrimSpace(strings.SplitN(strings.TrimSpace(out), "\n", 2)[0])
	if i := strings.LastIndexByte(line, ':'); i >= 0 {
		return line[i+1:]
	}
	return ""
}

// lastLine returns the most useful line of docker CLI output: the last line
// mentioning an error (docker run prints pull progress first and a
// "See 'docker run --help'" hint after the real error), else the last line.
func lastLine(out []byte, err error) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); strings.Contains(strings.ToLower(l), "error") {
			return strings.TrimPrefix(l, "docker: ")
		}
	}
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" && !strings.HasPrefix(l, "See 'docker") {
			return l
		}
	}
	return err.Error()
}
