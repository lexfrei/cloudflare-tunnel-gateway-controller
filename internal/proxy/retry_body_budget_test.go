package proxy_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/testnet"
)

// failingFirstBackend answers 502 to its first request and 200 after, and
// records every body it read whole and its declared length.
type failingFirstBackend struct {
	server  *httptest.Server
	hits    atomic.Int32
	mu      sync.Mutex
	bodies  []string
	lengths []int64
}

func newFailingFirstBackend(t *testing.T) *failingFirstBackend {
	t.Helper()

	backend := &failingFirstBackend{}
	backend.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err == nil {
			backend.mu.Lock()
			backend.bodies = append(backend.bodies, string(data))
			backend.lengths = append(backend.lengths, r.ContentLength)
			backend.mu.Unlock()
		}

		if backend.hits.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	t.Cleanup(backend.server.Close)

	return backend
}

func (b *failingFirstBackend) seen() ([]string, []int64) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return append([]string(nil), b.bodies...), append([]int64(nil), b.lengths...)
}

// TestRetry_FastSmallBodyIsReplayedWithItsLength pins the replay of a small
// body that arrives in time: every attempt carries it byte for byte with the
// declared length, on the tunnel's writers as well.
func TestRetry_FastSmallBodyIsReplayedWithItsLength(t *testing.T) {
	t.Parallel()

	for _, mode := range tunnelWriterModes {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()

			backend := newFailingFirstBackend(t)
			handler := retryHandler(t, backend.server.URL, &proxy.RouteRetry{Codes: []int{502}, Attempts: 1}, nil)

			fake := mode.new()
			handler.ServeHTTP(fake, guardedRequest(http.MethodPost, "/", strings.NewReader("payload")))

			assert.Equal(t, http.StatusOK, fake.Status())

			bodies, lengths := backend.seen()
			assert.Equal(t, []string{"payload", "payload"}, bodies)
			assert.Equal(t, []int64{7, 7}, lengths)
		})
	}
}

// TestRetry_SlowSmallBodyIsSentOnceWithoutReplay pins the bound on buffering a
// body for replay: one that has not arrived within the budget goes to the
// backend whole, once, and the request is not retried, which the retry
// metric does not count.
func TestRetry_SlowSmallBodyIsSentOnceWithoutReplay(t *testing.T) {
	t.Parallel()

	for _, mode := range tunnelWriterModes {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()

			backend := newFailingFirstBackend(t)
			reg := prometheus.NewRegistry()
			handler := retryHandler(t, backend.server.URL, &proxy.RouteRetry{Codes: []int{502}, Attempts: 1}, nil,
				proxy.WithMetrics(proxy.NewMetrics(reg)), proxy.WithBodyBufferBudgetForTest(100*time.Millisecond))

			req := guardedRequest(http.MethodPost, "/", nil)
			req.Body, req.ContentLength = slowUpload("head-", "tail", 500*time.Millisecond), int64(len("head-tail"))

			fake := mode.new()
			handler.ServeHTTP(fake, req)

			assert.Equal(t, http.StatusBadGateway, fake.Status(), "the first answer stands: the body could not be resent")

			bodies, lengths := backend.seen()
			assert.Equal(t, []string{"head-tail"}, bodies)
			assert.Equal(t, []int64{9}, lengths)
			assert.Equal(t, int32(1), backend.hits.Load())
			assert.Zero(t, retriesCounted(t, reg))
		})
	}
}

type failingAfterBody struct {
	sent bool
}

func (b *failingAfterBody) Read(payload []byte) (int, error) {
	if b.sent {
		return 0, errUploadCut
	}

	b.sent = true

	return copy(payload, "part"), nil
}

func (*failingAfterBody) Close() error { return nil }

