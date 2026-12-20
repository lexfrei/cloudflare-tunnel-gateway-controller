package tunnel_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cloudflare/cloudflared/connection"
	"github.com/cloudflare/cloudflared/tracing"
	"github.com/cloudflare/cloudflared/tunnelrpc/pogs"

	proxypkg "github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/tunnel"
)

// Compile-time check that GatewayOriginProxy implements connection.OriginProxy.
var _ connection.OriginProxy = (*tunnel.GatewayOriginProxy)(nil)

// testResponseWriter wraps httptest.ResponseRecorder to implement connection.ResponseWriter.
type testResponseWriter struct {
	*httptest.ResponseRecorder

	// trailers records values passed to AddTrailer — the ONLY path that puts
	// trailers on the cloudflared HTTP/2 wire (httptest.ResponseRecorder's own
	// Trailer map is not populated by that call).
	trailers http.Header
}

func (t *testResponseWriter) WriteRespHeaders(status int, header http.Header) error {
	maps.Copy(t.Header(), header)

	t.WriteHeader(status)

	return nil
}

func (t *testResponseWriter) AddTrailer(name, value string) {
	if t.trailers == nil {
		t.trailers = http.Header{}
	}

	t.trailers.Add(name, value)
}

func (t *testResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return nil, nil, http.ErrNotSupported
}

// strictStatusWriter counts status writes and refuses a second one.
//
// httptest.ResponseRecorder silently ignores a repeat WriteHeader, which hides
// the production hazard: cloudflared's HTTP/2 writer serializes its header map
// exactly once, so a second status is dropped on the wire and the client keeps
// the first. A recorder-based test would pass either way.
type strictStatusWriter struct {
	*testResponseWriter

	t            *testing.T
	statusWrites int
}

func (s *strictStatusWriter) WriteHeader(status int) {
	s.statusWrites++

	require.LessOrEqual(s.t, s.statusWrites, 1,
		"the cloudflared writer serializes headers once; a second status never reaches the client")

	s.testResponseWriter.WriteHeader(status)
}

func newStrictStatusWriter(t *testing.T) *strictStatusWriter {
	t.Helper()

	return &strictStatusWriter{testResponseWriter: newTestResponseWriter(), t: t}
}

func newTestResponseWriter() *testResponseWriter {
	return &testResponseWriter{ResponseRecorder: httptest.NewRecorder()}
}

func TestGatewayOriginProxy_ProxyHTTP_DelegatesToHandler(t *testing.T) {
	t.Parallel()

	var called atomic.Bool

	var receivedHost string

	var receivedPath string

	handler := http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		called.Store(true)
		receivedHost = req.Host
		receivedPath = req.URL.Path
	})

	proxy := tunnel.NewGatewayOriginProxy(handler, nil)

	// Test delegation through the exported Handler method.
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.com/test", nil)
	recorder := httptest.NewRecorder()

	proxy.Handler().ServeHTTP(recorder, req)

	assert.True(t, called.Load())
	assert.Equal(t, "example.com", receivedHost)
	assert.Equal(t, "/test", receivedPath)
}

func TestGatewayOriginProxy_ProxyHTTP_ViaTracedRequest(t *testing.T) {
	t.Parallel()

	var receivedMethod string

	var receivedPath string

	handler := http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		receivedMethod = req.Method
		receivedPath = req.URL.Path
	})

	proxy := tunnel.NewGatewayOriginProxy(handler, nil)

	req := httptest.NewRequestWithContext(
		t.Context(), http.MethodPost, "http://example.com/api/data", nil,
	)
	zlog := zerolog.Nop()
	tracedReq := tracing.NewTracedHTTPRequest(req, 0, &zlog)
	rw := newTestResponseWriter()

	err := proxy.ProxyHTTP(rw, tracedReq, false)

	require.NoError(t, err)
	assert.Equal(t, http.MethodPost, receivedMethod)
	assert.Equal(t, "/api/data", receivedPath)
}

func TestGatewayOriginProxy_ProxyHTTP_WritesResponse(t *testing.T) {
	t.Parallel()

	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("created"))
	})

	proxy := tunnel.NewGatewayOriginProxy(handler, nil)

	req := httptest.NewRequestWithContext(
		t.Context(), http.MethodGet, "http://example.com/resource", nil,
	)
	zlog := zerolog.Nop()
	tracedReq := tracing.NewTracedHTTPRequest(req, 0, &zlog)
	rw := newTestResponseWriter()

	err := proxy.ProxyHTTP(rw, tracedReq, false)

	require.NoError(t, err)
	assert.Equal(t, http.StatusCreated, rw.Code)
	assert.Equal(t, "created", rw.Body.String())
}

// TestGatewayOriginProxy_ProxyHTTP_GRPCNoMatchEmitsUnimplemented pins the
// gRPC half of the no-hostname-match clause (Gateway API v1.6.0, #4408) on the
// PRODUCTION path — the cloudflared HTTP/2 writer via the trailer bridge, NOT
// httptest. A gRPC request that matches no route must reach the client as
// Unimplemented, which requires a trailers-only response carrying
// grpc-status: 12. A bare HTTP 404 (what the handler emits for a non-gRPC
// no-match) reaches a gRPC client as "stream closed without trailers"
// (Internal) over the real tunnel — the exact failure the httptest-only test
// masked.
func TestGatewayOriginProxy_ProxyHTTP_GRPCNoMatchEmitsUnimplemented(t *testing.T) {
	t.Parallel()

	// Empty router → every request is a no-match.
	handler := proxypkg.NewHandler(proxypkg.NewRouter())
	originProxy := tunnel.NewGatewayOriginProxy(handler, nil)

	req := httptest.NewRequestWithContext(
		t.Context(), http.MethodPost, "http://example.com/pkg.Service/Method", nil,
	)
	req.Header.Set("Content-Type", "application/grpc")

	zlog := zerolog.Nop()
	tracedReq := tracing.NewTracedHTTPRequest(req, 0, &zlog)
	rw := newTestResponseWriter()

	err := originProxy.ProxyHTTP(rw, tracedReq, false)
	require.NoError(t, err)

	// gRPC always uses HTTP 200; the real status rides in the trailer.
	assert.Equal(t, http.StatusOK, rw.Code)
	assert.Equal(t, "application/grpc", rw.Header().Get("Content-Type"))
	require.NotNil(t, rw.trailers, "a gRPC no-match must emit a grpc-status trailer")
	assert.Equal(t, "12", rw.trailers.Get("Grpc-Status"),
		"a gRPC request matching no route must surface as Unimplemented (12)")
}

