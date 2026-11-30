package tunnel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/rs/zerolog"
	zlog "github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/logging"
)

// lockedBuffer lets parallel writers share one JSON handler output.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	n, err := b.buf.Write(p)
	if err != nil {
		return n, fmt.Errorf("lockedBuffer: %w", err)
	}

	return n, nil
}

func (b *lockedBuffer) lines(t *testing.T) []map[string]any {
	t.Helper()

	b.mu.Lock()
	defer b.mu.Unlock()

	var out []map[string]any

	for line := range strings.SplitSeq(strings.TrimSpace(b.buf.String()), "\n") {
		if line == "" {
			continue
		}

		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &m), "handler output is not JSON: %q", line)

		out = append(out, m)
	}

	return out
}

// productionSlog mirrors cmd/proxy's logger: JSON handler wrapped in the trace handler.
func productionSlog(level slog.Level) (*slog.Logger, *lockedBuffer) {
	buf := &lockedBuffer{}
	handler := slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: level})

	return slog.New(logging.NewTraceHandler(handler)), buf
}

// recordingHandler keeps every record it is handed, to inspect values after
// the bridge's Write has returned.
type recordingHandler struct {
	mu      sync.Mutex
	level   slog.Level
	records []slog.Record
}

func (h *recordingHandler) Enabled(_ context.Context, l slog.Level) bool { return l >= h.level }

func (h *recordingHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.records = append(h.records, r)

	return nil
}

func (h *recordingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recordingHandler) WithGroup(string) slog.Handler      { return h }

func TestNewZerologLogger_ProductionPathEmitsSlogJSON(t *testing.T) {
	t.Parallel()

	logger, buf := productionSlog(slog.LevelInfo)
	zlog := newZerologLogger(logger)

	before := time.Now()

	zlog.Error().
		Str("connIndex", "0").
		Int("attempt", 3).
		Err(errors.New("timeout: no recent network activity")).
		Msg("Failed to dial a quic connection")

	lines := buf.lines(t)
	require.Len(t, lines, 1)

	line := lines[0]
	assert.Equal(t, "ERROR", line["level"])
	assert.Equal(t, "Failed to dial a quic connection", line["msg"])
	assert.Equal(t, "cloudflared", line["component"])
	assert.Equal(t, "0", line["connIndex"])
	assert.InDelta(t, 3, line["attempt"], 0)
	assert.Equal(t, "timeout: no recent network activity", line["error"])
	assert.NotContains(t, line, "message")
	assert.NotContains(t, line, "trace_id", "no span on the background context")

	ts, ok := line["time"].(string)
	require.True(t, ok, "time must be the slog RFC3339 string, got %v", line["time"])

	parsed, err := time.Parse(time.RFC3339Nano, ts)
	require.NoError(t, err)
	assert.False(t, parsed.Before(before.Truncate(time.Millisecond)), "time must be the event time")

	raw := buf.buf.String()
	assert.Equal(t, 1, strings.Count(raw, `"time"`), "exactly one time key: %s", raw)
	assert.NotContains(t, raw, "\x1b[", "no ANSI escapes")
}

func TestNewZerologLogger_SlogDecidesThreshold(t *testing.T) {
	t.Parallel()

	logger, buf := productionSlog(slog.LevelDebug)
	zlog := newZerologLogger(logger)

	zlog.Debug().Msg("debug shown")

	quiet, quietBuf := productionSlog(slog.LevelWarn)
	zquiet := newZerologLogger(quiet)

	zquiet.Info().Msg("info hidden")
	zquiet.Warn().Msg("warn shown")

	require.Len(t, buf.lines(t), 1)

	lines := quietBuf.lines(t)
	require.Len(t, lines, 1)
	assert.Equal(t, "warn shown", lines[0]["msg"])
}

func TestNewZerologLogger_DisabledEventsAreNeverFormatted(t *testing.T) {
	t.Parallel()

	logger, buf := productionSlog(slog.LevelWarn)
	zlog := newZerologLogger(logger)

	info := zlog.Info()
	assert.Nil(t, info, "zerolog must not build an event slog will discard")
	info.Send()

	warn := zlog.Warn()
	assert.NotNil(t, warn)
	warn.Send()

	assert.Len(t, buf.lines(t), 1)
}

func TestSlogLevelFromZerolog(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in   zerolog.Level
		want slog.Level
	}{
		{zerolog.Level(-5), slog.LevelDebug - 4},
		{zerolog.TraceLevel, slog.LevelDebug - 4},
		{zerolog.DebugLevel, slog.LevelDebug},
		{zerolog.InfoLevel, slog.LevelInfo},
		{zerolog.WarnLevel, slog.LevelWarn},
		{zerolog.ErrorLevel, slog.LevelError},
		{zerolog.FatalLevel, slog.LevelError},
		{zerolog.PanicLevel, slog.LevelError},
		{zerolog.NoLevel, slog.LevelInfo},
	}

	for _, tt := range tests {
		t.Run(tt.in.String(), func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, slogLevelFromZerolog(tt.in))
		})
	}
}

