package logging_test

import (
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/logging"
)

func TestParseLevel(t *testing.T) {
	t.Parallel()

	tests := map[string]slog.Level{
		"":      slog.LevelInfo,
		"debug": slog.LevelDebug,
		"info":  slog.LevelInfo,
		"warn":  slog.LevelWarn,
		"error": slog.LevelError,
	}

	for value, want := range tests {
		t.Run("value "+value, func(t *testing.T) {
			t.Parallel()

			got, err := logging.ParseLevel(value)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}

func TestParseLevel_RejectsUnknownValues(t *testing.T) {
	t.Parallel()

	for _, value := range []string{"DEBUG", "trace", "warning", " info", "-4"} {
		t.Run(value, func(t *testing.T) {
			t.Parallel()

			_, err := logging.ParseLevel(value)
			require.ErrorIs(t, err, logging.ErrUnknownLevel)
			assert.Contains(t, err.Error(), "debug, info, warn, error")
			assert.Contains(t, err.Error(), value)
		})
	}
}