// TestGatewayOriginProxy_ProxyHTTP_GRPCUnavailableBackendEmitsUnavailable pins
// the GRPCRoute invalid-backend clause on the production writer: a gRPC
// request routed to a backend the proxy refuses to dial must reach the client
// as UNAVAILABLE (14) in a grpc-status trailer, not as a bare HTTP 500.
func TestGatewayOriginProxy_ProxyHTTP_GRPCUnavailableBackendEmitsUnavailable(t *testing.T) {
	t.Parallel()

	router := proxypkg.NewRouter()
	require.NoError(t, router.UpdateConfig(&proxypkg.Config{Version: 1, Rules: []proxypkg.RouteRule{{
		Hostnames: []string{"example.com"},
		Matches:   []proxypkg.RouteMatch{{Path: &proxypkg.PathMatch{Type: proxypkg.PathMatchPathPrefix, Value: "/"}}},
		Backends: []proxypkg.BackendRef{{
			URL: "http://backend.default.svc.cluster.local:8080", Weight: 1, UnavailableStatus: http.StatusInternalServerError,
		}},
	}}}))

	originProxy := tunnel.NewGatewayOriginProxy(proxypkg.NewHandler(router), nil)

	req := httptest.NewRequestWithContext(
		t.Context(), http.MethodPost, "http://example.com/pkg.Service/Method", nil,
	)
	req.Header.Set("Content-Type", "application/grpc")

	zlog := zerolog.Nop()
	rw := newTestResponseWriter()

	require.NoError(t, originProxy.ProxyHTTP(rw, tracing.NewTracedHTTPRequest(req, 0, &zlog), false))

	assert.Equal(t, http.StatusOK, rw.Code)
	require.NotNil(t, rw.trailers, "an unavailable gRPC backend must emit a grpc-status trailer")
	assert.Equal(t, "14", rw.trailers.Get("Grpc-Status"))
}

// TestGatewayOriginProxy_ProxyHTTP_GRPCDialFailureEmitsUnavailable covers a
// backend that drops the connection without answering: a gRPC client must read
// UNAVAILABLE from the grpc-status trailer, not a bare HTTP 502.
func TestGatewayOriginProxy_ProxyHTTP_GRPCDialFailureEmitsUnavailable(t *testing.T) {
	t.Parallel()

	hangup := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(writer).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	t.Cleanup(hangup.Close)

	router := proxypkg.NewRouter()
	require.NoError(t, router.UpdateConfig(&proxypkg.Config{Version: 1, Rules: []proxypkg.RouteRule{{
		Hostnames: []string{"example.com"},
		Matches:   []proxypkg.RouteMatch{{Path: &proxypkg.PathMatch{Type: proxypkg.PathMatchPathPrefix, Value: "/"}}},
		Backends:  []proxypkg.BackendRef{{URL: hangup.URL, Weight: 1}},
	}}}))

	originProxy := tunnel.NewGatewayOriginProxy(proxypkg.NewHandler(router), nil)

	req := httptest.NewRequestWithContext(
		t.Context(), http.MethodPost, "http://example.com/pkg.Service/Method", nil,
	)
	req.Header.Set("Content-Type", "application/grpc")

	zlog := zerolog.Nop()
	rw := newTestResponseWriter()

	require.NoError(t, originProxy.ProxyHTTP(rw, tracing.NewTracedHTTPRequest(req, 0, &zlog), false))

	assert.Equal(t, http.StatusOK, rw.Code)
	require.NotNil(t, rw.trailers, "a gRPC dial failure must emit a grpc-status trailer")
	assert.Equal(t, "14", rw.trailers.Get("Grpc-Status"))
}

// TestGatewayOriginProxy_ProxyHTTP_HTTPNoMatchStays404 confirms the non-gRPC
// no-match path is unchanged: a plain HTTP request still gets a bare 404, not
// the gRPC trailers-only shape.
func TestGatewayOriginProxy_ProxyHTTP_HTTPNoMatchStays404(t *testing.T) {
	t.Parallel()

	handler := proxypkg.NewHandler(proxypkg.NewRouter())
	originProxy := tunnel.NewGatewayOriginProxy(handler, nil)

	req := httptest.NewRequestWithContext(
		t.Context(), http.MethodGet, "http://example.com/nope", nil,
	)

	zlog := zerolog.Nop()
	tracedReq := tracing.NewTracedHTTPRequest(req, 0, &zlog)
	rw := newTestResponseWriter()

	err := originProxy.ProxyHTTP(rw, tracedReq, false)
	require.NoError(t, err)

	assert.Equal(t, http.StatusNotFound, rw.Code)
	assert.Nil(t, rw.trailers, "a plain HTTP no-match must not emit grpc trailers")
}

// TestGatewayOriginProxy_ProxyHTTP_WebSocketReinjectsHeaders pins the bridge
// contract between cloudflared and our L7 handler for WebSocket traffic.
//
// cloudflared (HTTP/2 connection) strips the standard HTTP/1.1 upgrade
// headers from the request before invoking OriginProxy.ProxyHTTP — the
// upgrade is signalled instead via the third (`isWebsocket bool`) parameter.
// Native cloudflared re-injects `Connection: Upgrade`, `Upgrade: websocket`,
// and `Sec-WebSocket-Version: 13` before forwarding to origin (see
// vendor/github.com/cloudflare/cloudflared/proxy/proxy.go:proxyHTTPRequest).
//
// Our L7 handler routes the request through the custom
// `proxyWebSocketUpgrade` path (not `httputil.ReverseProxy`) when it sees
// those same RFC 7230 §6.1 headers via `isHTTPUpgradeRequest`. Without
// re-injection here the handler sees a regular HTTP request, forwards it
// without upgrade headers, and the backend returns 400 "not websocket
// protocol". This pin captures the fix so a future revert breaks loudly
// with a deterministic mock instead of an opaque e2e failure.
func TestGatewayOriginProxy_ProxyHTTP_WebSocketReinjectsHeaders(t *testing.T) {
	t.Parallel()

	var (
		gotConnection string
		gotUpgrade    string
		gotWSVersion  string
	)

	handler := http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		gotConnection = req.Header.Get("Connection")
		gotUpgrade = req.Header.Get("Upgrade")
		gotWSVersion = req.Header.Get("Sec-WebSocket-Version")
	})

	proxy := tunnel.NewGatewayOriginProxy(handler, nil)

	req := httptest.NewRequestWithContext(
		t.Context(), http.MethodGet, "http://example.com/ws", nil,
	)
	// cloudflared already stripped these by the time ProxyHTTP runs.
	req.Header.Del("Connection")
	req.Header.Del("Upgrade")

	zlog := zerolog.Nop()
	tracedReq := tracing.NewTracedHTTPRequest(req, 0, &zlog)
	rw := newTestResponseWriter()

	err := proxy.ProxyHTTP(rw, tracedReq, true)

	require.NoError(t, err)
	assert.Equal(t, "Upgrade", gotConnection,
		"isWebsocket=true MUST re-inject Connection: Upgrade so the handler's "+
			"isHTTPUpgradeRequest predicate fires and routes the request through the "+
			"custom proxyWebSocketUpgrade path that hijacks on 101")
	assert.Equal(t, "websocket", gotUpgrade,
		"isWebsocket=true MUST re-inject Upgrade: websocket so the backend "+
			"completes the RFC 6455 handshake instead of returning 400")
	assert.Equal(t, "13", gotWSVersion,
		"Sec-WebSocket-Version: 13 is the only WebSocket version this proxy "+
			"path supports; native cloudflared pins it the same way")
}