// TestRetry_CutUploadIsNotSentAsWhole pins that a body whose read fails while
// it is buffered for replay never reaches the backend as the part read.
func TestRetry_CutUploadIsNotSentAsWhole(t *testing.T) {
	t.Parallel()

	backend := newFailingFirstBackend(t)
	handler := retryHandler(t, backend.server.URL, &proxy.RouteRetry{Codes: []int{502}, Attempts: 1}, nil)

	for _, result := range serveThroughWriters(handler, func() *http.Request {
		req := guardedRequest(http.MethodPost, "/", nil)
		req.Body, req.ContentLength = &failingAfterBody{}, 10

		return req
	}) {
		assert.Equal(t, http.StatusBadGateway, result.status, result.writer)
	}

	bodies, _ := backend.seen()
	assert.Empty(t, bodies)
	assert.Zero(t, backend.hits.Load())
}

// TestRetry_BufferedBodiesShareOneNetworkRead pins that a body an earlier
// filter already buffered is replayed from memory: the network body is read
// once, by the first buffer.
func TestRetry_BufferedBodiesShareOneNetworkRead(t *testing.T) {
	t.Parallel()

	auth := newRecordingServer(t, respondStatus(http.StatusOK))
	mirror := newRecordingServer(t, respondStatus(http.StatusOK))
	backend := newFailingFirstBackend(t)

	rule := backendRule(nil, backend.server.URL)
	rule.Retry = &proxy.RouteRetry{Codes: []int{502}, Attempts: 1}
	rule.Filters = []proxy.RouteFilter{
		{Type: proxy.FilterRequestMirror, RequestMirror: &proxy.MirrorConfig{BackendURL: mirror.server.URL}},
		forwardingAuth(auth.server.URL, 1024),
	}
	handler := newHandlerWith(t, authConfig(nil, rule))

	var sources []*countingSource

	for _, result := range serveThroughWriters(handler, func() *http.Request {
		source := &countingSource{data: "payload"}
		sources = append(sources, source)

		req := guardedRequest(http.MethodPost, "/", nil)
		req.Body, req.ContentLength = source, 7

		return req
	}) {
		assert.Equal(t, http.StatusOK, result.status, result.writer)
	}

	bodies, _ := backend.seen()
	assert.Equal(t, []string{"payload", "payload"}, bodies[:2])
	assert.Equal(t, "payload", auth.body(0))

	for _, source := range sources {
		assert.Equal(t, int32(1), source.eofs.Load(), "the network body must be read to its end exactly once")
		assert.Equal(t, int64(7), source.read.Load(), "no byte of the network body may be read twice")
	}
}

// countingSource is a request body that counts how often it was read to its
// end.
type countingSource struct {
	data string
	pos  int
	eofs atomic.Int32
	read atomic.Int64
}

func (s *countingSource) Read(payload []byte) (int, error) {
	if s.pos >= len(s.data) {
		s.eofs.Add(1)

		return 0, io.EOF
	}

	n := copy(payload, s.data[s.pos:])
	s.pos += n
	s.read.Add(int64(n))

	return n, nil
}

func (*countingSource) Close() error { return nil }

