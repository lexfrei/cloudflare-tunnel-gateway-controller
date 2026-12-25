package proxy_test

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/testnet"
)

const retriesMetric = "cftunnel_proxy_backend_retries_total"

type hangUp int

const (
	hangUpBeforeReading hangUp = iota
	closeAfterRequest
	resetAfterRequest
)

func (h hangUp) String() string {
	return [...]string{"closed before reading", "closed after the request", "reset after the request"}[h]
}

// hangUpListener hands every connection but the first to the server. The
// first is accepted and dropped as mode says, without a response.
type hangUpListener struct {
	net.Listener

	mode hangUp
	seen atomic.Bool
}

func (l *hangUpListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil || l.seen.Swap(true) {
			return conn, err //nolint:wrapcheck // http.Server inspects the listener's error as is
		}

		go l.hangUp(conn)
	}
}

func (l *hangUpListener) hangUp(conn net.Conn) {
	defer conn.Close()

	if l.mode == hangUpBeforeReading {
		return
	}

	req, err := http.ReadRequest(bufio.NewReader(conn))
	if err != nil {
		return
	}

	_, _ = io.Copy(io.Discard, req.Body)

	if tcp, ok := conn.(*net.TCPConn); ok && l.mode == resetAfterRequest {
		_ = tcp.SetLinger(0)
	}
}

// hangUpBackend drops its first connection as mode says and answers 200 "ok"
// on every later one, so a retried request succeeds and one that is not
// retried fails.
func hangUpBackend(t *testing.T, mode hangUp) string {
	t.Helper()

	backend := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		_, _ = io.WriteString(writer, "ok")
	}))
	backend.Listener = &hangUpListener{Listener: backend.Listener, mode: mode}
	backend.Start()
	t.Cleanup(backend.Close)

	return backend.URL
}

func retryMetricsHandler(t *testing.T, backend proxy.BackendRef, retry *proxy.RouteRetry) (*proxy.Handler, *prometheus.Registry) {
	t.Helper()

	reg := prometheus.NewRegistry()
	router := proxy.NewRouter()
	require.NoError(t, router.UpdateConfig(&proxy.Config{
		Version: 1,
		Rules: []proxy.RouteRule{{
			Hostnames: []string{"app.example.com"},
			Matches:   []proxy.RouteMatch{{Path: &proxy.PathMatch{Type: proxy.PathMatchPathPrefix, Value: "/"}}},
			Backends:  []proxy.BackendRef{backend},
			Retry:     retry,
		}},
	}))

	return proxy.NewHandler(router, proxy.WithMetrics(proxy.NewMetrics(reg))), reg
}

var retryMethods = []struct {
	method string
	body   string
}{
	{method: http.MethodGet},
	{method: http.MethodPost, body: "payload"},
}

// TestRetry_ConnectionLostOnceConnectedIsNotRetried pins that a connection
// that fails after it was established is not retried: the request may have
// reached the backend, which could already have acted on it. A backend that
// drops the connection before reading is included, since the proxy cannot
// tell that from one that read the request first.
func TestRetry_ConnectionLostOnceConnectedIsNotRetried(t *testing.T) {
	t.Parallel()

	for _, mode := range []hangUp{hangUpBeforeReading, closeAfterRequest, resetAfterRequest} {
		for _, tc := range retryMethods {
			t.Run(mode.String()+"/"+tc.method, func(t *testing.T) {
				t.Parallel()

				handler, reg := retryMetricsHandler(t,
					proxy.BackendRef{URL: hangUpBackend(t, mode), Weight: 1, Protocol: proxy.BackendProtocolHTTP},
					&proxy.RouteRetry{Attempts: 2})

				rec := serve(handler, tc.method, tc.body)

				assert.Equal(t, http.StatusBadGateway, rec.Code, "a retry would have reached the answering connection")
				assert.Zero(t, gatherValue(t, reg, retriesMetric, map[string]string{}))
			})
		}
	}
}

