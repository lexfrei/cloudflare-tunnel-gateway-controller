package tunnel

import (
	"context"
	"log/slog"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cloudflare/cloudflared/client"
	"github.com/cloudflare/cloudflared/connection"
	"github.com/cloudflare/cloudflared/credentials"
	"github.com/cloudflare/cloudflared/features"
	"github.com/cloudflare/cloudflared/orchestration"
	cfdsignal "github.com/cloudflare/cloudflared/signal"
	"github.com/cloudflare/cloudflared/supervisor"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/testnet"
)

// staticEdgeAddr keeps supervisor construction off the network: without
// EdgeAddrs, NewSupervisor resolves the edge through DNS SRV records.
const staticEdgeAddr = "127.0.0.1:7844"

// NOT parallel: buildTunnelConfig needs withFreshRegisterer.
func TestBuildTunnelConfig_SupervisorAcceptsConfig(t *testing.T) {
	for _, endpoint := range []string{"", credentials.FedEndpoint} {
		t.Run("endpoint="+endpoint, func(t *testing.T) {
			token := newTestToken()
			token.Endpoint = endpoint
			zlog := newZerologLogger(slog.New(slog.DiscardHandler))

			withFreshRegisterer(func() {
				tunnelCfg, orchCfg, err := buildTunnelConfig(t.Context(), token, "http://localhost:8080", connection.AutoSelectFlag, &zlog)
				require.NoError(t, err)

				orchestrator, err := orchestration.NewOrchestrator(t.Context(), orchCfg, nil, nil, &zlog)
				require.NoError(t, err)

				tunnelCfg.EdgeAddrs = []string{staticEdgeAddr}

				_, err = supervisor.NewSupervisor(tunnelCfg, orchestrator, make(chan struct{}))
				require.NoError(t, err)
			})
		})
	}
}

// A tunnel whose startup bootstrap cannot reach the Tunnel API never
// connects; the operator must still see why, at warn level, on every attempt.
//
// NOT parallel: buildTunnelConfig needs withFreshRegisterer.
func TestStartTunnelDaemon_UnreachableBootstrapLogsWarnings(t *testing.T) {
	var logged lockedBuffer

	zlog := newZerologLogger(slog.New(slog.NewJSONHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug})))
	token := newTestToken()

	withFreshRegisterer(func() {
		tunnelCfg, orchCfg, err := buildTunnelConfig(t.Context(), token, "http://localhost:8080", connection.AutoSelectFlag, &zlog)
		require.NoError(t, err)

		selector, err := features.NewFeatureSelector(t.Context(), token.AccountTag, []string{features.FeatureTunnelBootstrap}, false, &zlog)
		require.NoError(t, err)

		tunnelCfg.ClientConfig, err = client.NewConfig(proxyVersion, runtime.GOARCH, selector)
		require.NoError(t, err)

		tunnelCfg.EdgeAddrs = []string{staticEdgeAddr}
		tunnelCfg.TunnelAPIURL = testnet.RefusedURL(t)

		orchestrator, err := orchestration.NewOrchestrator(t.Context(), orchCfg, nil, nil, &zlog)
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		defer cancel()

		connected := cfdsignal.New(make(chan struct{}))
		err = supervisor.StartTunnelDaemon(ctx, tunnelCfg, orchestrator, connected, make(chan struct{}), nil)
		require.NoError(t, err, "bootstrap retries until the context ends and then returns cleanly")

		select {
		case <-connected.Wait():
			t.Fatal("the tunnel connected without bootstrap metadata")
		default:
		}
	})

	var warnings int

	for _, rec := range logged.lines(t) {
		if rec["msg"] == "Bootstrap request failed; retrying" {
			assert.Equal(t, slog.LevelWarn.String(), rec["level"])

			warnings++
		}
	}

	assert.GreaterOrEqual(t, warnings, 2, "every failed attempt logs a warning")
}
