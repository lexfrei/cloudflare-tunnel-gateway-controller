package tunnel

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"

	"github.com/cockroachdb/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cloudflare/cloudflared/connection"
	"github.com/cloudflare/cloudflared/orchestration"
	cfdsignal "github.com/cloudflare/cloudflared/signal"
	"github.com/cloudflare/cloudflared/supervisor"
)

// The supervisor's own configuration errors come back through
// StartTunnelDaemon unmarked, and the bootstrap retry loop retries them.
//
// A configuration error cannot clear on retry: issue #1143 tracks
// classifying the daemon's errors, and this test flips to assert that the
// loop returns such an error once that lands.
//
// NOT parallel: buildTunnelConfig needs withFreshRegisterer.
func TestStartTunnelWithRetry_SupervisorConfigErrorIsRetried(t *testing.T) {
	zlog := newZerologLogger(slog.New(slog.DiscardHandler))

	var daemonErr error

	withFreshRegisterer(func() {
		tunnelCfg, orchCfg, err := buildTunnelConfig(t.Context(), newTestToken(), "http://localhost:8080", connection.AutoSelectFlag, &zlog)
		require.NoError(t, err)

		orchestrator, err := orchestration.NewOrchestrator(t.Context(), orchCfg, nil, nil, &zlog)
		require.NoError(t, err)

		tunnelCfg.EdgeAddrs = []string{staticEdgeAddr}
		tunnelCfg.TunnelAPIURL = ""

		daemonErr = supervisor.StartTunnelDaemon(t.Context(), tunnelCfg, orchestrator, cfdsignal.New(make(chan struct{})), make(chan struct{}), nil)
	})

	require.ErrorContains(t, daemonErr, "configure tunnel bootstrap")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var dials atomic.Int32

	dial := func(context.Context, *Config) error {
		if dials.Add(1) == 3 {
			cancel()
		}

		return errors.Wrap(daemonErr, "tunnel daemon")
	}

	err := startTunnelWithRetry(ctx, &Config{Logger: slog.New(slog.DiscardHandler)}, make(chan struct{}), dial,
		testBaseDelay, testMaxDelay, identityJitter)

	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, int32(3), dials.Load())
}
