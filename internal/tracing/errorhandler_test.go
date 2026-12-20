package tracing

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/logging"
)

var (
	errExportRefused  = errors.New("traces export: connection refused")
	errCollectorDown  = errors.New("collector down")
	errAnotherFailure = errors.New("another failure")
)

// saveErrorReporting restores the global OTel error handler after a test and
// detaches the global OTel logger, whose previous value cannot be read back.
func saveErrorReporting(t *testing.T) {
	t.Helper()

	handler := otel.GetErrorHandler()

	t.Cleanup(func() {
		otel.SetErrorHandler(handler)
		otel.SetLogger(logr.Discard())
	})
}

func TestSetup_ExportErrorLoggedAtWarn(t *testing.T) {
	saveGlobals(t)
	saveErrorReporting(t)

	logger, buf := logging.TestLogger(t)

	shutdown, err := Setup(context.Background(), Config{Enabled: true, Endpoint: "127.0.0.1:1", SampleRate: 1, Logger: logger})
	require.NoError(t, err)
	t.Cleanup(func() { _ = shutdown(context.Background()) })

	otel.Handle(errExportRefused)

	assert.Contains(t, buf.String(), `"level":"WARN"`)
	assert.Contains(t, buf.String(), "traces export: connection refused")
}

func TestSetup_SDKInternalErrorLoggedAtWarn(t *testing.T) {
	saveGlobals(t)
	saveErrorReporting(t)
	t.Setenv("OTEL_EXPORTER_OTLP_TIMEOUT", "not-a-number")

	logger, buf := logging.TestLogger(t)

	shutdown, err := Setup(context.Background(), Config{Enabled: true, Endpoint: "127.0.0.1:1", SampleRate: 1, Logger: logger})
	require.NoError(t, err)
	t.Cleanup(func() { _ = shutdown(context.Background()) })

	assert.Contains(t, buf.String(), `"level":"WARN"`)
	assert.Contains(t, buf.String(), "OTEL_EXPORTER_OTLP_TIMEOUT")
}

func TestErrorReporter_SDKInfoStaysSilent(t *testing.T) {
	t.Parallel()

	logger, buf := logging.TestLogger(t)
	sdkLogger := logr.New(newErrorReporter(logger, time.Now))

	// The SDK logs warnings at V(1), info at V(4) and debug at V(8).
	for _, level := range []int{0, 1, 4, 8} {
		sdkLogger.V(level).Info("sdk detail")
	}

	assert.Empty(t, buf.String())
}

func TestErrorReporter_QuietsRepeats(t *testing.T) {
	t.Parallel()

	logger, buf := logging.TestLogger(t)
	now := time.Unix(0, 0)
	reporter := newErrorReporter(logger, func() time.Time { return now })

	warnings := func() int { return strings.Count(buf.String(), `"level":"WARN"`) }

	reporter.Handle(errCollectorDown)
	require.Equal(t, 1, warnings(), "the first sighting is a warning")

	for range 20 {
		now = now.Add(30 * time.Second)
		reporter.Handle(errCollectorDown)
	}

	assert.Equal(t, 1, warnings(), "an error that keeps recurring is not repeated")
	assert.Contains(t, buf.String(), `"level":"DEBUG"`, "a repeat is still logged at debug")

	reporter.Handle(errAnotherFailure)
	assert.Equal(t, 2, warnings(), "a different error is not quieted by the first")

	now = now.Add(3 * errorRepeatInterval)
	reporter.Handle(errCollectorDown)
	assert.Equal(t, 3, warnings(), "an error back after a pause is a warning again")
}
