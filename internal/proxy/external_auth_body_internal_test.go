package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stalledBody blocks every Read until Close, which interrupts it, as the
// request body of either tunnel transport does; it has no deadlines to honour.
type stalledBody struct {
	closed     chan struct{}
	closes     atomic.Int32
	readsEnded atomic.Int32
}

func newStalledBody() *stalledBody {
	return &stalledBody{closed: make(chan struct{})}
}

func (b *stalledBody) Read([]byte) (int, error) {
	defer b.readsEnded.Add(1)

	<-b.closed

	return 0, errStalledBodyClosed
}

var errStalledBodyClosed = errors.New("closed by handler")

func (b *stalledBody) Close() error {
	if b.closes.Add(1) == 1 {
		close(b.closed)
	}

	return nil
}

func TestReadBodyWithin(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		body string
		err  error
	}{
		{body: ""},
		{body: "abcd"},
		{body: "abcde", err: errBodyTooLarge},
	} {
		got, err := readBodyWithin(t.Context(), io.NopCloser(strings.NewReader(tt.body)), 4)
		if tt.err != nil {
			require.ErrorIs(t, err, tt.err)

			continue
		}

		require.NoError(t, err)
		assert.Equal(t, tt.body, string(got))
	}
}

// TestReadBodyWithin_StalledBodyIsClosedAndJoined pins that a body still
// arriving when the context ends is closed, and that the read has returned
// before the function does, so no goroutine is left behind.
func TestReadBodyWithin_StalledBodyIsClosedAndJoined(t *testing.T) {
	t.Parallel()

	body := newStalledBody()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	_, err := readBodyWithin(ctx, body, 1024)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, int32(1), body.closes.Load())
	assert.Equal(t, int32(1), body.readsEnded.Load())
}

func forwardingFilter(t *testing.T, url string, timeout time.Duration) (*externalAuthFilter, *prometheus.Registry) {
	t.Helper()

	factory := func(string, BackendProtocol, *BackendTLSConfig, time.Duration) http.RoundTripper {
		return http.DefaultTransport
	}
	filter, err := newExternalAuthFilter(&ExternalAuthConfig{URL: url, ForwardBodyMaxSize: 1024}, factory, timeout)
	require.NoError(t, err)

	reg := prometheus.NewRegistry()
	filter.metrics = NewMetrics(reg)

	return filter, reg
}

// TestExternalAuth_StalledBodyAnswers408 pins that a body the client does not
// finish within the filter's bound is answered 408 without calling the
// service, and is counted as refused, not as the service's failure.
func TestExternalAuth_StalledBodyAnswers408(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32

	service := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	t.Cleanup(service.Close)

	filter, _ := forwardingFilter(t, service.URL, 100*time.Millisecond)

	body := newStalledBody()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://app.example.com/", nil)
	req.Body, req.ContentLength = body, -1

	req, outcome := withExternalAuthOutcome(req)
	start := time.Now()
	resp := filter.ProcessRequest(req)

	require.NotNil(t, resp)

	defer resp.Body.Close()

	assert.Equal(t, http.StatusRequestTimeout, resp.StatusCode)
	assert.Less(t, time.Since(start), 2*time.Second)
	assert.Zero(t, calls.Load())
	assert.Equal(t, externalAuthRejected, outcome.value)
	assert.Equal(t, int32(1), body.readsEnded.Load())
}