// TestRetry_FailureBeforeConnectingIsRetried pins the retried side: a
// connection that could not be established never carried the request.
func TestRetry_FailureBeforeConnectingIsRetried(t *testing.T) {
	t.Parallel()

	tlsBackend := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(tlsBackend.Close)

	tests := []struct {
		name    string
		backend proxy.BackendRef
		reason  string
	}{
		{
			name:    "connection refused",
			backend: proxy.BackendRef{URL: testnet.RefusedURL(t), Weight: 1, Protocol: proxy.BackendProtocolHTTP},
			reason:  "dial",
		},
		{
			name: "TLS handshake failure",
			backend: proxy.BackendRef{URL: tlsBackend.URL, Weight: 1, TLS: &proxy.BackendTLSConfig{
				CABundlePEM: caPEMFromTLSServer(t, tlsBackend),
				ServerName:  "wrong-hostname.invalid",
			}},
			reason: "tls",
		},
	}

	for _, tt := range tests {
		for _, tc := range retryMethods {
			t.Run(tt.name+"/"+tc.method, func(t *testing.T) {
				t.Parallel()

				handler, reg := retryMetricsHandler(t, tt.backend, &proxy.RouteRetry{Attempts: 2})

				rec := serve(handler, tc.method, tc.body)

				assert.Equal(t, http.StatusBadGateway, rec.Code)
				assert.InDelta(t, 2, gatherValue(t, reg, retriesMetric, map[string]string{"reason": tt.reason}), 0)
			})
		}
	}
}

type h2Action int

const (
	h2Answer h2Action = iota
	h2RefuseStream
	h2GracefulGoAway
	h2GoAwayWithError
	h2GoAwayIncludingStream
	h2ResetInternalError
)

// h2Backend is an h2c server that applies first to the first stream it
// receives and answers 200 to every later one. It returns its URL and the
// number of streams that reached it.
func h2Backend(t *testing.T, first h2Action) (string, *atomic.Int32) {
	t.Helper()

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	var streams atomic.Int32

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}

			go serveH2(conn, &streams, first)
		}
	}()

	return "http://" + listener.Addr().String(), &streams
}

// closeGracefully half-closes conn and drains what the client still sends
// before closing it. Closing a socket with unread input resets the
// connection, and on Windows that reset discards a GOAWAY the client has not
// read yet, so the client reports a reset instead of the GOAWAY under test.
func closeGracefully(conn net.Conn) {
	defer conn.Close()

	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.CloseWrite()
	}

	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	_, _ = io.Copy(io.Discard, conn)
}

// serveH2 acts on each stream once the client has sent all of it.
func serveH2(conn net.Conn, streams *atomic.Int32, first h2Action) {
	defer closeGracefully(conn)

	preface := make([]byte, len(http2.ClientPreface))
	_, err := io.ReadFull(conn, preface)
	if err != nil {
		return
	}

	framer := http2.NewFramer(conn, conn)
	if framer.WriteSettings() != nil {
		return
	}

	for {
		frame, err := framer.ReadFrame()
		if err != nil {
			return
		}

		switch frame := frame.(type) {
		case *http2.SettingsFrame:
			if !frame.IsAck() && framer.WriteSettingsAck() != nil {
				return
			}

			continue
		case *http2.HeadersFrame, *http2.DataFrame:
			if !frame.Header().Flags.Has(http2.FlagDataEndStream) {
				continue
			}
		default:
			continue
		}

		action := h2Answer
		if streams.Add(1) == 1 {
			action = first
		}

		if !actH2(framer, frame.Header().StreamID, action) {
			return
		}
	}
}

// actH2 applies action to a stream and reports whether the connection stays
// open.
func actH2(framer *http2.Framer, streamID uint32, action h2Action) bool {
	switch action {
	case h2RefuseStream:
		return framer.WriteRSTStream(streamID, http2.ErrCodeRefusedStream) == nil
	case h2GracefulGoAway:
		_ = framer.WriteGoAway(0, http2.ErrCodeNo, nil)

		return false
	case h2GoAwayWithError:
		_ = framer.WriteGoAway(0, http2.ErrCodeEnhanceYourCalm, nil)

		return false
	case h2GoAwayIncludingStream:
		_ = framer.WriteGoAway(streamID, http2.ErrCodeNo, nil)

		return false
	case h2ResetInternalError:
		return framer.WriteRSTStream(streamID, http2.ErrCodeInternal) == nil
	case h2Answer:
	}

	var block bytes.Buffer

	_ = hpack.NewEncoder(&block).WriteField(hpack.HeaderField{Name: ":status", Value: "200"})

	return framer.WriteHeaders(http2.HeadersFrameParam{
		StreamID: streamID, BlockFragment: block.Bytes(), EndHeaders: true, EndStream: true,
	}) == nil
}