// TestGatewayOriginProxy_ProxyHTTP_NonWebSocketLeavesHeadersAlone is the
// negative pin: a regular HTTP request must NOT acquire WebSocket upgrade
// headers from the bridge, otherwise plain HTTP backends would interpret
// every routed request as an upgrade attempt.
func TestGatewayOriginProxy_ProxyHTTP_NonWebSocketLeavesHeadersAlone(t *testing.T) {
	t.Parallel()

	var (
		gotConnection string
		gotUpgrade    string
	)

	handler := http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		gotConnection = req.Header.Get("Connection")
		gotUpgrade = req.Header.Get("Upgrade")
	})

	proxy := tunnel.NewGatewayOriginProxy(handler, nil)

	req := httptest.NewRequestWithContext(
		t.Context(), http.MethodGet, "http://example.com/", nil,
	)
	zlog := zerolog.Nop()
	tracedReq := tracing.NewTracedHTTPRequest(req, 0, &zlog)
	rw := newTestResponseWriter()

	err := proxy.ProxyHTTP(rw, tracedReq, false)

	require.NoError(t, err)
	assert.Empty(t, gotConnection, "non-websocket request must not gain a Connection: Upgrade header")
	assert.Empty(t, gotUpgrade, "non-websocket request must not gain an Upgrade header")
}

// trailerContractWriter faithfully models cloudflared's http2RespWriter trailer
// contract (vendor/.../connection/http2.go), which the httptest.ResponseRecorder
// behind testResponseWriter does NOT: Header() returns a private map that is
// serialized into the response exactly once at WriteHeader time, so anything
// written to it afterwards (e.g. httputil.ReverseProxy's stdlib http.TrailerPrefix
// trailers) is dropped. Trailers reach the wire ONLY via AddTrailer. A gRPC
// response carries grpc-status in trailers, so without bridging stdlib trailers
// onto AddTrailer the client sees "server closed the stream without sending
// trailers".
type trailerContractWriter struct {
	header   http.Header
	wire     http.Header
	trailers http.Header
	body     bytes.Buffer
	status   int
	written  bool
}

func newTrailerContractWriter() *trailerContractWriter {
	return &trailerContractWriter{header: http.Header{}, wire: http.Header{}, trailers: http.Header{}}
}

func (w *trailerContractWriter) Header() http.Header { return w.header }

func (w *trailerContractWriter) WriteHeader(status int) {
	if w.written {
		return
	}

	w.written = true
	w.status = status

	// Snapshot the header map once — mirrors WriteRespHeaders serializing the
	// response headers a single time. Post-WriteHeader header mutations (where
	// ReverseProxy stashes unannounced trailers) never reach the wire.
	for k, v := range w.header {
		w.wire[k] = append([]string(nil), v...)
	}
}

func (w *trailerContractWriter) Write(b []byte) (int, error) {
	if !w.written {
		w.WriteHeader(http.StatusOK)
	}

	// bytes.Buffer.Write never returns an error.
	n, _ := w.body.Write(b)

	return n, nil
}

func (w *trailerContractWriter) WriteRespHeaders(status int, header http.Header) error {
	maps.Copy(w.header, header)
	w.WriteHeader(status)

	return nil
}

// AddTrailer is the ONLY path that puts a trailer on the wire — exactly like
// http2RespWriter, and it is ignored before the status is written.
func (w *trailerContractWriter) AddTrailer(name, value string) {
	if !w.written {
		return
	}

	w.trailers.Add(name, value)
}

func (w *trailerContractWriter) Flush() {}

func (w *trailerContractWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return nil, nil, http.ErrNotSupported
}

// TestGatewayOriginProxy_ProxyHTTP_ForwardsGRPCTrailers pins the production
// hazard the e2e suite surfaced: gRPC carries grpc-status in HTTP/2 trailers,
// httputil.ReverseProxy emits them via the stdlib http.TrailerPrefix mechanism
// onto the response writer's Header() map, but cloudflared's http2RespWriter
// only serializes that map once (at WriteHeader) and emits trailers solely via
// AddTrailer. ProxyHTTP must bridge the two, or the gRPC client fails with
// "server closed the stream without sending trailers". This uses a faithful
// cloudflared-contract writer (not httptest) per the proxy design principle.
func TestGatewayOriginProxy_ProxyHTTP_ForwardsGRPCTrailers(t *testing.T) {
	t.Parallel()

	// Backend emits an unannounced trailer the way a gRPC origin does: declared
	// only via the http.TrailerPrefix mechanism after the body.
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set(http.TrailerPrefix+"Grpc-Status", "0")
		w.Header().Set(http.TrailerPrefix+"Grpc-Message", "")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("\x00\x00\x00\x00\x00"))
	}))
	defer backend.Close()

	backendURL, err := url.Parse(backend.URL)
	require.NoError(t, err)

	handler := httputil.NewSingleHostReverseProxy(backendURL)
	proxy := tunnel.NewGatewayOriginProxy(handler, nil)

	req := httptest.NewRequestWithContext(
		t.Context(), http.MethodPost, "http://example.com/pkg.Svc/Method", http.NoBody,
	)
	req.Header.Set("Content-Type", "application/grpc")

	zlog := zerolog.Nop()
	tracedReq := tracing.NewTracedHTTPRequest(req, 0, &zlog)
	rw := newTrailerContractWriter()

	require.NoError(t, proxy.ProxyHTTP(rw, tracedReq, false))

	assert.Equal(t, "0", rw.trailers.Get("Grpc-Status"),
		"grpc-status trailer must reach the wire via AddTrailer; ReverseProxy's "+
			"stdlib-trailer write to Header() is dropped by the cloudflared writer")
}

// TestGatewayOriginProxy_ProxyHTTP_ForwardsAnnouncedTrailers covers the other
// ReverseProxy trailer path: a backend that pre-declares its trailers in the
// Trailer header. ReverseProxy then sets the trailer value as a plain
// (non-prefixed) header after the body, so the bridge must recognize it via the
// announced-trailer set and replay it through AddTrailer — without leaking it as
// a regular wire header.
func TestGatewayOriginProxy_ProxyHTTP_ForwardsAnnouncedTrailers(t *testing.T) {
	t.Parallel()

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Trailer", "Grpc-Status")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("\x00\x00\x00\x00\x00"))
		// Announced trailer value, set after the body per the stdlib contract.
		w.Header().Set("Grpc-Status", "0")
	}))
	defer backend.Close()

	backendURL, err := url.Parse(backend.URL)
	require.NoError(t, err)

	handler := httputil.NewSingleHostReverseProxy(backendURL)
	proxy := tunnel.NewGatewayOriginProxy(handler, nil)

	req := httptest.NewRequestWithContext(
		t.Context(), http.MethodPost, "http://example.com/pkg.Svc/Method", http.NoBody,
	)
	req.Header.Set("Content-Type", "application/grpc")

	zlog := zerolog.Nop()
	tracedReq := tracing.NewTracedHTTPRequest(req, 0, &zlog)
	rw := newTrailerContractWriter()

	require.NoError(t, proxy.ProxyHTTP(rw, tracedReq, false))

	assert.Equal(t, "0", rw.trailers.Get("Grpc-Status"),
		"announced grpc-status trailer must reach the wire via AddTrailer")
	assert.Empty(t, rw.wire.Get("Grpc-Status"),
		"an announced trailer must not be duplicated as a serialized response header")
}

