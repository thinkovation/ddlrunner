package main

import (
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
)

const (
	// defaultPort is used when neither PORT nor 'listen' names a port.
	defaultPort = 8970
	// portFallbacks is how many following port numbers are tried when the
	// chosen port is already in use (e.g. 8970 busy → try 8971 … 8975).
	portFallbacks = 5
)

// defaultListen is the listen address when neither 'listen' nor -addr is set.
var defaultListen = net.JoinHostPort("127.0.0.1", strconv.Itoa(defaultPort))

// applyPortEnv returns listen with its port replaced by the PORT environment
// variable (typically set in .env), keeping the host. If PORT is unset or
// empty, listen is returned unchanged.
func applyPortEnv(listen string) (string, error) {
	v := strings.TrimSpace(os.Getenv("PORT"))
	if v == "" {
		return listen, nil
	}
	p, err := strconv.Atoi(v)
	if err != nil || p < 1 || p > 65535 {
		return "", fmt.Errorf("PORT must be a number between 1 and 65535, got %q", v)
	}
	host := "127.0.0.1"
	if listen != "" {
		if h, _, err := net.SplitHostPort(listen); err == nil {
			host = h
		} else {
			return "", fmt.Errorf("listen address %q: %w", listen, err)
		}
	}
	return net.JoinHostPort(host, strconv.Itoa(p)), nil
}

// listenWithFallback binds addr. If its port is already in use it tries the
// next port number, up to fallbacks more times, and returns the listener on
// the first free one. Any error other than "address in use" fails immediately.
func listenWithFallback(addr string, fallbacks int) (net.Listener, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("listen address %q: %w", addr, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 0 || port > 65535 {
		return nil, fmt.Errorf("listen address %q: invalid port", addr)
	}
	if port == 0 { // OS picks a free port; nothing to fall back from
		fallbacks = 0
	}
	for i := 0; ; i++ {
		try := net.JoinHostPort(host, strconv.Itoa(port+i))
		ln, err := net.Listen("tcp", try)
		if err == nil {
			if i > 0 {
				log.Printf("port %d is in use; using %d instead", port, port+i)
			}
			return ln, nil
		}
		if !isAddrInUse(err) {
			return nil, err
		}
		if i >= fallbacks || port+i >= 65535 {
			ports := fmt.Sprintf("port %d is", port)
			if i > 0 {
				ports = fmt.Sprintf("ports %d-%d are all", port, port+i)
			}
			return nil, fmt.Errorf("%s in use on %s; free one, or set PORT (in .env) or -addr to a different port: %w",
				ports, host, err)
		}
	}
}

// isAddrInUse reports whether err is "address already in use"
// (EADDRINUSE on Unix, WSAEADDRINUSE = 10048 on Windows).
func isAddrInUse(err error) bool {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno == syscall.EADDRINUSE || errno == 10048
	}
	return false
}
