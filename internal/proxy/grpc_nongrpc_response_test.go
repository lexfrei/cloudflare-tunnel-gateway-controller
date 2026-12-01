package proxy_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
)

// newGRPCRouteHandler serves grpcUnavailableHost from one h2c backend, the
// shape a GRPCRoute backendRef converts to.
func newGRPCRouteHandler(t *testing.T, backendURL string, retry *proxy.RouteRetry, opts ...proxy.HandlerOption) *proxy.Handler {
	t.Helper()

	router := proxy.NewRouter()
	handler := proxy.NewHandler(router, opts...)
	router.SetHandler(handler)

	require.NoError(t, router.UpdateConfig(&proxy.Config{
		Version: 1,
		Rules: []proxy.RouteRule{{
			Hostnames: []string{grpcUnavailableHost},
			Matches:   []proxy.RouteMatch{{Path: &proxy.PathMatch{Type: proxy.PathMatchPathPrefix, Value: "/"}}},
			Timeouts:  &proxy.RouteTimeouts{Request: 5 * time.Second},
			Retry:     retry,
			Backends:  []proxy.BackendRef{{URL: backendURL, Weight: 1, Protocol: proxy.BackendProtocolH2C}},
		}},
	}))

	return handler
}

func newGRPCCall(t *testing.T) *http.Request {
	t.Helper()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
		"http://"+grpcUnavailableHost+"/pkg.Service/Method", http.NoBody)
	req.ProtoMajor, req.ProtoMinor, req.Proto = 2, 0, "HTTP/2.0"
	req.Header.Set("Content-Type", "application/grpc")
	req.Header.Set("TE", "trailers")

	return req
}

// fakeGRPCField reads a gRPC status field from the tunnel fake, wherever the
// handler put it: a header, an announced trailer, or a TrailerPrefix trailer.
// The trailer bridge forwards all three.
func fakeGRPCField(fake *fakeCloudflaredRespWriter, name string) string {
	if v := fake.Header().Get(name); v != "" {
		return v
	}

	return fake.Header().Get(http.TrailerPrefix + name)
}

// callStandalone calls handler with a real grpc-go client over the standalone
// HTTP/2 server.
func callStandalone(t *testing.T, handler http.Handler) *status.Status {
	t.Helper()

	srv := httptest.NewUnstartedServer(handler)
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

func newPlainBackend(t *testing.T, code int) *httptest.Server {
	t.Helper()

	return newH2COnlyBackend(t, http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
		writer.WriteHeader(code)
		_, _ = writer.Write([]byte("not a gRPC server"))
	}))
}

// httpToGRPCRows is the table of
// https://github.com/grpc/grpc/blob/72a06098a22567a5229a0586e35d1bb7ef70b43f/doc/http-grpc-status-mapping.md
// plus samples of its "all other codes" row.
var httpToGRPCRows = []struct {
	http int
	grpc codes.Code
}{
	{http.StatusBadRequest, codes.Internal},
	{http.StatusUnauthorized, codes.Unauthenticated},
	{http.StatusForbidden, codes.PermissionDenied},
	{http.StatusNotFound, codes.Unimplemented},
	{http.StatusTooManyRequests, codes.Unavailable},
	{http.StatusBadGateway, codes.Unavailable},
	{http.StatusServiceUnavailable, codes.Unavailable},
	{http.StatusGatewayTimeout, codes.Unavailable},
	{http.StatusOK, codes.Unknown},
	{http.StatusFound, codes.Unknown},
	{http.StatusTeapot, codes.Unknown},
	{http.StatusInternalServerError, codes.Unknown},
}

func TestNonGRPCBackendResponse_MappedToGRPCStatus_TunnelWriter(t *testing.T) {
	t.Parallel()

	for _, row := range httpToGRPCRows {
		for _, mode := range tunnelWriterModes {
			t.Run(strconv.Itoa(row.http)+"/"+mode.name, func(t *testing.T) {
				t.Parallel()

				backend := newPlainBackend(t, row.http)
				fake := mode.new()

				newGRPCRouteHandler(t, backend.URL, nil).ServeHTTP(fake, newGRPCCall(t))

				assert.Equal(t, http.StatusOK, fake.Status())
				assert.Equal(t, "application/grpc", fake.Header().Get("Content-Type"))
				assert.Equal(t, strconv.Itoa(int(row.grpc)), fakeGRPCField(fake, "Grpc-Status"))
				assert.Contains(t, fakeGRPCField(fake, "Grpc-Message"), strconv.Itoa(row.http))
				assert.Empty(t, fake.Body(), "the backend's non-gRPC body must not be forwarded")
			})
		}
	}
}