// TestRetry_StreamTheHTTP2BackendDidNotProcessIsRetried pins that a stream
// the backend refused, or left out of a GOAWAY, is retried. Go's HTTP/2
// transport replays such a request itself when it has no body, so the proxy
// retries only what it hands back; the error text it then returns is the
// only way to tell, and these cases are what pins it.
func TestRetry_StreamTheHTTP2BackendDidNotProcessIsRetried(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		first       h2Action
		method      string
		body        string
		wantRetries float64
	}{
		{name: "refused stream with a body", first: h2RefuseStream, method: http.MethodPost, body: "payload", wantRetries: 1},
		{name: "graceful GOAWAY with a body", first: h2GracefulGoAway, method: http.MethodPost, body: "payload", wantRetries: 1},
		{name: "GOAWAY with an error code with a body", first: h2GoAwayWithError, method: http.MethodPost, body: "payload", wantRetries: 1},
		{name: "GOAWAY with an error code without a body", first: h2GoAwayWithError, method: http.MethodGet, wantRetries: 1},
		{name: "refused stream without a body is replayed by the transport", first: h2RefuseStream, method: http.MethodGet},
		{name: "graceful GOAWAY without a body is replayed by the transport", first: h2GracefulGoAway, method: http.MethodGet},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			url, streams := h2Backend(t, tt.first)
			handler, reg := retryMetricsHandler(t,
				proxy.BackendRef{URL: url, Weight: 1, Protocol: proxy.BackendProtocolH2C},
				&proxy.RouteRetry{Attempts: 2})

			rec := serve(handler, tt.method, tt.body)

			assert.Equal(t, http.StatusOK, rec.Code)
			assert.InDelta(t, tt.wantRetries, gatherValue(t, reg, retriesMetric, map[string]string{"reason": "other"}), 0)
			assert.Equal(t, int32(2), streams.Load())
		})
	}
}

// TestRetry_StreamTheHTTP2BackendMayHaveProcessedIsNotRetried pins the other
// side of the HTTP/2 error texts: a stream the backend reset with another
// code, or one a GOAWAY counts as received before the connection closed, may
// have been processed.
func TestRetry_StreamTheHTTP2BackendMayHaveProcessedIsNotRetried(t *testing.T) {
	t.Parallel()

	for _, first := range []struct {
		name   string
		action h2Action
	}{
		{name: "stream reset with INTERNAL_ERROR", action: h2ResetInternalError},
		{name: "GOAWAY that includes the stream", action: h2GoAwayIncludingStream},
	} {
		for _, tc := range retryMethods {
			t.Run(first.name+"/"+tc.method, func(t *testing.T) {
				t.Parallel()

				url, _ := h2Backend(t, first.action)
				handler, reg := retryMetricsHandler(t,
					proxy.BackendRef{URL: url, Weight: 1, Protocol: proxy.BackendProtocolH2C},
					&proxy.RouteRetry{Attempts: 2})

				rec := serve(handler, tc.method, tc.body)

				assert.Equal(t, http.StatusBadGateway, rec.Code, "a retry would have reached the answering stream")
				assert.Zero(t, gatherValue(t, reg, retriesMetric, map[string]string{}))
			})
		}
	}
}

// nextFixedPort hands each fixedPortListener call its own port.
var nextFixedPort atomic.Int32

// fixedPortListener listens on a port below the ephemeral range that no other
// call in this process is given, so nothing else can take the port while its
// owner has it closed.
func fixedPortListener(t *testing.T) (net.Listener, string) {
	t.Helper()

	for port := 21000 + nextFixedPort.Add(1); port < 25000; port = 21000 + nextFixedPort.Add(1) {
		addr := "127.0.0.1:" + strconv.Itoa(int(port))

		listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", addr)
		if err == nil {
			return listener, addr
		}
	}

	t.Fatal("no free port in 21000-24999")

	return nil, ""
}

