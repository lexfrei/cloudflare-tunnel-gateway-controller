package tracing

import (
	"context"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// The first byte the collector side receives tells the transport apart:
// 'P' opens the plaintext HTTP/2 preface, 0x16 a TLS handshake record.
const (
	plaintextFirstByte = 'P'
	tlsFirstByte       = 0x16
)

const (
	networkTCP          = "tcp"
	networkUnix         = "unix"
	networkUnixAbstract = "unix-abstract"
)

// TestNewExporter_EndpointTransport pins which transport each endpoint form
// dials.
func TestNewExporter_EndpointTransport(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		network   string
		format    string
		wantFirst byte
	}{
		{name: "bare host:port dials plaintext", format: "%s", wantFirst: plaintextFirstByte},
		{name: "http scheme dials plaintext", format: "http://%s", wantFirst: plaintextFirstByte},
		{name: "https scheme dials TLS", format: "https://%s", wantFirst: tlsFirstByte},
		{name: "upper-case https scheme dials TLS", format: "HTTPS://%s", wantFirst: tlsFirstByte},
		{name: "other scheme dials host:port plaintext", format: "grpc://%s", wantFirst: plaintextFirstByte},
		{name: "single-slash unix target dials the socket plaintext", network: networkUnix, format: "unix:%s", wantFirst: plaintextFirstByte},
		{name: "unix socket URL dials the socket plaintext", network: networkUnix, format: "unix://%s", wantFirst: plaintextFirstByte},
		{name: "upper-case unix scheme dials the socket plaintext", network: networkUnix, format: "UNIX://%s", wantFirst: plaintextFirstByte},
		{name: "abstract unix URL dials the socket plaintext", network: networkUnixAbstract, format: "unix-abstract://%s", wantFirst: plaintextFirstByte},
		{name: "dns resolver target dials plaintext", format: "dns:///%s", wantFirst: plaintextFirstByte},
		{name: "passthrough target dials plaintext", format: "passthrough:///%s", wantFirst: plaintextFirstByte},
		{name: "dns scheme with a host dials host:port plaintext", format: "dns://%s", wantFirst: plaintextFirstByte},
		{name: "dns scheme with a host and path dials host:port plaintext", format: "dns://%s/collector", wantFirst: plaintextFirstByte},
		{name: "passthrough scheme with a host dials host:port plaintext", format: "passthrough://%s", wantFirst: plaintextFirstByte},
		{name: "unix scheme with a host dials host:port plaintext", format: "unix://%s", wantFirst: plaintextFirstByte},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.wantFirst, firstByteDialed(t, tt.network, tt.format))
		})
	}
}

// TestNewExporter_EndpointOverridesTransportEnv pins that an explicit endpoint
// decides plaintext vs TLS over OTEL_EXPORTER_OTLP_INSECURE, while
// OTEL_EXPORTER_OTLP_CERTIFICATE turns every endpoint to TLS: the exporter
// ranks credentials from it above an insecure setting.
func TestNewExporter_EndpointOverridesTransportEnv(t *testing.T) {
	certFile := writeCertificate(t)

	tests := []struct {
		name      string
		env       map[string]string
		format    string
		wantFirst byte
	}{
		{name: "insecure env leaves https on TLS", env: map[string]string{"OTEL_EXPORTER_OTLP_INSECURE": "true"}, format: "https://%s", wantFirst: tlsFirstByte},
		{name: "insecure=false env leaves bare host:port plaintext", env: map[string]string{"OTEL_EXPORTER_OTLP_INSECURE": "false"}, format: "%s", wantFirst: plaintextFirstByte},
		{name: "insecure=false env leaves http plaintext", env: map[string]string{"OTEL_EXPORTER_OTLP_INSECURE": "false"}, format: "http://%s", wantFirst: plaintextFirstByte},
		{name: "insecure=false env leaves dns target plaintext", env: map[string]string{"OTEL_EXPORTER_OTLP_INSECURE": "false"}, format: "dns:///%s", wantFirst: plaintextFirstByte},
		{name: "certificate env turns bare host:port to TLS", env: map[string]string{"OTEL_EXPORTER_OTLP_CERTIFICATE": certFile}, format: "%s", wantFirst: tlsFirstByte},
		{name: "certificate env turns http to TLS", env: map[string]string{"OTEL_EXPORTER_OTLP_CERTIFICATE": certFile}, format: "http://%s", wantFirst: tlsFirstByte},
		{name: "certificate env turns dns target to TLS", env: map[string]string{"OTEL_EXPORTER_OTLP_CERTIFICATE": certFile}, format: "dns:///%s", wantFirst: tlsFirstByte},
		{name: "certificate env keeps https on TLS", env: map[string]string{"OTEL_EXPORTER_OTLP_CERTIFICATE": certFile}, format: "https://%s", wantFirst: tlsFirstByte},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for key, value := range tt.env {
				t.Setenv(key, value)
			}

			assert.Equal(t, tt.wantFirst, firstByteDialed(t, networkTCP, tt.format))
		})
	}
}