func TestNonGRPCBackendResponse_MappedToGRPCStatus_Standalone(t *testing.T) {
	t.Parallel()

	for _, row := range httpToGRPCRows {
		t.Run(strconv.Itoa(row.http), func(t *testing.T) {
			t.Parallel()

			backend := newPlainBackend(t, row.http)

			st := callStandalone(t, newGRPCRouteHandler(t, backend.URL, nil))

			require.Equalf(t, row.grpc, st.Code(), "got: %v", st)
			// grpc-go maps a bare HTTP status on its own; this message tells
			// that fallback apart from the proxy's grpc-status.
			assert.NotContains(t, st.Message(), "unexpected HTTP status code")
			assert.Contains(t, st.Message(), strconv.Itoa(row.http))
		})
	}
}

// grpcPassthroughCases are genuine gRPC responses; each must reach the client
// exactly as the backend sent it.
var grpcPassthroughCases = map[string]struct {
	handler    http.HandlerFunc
	wantBody   []byte
	wantStatus string
}{
	"unary success": {
		handler: func(writer http.ResponseWriter, _ *http.Request) {
			writer.Header().Set("Content-Type", "application/grpc")
			writer.Header().Set("Trailer", "Grpc-Status")
			writer.WriteHeader(http.StatusOK)
			_, _ = writer.Write([]byte{0, 0, 0, 0, 2, 'h', 'i'})
			writer.Header().Set("Grpc-Status", "0")
		},
		wantBody:   []byte{0, 0, 0, 0, 2, 'h', 'i'},
		wantStatus: "0",
	},
	"unary error": {
		handler: func(writer http.ResponseWriter, _ *http.Request) {
			writer.Header().Set("Content-Type", "application/grpc+proto")
			writer.Header().Set("Trailer", "Grpc-Status, Grpc-Message")
			writer.WriteHeader(http.StatusOK)
			writer.Header().Set("Grpc-Status", "5")
			writer.Header().Set("Grpc-Message", "not found")
		},
		wantBody:   []byte{},
		wantStatus: "5",
	},
	"server streaming with a mid-stream error": {
		handler: func(writer http.ResponseWriter, _ *http.Request) {
			writer.Header().Set("Content-Type", "application/grpc")
			writer.Header().Set("Trailer", "Grpc-Status, Grpc-Message")
			writer.WriteHeader(http.StatusOK)

			for _, msg := range []byte{'a', 'b'} {
				_, _ = writer.Write([]byte{0, 0, 0, 0, 1, msg})
				_ = http.NewResponseController(writer).Flush()
			}

			writer.Header().Set("Grpc-Status", "13")
			writer.Header().Set("Grpc-Message", "stream broke")
		},
		wantBody:   []byte{0, 0, 0, 0, 1, 'a', 0, 0, 0, 0, 1, 'b'},
		wantStatus: "13",
	},
	"trailers-only": {
		handler: func(writer http.ResponseWriter, _ *http.Request) {
			writer.Header().Set("Content-Type", "application/grpc")
			writer.Header().Set("Grpc-Status", "7")
			writer.Header().Set("Grpc-Message", "denied")
			writer.WriteHeader(http.StatusOK)
		},
		wantBody:   []byte{},
		wantStatus: "7",
	},
	// The mapping document: "If grpc-status was provided, it must be used."
	"grpc-status in headers of a non-gRPC content type": {
		handler: func(writer http.ResponseWriter, _ *http.Request) {
			writer.Header().Set("Content-Type", "text/plain")
			writer.Header().Set("Grpc-Status", "14")
			writer.WriteHeader(http.StatusServiceUnavailable)
		},
		wantBody:   []byte{},
		wantStatus: "14",
	},
}

func TestGRPCBackendResponse_PassesThrough_TunnelWriter(t *testing.T) {
	t.Parallel()

	for name, tc := range grpcPassthroughCases {
		for _, mode := range tunnelWriterModes {
			t.Run(name+"/"+mode.name, func(t *testing.T) {
				t.Parallel()

				sent := httptest.NewRecorder()
				tc.handler(sent, newGRPCCall(t))

				backend := newH2COnlyBackend(t, tc.handler)
				fake := mode.new()

				newGRPCRouteHandler(t, backend.URL, nil).ServeHTTP(fake, newGRPCCall(t))

				assert.Equal(t, sent.Header().Get("Content-Type"), fake.Header().Get("Content-Type"))
				assert.True(t, bytes.Equal(tc.wantBody, fake.Body()), "body: got %v", fake.Body())
				assert.Equal(t, tc.wantStatus, fakeGRPCField(fake, "Grpc-Status"))
			})
		}
	}
}