func TestGatewayOriginProxy_ProxyTCP_ReturnsError(t *testing.T) {
	t.Parallel()

	proxy := tunnel.NewGatewayOriginProxy(http.NotFoundHandler(), nil)

	err := proxy.ProxyTCP(context.Background(), nil, &connection.TCPRequest{
		Dest: "localhost:22",
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "TCP proxying is not supported")
}

func TestGatewayOriginProxy_ProxyTCP_NilRequest(t *testing.T) {
	t.Parallel()

	proxy := tunnel.NewGatewayOriginProxy(http.NotFoundHandler(), nil)

	err := proxy.ProxyTCP(context.Background(), nil, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "TCP proxying is not supported")
}

func TestGatewayOriginProxy_NilLogger(t *testing.T) {
	t.Parallel()

	proxy := tunnel.NewGatewayOriginProxy(http.NotFoundHandler(), nil)
	require.NotNil(t, proxy)
	assert.NotNil(t, proxy.Handler())
}

func TestGatewayOriginProxy_WithExplicitLogger(t *testing.T) {
	t.Parallel()

	logger := slog.Default()
	proxy := tunnel.NewGatewayOriginProxy(http.NotFoundHandler(), logger)

	require.NotNil(t, proxy)
	assert.NotNil(t, proxy.Handler())
}

func TestGatewayOriginProxy_HandlerPreserved(t *testing.T) {
	t.Parallel()

	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})

	proxy := tunnel.NewGatewayOriginProxy(handler, nil)

	req := httptest.NewRequestWithContext(
		t.Context(), http.MethodGet, "http://example.com/", nil,
	)
	recorder := httptest.NewRecorder()

	proxy.Handler().ServeHTTP(recorder, req)

	assert.Equal(t, http.StatusTeapot, recorder.Code)
}

// TestGatewayOriginProxy_ProxyHTTP_ContainsHandlerPanic pins panic containment
// at the tunnel entry point.
//
// Nothing recovers between cloudflared's per-stream goroutine and this method
// on the QUIC chain, and `protocol: auto` dials QUIC first, so a panic in the
// handler takes the whole proxy process down and every other tenant's traffic
// with it. Containment turns one request's bug into one failed request.
func TestGatewayOriginProxy_ProxyHTTP_ContainsHandlerPanic(t *testing.T) {
	t.Parallel()

	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Set before panicking: these headers describe a response that never
		// happens, and a Content-Length among them would promise a body.
		w.Header().Set("Content-Length", "42")
		w.Header().Set("X-From-Handler", "yes")

		panic("handler exploded")
	})

	proxy := tunnel.NewGatewayOriginProxy(handler, nil)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.com/boom", nil)
	zlog := zerolog.Nop()
	tracedReq := tracing.NewTracedHTTPRequest(req, 0, &zlog)
	writer := newTestResponseWriter()

	require.NotPanics(t, func() {
		_ = proxy.ProxyHTTP(writer, tracedReq, false)
	}, "a panicking handler must not escape into cloudflared's stream goroutine")

	assert.Equal(t, http.StatusInternalServerError, writer.Code,
		"a contained panic must still answer the request")
	assert.Empty(t, writer.Header().Get("Content-Length"),
		"the 500 must not inherit a body length the panicking handler promised")
	assert.Empty(t, writer.Header().Get("X-From-Handler"),
		"headers staged for a response that never happened must not ship with the 500")
}

// TestGatewayOriginProxy_ProxyHTTP_ContainsWebSocketHandlerPanic pins the same
// contract on the upgrade branch, which hands cloudflared's writer straight to
// the handler and never goes through the trailer bridge.
func TestGatewayOriginProxy_ProxyHTTP_ContainsWebSocketHandlerPanic(t *testing.T) {
	t.Parallel()

	handler := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("upgrade handler exploded")
	})

	proxy := tunnel.NewGatewayOriginProxy(handler, nil)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.com/ws", nil)
	zlog := zerolog.Nop()
	tracedReq := tracing.NewTracedHTTPRequest(req, 0, &zlog)
	writer := newTestResponseWriter()

	var err error

	require.NotPanics(t, func() {
		err = proxy.ProxyHTTP(writer, tracedReq, true)
	}, "a panicking upgrade handler must not escape into cloudflared's stream goroutine")

	require.Error(t, err,
		"the upgrade branch cannot answer on its own, so the outcome is handed back to cloudflared")
}

// TestGatewayOriginProxy_ProxyHTTP_PanicAfterStatusResetsTheStream pins the
// other half of the containment decision.
//
// Once the status is on the wire there is no way to turn the response into a
// 500, so the only signal left is resetting the stream — cloudflared turns the
// returned error into an aborted HTTP/2 handler or a QUIC RST_STREAM. Writing a
// second status here would be worse than useless: the client already has the
// first one, and the trailer bridge would drop the write silently.
func TestGatewayOriginProxy_ProxyHTTP_PanicAfterStatusResetsTheStream(t *testing.T) {
	t.Parallel()

	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("partial"))

		panic("handler exploded mid-response")
	})

	proxy := tunnel.NewGatewayOriginProxy(handler, nil)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.com/late", nil)
	zlog := zerolog.Nop()
	tracedReq := tracing.NewTracedHTTPRequest(req, 0, &zlog)
	writer := newStrictStatusWriter(t)

	var err error

	require.NotPanics(t, func() {
		err = proxy.ProxyHTTP(writer, tracedReq, false)
	})

	require.Error(t, err, "a panic that cannot be answered must reset the stream")
	assert.Equal(t, http.StatusOK, writer.Code,
		"the status already sent to the client must not be rewritten")
	assert.Equal(t, 1, writer.statusWrites,
		"the panic path must not attempt a second status write")
}

// TestGatewayOriginProxy_ProxyHTTP_PanicAfterFlushResetsTheStream pins that a
// flush with no prior status counts as the status being sent. Both net/http
// and x/net/http2 commit an implicit 200 on such a flush, so a panic after it
// can no longer be answered with a 500.
func TestGatewayOriginProxy_ProxyHTTP_PanicAfterFlushResetsTheStream(t *testing.T) {
	t.Parallel()

	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = http.NewResponseController(w).Flush()

		panic("handler exploded after flushing")
	})

	proxy := tunnel.NewGatewayOriginProxy(handler, nil)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.com/flushed", nil)
	zlog := zerolog.Nop()
	tracedReq := tracing.NewTracedHTTPRequest(req, 0, &zlog)
	writer := newStrictStatusWriter(t)

	var err error

	require.NotPanics(t, func() {
		err = proxy.ProxyHTTP(writer, tracedReq, false)
	})

	require.Error(t, err, "the flush committed a status, so the panic must reset the stream")
	assert.Equal(t, http.StatusOK, writer.Code)
	assert.Equal(t, 1, writer.statusWrites,
		"the flush must go through the status write the panic path checks")
}

// TestGatewayOriginProxy_ProxyHTTP_InformationalStatusIsNotFinal pins that a
// 1xx from the backend, which httputil.ReverseProxy relays through WriteHeader
// before the final status, does not become the response. The bridge drops it
// and the final status and headers go out as the only head; see
// trailerBridge.WriteHeader for why neither cloudflared writer gets the 1xx.
func TestGatewayOriginProxy_ProxyHTTP_InformationalStatusIsNotFinal(t *testing.T) {
	t.Parallel()

	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Link", "</style.css>; rel=preload")
		w.WriteHeader(http.StatusEarlyHints)

		w.Header().Set("X-Final", "yes")
		w.WriteHeader(http.StatusNotFound)
	})

	proxy := tunnel.NewGatewayOriginProxy(handler, nil)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.com/hints", nil)
	zlog := zerolog.Nop()
	writer := newStrictStatusWriter(t)

	require.NoError(t, proxy.ProxyHTTP(writer, tracing.NewTracedHTTPRequest(req, 0, &zlog), false))

	assert.Equal(t, http.StatusNotFound, writer.Code)
	assert.Equal(t, 1, writer.statusWrites, "only the final status reaches cloudflared")
	assert.Equal(t, "yes", writer.Header().Get("X-Final"))
}

