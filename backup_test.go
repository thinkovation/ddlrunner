package main

import (
	"os"
	"strings"
	"testing"
)

func TestSplitPassword(t *testing.T) {
	cases := []struct{ in, dsn, pw string }{
		{"postgres://app:s3cr%40t@db:5432/app?sslmode=require", "postgres://app@db:5432/app?sslmode=require", "s3cr@t"},
		{"postgresql://app@db/app", "postgresql://app@db/app", ""},
		{"host=db user=app password=abc dbname=app", "host=db user=app dbname=app", "abc"},
		{"password='it\\'s here' host=db", "host=db", "it's here"},
		{"host=db dbname=app", "host=db dbname=app", ""},
	}
	for _, c := range cases {
		dsn, pw, err := splitPassword(c.in)
		if err != nil {
			t.Errorf("splitPassword(%q): %v", c.in, err)
			continue
		}
		if dsn != c.dsn || pw != c.pw {
			t.Errorf("splitPassword(%q) = (%q, %q), want (%q, %q)", c.in, dsn, pw, c.dsn, c.pw)
		}
	}
}

func TestSplitPasswordFailsClosed(t *testing.T) {
	// Unencoded '%' makes the URL unparseable: must error, never return the raw DSN.
	if dsn, _, err := splitPassword("postgres://app:pa%zzword@db/app"); err == nil {
		t.Errorf("expected error, got dsn %q", dsn)
	}
	// Password in the query string is moved out of the DSN.
	dsn, pw, err := splitPassword("postgres://app@db/app?sslmode=require&password=s3cret")
	if err != nil || pw != "s3cret" || strings.Contains(dsn, "s3cret") {
		t.Errorf("query password: dsn=%q pw=%q err=%v", dsn, pw, err)
	}
}

func TestUniquePath(t *testing.T) {
	dir := t.TempDir()
	p := dir + "/20260101-120000_dev_schema.sql"
	if got := uniquePath(p); got != p {
		t.Fatalf("fresh path changed: %s", got)
	}
	os.WriteFile(p, nil, 0o600)
	if got, want := uniquePath(p), dir+"/20260101-120000_dev_schema-2.sql"; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	os.WriteFile(dir+"/20260101-120000_dev_schema-2.sql", nil, 0o600)
	if got, want := uniquePath(p), dir+"/20260101-120000_dev_schema-3.sql"; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestParsePgVersion(t *testing.T) {
	for in, want := range map[string]pgVersion{
		"pg_dump (PostgreSQL) 16.3\n":                                {16, 3},
		"pg_dump (PostgreSQL) 17.12\r\n":                             {17, 12},
		"pg_dump (PostgreSQL) 18beta1\n":                             {18, 0},
		"pg_dump (PostgreSQL) 9.6.24\n":                              {9, 6},
		"pg_dump (PostgreSQL) 17.7 (Ubuntu 17.7-0ubuntu0.25.04.1)\n": {17, 7}, // distro builds append details
		"":                 {-1, -1},
		"something else\n": {-1, -1},
	} {
		if got := parsePgVersion(in); got != want {
			t.Errorf("parsePgVersion(%q) = %v, want %v", in, got, want)
		}
	}
	if !(pgVersion{17, 12}).newerThan(pgVersion{16, 3}) || (pgVersion{16, 3}).newerThan(pgVersion{17, 0}) {
		t.Error("newerThan ordering wrong")
	}
}
