package proxy_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
)

func forwardingAuth(url string, maxSize int64) proxy.RouteFilter {
	return proxy.RouteFilter{
		Type:         proxy.FilterExternalAuthForwardBody,
		ExternalAuth: &proxy.ExternalAuthConfig{URL: url, ForwardBodyMaxSize: maxSize},
	}
}

// bodyRequest is a POST carrying body; with unknownLength it has no declared
// length, as the edge hands most bodies to the proxy.
func bodyRequest(body string, unknownLength bool) *http.Request {
	req := guardedRequest(http.MethodPost, "/", strings.NewReader(body))
	if unknownLength {
		req.ContentLength = -1
		req.Body = io.NopCloser(strings.NewReader(body))
	}

	return req
}

// writerResult is one request served through one response writer.
type writerResult struct {
	writer string
	status int
	header http.Header
}

func serveThroughWriters(handler http.Handler, newReq func() *http.Request) []writerResult {
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, newReq())

	results := make([]writerResult, 0, 1+len(tunnelWriterModes))
	results = append(results, writerResult{writer: "httptest", status: recorder.Code, header: recorder.Header()})

	for _, mode := range tunnelWriterModes {
		fake := mode.new()
		handler.ServeHTTP(fake, newReq())
		results = append(results, writerResult{writer: mode.name, status: fake.Status(), header: fake.Header()})
	}

	return results
}

// TestExternalAuth_ForwardBodyUpToMaxSize pins the forwardBody rule: a body
// of at most maxSize bytes reaches the service with its exact Content-Length
// and then the backend whole, and a larger one is answered 413 with neither
// called.
func TestExternalAuth_ForwardBodyUpToMaxSize(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		size   int
		status int
	}{
		{size: 1023, status: http.StatusOK},
		{size: 1024, status: http.StatusOK},
		{size: 1025, status: http.StatusRequestEntityTooLarge},
	} {
		for _, unknownLength := range []bool{false, true} {
			t.Run(strconv.Itoa(tt.size)+map[bool]string{false: " declared", true: " undeclared"}[unknownLength], func(t *testing.T) {
				t.Parallel()

				auth := newRecordingServer(t, respondStatus(http.StatusOK))
				backend := newRecordingServer(t, respondStatus(http.StatusOK))
				handler := newHandlerWith(t, authConfig([]proxy.RouteFilter{forwardingAuth(auth.server.URL, 1024)},
					backendRule(nil, backend.server.URL)))

				body := strings.Repeat("a", tt.size)
				results := serveThroughWriters(handler, func() *http.Request { return bodyRequest(body, unknownLength) })

				for _, result := range results {
					assert.Equal(t, tt.status, result.status, result.writer)
				}

				if tt.status != http.StatusOK {
					assert.Zero(t, auth.count())
					assert.Zero(t, backend.count())

					return
				}

				require.Equal(t, len(results), auth.count())
				require.Equal(t, len(results), backend.count())

				for idx := range results {
					assert.Equal(t, body, auth.body(idx))
					assert.Equal(t, int64(tt.size), auth.request(idx).ContentLength)
					assert.Equal(t, body, backend.body(idx))
				}
			})
		}
	}
}

func TestExternalAuth_ForwardBodyWithoutABody(t *testing.T) {
	t.Parallel()

	for _, method := range []string{http.MethodGet, http.MethodPost} {
		auth := newRecordingServer(t, respondStatus(http.StatusOK))
		backend := newRecordingServer(t, respondStatus(http.StatusOK))
		handler := newHandlerWith(t, authConfig([]proxy.RouteFilter{forwardingAuth(auth.server.URL, 1024)},
			backendRule(nil, backend.server.URL)))

		require.Equal(t, http.StatusOK, do(handler, guardedRequest(method, "/", nil)).Code, method)
		assert.Empty(t, auth.body(0), method)
		assert.Equal(t, 1, backend.count(), method)
	}
}

// TestExternalAuth_ForwardBodyRefusesGRPC pins that a gRPC request on a
// filter that forwards the body is refused without calling the service: its
// body is a stream, and authorizing without it would weaken the policy.
func TestExternalAuth_ForwardBodyRefusesGRPC(t *testing.T) {
	t.Parallel()

	auth := newRecordingServer(t, respondStatus(http.StatusOK))
	backend := newRecordingServer(t, respondStatus(http.StatusOK))
	handler := newHandlerWith(t, authConfig([]proxy.RouteFilter{forwardingAuth(auth.server.URL, 1024)},
		backendRule(nil, backend.server.URL)))

	for _, result := range serveThroughWriters(handler, func() *http.Request {
		req := guardedRequest(http.MethodPost, "/pkg.Service/Method", strings.NewReader("\x00\x00\x00\x00\x00"))
		req.Header.Set("Content-Type", "application/grpc")

		return req
	}) {
		assert.Equal(t, http.StatusOK, result.status, result.writer)
		assert.Equal(t, "7", grpcStatusOf(result.header), result.writer)
	}

	assert.Zero(t, auth.count())
	assert.Zero(t, backend.count())
}

func grpcStatusOf(header http.Header) string {
	if status := header.Get("Grpc-Status"); status != "" {
		return status
	}

	return header.Get(http.TrailerPrefix + "Grpc-Status")
}

