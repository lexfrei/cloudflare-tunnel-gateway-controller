package tunnel_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/cloudflare/cloudflared/tracing"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/tunnel"
)

// countingPanicHandler panics with a chosen value and counts the panics the
// adapter reports back through tunnel.PanicRecorder.
type countingPanicHandler struct {
	value    any
	recorded atomic.Int32
}

func (h *countingPanicHandler) ServeHTTP(http.ResponseWriter, *http.Request) {
	panic(h.value)
}

func (h *countingPanicHandler) RecordContainedPanic() {
	h.recorded.Add(1)
}

var _ tunnel.PanicRecorder = (*countingPanicHandler)(nil)

// TestGatewayOriginProxy_CountsContainedPanics pins that every panic the
// adapter contains reaches a handler that records them, on both branches,
// while the routine client-abort sentinel does not — whether contained without
// an http.Server boundary or re-panicked into an http.Server boundary.
func TestGatewayOriginProxy_CountsContainedPanics(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		value       any
		upgrade     bool
		serverCtx   bool
		wantRepanic bool
		wantErr     bool
		wantCount   int32
	}{
		{name: "request branch", value: "handler exploded", wantCount: 1},
		{name: "upgrade branch", value: "upgrade handler exploded", upgrade: true, wantErr: true, wantCount: 1},
		{name: "client abort is routine", value: http.ErrAbortHandler, wantErr: true, wantCount: 0},
		{name: "client abort on upgrade branch is routine", value: http.ErrAbortHandler, upgrade: true, wantErr: true, wantCount: 0},
		{name: "client abort under http server re-panics without counting", value: http.ErrAbortHandler, serverCtx: true, wantRepanic: true, wantCount: 0},
		{name: "client abort on upgrade branch under http server re-panics without counting", value: http.ErrAbortHandler, upgrade: true, serverCtx: true, wantRepanic: true, wantCount: 0},
		{name: "real panic under http server is still contained and counted", value: "handler exploded", serverCtx: true, wantCount: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			handler := &countingPanicHandler{value: tt.value}
			proxy := tunnel.NewGatewayOriginProxy(handler, nil)

			ctx := t.Context()
			if tt.serverCtx {
				ctx = context.WithValue(ctx, http.ServerContextKey, &http.Server{})
			}

			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://example.com/x", nil)
			zlog := zerolog.Nop()
			tracedReq := tracing.NewTracedHTTPRequest(req, 0, &zlog)

			var (
				err       error
				repaniced any
			)

			func() {
				defer func() {
					repaniced = recover()
				}()

				err = proxy.ProxyHTTP(newTestResponseWriter(), tracedReq, tt.upgrade)
			}()

			if tt.wantRepanic {
				assert.Equal(t, http.ErrAbortHandler, repaniced)
			} else {
				require.Nil(t, repaniced)

				if tt.wantErr {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
				}
			}

			assert.Equal(t, tt.wantCount, handler.recorded.Load())
		})
	}
}
