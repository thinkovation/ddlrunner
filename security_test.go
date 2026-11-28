package main

import (
	"strings"
	"testing"
)

func TestHostAllowed(t *testing.T) {
	s := &Server{cfg: &Config{Listen: "127.0.0.1:8080", AllowedHosts: []string{"ddl.example.com"}}}
	for host, want := range map[string]bool{
		"127.0.0.1:8080":     true,
		"localhost:8080":     true,
		"LOCALHOST":          true,
		"[::1]:8080":         true,
		"ddl.example.com":    true,
		"evil.example:8080":  false,
		"127.0.0.1.nip.io":   false,
		"localhost.evil.com": false,
		"":                   false,
	} {
		if got := s.hostAllowed(host); got != want {
			t.Errorf("hostAllowed(%q) = %v, want %v", host, got, want)
		}
	}
}

func TestCheckListen(t *testing.T) {
	for listen, wantErr := range map[string]bool{
		"127.0.0.1:8080": false,
		"localhost:8080": false,
		"[::1]:8080":     false,
		"0.0.0.0:8080":   true,
		":8080":          true,
		"10.1.2.3:8080":  true,
	} {
		_, err := checkListen(&Config{Listen: listen})
		if (err != nil) != wantErr {
			t.Errorf("checkListen(%q) err = %v, want error %v", listen, err, wantErr)
		}
	}
	if warn, err := checkListen(&Config{Listen: "0.0.0.0:8080", AllowRemote: true}); err != nil || warn == "" {
		t.Errorf("allow_remote: warn=%q err=%v, want a warning and no error", warn, err)
	}
}

func TestImageAllowed(t *testing.T) {
	c := &Cloner{images: []string{"postgis/postgis:*"}}
	for image, ok := range map[string]bool{
		"postgres:17-alpine":            true,
		"postgres:16":                   true,
		"postgres:9.6-alpine":           true,
		"docker.io/library/postgres:17": true,
		"postgis/postgis:17-3.5-alpine": true,
		"evil/pg":                       false,
		"postgres:latest":               false,
		"postgres:17-alpine;rm":         false,
		"--privileged":                  false,
		"Postgres:17":                   false,
	} {
		if err := c.imageAllowed(image); (err == nil) != ok {
			t.Errorf("imageAllowed(%q) err = %v, want allowed=%v", image, err, ok)
		}
	}
}

func TestChildEnvStripsSecrets(t *testing.T) {
	t.Setenv("DDLR_SECRET_X", "s3cret")
	t.Setenv("PGPASSWORD", "inherited")
	t.Setenv("DDLR_PLAIN_X", "fine")
	markSecretEnv("DDLR_SECRET_X")
	t.Cleanup(func() { delete(secretEnv, envName("DDLR_SECRET_X")) })

	env := strings.Join(childEnv("PGPASSWORD=ours"), "\n")
	if strings.Contains(env, "s3cret") || strings.Contains(env, "inherited") {
		t.Error("secret or inherited PGPASSWORD passed to child")
	}
	if !strings.Contains(env, "DDLR_PLAIN_X=fine") || !strings.Contains(env, "PGPASSWORD=ours") {
		t.Error("expected non-secret variable and explicit extra to be present")
	}
}