func TestNewExporter_RejectsUndialableEndpoint(t *testing.T) {
	t.Parallel()

	for _, endpoint := range []string{
		"xds:///collector",
		"custom:///collector:4317",
		"http://[::1",
	} {
		t.Run(endpoint, func(t *testing.T) {
			t.Parallel()

			_, err := newExporter(t.Context(), Config{Endpoint: endpoint})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "dns:///host:port")
			assert.Contains(t, err.Error(), "unix:///path")
		})
	}
}

// firstByteDialed exports a span to an endpoint built from format and a fresh
// listener's address, and returns the first byte the listener receives.
func firstByteDialed(t *testing.T, network, format string) byte {
	t.Helper()

	listener, address := listen(t, network)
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

	exporter, err := newExporter(ctx, Config{Endpoint: fmt.Sprintf(format, address)})
	require.NoError(t, err)

	t.Cleanup(func() {
		// Cancel first: the probe export is still blocked on ctx.
		cancel()

		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), time.Second)
		defer shutdownCancel()
		_ = exporter.Shutdown(shutdownCtx)
	})

	go func() {
		_ = exporter.ExportSpans(ctx, []sdktrace.ReadOnlySpan{tracetest.SpanStub{Name: "probe"}.Snapshot()})
	}()

	select {
	case got := <-first:
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("the exporter never connected to the collector")

		return 0
	}
}

// listen opens a listener and returns the address an endpoint names it by.
func listen(t *testing.T, network string) (net.Listener, string) {
	t.Helper()

	var listenConfig net.ListenConfig

	switch network {
	case networkUnix:
		path := shortSocketPath(t)

		listener, err := listenConfig.Listen(t.Context(), "unix", path)
		require.NoError(t, err)
		t.Cleanup(func() { _ = listener.Close() })

		return listener, path
	case networkUnixAbstract:
		if runtime.GOOS != "linux" {
			t.Skip("abstract unix sockets are Linux-only")
		}

		// gRPC dials unix-abstract:///name at the abstract address "/name".
		name := fmt.Sprintf("/otlp-test-%d", time.Now().UnixNano())

		listener, err := listenConfig.Listen(t.Context(), "unix", "@"+name)
		require.NoError(t, err)
		t.Cleanup(func() { _ = listener.Close() })

		return listener, name
	default:
		listener, err := listenConfig.Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = listener.Close() })

		return listener, listener.Addr().String()
	}
}

// shortSocketPath keeps the file name short: a socket path must fit in
// sun_path, and t.TempDir already spends most of it.
func shortSocketPath(t *testing.T) string {
	t.Helper()

	return filepath.Join(t.TempDir(), "s")
}

// writeCertificate writes a PEM certificate for OTEL_EXPORTER_OTLP_CERTIFICATE.
func writeCertificate(t *testing.T) string {
	t.Helper()

	server := httptest.NewTLSServer(nil)
	der := server.Certificate().Raw
	server.Close()

	path := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))

	return path
}