// TestGatewayOriginProxy_ProxyHTTP_ReverseProxyEarlyHintsStayOutOfFinal runs a
// backend's 103 through a real httputil.ReverseProxy: its hint headers must
// not leak into the final response head the bridge sends.
func TestGatewayOriginProxy_ProxyHTTP_ReverseProxyEarlyHintsStayOutOfFinal(t *testing.T) {
	t.Parallel()

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Link", "</style.css>; rel=preload")
		w.WriteHeader(http.StatusEarlyHints)

		w.Header().Del("Link")
		w.Header().Set("X-Final", "yes")
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(backend.Close)

	target, err := url.Parse(backend.URL)
	require.NoError(t, err)

	rp := &httputil.ReverseProxy{
		Rewrite:   func(r *httputil.ProxyRequest) { r.SetURL(target) },
		Transport: &http.Transport{},
	}

	proxy := tunnel.NewGatewayOriginProxy(rp, nil)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.com/hints", nil)
	zlog := zerolog.Nop()
	writer := newStrictStatusWriter(t)

	require.NoError(t, proxy.ProxyHTTP(writer, tracing.NewTracedHTTPRequest(req, 0, &zlog), false))

	assert.Equal(t, http.StatusNotFound, writer.Code)
	assert.Equal(t, "yes", writer.Header().Get("X-Final"))
	assert.Empty(t, writer.Header().Get("Link"), "a hint header must not reach the final head")
}

// TestGatewayOriginProxy_ProxyHTTP_AbortHandlerIsNotLoggedAsAPanic pins that a
// routine client abort stays quiet.
//
// httputil.ReverseProxy panics with http.ErrAbortHandler whenever the response
// copy fails — a client that closed mid-download, a backend that reset. The
// standard library treats that as ordinary and deliberately suppresses the
// stack; net/http and x/net/http2 both special-case the sentinel. Logging it
// would put a stack trace into a shared data plane's log for every aborted
// download and bury the panics this containment exists to surface.
//
// The stream is still reset: the response has started, so there is nothing left
// to answer with either way.
func TestGatewayOriginProxy_ProxyHTTP_AbortHandlerIsNotLoggedAsAPanic(t *testing.T) {
	t.Parallel()

	var logged bytes.Buffer

	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("partial"))

		panic(http.ErrAbortHandler)
	})

	proxy := tunnel.NewGatewayOriginProxy(handler, slog.New(slog.NewTextHandler(&logged, nil)))

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.com/abort", nil)
	zlog := zerolog.Nop()
	tracedReq := tracing.NewTracedHTTPRequest(req, 0, &zlog)
	writer := newTestResponseWriter()

	var err error

	require.NotPanics(t, func() {
		err = proxy.ProxyHTTP(writer, tracedReq, false)
	})

	require.Error(t, err, "an aborted response still cannot be answered, so the stream resets")
	assert.NotContains(t, err.Error(), "panic",
		"routine http.ErrAbortHandler must not be reported as a handler panic")
	assert.Empty(t, logged.String(),
		"a client abort is routine and must not be logged as a panic")
}

// TestGatewayOriginProxy_ProxyHTTP_AbortHandlerWithoutServerContext pins that
// when no http.Server / x/net/http2.Server recover boundary exists above
// ProxyHTTP (e.g. QUIC streams or direct test callers), http.ErrAbortHandler is
// still contained cleanly without panicking the goroutine, without logging,
// without synthesizing a 500, and without misreporting the abort as
// errHandlerPanic.
func TestGatewayOriginProxy_ProxyHTTP_AbortHandlerWithoutServerContext(t *testing.T) {
	t.Parallel()

	wrappedAbort := fmt.Errorf("downstream copy aborted: %w", http.ErrAbortHandler)

	tests := []struct {
		name         string
		panicVal     any
		writeHeaders bool
		websocket    bool
	}{
		{name: "plain before headers", panicVal: http.ErrAbortHandler},
		{name: "plain after headers", panicVal: http.ErrAbortHandler, writeHeaders: true},
		{name: "upgrade branch", panicVal: http.ErrAbortHandler, websocket: true},
		{name: "wrapped ErrAbortHandler", panicVal: wrappedAbort, writeHeaders: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var logged bytes.Buffer

			handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tt.writeHeaders {
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte("partial"))
				}

				panic(tt.panicVal)
			})

			proxy := tunnel.NewGatewayOriginProxy(handler, slog.New(slog.NewTextHandler(&logged, nil)))
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.com/abort", nil)
			zlog := zerolog.Nop()
			writer := newStrictStatusWriter(t)

			var err error

			require.NotPanics(t, func() {
				err = proxy.ProxyHTTP(writer, tracing.NewTracedHTTPRequest(req, 0, &zlog), tt.websocket)
			})

			require.Error(t, err)
			assert.NotContains(t, err.Error(), "panic",
				"abort without http.ServerContextKey must not misreport as errHandlerPanic")
			assert.Empty(t, logged.String())

			if !tt.writeHeaders {
				assert.Zero(t, writer.statusWrites,
					"aborted handler before WriteHeader must not synthesize a 500 response")
			}
		})
	}
}