// TestNonGRPCBackendResponse_BodyNotRead pins that the decision is taken on
// headers: a backend streaming an endless non-gRPC body must not hold the
// call open.
func TestNonGRPCBackendResponse_BodyNotRead(t *testing.T) {
	t.Parallel()

	backend := newH2COnlyBackend(t, http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		writer.Header().Set("Content-Type", "text/html")
		writer.WriteHeader(http.StatusNotFound)

		chunk := bytes.Repeat([]byte("x"), 32<<10)

		for req.Context().Err() == nil {
			_, err := writer.Write(chunk)
			if err != nil {
				return
			}

			_ = http.NewResponseController(writer).Flush()
		}
	}))

	fake := newFakeCloudflaredRespWriter()
	done := make(chan struct{})

	go func() {
		defer close(done)

		newGRPCRouteHandler(t, backend.URL, nil).ServeHTTP(fake, newGRPCCall(t))
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the handler kept reading the non-gRPC body")
	}

	assert.Equal(t, strconv.Itoa(int(codes.Unimplemented)), fakeGRPCField(fake, "Grpc-Status"))
	assert.Empty(t, fake.Body())
}

// TestNonGRPCBackendResponse_StalledBodyNotAwaited covers a short body that
// stays open: waiting for more of it would hold the call until the backend
// gives up.
func TestNonGRPCBackendResponse_StalledBodyNotAwaited(t *testing.T) {
	t.Parallel()

	backend := newH2COnlyBackend(t, http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		writer.Header().Set("Content-Type", "text/html")
		writer.WriteHeader(http.StatusNotFound)
		_, _ = writer.Write([]byte("<html"))
		_ = http.NewResponseController(writer).Flush()

		<-req.Context().Done()
	}))

	fake := newFakeCloudflaredRespWriter()
	done := make(chan struct{})

	go func() {
		defer close(done)

		newGRPCRouteHandler(t, backend.URL, nil).ServeHTTP(fake, newGRPCCall(t))
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("the handler waited on a stalled non-gRPC body")
	}

	assert.Equal(t, strconv.Itoa(int(codes.Unimplemented)), fakeGRPCField(fake, "Grpc-Status"))
}

// countingPlainBackend answers 503 until the request count passes failures,
// then a gRPC OK.
func countingPlainBackend(t *testing.T, failures int64, count *atomic.Int64) *httptest.Server {
	t.Helper()

	return newH2COnlyBackend(t, http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		if count.Add(1) <= failures {
			writer.Header().Set("Content-Type", "text/plain")
			writer.WriteHeader(http.StatusServiceUnavailable)

			return
		}

		writer.Header().Set("Content-Type", "application/grpc")
		writer.Header().Set("Grpc-Status", "0")
		writer.WriteHeader(http.StatusOK)
	}))
}

func TestNonGRPCBackendResponse_RetryCodesSeeBackendStatus(t *testing.T) {
	t.Parallel()

	retry := &proxy.RouteRetry{Codes: []int{http.StatusServiceUnavailable}, Attempts: 2, Backoff: 10 * time.Millisecond}

	t.Run("retried until the backend answers gRPC", func(t *testing.T) {
		t.Parallel()

		var count atomic.Int64

		backend := countingPlainBackend(t, 2, &count)
		fake := newFakeCloudflaredRespWriter()

		newGRPCRouteHandler(t, backend.URL, retry).ServeHTTP(fake, newGRPCCall(t))

		assert.Equal(t, "0", fakeGRPCField(fake, "Grpc-Status"))
	})

	t.Run("exhausted retries end as the mapped status", func(t *testing.T) {
		t.Parallel()

		var count atomic.Int64

		backend := countingPlainBackend(t, 100, &count)
		fake := newFakeCloudflaredRespWriter()

		newGRPCRouteHandler(t, backend.URL, retry).ServeHTTP(fake, newGRPCCall(t))

		assert.Equal(t, strconv.Itoa(int(codes.Unavailable)), fakeGRPCField(fake, "Grpc-Status"))
		assert.Eventually(t, func() bool { return count.Load() == 3 }, 2*time.Second, 10*time.Millisecond)
	})

	t.Run("a code outside retry.codes is not retried", func(t *testing.T) {
		t.Parallel()

		var count atomic.Int64

		backend := newH2COnlyBackend(t, http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			count.Add(1)
			writer.WriteHeader(http.StatusNotFound)
		}))
		fake := newFakeCloudflaredRespWriter()

		newGRPCRouteHandler(t, backend.URL, retry).ServeHTTP(fake, newGRPCCall(t))

		assert.Equal(t, strconv.Itoa(int(codes.Unimplemented)), fakeGRPCField(fake, "Grpc-Status"))
		assert.Never(t, func() bool { return count.Load() > 1 }, 200*time.Millisecond, 10*time.Millisecond)
	})
}

