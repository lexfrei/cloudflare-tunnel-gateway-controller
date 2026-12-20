package tunnel_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// vendoredFunc returns the source of the function whose declaration starts
// with signature in the vendored file, up to the next top-level declaration.
func vendoredFunc(t *testing.T, file, signature string) string {
	t.Helper()

	source, err := os.ReadFile(filepath.Join("..", "..", "vendor", filepath.FromSlash(file)))
	require.NoError(t, err)

	text := string(source)

	start := strings.Index(text, "\n"+signature)
	require.GreaterOrEqual(t, start, 0, "%s no longer declares %q", file, signature)

	body := text[start+1:]
	if end := strings.Index(body, "\n}\n"); end >= 0 {
		body = body[:end]
	}

	return body
}

// TestVendoredRequestBodyCloseInterruptsRead guards the assumption the
// ExternalAuth body read rests on (internal/proxy readBodyWithin): on both
// tunnel transports, closing a request body interrupts a Read still waiting
// for the client. The HTTP/2 transport serves requests through
// golang.org/x/net/http2, whose body Close breaks the pipe a Read waits on;
// the QUIC transport hands over cloudflared's nopCloserReadWriter, whose
// Close cancels the stream's read side. If a re-vendor changes either, a
// stalled body would pin the filter's goroutine until the stream ends, so
// audit readBodyWithin before updating these expectations.
func TestVendoredRequestBodyCloseInterruptsRead(t *testing.T) {
	t.Parallel()

	h2Close := vendoredFunc(t, "golang.org/x/net/http2/server.go", "func (b *requestBody) Close() error {")
	assert.Contains(t, h2Close, "b.pipe.BreakWithError(errClosedBody)")

	quicClose := vendoredFunc(t, "github.com/cloudflare/cloudflared/connection/quic_connection.go",
		"func (np *nopCloserReadWriter) Close() error {")
	assert.Contains(t, quicClose, "return np.CloseRead()")

	cancelRead := vendoredFunc(t, "github.com/cloudflare/cloudflared/quic/safe_stream.go",
		"func (s *SafeStreamCloser) CloseRead() error {")
	assert.Contains(t, cancelRead, "s.stream.CancelRead(0)")

	quicBody := vendoredFunc(t, "github.com/cloudflare/cloudflared/connection/quic_connection.go",
		"func (q *quicConnection) runStream(quicStream *quic.Stream) {")
	assert.Contains(t, quicBody, "noCloseStream := &nopCloserReadWriter{readWriteCloser: stream}")
}