// TestRetry_RequestTimeoutCoversTheUploadAsBefore pins what timeouts.request
// covers on a rule with retry, side by side: a small body of known length is
// read before the budget starts, so a slow upload of one is not cut short,
// also when the proxy gives up buffering it; a body of unknown length or over
// 64 KiB is uploaded inside the budget, as before.
func TestRetry_RequestTimeoutCoversTheUploadAsBefore(t *testing.T) {
	t.Parallel()

	large := strings.Repeat("x", proxy.MaxRetryBodyBytes+1)

	for _, tt := range []struct {
		name   string
		head   string
		tail   string
		length func(int) int64
		status int
	}{
		{name: "small, declared length", head: "head-", tail: "tail", length: func(n int) int64 { return int64(n) }, status: http.StatusOK},
		{name: "small, no length", head: "head-", tail: "tail", length: func(int) int64 { return -1 }, status: http.StatusGatewayTimeout},
		{name: "over 64 KiB, declared length", head: large, tail: "tail", length: func(n int) int64 { return int64(n) }, status: http.StatusGatewayTimeout},
	} {
		for _, mode := range tunnelWriterModes {
			t.Run(tt.name+"/"+mode.name, func(t *testing.T) {
				t.Parallel()

				backend := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
				}))
				t.Cleanup(backend.Close)

				handler := retryHandler(t, backend.URL, &proxy.RouteRetry{Codes: []int{502}, Attempts: 1},
					&proxy.RouteTimeouts{Request: 500 * time.Millisecond}, proxy.WithBodyBufferBudgetForTest(100*time.Millisecond))

				req := guardedRequest(http.MethodPost, "/", nil)
				req.Body, req.ContentLength = slowUpload(tt.head, tt.tail, time.Second), tt.length(len(tt.head)+len(tt.tail))

				fake := mode.new()
				handler.ServeHTTP(fake, req)

				assert.Equal(t, tt.status, fake.Status())
			})
		}
	}
}

func slowUpload(head, tail string, pause time.Duration) io.ReadCloser {
	reader, writer := io.Pipe()

	go func() {
		_, _ = writer.Write([]byte(head))
		time.Sleep(pause)
		_, _ = writer.Write([]byte(tail))
		_ = writer.Close()
	}()

	return reader
}

// TestRetry_RequestTimeoutStartsOnceTheBodyEnds pins that the budget the
// buffer handed over does start: a backend that answers too long after the
// slow body ended gets the client 504.
func TestRetry_RequestTimeoutStartsOnceTheBodyEnds(t *testing.T) {
	t.Parallel()

	backend := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		time.Sleep(time.Second)
	}))
	t.Cleanup(backend.Close)

	handler := retryHandler(t, backend.URL, &proxy.RouteRetry{Codes: []int{502}, Attempts: 1},
		&proxy.RouteTimeouts{Request: 300 * time.Millisecond}, proxy.WithBodyBufferBudgetForTest(100*time.Millisecond))

	for _, mode := range tunnelWriterModes {
		req := guardedRequest(http.MethodPost, "/", nil)
		req.Body, req.ContentLength = slowUpload("head-", "tail", 500*time.Millisecond), 9

		fake := mode.new()
		handler.ServeHTTP(fake, req)

		assert.Equal(t, http.StatusGatewayTimeout, fake.Status(), mode.name)
	}
}

// TestRetry_GivenUpBodyIsNotRetriedAfterARefusedDial pins the one exception
// to retrying a refused connection with the body untouched: a body the
// buffer gave up on is not resent even when nothing has read it yet.
func TestRetry_GivenUpBodyIsNotRetriedAfterARefusedDial(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	handler := retryHandler(t, testnet.RefusedURL(t), &proxy.RouteRetry{Attempts: 1}, nil,
		proxy.WithMetrics(proxy.NewMetrics(reg)), proxy.WithBodyBufferBudgetForTest(100*time.Millisecond))

	for _, mode := range tunnelWriterModes {
		req := guardedRequest(http.MethodPost, "/", nil)
		req.Body, req.ContentLength = slowUpload("head-", "tail", 500*time.Millisecond), 9

		fake := mode.new()
		handler.ServeHTTP(fake, req)

		assert.Equal(t, http.StatusBadGateway, fake.Status(), mode.name)
	}

	assert.Zero(t, retriesCounted(t, reg))
}

// retriesCounted sums cftunnel_proxy_backend_retries_total over every label.
func retriesCounted(t *testing.T, reg *prometheus.Registry) float64 {
	t.Helper()

	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}

	var total float64

	for _, family := range families {
		if family.GetName() != "cftunnel_proxy_backend_retries_total" {
			continue
		}

		for _, metric := range family.GetMetric() {
			total += metric.GetCounter().GetValue()
		}
	}

	return total
}