// redialRefusedBackend answers the first request on a keep-alive connection.
// It reads the second request on that connection, stops listening and then
// closes the connection without a response, so the transport's own replay of
// that request is refused at dial. reopen listens again on the same port and
// answers 200 "ok" from then on; the caller runs it once a dial was refused,
// since a port reopened on a timer could take the replay too.
func redialRefusedBackend(t *testing.T) (string, func()) {
	t.Helper()

	listener, addr := fixedPortListener(t)
	ctx := t.Context()

	var once sync.Once

	reopen := func() {
		once.Do(func() {
			reopened, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
			if err != nil {
				t.Errorf("reopen %s: %v", addr, err)

				return
			}

			context.AfterFunc(ctx, func() { _ = reopened.Close() })

			go func() {
				_ = http.Serve(reopened, http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
					_, _ = io.Copy(io.Discard, req.Body)
					_, _ = io.WriteString(writer, "ok")
				}))
			}()
		})
	}

	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}

		reader := bufio.NewReader(conn)

		for request := 1; ; request++ {
			req, err := http.ReadRequest(reader)
			if err != nil {
				_ = conn.Close()

				return
			}

			_, _ = io.Copy(io.Discard, req.Body)

			if request == 2 {
				_ = listener.Close()
				_ = conn.Close()

				return
			}

			_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
		}
	}()

	return "http://" + addr, reopen
}

// TestRetry_DialRefusedAfterTransportReplayIsRetried pins the boundary of the
// "connected" rule. The transport replays a request on a new connection only
// when nothing was sent on the dead one or the request is idempotent and has
// no body; if that new connection is refused, the replayed copy never went
// out, so the retry policy retries it. The first copy may have been
// processed, as here, which an idempotent request allows. A POST with a body
// is never replayed, so its lost connection stays unretried.
func TestRetry_DialRefusedAfterTransportReplayIsRetried(t *testing.T) {
	t.Parallel()

	tests := []struct {
		method      string
		body        string
		wantStatus  int
		wantRetries float64
	}{
		{method: http.MethodGet, wantStatus: http.StatusOK, wantRetries: 1},
		{method: http.MethodPost, body: "payload", wantStatus: http.StatusBadGateway},
	}

	for _, tt := range tests {
		t.Run(tt.method, func(t *testing.T) {
			t.Parallel()

			url, reopen := redialRefusedBackend(t)
			handler, reg := retryMetricsHandler(t,
				proxy.BackendRef{URL: url, Weight: 1, Protocol: proxy.BackendProtocolHTTP},
				&proxy.RouteRetry{Attempts: 1, Backoff: 500 * time.Millisecond})

			require.Equal(t, http.StatusOK, serve(handler, http.MethodGet, "").Code)

			ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
				ConnectDone: func(_, _ string, err error) {
					if err != nil {
						reopen()
					}
				},
			})

			var reader io.Reader
			if tt.body != "" {
				reader = strings.NewReader(tt.body)
			}

			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, tt.method, "http://app.example.com/", reader))

			assert.Equal(t, tt.wantStatus, rec.Code)
			assert.InDelta(t, tt.wantRetries, gatherValue(t, reg, retriesMetric, map[string]string{"reason": "dial"}), 0)
			// A wrongly retried POST is counted under the lost connection's
			// reason, not "dial", and still ends in 502.
			assert.InDelta(t, tt.wantRetries, gatherValue(t, reg, retriesMetric, map[string]string{}), 0)
		})
	}
}

// TestRetry_ConnectionLostOnceConnectedIsNotRetriedInTunnelMode runs the
// not-retried case through the tunnel's response writer, with the request
// shapes the edge forwards.
func TestRetry_ConnectionLostOnceConnectedIsNotRetriedInTunnelMode(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name          string
		contentLength int64
	}{
		{name: "stream closed with the headers", contentLength: 0},
		{name: "stream left open", contentLength: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			handler, reg := retryMetricsHandler(t,
				proxy.BackendRef{URL: hangUpBackend(t, resetAfterRequest), Weight: 1, Protocol: proxy.BackendProtocolHTTP},
				&proxy.RouteRetry{Attempts: 2})

			fake := newFakeCloudflaredRespWriter()
			t.Cleanup(func() {
				_ = fake.serverSide.Close()
				_ = fake.clientSide.Close()
			})

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://app.example.com/", io.NopCloser(strings.NewReader("")))
			req.ContentLength = tc.contentLength

			handler.ServeHTTP(fake, req)

			assert.Equal(t, http.StatusBadGateway, fake.Status())
			assert.Zero(t, gatherValue(t, reg, retriesMetric, map[string]string{}))
		})
	}
}
