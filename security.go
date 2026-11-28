package main

import (
	"fmt"
	"mime"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
)

// DDL Runner has no authentication and normally listens on 127.0.0.1. That
// alone does not stop other web pages in the operator's browser from sending
// it requests, so every request passes through protect():
//
//  1. Host allowlist: rejects DNS-rebinding attacks, where an attacker's
//     domain resolves to 127.0.0.1 and becomes "same-origin" with us.
//  2. Cross-origin protection (Go's http.CrossOriginProtection): rejects
//     state-changing requests from other origins using Sec-Fetch-Site / Origin.
//  3. POST bodies must be application/json, which a cross-site page cannot
//     send without a CORS preflight (which we never approve).
//  4. Security headers: no framing, no MIME sniffing, a restrictive CSP.

// The UI is one embedded file with inline script/style and onclick handlers,
// hence 'unsafe-inline'; everything else is locked to our own origin.
const contentSecurityPolicy = "default-src 'none'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data:; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

func (s *Server) protect(next http.Handler) http.Handler {
	cop := http.NewCrossOriginProtection()
	inner := cop.Handler(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", contentSecurityPolicy)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")

		if !s.hostAllowed(r.Host) {
			writeError(w, http.StatusForbidden, fmt.Sprintf(
				"request rejected: unexpected Host %q. Open DDL Runner via http://127.0.0.1 or http://localhost "+
					"(or add the name to allowed_hosts)", r.Host))
			return
		}
		if r.Method == http.MethodPost {
			if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
				writeError(w, http.StatusUnsupportedMediaType, "request body must be application/json")
				return
			}
		}
		inner.ServeHTTP(w, r)
	})
}

// hostAllowed reports whether the Host header names this server.
func (s *Server) hostAllowed(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.ToLower(strings.Trim(host, "[]"))
	switch host {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	if lh := listenHost(s.cfg.Listen); lh != "" && !isUnspecified(lh) && strings.EqualFold(lh, host) {
		return true
	}
	for _, a := range s.cfg.AllowedHosts {
		if strings.EqualFold(strings.TrimSpace(a), host) {
			return true
		}
	}
	return false
}

func listenHost(listen string) string {
	if h, _, err := net.SplitHostPort(listen); err == nil {
		return strings.Trim(h, "[]")
	}
	return listen
}

func isUnspecified(host string) bool {
	if host == "" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsUnspecified()
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// checkListen refuses non-loopback listen addresses unless allow_remote is set.
func checkListen(cfg *Config) (warning string, err error) {
	host := listenHost(cfg.Listen)
	if isLoopback(host) {
		return "", nil
	}
	if !cfg.AllowRemote {
		return "", fmt.Errorf("refusing to listen on %q: DDL Runner has no authentication. Use 127.0.0.1, "+
			"or set allow_remote: true (and allowed_hosts) only if it is behind an authenticating proxy", cfg.Listen)
	}
	return fmt.Sprintf("WARNING: listening on %s with allow_remote: anyone who can reach this address can run SQL "+
		"against every configured database. Make sure an authenticating proxy is in front.", cfg.Listen), nil
}

// --- secrets in the environment ----------------------------------------------

// secretEnv holds names of environment variables that carry secrets: those
// loaded from .env and those referenced as ${VAR} in the config. They are
// stripped from the environment of every child process (pg_dump, pg_restore,
// docker). Written only during startup, before any goroutines start.
var secretEnv = map[string]bool{}

func envName(name string) string {
	if runtime.GOOS == "windows" { // environment names are case-insensitive
		return strings.ToUpper(name)
	}
	return name
}

func markSecretEnv(name string) { secretEnv[envName(name)] = true }

// childEnv returns the current environment minus secrets (and minus any
// inherited PGPASSWORD / POSTGRES_PASSWORD), plus extra KEY=value entries.
func childEnv(extra ...string) []string {
	env := os.Environ()
	out := make([]string, 0, len(env)+len(extra))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if name == "" { // Windows per-drive entries such as "=C:=C:\\"
			out = append(out, kv)
			continue
		}
		k := envName(name)
		if secretEnv[k] || k == envName("PGPASSWORD") || k == envName("POSTGRES_PASSWORD") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, extra...)
}
