package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/logging"
)

// debugLogCapture returns ctx carrying a slog and a logr logger, wired as the
// controller binary wires them, that write every level into the buffer.
func debugLogCapture(ctx context.Context, t *testing.T) (context.Context, *bytes.Buffer) {
	t.Helper()

	logger, buf := logging.TestLogger(t)

	ctx = logging.WithLogger(ctx, logger)

	return log.IntoContext(ctx, logr.FromSlogHandler(logger.Handler())), buf
}

// assertLoggedBelowInfo fails unless msg was logged, and only at a debug level:
// a line that only says a pass ran must not reach an info-level log.
func assertLoggedBelowInfo(t *testing.T, buf *bytes.Buffer, msg string) {
	t.Helper()

	found := false

	for line := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
		var entry struct {
			Level string `json:"level"`
			Msg   string `json:"msg"`
		}

		require.NoError(t, json.Unmarshal([]byte(line), &entry))

		if entry.Msg != msg {
			continue
		}

		found = true

		assert.True(t, strings.HasPrefix(entry.Level, "DEBUG"), "%q logged at %s", msg, entry.Level)
	}

	assert.True(t, found, "%q was not logged at all", msg)
}
