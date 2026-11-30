package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"testing"

	zlog "github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/logging"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/tunnel"
)

func TestNewProxyLogger_ReadsTheLevelFromTheEnvironment(t *testing.T) {
	tests := map[string]slog.Level{
		"":      slog.LevelInfo,
		"debug": slog.LevelDebug,
		"warn":  slog.LevelWarn,
		"error": slog.LevelError,
	}

	for value, want := range tests {
		t.Run("value "+value, func(t *testing.T) {
			t.Setenv(logLevelEnv, value)

			logger, err := newProxyLogger(&bytes.Buffer{})
			require.NoError(t, err)
			assert.True(t, logger.Enabled(context.Background(), want))
			assert.False(t, logger.Enabled(context.Background(), want-1))
		})
	}
}

func TestNewProxyLogger_RejectsAnUnknownLevel(t *testing.T) {
	t.Setenv(logLevelEnv, "verbose")

	logger, err := newProxyLogger(&bytes.Buffer{})
	require.ErrorIs(t, err, logging.ErrUnknownLevel)
	assert.NotNil(t, logger, "the refusal still needs a logger to report through")
}

// TestNewProxyLogger_CloudflaredDebugFollowsTheLevel pins that cloudflared's
// own debug lines need no second switch: the bridge defers to the proxy's
// handler. Not parallel: it rewrites zerolog's process-global logger.
func TestNewProxyLogger_CloudflaredDebugFollowsTheLevel(t *testing.T) {
	for value, shown := range map[string]bool{"debug": true, "info": false} {
		t.Run(value, func(t *testing.T) {
			t.Setenv(logLevelEnv, value)

			var buf bytes.Buffer

			logger, err := newProxyLogger(&buf)
			require.NoError(t, err)

			restore := tunnel.RouteGlobalLogs(logger)
			defer restore()

			zlog.Debug().Msg("cloudflared debug event")

			assert.Equal(t, shown, strings.Contains(buf.String(), `"level":"DEBUG","msg":"cloudflared debug event"`),
				"output: %s", buf.String())
		})
	}
}

// TestMain_RefusesAnUnknownLogLevel runs the binary's main in a child process,
// since it exits.
func TestMain_RefusesAnUnknownLogLevel(t *testing.T) {
	if os.Getenv(runModeHelperEnv) == "1" {
		main()

		return
	}

	ctx, cancel := context.WithTimeout(t.Context(), runModeChildTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=TestMain_RefusesAnUnknownLogLevel")
	cmd.Env = childEnv(t, logLevelEnv+"=verbose", "PROXY_CONFIG_ADDR=127.0.0.1:0", "PROXY_ADDR=127.0.0.1:0")

	out, err := cmd.CombinedOutput()

	var exitErr *exec.ExitError
	require.True(t, errors.As(err, &exitErr), "the proxy must exit, got %v: %s", err, out)
	assert.Equal(t, 1, exitErr.ExitCode())
	assert.Contains(t, string(out), "refusing to start")
	assert.Contains(t, string(out), "debug, info, warn, error")
}

// TestAccessLogger_IgnoresAThresholdAboveInfo pins that the access log, a
// stream the operator turns on by itself, is not hidden by a proxy log level
// of warn or error, and still goes through the proxy's handler.
func TestAccessLogger_IgnoresAThresholdAboveInfo(t *testing.T) {
	t.Setenv(logLevelEnv, "error")

	var buf bytes.Buffer

	logger, err := newProxyLogger(&buf)
	require.NoError(t, err)

	access := accessLogger(logger)
	access.Info("request served")
	access.Debug("not an access line")
	logger.Info("ordinary info line")

	assert.Contains(t, buf.String(), `"level":"INFO","msg":"request served"`)
	assert.NotContains(t, buf.String(), "not an access line")
	assert.NotContains(t, buf.String(), "ordinary info line", "the proxy's own threshold still applies elsewhere")
	assert.True(t, access.With("k", "v").Enabled(context.Background(), slog.LevelInfo), "derived loggers keep the floor")
}

func TestNewProxyLogger_RendersEveryLevelBelowInfoAsDebug(t *testing.T) {
	t.Setenv(logLevelEnv, "debug")

	var buf bytes.Buffer

	logger, err := newProxyLogger(&buf)
	require.NoError(t, err)

	logger.Log(context.Background(), slog.LevelDebug+3, "library verbosity")

	assert.Contains(t, buf.String(), `"level":"DEBUG","msg":"library verbosity"`)
}