// TestExternalAuth_UpgradeHeadersDoNotExemptABody pins that upgrade headers,
// which the client controls, never let a body past the filter: a WebSocket
// handshake reaches it without one, as the tunnel hands it over, and a request
// that carries a body is forwarded and limited like any other.
func TestExternalAuth_UpgradeHeadersDoNotExemptABody(t *testing.T) {
	t.Parallel()

	upgrade := func(method string, body io.Reader) *http.Request {
		req := httptest.NewRequestWithContext(t.Context(), method, "http://app.example.com/ws", body)
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")

		return req
	}

	for _, tt := range []struct {
		name   string
		req    *http.Request
		status int
		want   string
	}{
		{name: "handshake without a body", req: upgrade(http.MethodGet, nil)},
		{name: "body within maxSize", req: upgrade(http.MethodPost, strings.NewReader("0123456789")), want: "0123456789"},
		{name: "body past maxSize", req: upgrade(http.MethodPost, strings.NewReader(strings.Repeat("a", 1025))), status: http.StatusRequestEntityTooLarge},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var seen atomic.Value

			service := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				seen.Store(string(body))
			}))
			t.Cleanup(service.Close)

			filter, _ := forwardingFilter(t, service.URL, time.Second)

			resp := filter.ProcessRequest(tt.req)
			if resp != nil {
				defer resp.Body.Close()
			}

			if tt.status != 0 {
				require.NotNil(t, resp)
				assert.Equal(t, tt.status, resp.StatusCode)
				assert.Nil(t, seen.Load(), "the service must not be called")

				return
			}

			assert.Nil(t, resp)
			assert.Equal(t, tt.want, seen.Load())
		})
	}
}

func TestExternalAuth_RefusalsCountAsRejected(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32

	service := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	t.Cleanup(service.Close)

	filter, reg := forwardingFilter(t, service.URL, time.Second)

	large := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://app.example.com/", strings.NewReader(strings.Repeat("a", 1025)))
	grpc := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://app.example.com/pkg.S/M", strings.NewReader("x"))
	grpc.Header.Set("Content-Type", "application/grpc")

	for _, req := range []*http.Request{large, grpc} {
		resp := filter.ProcessRequest(req)
		require.NotNil(t, resp)
		_ = resp.Body.Close()
	}

	assert.Zero(t, calls.Load())

	families, err := reg.Gather()
	require.NoError(t, err)

	counts := map[string]float64{}

	for _, family := range families {
		if family.GetName() != "cftunnel_proxy_external_auth_total" {
			continue
		}

		for _, metric := range family.GetMetric() {
			counts[metric.GetLabel()[0].GetValue()] = metric.GetCounter().GetValue()
		}
	}

	assert.Equal(t, map[string]float64{externalAuthAllowed: 0, externalAuthDenied: 0, externalAuthError: 0, externalAuthRejected: 2}, counts)
}

var errBrokenBody = errors.New("connection reset")

type brokenBody struct{}

func (brokenBody) Read([]byte) (int, error) { return 0, errBrokenBody }
func (brokenBody) Close() error             { return nil }

// TestExternalAuth_BodyFailures pins the two other ends of a body read: one
// that fails is answered 400 and counted as refused, and one cut short by the
// client going away is answered like a failure and counted under nothing.
func TestExternalAuth_BodyFailures(t *testing.T) {
	t.Parallel()

	t.Run("unreadable", func(t *testing.T) {
		t.Parallel()

		calls, url := countingService(t)
		filter, _ := forwardingFilter(t, url, time.Second)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://app.example.com/", nil)
		req.Body, req.ContentLength = brokenBody{}, -1

		req, outcome := withExternalAuthOutcome(req)
		resp := filter.ProcessRequest(req)
		require.NotNil(t, resp)

		defer resp.Body.Close()

		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		assert.Equal(t, externalAuthRejected, outcome.value)
		assert.Zero(t, calls.Load())
	})

	t.Run("client gone", func(t *testing.T) {
		t.Parallel()

		calls, url := countingService(t)
		filter, _ := forwardingFilter(t, url, 5*time.Second)
		ctx, cancel := context.WithCancel(t.Context())
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "http://app.example.com/", nil)
		req.Body, req.ContentLength = newStalledBody(), -1

		req, outcome := withExternalAuthOutcome(req)

		time.AfterFunc(50*time.Millisecond, cancel)

		resp := filter.ProcessRequest(req)
		require.NotNil(t, resp)

		defer resp.Body.Close()

		assert.Equal(t, http.StatusForbidden, resp.StatusCode)
		assert.Empty(t, outcome.value)
		assert.Zero(t, calls.Load())
	})
}

func countingService(t *testing.T) (*atomic.Int32, string) {
	t.Helper()

	calls := &atomic.Int32{}
	service := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	t.Cleanup(service.Close)

	return calls, service.URL
}
