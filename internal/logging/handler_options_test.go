package logging_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/logging"
)

func renderedLevels(t *testing.T, buf *bytes.Buffer) []string {
	t.Helper()

	var levels []string

	for line := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}

		var entry struct {
			Level string `json:"level"`
		}

		require.NoError(t, json.Unmarshal([]byte(line), &entry))

		levels = append(levels, entry.Level)
	}

	return levels
}

// TestHandlerOptions_EveryLevelBelowInfoRendersAsDebug pins the level a log
// filter sees: libraries such as controller-runtime and client-go log at
// verbosities that slog would render as "DEBUG+3" or "DEBUG-4".
func TestHandlerOptions_EveryLevelBelowInfoRendersAsDebug(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	logger := slog.New(slog.NewJSONHandler(&buf, logging.HandlerOptions(slog.LevelDebug-4)))

	for _, level := range []slog.Level{-1, -2, -3, -4, -8} {
		logger.Log(context.Background(), level, "below info")
	}

	logger.Info("info")
	logger.Warn("warn")
	logger.Error("error")
	logger.Log(context.Background(), slog.LevelError+4, "above error")

	assert.Equal(t,
		[]string{"DEBUG", "DEBUG", "DEBUG", "DEBUG", "DEBUG", "INFO", "WARN", "ERROR", "ERROR+4"},
		renderedLevels(t, &buf))
}

func TestHandlerOptions_ThresholdStillFilters(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	logger := slog.New(slog.NewJSONHandler(&buf, logging.HandlerOptions(slog.LevelDebug)))

	logger.Log(context.Background(), slog.LevelDebug-4, "dropped")
	logger.Log(context.Background(), slog.LevelDebug+3, "kept")

	assert.Equal(t, []string{"DEBUG"}, renderedLevels(t, &buf))
	assert.NotContains(t, buf.String(), "dropped")
}

func TestHandlerOptions_LeavesOtherLevelKeysAlone(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	logger := slog.New(slog.NewJSONHandler(&buf, logging.HandlerOptions(slog.LevelInfo)))

	logger.Info("attrs", slog.Int("level", -3), slog.Group("inner", slog.Any("level", slog.Level(-3))))

	assert.Contains(t, buf.String(), `"level":"INFO"`)
	assert.Contains(t, buf.String(), `"inner":{"level":"DEBUG+1"}`)
	assert.Equal(t, 1, strings.Count(buf.String(), `"level":-3`))
}