// TestGatewayOriginProxy_ProxyHTTP_AbortHandlerUnderHTTPServerRepanics pins
// the HTTP/2 server contract: when http.ServerContextKey is present (the
// context set by x/net/http2.Server via cloudflared's HTTP2Connection),
// ProxyHTTP re-panics the exact http.ErrAbortHandler sentinel on both
// proxyRequest and proxyUpgrade so x/net/http2 sends RST_STREAM silently
// without cloudflared logging "failed to serve incoming request" at ERR level.
// Real non-abort panics remain contained.
func TestGatewayOriginProxy_ProxyHTTP_AbortHandlerUnderHTTPServerRepanics(t *testing.T) {
	t.Parallel()

	wrappedAbort := fmt.Errorf("downstream copy aborted: %w", http.ErrAbortHandler)

	tests := []struct {
		name         string
		panicVal     any
		writeHeaders bool
		websocket    bool
		wantRepanic  bool
		wantErr      bool
		wantLogged   bool
	}{
		{
			name:         "plain after headers re-panics ErrAbortHandler",
			panicVal:     http.ErrAbortHandler,
			writeHeaders: true,
			wantRepanic:  true,
		},
		{
			name:        "plain before headers re-panics ErrAbortHandler without writing 500",
			panicVal:    http.ErrAbortHandler,
			wantRepanic: true,
		},
		{
			name:        "upgrade branch re-panics ErrAbortHandler",
			panicVal:    http.ErrAbortHandler,
			websocket:   true,
			wantRepanic: true,
		},
		{
			name:         "wrapped ErrAbortHandler unwraps to exact http.ErrAbortHandler",
			panicVal:     wrappedAbort,
			writeHeaders: true,
			wantRepanic:  true,
		},
		{
			name:       "real panic on plain branch stays contained",
			panicVal:   "real handler explosion",
			wantLogged: true,
		},
		{
			name:       "real panic on upgrade branch stays contained",
			panicVal:   "real upgrade explosion",
			websocket:  true,
			wantErr:    true,
			wantLogged: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var logged bytes.Buffer

			handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tt.writeHeaders {
					w.WriteHeader(http.StatusOK)
				}

				panic(tt.panicVal)
			})

			proxy := tunnel.NewGatewayOriginProxy(handler, slog.New(slog.NewTextHandler(&logged, nil)))
			ctx := context.WithValue(t.Context(), http.ServerContextKey, &http.Server{})
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://example.com/h2", nil)
			zlog := zerolog.Nop()
			writer := newStrictStatusWriter(t)

			var (
				err       error
				repaniced any
			)

			func() {
				defer func() {
					repaniced = recover()
				}()

				err = proxy.ProxyHTTP(writer, tracing.NewTracedHTTPRequest(req, 0, &zlog), tt.websocket)
			}()

			if tt.wantRepanic {
				// x/net/http2 checks `e != http.ErrAbortHandler` by identity,
				// so the re-panicked value must be the exact sentinel.
				assert.Equal(t, http.ErrAbortHandler, repaniced)
				assert.Empty(t, logged.String())

				if !tt.writeHeaders {
					assert.Zero(t, writer.statusWrites)
				}

				return
			}

			require.Nil(t, repaniced)

			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			if tt.wantLogged {
				assert.NotEmpty(t, logged.String())
			}
		})
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	n, err := b.buf.Write(p)
	if err != nil {
		return n, fmt.Errorf("write buffer: %w", err)
	}

	return n, nil
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

type testOrchestrator struct {
	proxy connection.OriginProxy
}

func (o testOrchestrator) UpdateConfig(int32, []byte) *pogs.UpdateConfigurationResponse {
	return nil
}

func (o testOrchestrator) GetConfigJSON() ([]byte, error) {
	return nil, nil
}

func (o testOrchestrator) GetOriginProxy() (connection.OriginProxy, error) {
	return o.proxy, nil
}

type testControlStreamHandler struct{}

func (testControlStreamHandler) ServeControlStream(
	context.Context, io.ReadWriteCloser, *pogs.ConnectionOptions, connection.TunnelConfigJSONGetter, connection.TLSInfo,
) error {
	return nil
}

func (testControlStreamHandler) IsStopped() bool {
	return true
}

type recordingHandler struct {
	next      http.Handler
	panicHits atomic.Int32
}

func (r *recordingHandler) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.next.ServeHTTP(w, req)
}

func (r *recordingHandler) RecordContainedPanic() {
	r.panicHits.Add(1)
}

type http2RunResult struct {
	zlogOut    string
	slogOut    string
	panicCount int32
	body       []byte
	readErr    error
}

// TestGatewayOriginProxy_HTTP2Connection_AbortHandler exercises the full
// vendored cloudflared HTTP2Connection + x/net/http2.Server chain end-to-end
// over a net.Pipe() so both halves of the caller contract are proven on wire:
//
//   - A mid-body backend drop causes httputil.ReverseProxy to panic with
//     http.ErrAbortHandler (on both plain HTTP and upgrade-flagged requests);
//     ProxyHTTP re-panics it so x/net/http2 resets the stream cleanly without
//     cloudflared emitting an ERR log.
//   - A real mid-body handler panic stays contained, increments PanicRecorder,
//     and returns errHandlerPanic so cloudflared logs and resets the stream.
func TestGatewayOriginProxy_HTTP2Connection_AbortHandler(t *testing.T) {
	t.Parallel()

	runHTTP2Case := func(t *testing.T, handler http.Handler, extraHeaders http.Header) http2RunResult {
		t.Helper()

		var (
			zlogBuf syncBuffer
			slogBuf syncBuffer
		)

		recorder := &recordingHandler{next: handler}
		originProxy := tunnel.NewGatewayOriginProxy(
			recorder,
			slog.New(slog.NewTextHandler(&slogBuf, nil)),
		)

		zlog := zerolog.New(&zlogBuf)
		observer := connection.NewObserver(&zlog)
		t.Cleanup(observer.Close)

		clientConn, serverConn := net.Pipe()
		t.Cleanup(func() {
			_ = clientConn.Close()
			_ = serverConn.Close()
		})

		h2Conn := connection.NewHTTP2Connection(
			serverConn,
			testOrchestrator{proxy: originProxy},
			nil,
			observer,
			0,
			testControlStreamHandler{},
			&zlog,
		)

		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)

		serveDone := make(chan error, 1)

		go func() {
			serveDone <- h2Conn.Serve(ctx)
		}()

		var (
			dialOnce  sync.Once
			protocols http.Protocols
		)

		protocols.SetUnencryptedHTTP2(true)

		tr := &http.Transport{
			Protocols: &protocols,
			DialContext: func(context.Context, string, string) (net.Conn, error) {
				var conn net.Conn

				dialOnce.Do(func() {
					conn = clientConn
				})

				if conn == nil {
					return nil, errSecretPanic
				}

				return conn, nil
			},
		}
		t.Cleanup(tr.CloseIdleConnections)

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.com/stream", nil)
		require.NoError(t, err)

		for key, vals := range extraHeaders {
			req.Header[key] = vals
		}

		resp, err := tr.RoundTrip(req)
		require.NoError(t, err)

		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()

		cancel()
		_ = clientConn.Close()
		_ = serverConn.Close()
		<-serveDone

		return http2RunResult{
			zlogOut:    zlogBuf.String(),
			slogOut:    slogBuf.String(),
			panicCount: recorder.panicHits.Load(),
			body:       body,
			readErr:    readErr,
		}
	}

	newDroppingBackend := func(t *testing.T) *url.URL {
		t.Helper()

		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("partial"))
			http.NewResponseController(w).Flush()

			conn, _, hijackErr := http.NewResponseController(w).Hijack()
			if hijackErr == nil {
				_ = conn.Close()
			}
		}))
		t.Cleanup(backend.Close)

		target, err := url.Parse(backend.URL)
		require.NoError(t, err)

		return target
	}

	t.Run("ReverseProxy mid-body backend drop resets stream without error log", func(t *testing.T) {
		t.Parallel()

		target := newDroppingBackend(t)
		rp := &httputil.ReverseProxy{
			Rewrite:   func(r *httputil.ProxyRequest) { r.SetURL(target) },
			Transport: &http.Transport{},
		}

		res := runHTTP2Case(t, rp, nil)

		require.Error(t, res.readErr, "aborted HTTP/2 stream must fail with RST_STREAM, not clean EOF")
		assert.Equal(t, []byte("partial"), res.body)
		assert.Zero(t, res.panicCount, "routine http.ErrAbortHandler must not increment PanicRecorder")
		assert.Empty(t, res.slogOut, "routine http.ErrAbortHandler must not emit slog panic trace")
		assert.NotContains(t, res.zlogOut, `"level":"error"`,
			"cloudflared HTTP2Connection must not emit ERR logs on routine client/backend aborts: %s", res.zlogOut)
		assert.NotContains(t, res.zlogOut, "failed to serve incoming request")
	})

	t.Run("upgrade-flagged ReverseProxy mid-body backend drop resets stream without error log", func(t *testing.T) {
		t.Parallel()

		target := newDroppingBackend(t)
		rp := &httputil.ReverseProxy{
			Rewrite:   func(r *httputil.ProxyRequest) { r.SetURL(target) },
			Transport: &http.Transport{},
		}

		upgradeHeaders := http.Header{
			connection.InternalUpgradeHeader: []string{connection.WebsocketUpgrade},
		}
		res := runHTTP2Case(t, rp, upgradeHeaders)

		require.Error(t, res.readErr, "aborted HTTP/2 upgrade-path stream must fail with RST_STREAM, not clean EOF")
		assert.Equal(t, []byte("partial"), res.body)
		assert.Zero(t, res.panicCount)
		assert.Empty(t, res.slogOut)
		assert.NotContains(t, res.zlogOut, `"level":"error"`,
			"cloudflared HTTP2Connection must not emit ERR logs on upgrade-branch aborts: %s", res.zlogOut)
		assert.NotContains(t, res.zlogOut, "failed to serve incoming request")
	})

	t.Run("real mid-body handler panic logs and resets stream", func(t *testing.T) {
		t.Parallel()

		handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("partial"))
			http.NewResponseController(w).Flush()

			panic("boom mid-body")
		})

		res := runHTTP2Case(t, handler, nil)

		require.Error(t, res.readErr, "real mid-body panic must reset the HTTP/2 stream")
		assert.Equal(t, int32(1), res.panicCount)
		assert.Contains(t, res.slogOut, "boom mid-body")
		assert.Contains(t, res.zlogOut, "failed to serve incoming request")
		assert.Contains(t, res.zlogOut, "panic in request handler")
	})
}

