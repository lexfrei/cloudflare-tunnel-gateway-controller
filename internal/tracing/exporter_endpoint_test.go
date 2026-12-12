package tracing

import (
	"context"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// TestNewExporter_EndpointTransport pins which transport each endpoint form
// dials, by the first byte the collector side receives: 'P' opens the
// plaintext HTTP/2 preface, 0x16 a TLS handshake record.
func TestNewExporter_EndpointTransport(t *testing.T) {
	t.Parallel()

	const (
		plaintextFirstByte = 'P'
		tlsFirstByte       = 0x16
	)

	tests := []struct {
		name      string
		format    string
		wantFirst byte
	}{
		{name: "bare host:port dials plaintext", format: "%s", wantFirst: plaintextFirstByte},
		{name: "http scheme dials plaintext", format: "http://%s", wantFirst: plaintextFirstByte},
		{name: "https scheme dials TLS", format: "https://%s", wantFirst: tlsFirstByte},
		{name: "upper-case https scheme dials TLS", format: "HTTPS://%s", wantFirst: tlsFirstByte},
		{name: "other scheme dials host:port plaintext", format: "grpc://%s", wantFirst: plaintextFirstByte},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var listenConfig net.ListenConfig

			listener, err := listenConfig.Listen(t.Context(), "tcp", "127.0.0.1:0")
			require.NoError(t, err)
			t.Cleanup(func() { _ = listener.Close() })

			first := make(chan byte, 1)

			go func() {
				conn, acceptErr := listener.Accept()
				if acceptErr != nil {
					return
				}
				defer conn.Close()

				_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))

				buf := make([]byte, 1)

				_, readErr := io.ReadFull(conn, buf)
				if readErr == nil {
					first <- buf[0]
				}
			}()

			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)

			exporter, err := newExporter(ctx, Config{Endpoint: fmt.Sprintf(tt.format, listener.Addr().String())})
			require.NoError(t, err)

			t.Cleanup(func() {
				shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), time.Second)
				defer shutdownCancel()
				_ = exporter.Shutdown(shutdownCtx)
			})

			go func() {
				_ = exporter.ExportSpans(ctx, []sdktrace.ReadOnlySpan{tracetest.SpanStub{Name: "probe"}.Snapshot()})
			}()

			select {
			case got := <-first:
				assert.Equal(t, tt.wantFirst, got)
			case <-time.After(5 * time.Second):
				t.Fatal("the exporter never connected to the collector")
			}
		})
	}
}
