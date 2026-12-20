package proxy_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
)

func mirrorRule(mirrorURL, backendURL string) *proxy.Config {
	rule := backendRule(nil, backendURL)
	rule.Filters = []proxy.RouteFilter{{Type: proxy.FilterRequestMirror, RequestMirror: &proxy.MirrorConfig{BackendURL: mirrorURL}}}

	return authConfig(nil, rule)
}

// TestRequestMirror_SlowBodyReachesTheBackendWhole pins that a body the
// client sends more slowly than the mirror's read budget skips the mirror and
// still reaches the backend, every byte once, on the tunnel's writers.
func TestRequestMirror_SlowBodyReachesTheBackendWhole(t *testing.T) {
	t.Parallel()

	for _, mode := range tunnelWriterModes {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()

			mirror := newRecordingServer(t, respondStatus(http.StatusOK))
			backend := newRecordingServer(t, respondStatus(http.StatusOK))
			handler := newHandlerWith(t, mirrorRule(mirror.server.URL, backend.server.URL))

			reader, writer := io.Pipe()

			go func() {
				_, _ = writer.Write([]byte("head-"))
				time.Sleep(6 * time.Second)
				_, _ = writer.Write([]byte("tail"))
				_ = writer.Close()
			}()

			req := guardedRequest(http.MethodPost, "/", nil)
			req.Body, req.ContentLength = reader, int64(len("head-tail"))

			fake := mode.new()
			handler.ServeHTTP(fake, req)

			require.Equal(t, http.StatusOK, fake.Status())
			require.Equal(t, 1, backend.count())
			assert.Equal(t, "head-tail", backend.body(0))
			assert.Equal(t, int64(len("head-tail")), backend.request(0).ContentLength, "the declared length must survive the skip")
			assert.Empty(t, backend.request(0).TransferEncoding)

			time.Sleep(100 * time.Millisecond)
			assert.Zero(t, mirror.count())
		})
	}
}

var errUploadCut = errors.New("connection reset")

type cutBody struct{ sent bool }

func (b *cutBody) Read(payload []byte) (int, error) {
	if b.sent {
		return 0, errUploadCut
	}

	b.sent = true

	return copy(payload, "partial"), nil
}

func (*cutBody) Close() error { return nil }

// TestRequestMirror_CutUploadIsNotForwarded pins that a body whose read fails
// is answered 400 and reaches neither the backend nor the mirror, instead of
// arriving as a shorter body that looks complete.
func TestRequestMirror_CutUploadIsNotForwarded(t *testing.T) {
	t.Parallel()

	mirror := newRecordingServer(t, respondStatus(http.StatusOK))
	backend := newRecordingServer(t, respondStatus(http.StatusOK))
	handler := newHandlerWith(t, mirrorRule(mirror.server.URL, backend.server.URL))

	for _, result := range serveThroughWriters(handler, func() *http.Request {
		req := guardedRequest(http.MethodPost, "/", strings.NewReader(""))
		req.Body, req.ContentLength = &cutBody{}, -1

		return req
	}) {
		assert.Equal(t, http.StatusBadRequest, result.status, result.writer)
	}

	time.Sleep(100 * time.Millisecond)
	assert.Zero(t, backend.count())
	assert.Zero(t, mirror.count())
}

// TestRequestMirror_UploadFailingAfterTheBudgetIsNotCompleted pins the other
// side of the buffering window: an upload that fails after the mirror stopped
// waiting reaches the backend as a failed body, never as the shorter body that
// arrived before the failure.
func TestRequestMirror_UploadFailingAfterTheBudgetIsNotCompleted(t *testing.T) {
	t.Parallel()

	mirror := newRecordingServer(t, respondStatus(http.StatusOK))

	var (
		mu       sync.Mutex
		complete []string
	)

	backend := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err == nil {
			mu.Lock()
			complete = append(complete, string(body))
			mu.Unlock()
		}
	}))
	t.Cleanup(backend.Close)

	handler := newHandlerWith(t, mirrorRule(mirror.server.URL, backend.URL))

	reader, writer := io.Pipe()

	go func() {
		_, _ = writer.Write([]byte("head-"))
		time.Sleep(6 * time.Second)
		_ = writer.CloseWithError(errUploadCut)
	}()

	req := guardedRequest(http.MethodPost, "/", nil)
	req.Body, req.ContentLength = reader, -1

	recorder := do(handler, req)

	assert.NotEqual(t, http.StatusOK, recorder.Code)

	mu.Lock()
	assert.Empty(t, complete, "the backend must never read the part before the failure as a whole body")
	mu.Unlock()
	assert.Zero(t, mirror.count())
}
