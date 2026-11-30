package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/cockroachdb/errors"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/log"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/config"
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

// assertLoggedBelowInfo fails unless msg was logged, and only at exactly
// slog's debug level: a line that only says a pass ran must not reach an
// info-level log, and a filter on level "DEBUG" must find it.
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

		assert.Equal(t, "DEBUG", entry.Level, "%q logged at %s", msg, entry.Level)
	}

	assert.True(t, found, "%q was not logged at all", msg)
}

type failingTunnelResolver struct{}

func (failingTunnelResolver) ResolveTunnelClaimForGateway(
	context.Context, *gatewayv1.Gateway,
) (*config.TunnelClaim, error) {
	return nil, errors.New("connector token unreadable")
}

func TestClaimedTunnelID_UnreadableConfigurationLogsAtDebug(t *testing.T) {
	t.Parallel()

	ctx, logs := debugLogCapture(context.Background(), t)
	gateway := &gatewayv1.Gateway{}
	gateway.Name, gateway.Namespace = "gw", "team"

	claimTunnel, _ := claimedTunnelID(ctx, failingTunnelResolver{}, gateway, "11111111-1111-4111-8111-111111111111", "")
	require.NotEmpty(t, claimTunnel)

	assertLoggedBelowInfo(t, logs,
		"arbitrating a tunnel claim from the advertised address; the Gateway's configuration is unreadable")
}