// TestExternalAuth_ForwardedBodyMeetsMirrorAndRetry pins that the buffered
// body reaches every leg whole: a mirror listed before or after the filter,
// and each attempt of a retried backend.
func TestExternalAuth_ForwardedBodyMeetsMirrorAndRetry(t *testing.T) {
	t.Parallel()

	for _, mirrorFirst := range []bool{false, true} {
		auth := newRecordingServer(t, respondStatus(http.StatusOK))
		mirror := newRecordingServer(t, respondStatus(http.StatusOK))

		var attempts sync.Mutex

		first := true
		backend := newRecordingServer(t, func(w http.ResponseWriter, _ *http.Request) {
			attempts.Lock()
			defer attempts.Unlock()

			if first {
				first = false
				w.WriteHeader(http.StatusServiceUnavailable)

				return
			}

			w.WriteHeader(http.StatusOK)
		})

		mirroring := proxy.RouteFilter{Type: proxy.FilterRequestMirror, RequestMirror: &proxy.MirrorConfig{BackendURL: mirror.server.URL}}
		chain := []proxy.RouteFilter{forwardingAuth(auth.server.URL, 1024), mirroring}

		if mirrorFirst {
			chain = []proxy.RouteFilter{mirroring, forwardingAuth(auth.server.URL, 1024)}
		}

		rule := backendRule(nil, backend.server.URL)
		rule.Retry = &proxy.RouteRetry{Codes: []int{http.StatusServiceUnavailable}, Attempts: 1}

		handler := newHandlerWith(t, authConfig(chain, rule))

		require.Equal(t, http.StatusOK, do(handler, bodyRequest("payload", true)).Code)
		assert.Equal(t, "payload", auth.body(0))
		require.Equal(t, 2, backend.count())
		assert.Equal(t, "payload", backend.body(0))
		assert.Equal(t, "payload", backend.body(1))

		assert.Eventually(t, func() bool { return mirror.count() == 1 }, 5*time.Second, 10*time.Millisecond)
		assert.Equal(t, "payload", mirror.body(0))
	}
}

// TestListenerChain_ForwardedBodyReachesBothFilters pins that a listener's
// filter and a rule's filter that both forward the body see it whole, and so
// does the backend.
func TestListenerChain_ForwardedBodyReachesBothFilters(t *testing.T) {
	t.Parallel()

	listenerAuth := newRecordingServer(t, respondStatus(http.StatusOK))
	ruleAuth := newRecordingServer(t, respondStatus(http.StatusOK))
	backend := newRecordingServer(t, respondStatus(http.StatusOK))

	rule := guardedRule(guardedListener, backend.server.URL)
	rule.Filters = []proxy.RouteFilter{forwardingAuth(ruleAuth.server.URL, 64)}
	handler := newHandlerWith(t, chainConfig([]proxy.ListenerChain{chainOn(guardedListener, forwardingAuth(listenerAuth.server.URL, 64))}, rule))

	for _, result := range serveThroughWriters(handler, func() *http.Request { return bodyRequest("payload", true) }) {
		assert.Equal(t, http.StatusOK, result.status, result.writer)
	}

	for idx := range backend.count() {
		assert.Equal(t, "payload", listenerAuth.body(idx))
		assert.Equal(t, "payload", ruleAuth.body(idx))
		assert.Equal(t, "payload", backend.body(idx))
	}

	assert.Equal(t, 1+len(tunnelWriterModes), backend.count())
}

// TestExternalAuth_ForwardBodyConfigThatCannotRunFailsClosed covers a
// document whose body limit the proxy cannot honour: the rule answers 500.
func TestExternalAuth_ForwardBodyConfigThatCannotRunFailsClosed(t *testing.T) {
	t.Parallel()

	for name, filter := range map[string]proxy.RouteFilter{
		"no limit":            forwardingAuth("http://authz:9000", 0),
		"limit past 64 KiB":   forwardingAuth("http://authz:9000", 65537),
		"limit on plain type": {Type: proxy.FilterExternalAuth, ExternalAuth: &proxy.ExternalAuthConfig{URL: "http://authz:9000", ForwardBodyMaxSize: 64}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			backend := newRecordingServer(t, respondStatus(http.StatusOK))
			handler := newHandlerWith(t, authConfig([]proxy.RouteFilter{filter}, backendRule(nil, backend.server.URL)))

			assert.Equal(t, http.StatusInternalServerError, do(handler, bodyRequest("x", false)).Code)
			assert.Zero(t, backend.count())
		})
	}
}

// TestExternalAuth_StalledBodyThroughTheTunnel covers a body the client never
// finishes on the tunnel's response writers: the request is answered 408
// within the filter's bound, the service is not called, and the stalled read
// is interrupted by closing the body, which has no deadline to rely on.
func TestExternalAuth_StalledBodyThroughTheTunnel(t *testing.T) {
	t.Parallel()

	auth := newRecordingServer(t, respondStatus(http.StatusOK))
	backend := newRecordingServer(t, respondStatus(http.StatusOK))
	handler := newHandlerWith(t, authConfig([]proxy.RouteFilter{forwardingAuth(auth.server.URL, 1024)},
		backendRule(nil, backend.server.URL)))

	for _, mode := range tunnelWriterModes {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()

			reader, writer := io.Pipe()
			t.Cleanup(func() { _ = writer.Close() })

			req := guardedRequest(http.MethodPost, "/", nil)
			req.Body, req.ContentLength = reader, -1

			fake := mode.new()
			start := time.Now()
			handler.ServeHTTP(fake, req)

			assert.Equal(t, http.StatusRequestTimeout, fake.Status())
			assert.Less(t, time.Since(start), 10*time.Second)

			_, err := writer.Write([]byte("late"))
			require.ErrorIs(t, err, io.ErrClosedPipe, "the stalled body must have been closed")
		})
	}

	assert.Zero(t, auth.count())
	assert.Zero(t, backend.count())
}
