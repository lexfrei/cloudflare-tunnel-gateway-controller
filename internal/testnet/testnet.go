// Package testnet provides network fixtures for tests.
package testnet

import (
	"errors"
	"net"
	"syscall"
	"testing"
	"time"
)

// refusedAddr is outside the ephemeral port range, so the kernel never hands
// it to a listener that asks for a free port. The address of a closed
// httptest server does not work as a dead backend: the kernel hands its port
// to the next such listener, often another parallel test's server, which then
// answers the request.
const refusedAddr = "127.0.0.1:1"

// errWSAConnRefused is WSAECONNREFUSED, what Windows reports for a refused
// dial. Go's syscall.ECONNREFUSED on Windows is a different, invented value
// that the real error never matches, so errors.Is needs this one as well.
const errWSAConnRefused syscall.Errno = 10061

// RefusedURL returns an http URL whose dial is refused. It fails the test when
// the host lets the dial through or answers it in some other way, instead of
// letting the test assert on a backend that is not dead.
func RefusedURL(tb testing.TB) string {
	tb.Helper()

	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(tb.Context(), "tcp", refusedAddr)
	if err == nil {
		_ = conn.Close()

		tb.Fatalf("%s accepted a connection, a dead backend needs it refused", refusedAddr)
	}

	if !errors.Is(err, syscall.ECONNREFUSED) && !errors.Is(err, errWSAConnRefused) {
		tb.Fatalf("dial %s: %v, a dead backend needs it refused", refusedAddr, err)
	}

	return "http://" + refusedAddr
}