// TestGatewayOriginProxy_ProxyHTTP_RealPanicIsLogged is the other half: the
// abort exemption must not swallow the panics worth reading.
func TestGatewayOriginProxy_ProxyHTTP_RealPanicIsLogged(t *testing.T) {
	t.Parallel()

	var logged bytes.Buffer

	handler := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("nil map write somewhere in a filter")
	})

	proxy := tunnel.NewGatewayOriginProxy(handler, slog.New(slog.NewTextHandler(&logged, nil)))

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.com/real", nil)
	zlog := zerolog.Nop()
	tracedReq := tracing.NewTracedHTTPRequest(req, 0, &zlog)

	require.NotPanics(t, func() {
		_ = proxy.ProxyHTTP(newTestResponseWriter(), tracedReq, false)
	})

	assert.Contains(t, logged.String(), "nil map write somewhere in a filter",
		"a genuine panic must still reach the operator")
}

// TestGatewayOriginProxy_ProxyHTTP_RefusedHijackStillAnswers pins that a
// hijack the writer refused does not cost the response.
//
// cloudflared's HTTP/2 writer rejects a hijack before the status is written,
// and httputil.ReverseProxy hijacks before writing one, so the refusal is
// reachable. The bridge must not read it as the handler having taken the
// connection: nothing went out, so a panic afterwards can still be answered.
func TestGatewayOriginProxy_ProxyHTTP_RefusedHijackStillAnswers(t *testing.T) {
	t.Parallel()

	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hijacker, ok := w.(http.Hijacker)
		require.True(t, ok, "the bridge must expose Hijack for the upgrade path")

		_, _, hijackErr := hijacker.Hijack()
		require.Error(t, hijackErr, "the test writer refuses a hijack, like the HTTP/2 writer before a status")

		panic("panicked after a refused hijack")
	})

	proxy := tunnel.NewGatewayOriginProxy(handler, nil)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.com/refused", nil)
	zlog := zerolog.Nop()
	tracedReq := tracing.NewTracedHTTPRequest(req, 0, &zlog)
	writer := newTestResponseWriter()

	var err error

	require.NotPanics(t, func() {
		err = proxy.ProxyHTTP(writer, tracedReq, false)
	})

	require.NoError(t, err, "a refused hijack left the response writable, so the panic must be answered")
	assert.Equal(t, http.StatusInternalServerError, writer.Code)
}

// hijackableWriter succeeds at Hijack, like cloudflared's QUIC adapter.
//
// The HTTP/2 writer refuses a hijack before the status is written; the QUIC one
// has no such precondition and always succeeds. Every other writer here refuses,
// so without this shape the success half of the hijack latch is unreachable in
// tests while being the default transport in production.
type hijackableWriter struct {
	*strictStatusWriter
}

func (h *hijackableWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, _ := net.Pipe()

	return conn, bufio.NewReadWriter(bufio.NewReader(conn), bufio.NewWriter(conn)), nil
}

// TestGatewayOriginProxy_ProxyHTTP_HijackedResponseIsNotAnswered pins the other
// half of the containment decision: a connection the handler has taken is not
// ours to write to.
//
// ReverseProxy hijacks before writing any status, so on QUIC a panic can land
// with the connection handed over and no status sent. Answering it there would
// push response headers into a stream that has already switched protocols.
func TestGatewayOriginProxy_ProxyHTTP_HijackedResponseIsNotAnswered(t *testing.T) {
	t.Parallel()

	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hijacker, ok := w.(http.Hijacker)
		require.True(t, ok)

		conn, _, hijackErr := hijacker.Hijack()
		require.NoError(t, hijackErr, "this writer models the QUIC adapter, which always succeeds")

		t.Cleanup(func() { _ = conn.Close() })

		panic("panicked after taking the connection")
	})

	proxy := tunnel.NewGatewayOriginProxy(handler, nil)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.com/hijacked", nil)
	zlog := zerolog.Nop()
	tracedReq := tracing.NewTracedHTTPRequest(req, 0, &zlog)
	writer := &hijackableWriter{strictStatusWriter: newStrictStatusWriter(t)}

	var err error

	require.NotPanics(t, func() {
		err = proxy.ProxyHTTP(writer, tracedReq, false)
	})

	require.Error(t, err, "a hijacked response cannot be answered, so the panic resets the stream")
	assert.Zero(t, writer.statusWrites,
		"nothing may be written to a connection the handler already took over")
}

// TestGatewayOriginProxy_ProxyHTTP_PanicHandlerSurvivesANilRequest pins that
// the recover cannot become the crash.
//
// A nil Request is how the clone in the upgrade branch panics, which is one of
// the cases the recover was armed early to catch. Reading req.Host to log it
// would then panic inside the panic handler and take the process down for the
// exact input the guard exists for.
func TestGatewayOriginProxy_ProxyHTTP_PanicHandlerSurvivesANilRequest(t *testing.T) {
	t.Parallel()

	// Reads the request, so the nil reaches the recover on the plain branch the
	// same way the clone raises it on the upgrade branch.
	proxy := tunnel.NewGatewayOriginProxy(
		http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) { _ = req.Host }), nil)

	var upgradeErr error

	require.NotPanics(t, func() {
		upgradeErr = proxy.ProxyHTTP(newTestResponseWriter(), &tracing.TracedHTTPRequest{}, true)
	}, "the recover must contain a panic whose request is nil, not add a second one")

	require.Error(t, upgradeErr, "an upgrade has nothing left to answer with")

	plain := newTestResponseWriter()

	var plainErr error

	require.NotPanics(t, func() {
		plainErr = proxy.ProxyHTTP(plain, &tracing.TracedHTTPRequest{}, false)
	}, "the recover must contain a panic whose request is nil, not add a second one")

	require.NoError(t, plainErr, "nothing was written yet, so the plain branch answers instead")
	assert.Equal(t, http.StatusInternalServerError, plain.Code)
}