// syncBuffer is a bytes.Buffer safe for the access logger's writes.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p) //nolint:wrapcheck // bytes.Buffer never fails
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

func TestNonGRPCBackendResponse_ObservabilityRecordsBackendStatus(t *testing.T) {
	t.Parallel()

	backend := newPlainBackend(t, http.StatusNotFound)

	reg := prometheus.NewRegistry()
	logs := &syncBuffer{}
	handler := newGRPCRouteHandler(t, backend.URL, nil,
		proxy.WithMetrics(proxy.NewMetrics(reg)),
		proxy.WithAccessLog(slog.New(slog.NewJSONHandler(logs, nil)), 1.0))

	fake := newFakeCloudflaredRespWriter()
	handler.ServeHTTP(fake, newGRPCCall(t))

	require.Equal(t, strconv.Itoa(int(codes.Unimplemented)), fakeGRPCField(fake, "Grpc-Status"))
	assert.InDelta(t, 1.0, gatherValue(t, reg, "cftunnel_proxy_requests_total",
		map[string]string{"hostname": grpcUnavailableHost, "status_class": "4xx"}), 0.001)
	assert.InDelta(t, 0.0, gatherValue(t, reg, "cftunnel_proxy_backend_errors_total", nil), 0.001,
		"a backend that answered is not a backend transport error")
	assert.Contains(t, logs.String(), `"status":404`)
}

// gRPC-Web carries its status in the response body, so a browser client
// cannot read a trailer; it maps a relayed HTTP status itself.
func TestGRPCWebRequest_NonGRPCResponseRelayedAsIs(t *testing.T) {
	t.Parallel()

	for _, contentType := range []string{"application/grpc-web", "application/grpc-web+proto", "application/grpc-web-text"} {
		t.Run(contentType, func(t *testing.T) {
			t.Parallel()

			backend := newPlainBackend(t, http.StatusNotFound)
			fake := newFakeCloudflaredRespWriter()
			req := newGRPCCall(t)
			req.Header.Set("Content-Type", contentType)

			newGRPCRouteHandler(t, backend.URL, nil).ServeHTTP(fake, req)

			assert.Equal(t, http.StatusNotFound, fake.Status())
			assert.Empty(t, fakeGRPCField(fake, "Grpc-Status"))
		})
	}
}

func TestGRPCWebRequest_UnavailableBackendGetsHTTPStatus(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
		"http://"+grpcUnavailableHost+"/pkg.Service/Method", nil)
	req.Header.Set("Content-Type", "application/grpc-web+proto")

	rec := httptest.NewRecorder()
	newUnservableGRPCHandler(t, unservableGRPCConfigs()["backend unavailable"]).ServeHTTP(rec, req)

	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Empty(t, rec.Header().Get(http.TrailerPrefix+"Grpc-Status"))
}

func TestGRPCContentTypeVariants_StillGRPC(t *testing.T) {
	t.Parallel()

	for _, contentType := range []string{"application/grpc", "application/grpc+proto", "application/grpc; charset=utf-8"} {
		t.Run(contentType, func(t *testing.T) {
			t.Parallel()

			backend := newPlainBackend(t, http.StatusNotFound)
			fake := newFakeCloudflaredRespWriter()
			req := newGRPCCall(t)
			req.Header.Set("Content-Type", contentType)

			newGRPCRouteHandler(t, backend.URL, nil).ServeHTTP(fake, req)

			assert.Equal(t, strconv.Itoa(int(codes.Unimplemented)), fakeGRPCField(fake, "Grpc-Status"))
		})
	}
}

func TestGRPCWebRequest_UnmatchedRouteGets404(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://unknown.example.com/pkg.Service/Method", nil)
	req.Header.Set("Content-Type", "application/grpc-web+proto")

	rec := httptest.NewRecorder()
	newUnservableGRPCHandler(t, unservableGRPCConfigs()["backend unavailable"]).ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Empty(t, rec.Header().Get(http.TrailerPrefix+"Grpc-Status"))
}
