package main

import (
	"net"
	"strconv"
	"testing"
)

func TestApplyPortEnv(t *testing.T) {
	cases := []struct{ env, listen, want string }{
		{"", "127.0.0.1:8080", "127.0.0.1:8080"},
		{"8970", "127.0.0.1:8080", "127.0.0.1:8970"},
		{" 9001 ", "[::1]:8080", "[::1]:9001"},
		{"8970", "", "127.0.0.1:8970"},
	}
	for _, c := range cases {
		t.Setenv("PORT", c.env)
		got, err := applyPortEnv(c.listen)
		if err != nil || got != c.want {
			t.Errorf("PORT=%q listen=%q: got %q, %v; want %q", c.env, c.listen, got, err, c.want)
		}
	}
	for _, bad := range []string{"abc", "0", "65536", "-1"} {
		t.Setenv("PORT", bad)
		if _, err := applyPortEnv("127.0.0.1:8080"); err == nil {
			t.Errorf("PORT=%q: expected an error", bad)
		}
	}
}

// freePortRun finds n consecutive free ports and returns the first.
func freePortRun(t *testing.T, n int) int {
	t.Helper()
	for base := 20000; base < 60000; base += 97 {
		ok := true
		for i := 0; i < n && ok; i++ {
			ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(base+i))
			if err != nil {
				ok = false
				continue
			}
			ln.Close()
		}
		if ok {
			return base
		}
	}
	t.Skip("no run of free ports found")
	return 0
}

func TestListenWithFallback(t *testing.T) {
	base := freePortRun(t, 3)
	busy, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(base))
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	addr := "127.0.0.1:" + strconv.Itoa(base)

	// Busy port with fallbacks → next port.
	ln, err := listenWithFallback(addr, 2)
	if err != nil {
		t.Fatalf("fallback: %v", err)
	}
	if got := ln.Addr().(*net.TCPAddr).Port; got != base+1 {
		t.Errorf("got port %d, want %d", got, base+1)
	}

	// Busy port with no fallbacks (explicit -addr) → error.
	if l, err := listenWithFallback(addr, 0); err == nil {
		l.Close()
		t.Error("expected an error with no fallbacks")
	} else if !isAddrInUse(err) {
		t.Errorf("expected address-in-use error, got %v", err)
	}

	// All tried ports busy → error.
	if l, err := listenWithFallback(addr, 1); err == nil {
		l.Close()
		t.Error("expected an error when every port is busy")
	}
	ln.Close()
}