func TestZerologBridge_FatalAndPanicEventsOnlyReport(t *testing.T) {
	t.Parallel()

	logger, buf := productionSlog(slog.LevelInfo)
	zlog := newZerologLogger(logger)

	require.NotPanics(t, func() {
		zlog.WithLevel(zerolog.FatalLevel).Msg("fatal event")
		zlog.WithLevel(zerolog.PanicLevel).Msg("panic event")
		zlog.Log().Msg("no level event")
	})

	lines := buf.lines(t)
	require.Len(t, lines, 3)
	assert.Equal(t, "ERROR", lines[0]["level"])
	assert.Equal(t, "ERROR", lines[1]["level"])
	assert.Equal(t, "INFO", lines[2]["level"])
}

func TestZerologBridge_TraceReachesSlogWhenEnabled(t *testing.T) {
	t.Parallel()

	logger, buf := productionSlog(slog.LevelDebug - 4)
	bridge := newZerologBridge(logger)

	_, err := bridge.WriteLevel(zerolog.TraceLevel, []byte(`{"level":"trace","message":"t"}`+"\n"))
	require.NoError(t, err)

	lines := buf.lines(t)
	require.Len(t, lines, 1)
	assert.Equal(t, "DEBUG-4", lines[0]["level"])
}

func TestZerologBridge_FieldFidelity(t *testing.T) {
	t.Parallel()

	logger, buf := productionSlog(slog.LevelInfo)
	zlog := newZerologLogger(logger)

	zlog.Info().
		Str("s", "text").
		Int64("i", 1<<53+1).
		Float64("f", 1.5).
		Bool("b", true).
		Dur("latency", 1500*time.Millisecond).
		Strs("arr", []string{"a", "b"}).
		Dict("nested", zerolog.Dict().Str("inner", "v").Int("n", 2)).
		Interface("null", nil).
		RawJSON("huge", []byte("1e400")).
		Uint64("u", 1<<63+1).
		Msg("fields")

	lines := buf.lines(t)
	require.Len(t, lines, 1)

	line := lines[0]
	assert.Equal(t, "text", line["s"])
	assert.InDelta(t, 1.5, line["f"], 0)
	assert.Equal(t, true, line["b"])
	assert.InDelta(t, 1500, line["latency"], 0)
	assert.Equal(t, []any{"a", "b"}, line["arr"])
	assert.Equal(t, map[string]any{"inner": "v", "n": float64(2)}, line["nested"])
	assert.Contains(t, line, "null")
	assert.Nil(t, line["null"])
	assert.Contains(t, buf.buf.String(), `"i":9007199254740993`, "large ints keep full precision")
	assert.Equal(t, "1e400", line["huge"], "a number no Go type holds keeps its digits")
	assert.Contains(t, buf.buf.String(), `"u":9223372036854775809`, "uint64 above int64 keeps full precision")
}

func TestZerologBridge_ReservedKeysDoNotCollide(t *testing.T) {
	t.Parallel()

	logger, buf := productionSlog(slog.LevelInfo)
	bridge := newZerologBridge(logger)

	event := `{"level":"info","time":"not-a-time","msg":"inner","source":"x.go:1",` +
		`"component":"other","message":"outer"}` + "\n"

	_, err := bridge.WriteLevel(zerolog.InfoLevel, []byte(event))
	require.NoError(t, err)

	raw := buf.buf.String()
	for _, key := range []string{`"time"`, `"level"`, `"msg"`, `"source"`, `"component"`} {
		assert.LessOrEqual(t, strings.Count(raw, key), 1, "key %s must not repeat: %s", key, raw)
	}

	line := buf.lines(t)[0]
	assert.Equal(t, "outer", line["msg"])
	assert.Equal(t, "cloudflared", line["component"])
	assert.Equal(t, "inner", line["cloudflared_msg"])
	assert.Equal(t, "x.go:1", line["cloudflared_source"])
	assert.Equal(t, "not-a-time", line["cloudflared_time"])
	assert.Equal(t, "other", line["cloudflared_component"])
}

func TestZerologBridge_EventTimeIsRecordTime(t *testing.T) {
	t.Parallel()

	handler := &recordingHandler{level: slog.LevelInfo}
	bridge := newZerologBridge(slog.New(handler))

	_, err := bridge.WriteLevel(zerolog.InfoLevel,
		[]byte(`{"time":"2026-01-02T03:04:05.123456789Z","message":"m"}`+"\n"))
	require.NoError(t, err)

	require.Len(t, handler.records, 1)
	assert.Equal(t, time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.UTC), handler.records[0].Time.UTC())
	handler.records[0].Attrs(func(a slog.Attr) bool {
		assert.NotEqual(t, "time", a.Key)

		return true
	})
}