// TestGatewayOriginProxy_ProxyHTTP_NilTracedRequestIsRefused pins the boundary
// check. Both branches reach the request through that pointer, including from
// inside their recovers, so a nil there would panic in the one place that must
// not.
func TestGatewayOriginProxy_ProxyHTTP_NilTracedRequestIsRefused(t *testing.T) {
	t.Parallel()

	proxy := tunnel.NewGatewayOriginProxy(
		http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), nil)

	for _, isWebsocket := range []bool{true, false} {
		var err error

		require.NotPanics(t, func() {
			err = proxy.ProxyHTTP(newTestResponseWriter(), nil, isWebsocket)
		}, "websocket=%v", isWebsocket)

		require.Error(t, err, "websocket=%v", isWebsocket)
	}
}

// TestGatewayOriginProxy_ProxyHTTP_RefusedHijackStillFlushesTrailers pins a
// side effect of latching the hijack flag on success only.
//
// flushTrailers skips its work when the flag is set. While a refused hijack
// latched it too, a handler that went on to stage trailers would have had them
// dropped, grpc-status included. No handler does that today — ReverseProxy
// hands a refused hijack to its error handler and returns — so this closes the
// window rather than recovering a loss anyone was taking.
func TestGatewayOriginProxy_ProxyHTTP_RefusedHijackStillFlushesTrailers(t *testing.T) {
	t.Parallel()

	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _, hijackErr := w.(http.Hijacker).Hijack()
		require.Error(t, hijackErr, "the test writer refuses a hijack")

		w.Header().Set(http.TrailerPrefix+"grpc-status", "0")
		w.WriteHeader(http.StatusOK)
	})

	proxy := tunnel.NewGatewayOriginProxy(handler, nil)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://example.com/svc/method", nil)
	zlog := zerolog.Nop()
	writer := newTestResponseWriter()

	require.NoError(t, proxy.ProxyHTTP(writer, tracing.NewTracedHTTPRequest(req, 0, &zlog), false))

	assert.Equal(t, "0", writer.trailers.Get("Grpc-Status"),
		"a refused hijack left the response ours, so its trailers must still reach the wire")
}

var errSecretPanic = errors.New("token sk-live-do-not-leak")

// TestGatewayOriginProxy_ProxyHTTP_ErrorsAreConstantSentinels pins that an
// error returned from ProxyHTTP carries nothing request-specific.
//
// On QUIC, when no response has been sent yet, cloudflared copies the returned
// error's text verbatim into the ConnectResponse it sends to the edge, so
// anything a panic value or a wrapped error put into that string would leave
// the process. Each case below drives one return path and panics with a
// secret-looking value, both as a string and as an error, since an error value
// is the one a wrap would be tempted to keep.
func TestGatewayOriginProxy_ProxyHTTP_ErrorsAreConstantSentinels(t *testing.T) {
	t.Parallel()

	panicValues := map[string]any{
		"string": errSecretPanic.Error(),
		"error":  errSecretPanic,
	}

	wrappedAbortWithSecret := fmt.Errorf("%w: %w", errSecretPanic, http.ErrAbortHandler)

	panicAfterStatus := func(value any) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)

			panic(value)
		}
	}

	panicAfterHijack := func(value any) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			conn, _, hijackErr := w.(http.Hijacker).Hijack()
			if hijackErr == nil {
				t.Cleanup(func() { _ = conn.Close() })
			}

			panic(value)
		}
	}

	panicAtOnce := func(value any) http.HandlerFunc {
		return func(http.ResponseWriter, *http.Request) { panic(value) }
	}

	tests := []struct {
		name      string
		handler   func(value any) http.HandlerFunc
		writer    func(t *testing.T) connection.ResponseWriter
		websocket bool
		nilTraced bool
		values    map[string]any
	}{
		{
			name:      "nil traced request, plain",
			handler:   panicAtOnce,
			writer:    func(*testing.T) connection.ResponseWriter { return newTestResponseWriter() },
			nilTraced: true,
		},
		{
			name:      "nil traced request, upgrade",
			handler:   panicAtOnce,
			writer:    func(*testing.T) connection.ResponseWriter { return newTestResponseWriter() },
			websocket: true,
			nilTraced: true,
		},
		{
			name:      "panic on the upgrade branch",
			handler:   panicAtOnce,
			writer:    func(*testing.T) connection.ResponseWriter { return newTestResponseWriter() },
			websocket: true,
		},
		{
			name:    "panic after the status was written",
			handler: panicAfterStatus,
			writer: func(t *testing.T) connection.ResponseWriter {
				t.Helper()

				return newStrictStatusWriter(t)
			},
		},
		{
			name:    "panic after the connection was hijacked",
			handler: panicAfterHijack,
			writer: func(t *testing.T) connection.ResponseWriter {
				t.Helper()

				return &hijackableWriter{strictStatusWriter: newStrictStatusWriter(t)}
			},
		},
		{
			name:    "abort before status without server context",
			handler: panicAtOnce,
			writer:  func(*testing.T) connection.ResponseWriter { return newTestResponseWriter() },
			values:  map[string]any{"abort": http.ErrAbortHandler, "wrappedAbort": wrappedAbortWithSecret},
		},
		{
			name:    "abort after status without server context",
			handler: panicAfterStatus,
			writer: func(t *testing.T) connection.ResponseWriter {
				t.Helper()

				return newStrictStatusWriter(t)
			},
			values: map[string]any{"abort": http.ErrAbortHandler, "wrappedAbort": wrappedAbortWithSecret},
		},
		{
			name:      "abort on upgrade branch without server context",
			handler:   panicAtOnce,
			writer:    func(*testing.T) connection.ResponseWriter { return newTestResponseWriter() },
			websocket: true,
			values:    map[string]any{"abort": http.ErrAbortHandler, "wrappedAbort": wrappedAbortWithSecret},
		},
	}

	for _, tt := range tests {
		values := panicValues
		if tt.values != nil {
			values = tt.values
		}

		for kind, value := range values {
			t.Run(tt.name+"/"+kind, func(t *testing.T) {
				t.Parallel()

				proxy := tunnel.NewGatewayOriginProxy(tt.handler(value), slog.New(slog.DiscardHandler))

				var tracedReq *tracing.TracedHTTPRequest

				if !tt.nilTraced {
					req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.com/x", nil)
					zlog := zerolog.Nop()
					tracedReq = tracing.NewTracedHTTPRequest(req, 0, &zlog)
				}

				var err error

				require.NotPanics(t, func() {
					err = proxy.ProxyHTTP(tt.writer(t), tracedReq, tt.websocket)
				})
				require.Error(t, err)

				matched := false

				for _, sentinel := range tunnel.ProxyHTTPSentinelsForTest() {
					if errors.Is(err, sentinel) && err.Error() == sentinel.Error() {
						matched = true
					}
				}

				assert.True(t, matched, "ProxyHTTP returned %q, which is not a constant sentinel", err.Error())
			})
		}
	}
}
