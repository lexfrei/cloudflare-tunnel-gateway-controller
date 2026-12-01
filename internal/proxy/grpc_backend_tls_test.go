package proxy_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
)

// newGRPCTLSBackend starts a TLS backend offering h2 and http/1.1 in ALPN and
// answering like a unary gRPC server with NOT_FOUND in its trailer; the
// protocol each request arrived on is stored in proto.
func newGRPCTLSBackend(t *testing.T, proto *atomic.Value) *httptest.Server {
	t.Helper()

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		proto.Store(req.Proto)

		_, _ = io.Copy(io.Discard, req.Body)

		writer.Header().Set("Content-Type", "application/grpc")
		writer.Header().Set("Trailer", "Grpc-Status, Grpc-Message")
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write([]byte{0, 0, 0, 0, 0})

		writer.Header().Set("Grpc-Status", "5")
		writer.Header().Set("Grpc-Message", "not found")
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)

	return srv
}

// grpcTLSRule routes to backend over TLS the way a BackendTLSPolicy-backed
// GRPCRoute backendRef is converted: https:// URL, default protocol, TLS set.
func grpcTLSRule(backend *httptest.Server, caPEM, serverName string) proxy.RouteRule {
	return proxy.RouteRule{
		Timeouts: &proxy.RouteTimeouts{Request: 5 * time.Second},
		Backends: []proxy.BackendRef{{
			URL:    backend.URL,
			Weight: 1,
			TLS:    &proxy.BackendTLSConfig{CABundlePEM: caPEM, ServerName: serverName},
		}},
	}
}

func newGRPCTunnelRequest(t *testing.T) *http.Request {
	t.Helper()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
		"http://"+grpcUnavailableHost+"/pkg.Service/Method", http.NoBody)
	req.ProtoMajor, req.ProtoMinor, req.Proto = 2, 0, "HTTP/2.0"
	req.Header.Set("Content-Type", "application/grpc")
	req.Header.Set("TE", "trailers")

	return req
}

// invokeThroughStandalone calls the proxy with a real grpc-go client over the
// standalone HTTP/2 server and returns the call's status.
func invokeThroughStandalone(t *testing.T, rule proxy.RouteRule) *status.Status {
	t.Helper()

	srv := httptest.NewUnstartedServer(newUnservableGRPCHandler(t, rule))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)

	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())

	conn, err := grpc.NewClient(
		"passthrough:///"+srv.Listener.Addr().String(),
		grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12})),
		grpc.WithAuthority(grpcUnavailableHost),
		grpc.WithDefaultCallOptions(grpc.ForceCodec(rawCodec{})),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	var out []byte

	return status.Convert(conn.Invoke(ctx, "/pkg.Service/Method", []byte{}, &out))
}

func TestGRPCOverTLSBackend_NegotiatesHTTP2AndRelaysTrailers_TunnelWriter(t *testing.T) {
	t.Parallel()

	for _, mode := range tunnelWriterModes {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()

			var proto atomic.Value

			backend := newGRPCTLSBackend(t, &proto)
			rule := grpcTLSRule(backend, caPEMFromTLSServer(t, backend), "example.com")
			fake := mode.new()

			newUnservableGRPCHandler(t, rule).ServeHTTP(fake, newGRPCTunnelRequest(t))

			assert.Equal(t, http.StatusOK, fake.Status())
			assert.Equal(t, "HTTP/2.0", proto.Load(), "ALPN must select h2 for the backend leg")
			assert.Equal(t, "5", fake.Header().Get("Grpc-Status"), "the backend's grpc-status must reach the tunnel writer")
			assert.Equal(t, "not found", fake.Header().Get("Grpc-Message"))
		})
	}
}

func TestGRPCOverTLSBackend_NegotiatesHTTP2AndRelaysTrailers_Standalone(t *testing.T) {
	t.Parallel()

	var proto atomic.Value

	backend := newGRPCTLSBackend(t, &proto)

	st := invokeThroughStandalone(t, grpcTLSRule(backend, caPEMFromTLSServer(t, backend), "example.com"))

	require.Equalf(t, codes.NotFound, st.Code(), "got: %v", st)
	assert.Equal(t, "not found", st.Message())
	assert.Equal(t, "HTTP/2.0", proto.Load(), "ALPN must select h2 for the backend leg")
}

// grpcTLSVerificationFailures are policies the backend's certificate does not
// satisfy: a hostname its SANs do not cover, and a CA that did not sign it.
func grpcTLSVerificationFailures(t *testing.T) map[string]proxy.RouteRule {
	t.Helper()

	var proto atomic.Value

	backend := newGRPCTLSBackend(t, &proto)
	otherCA := newURITLSServer(t, []string{"example.com"}, nil).CAPEM

	return map[string]proxy.RouteRule{
		"hostname mismatch": grpcTLSRule(backend, caPEMFromTLSServer(t, backend), "mismatch.example.org"),
		"untrusted CA":      grpcTLSRule(backend, otherCA, "example.com"),
	}
}

func TestGRPCOverTLSBackend_VerificationFailureIsUnavailable_TunnelWriter(t *testing.T) {
	t.Parallel()

	for name, rule := range grpcTLSVerificationFailures(t) {
		for _, mode := range tunnelWriterModes {
			t.Run(name+"/"+mode.name, func(t *testing.T) {
				t.Parallel()

				fake := mode.new()

				newUnservableGRPCHandler(t, rule).ServeHTTP(fake, newGRPCTunnelRequest(t))

				assert.Equal(t, http.StatusOK, fake.Status())
				assert.Equal(t, "14", fake.Header().Get(http.TrailerPrefix+"Grpc-Status"))
			})
		}
	}
}

func TestGRPCOverTLSBackend_VerificationFailureIsUnavailable_Standalone(t *testing.T) {
	t.Parallel()

	for name, rule := range grpcTLSVerificationFailures(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			st := invokeThroughStandalone(t, rule)

			require.Equalf(t, codes.Unavailable, st.Code(), "got: %v", st)
			assert.NotContains(t, st.Message(), "unexpected HTTP status code")
		})
	}
}