func TestZerologBridge_MalformedEventIsLoggedAtWarn(t *testing.T) {
	t.Parallel()

	for name, event := range map[string]string{
		"truncated":  `{"level":"info","message":"cut`,
		"not json":   "plain text line\n",
		"trailing":   `{"message":"a"} garbage`,
		"empty":      "",
		"top array":  `["a"]`,
		"bad nested": `{"a":{"b":}}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			logger, buf := productionSlog(slog.LevelInfo)
			bridge := newZerologBridge(logger)

			var (
				n   int
				err error
			)

			require.NotPanics(t, func() {
				n, err = bridge.WriteLevel(zerolog.InfoLevel, []byte(event))
			})
			require.NoError(t, err)
			assert.Equal(t, len(event), n)

			lines := buf.lines(t)
			require.Len(t, lines, 1)
			assert.Equal(t, "WARN", lines[0]["level"])
			assert.Equal(t, "cloudflared", lines[0]["component"])
			assert.Equal(t, strings.TrimSuffix(event, "\n"), lines[0]["raw"])
		})
	}
}

func TestZerologBridge_MalformedErrorEventKeepsItsLevel(t *testing.T) {
	t.Parallel()

	logger, buf := productionSlog(slog.LevelInfo)
	bridge := newZerologBridge(logger)

	_, err := bridge.WriteLevel(zerolog.ErrorLevel, []byte("{broken"))
	require.NoError(t, err)

	assert.Equal(t, "ERROR", buf.lines(t)[0]["level"])
}

func TestZerologBridge_DoesNotRetainEventBuffer(t *testing.T) {
	t.Parallel()

	handler := &recordingHandler{level: slog.LevelInfo}
	bridge := newZerologBridge(slog.New(handler))

	good := []byte(`{"message":"hello","k":"value","o":{"in":"side"}}` + "\n")
	bad := []byte("not json at all\n")

	_, err := bridge.WriteLevel(zerolog.InfoLevel, good)
	require.NoError(t, err)
	_, err = bridge.WriteLevel(zerolog.InfoLevel, bad)
	require.NoError(t, err)

	for _, p := range [][]byte{good, bad} {
		for i := range p {
			p[i] = 'X'
		}
	}

	require.Len(t, handler.records, 2)
	assert.Equal(t, "hello", handler.records[0].Message)

	got := map[string]string{}
	handler.records[0].Attrs(func(a slog.Attr) bool {
		got[a.Key] = a.Value.Resolve().String()

		return true
	})
	assert.Equal(t, "value", got["k"])
	assert.Equal(t, "[in=side]", got["o"])

	handler.records[1].Attrs(func(a slog.Attr) bool {
		assert.Equal(t, "not json at all", a.Value.String())

		return true
	})
}

func TestZerologBridge_ParallelWriters(t *testing.T) {
	t.Parallel()

	logger, buf := productionSlog(slog.LevelInfo)
	zlog := newZerologLogger(logger)

	const writers, perWriter = 16, 200

	var wg sync.WaitGroup

	for w := range writers {
		wg.Go(func() {
			for i := range perWriter {
				zlog.Warn().Int("writer", w).Int("i", i).Str("pad", strings.Repeat("p", w*10)).Msg("parallel")
			}
		})
	}

	wg.Wait()

	lines := buf.lines(t)
	require.Len(t, lines, writers*perWriter)

	for _, line := range lines {
		w, ok := line["writer"].(float64)
		require.True(t, ok)
		assert.Equal(t, strings.Repeat("p", int(w)*10), line["pad"], "fields of one event must not mix with another's")
	}
}

func TestZerologBridge_WriteWithoutLevelUsesEventLevel(t *testing.T) {
	t.Parallel()

	logger, buf := productionSlog(slog.LevelInfo)
	bridge := newZerologBridge(logger)

	_, err := bridge.Write([]byte(`{"level":"error","message":"via Write"}` + "\n"))
	require.NoError(t, err)

	lines := buf.lines(t)
	require.Len(t, lines, 1)
	assert.Equal(t, "ERROR", lines[0]["level"])
	assert.NotContains(t, lines[0], "cloudflared_level")
}

func TestRouteGlobalLogs_RedirectsZerologGlobalLogger(t *testing.T) {
	// Not parallel: it rewrites zerolog's process-global logger and level.
	logger, buf := productionSlog(slog.LevelInfo)

	restore := RouteGlobalLogs(logger)
	defer restore()

	zlog.Error().Msg("from the global logger")

	lines := buf.lines(t)
	require.Len(t, lines, 1)
	assert.Equal(t, "cloudflared", lines[0]["component"])
	assert.Equal(t, "ERROR", lines[0]["level"])
	assert.Equal(t, zerolog.TraceLevel, zerolog.GlobalLevel())
}

// TestZerologBridge_MessageFieldBesideMsgKeepsBoth pins an event that carries
// a "message" field of its own next to the one Msg writes: Msg's value is the
// record message, and the field's value is kept rather than dropped.
func TestZerologBridge_MessageFieldBesideMsgKeepsBoth(t *testing.T) {
	t.Parallel()

	logger, buf := productionSlog(slog.LevelInfo)
	zlog := newZerologLogger(logger)

	zlog.Info().Str("message", "field value").Msg("the message")

	lines := buf.lines(t)
	require.Len(t, lines, 1)
	assert.Equal(t, "the message", lines[0]["msg"])
	assert.Equal(t, "field value", lines[0]["cloudflared_message"])
}
