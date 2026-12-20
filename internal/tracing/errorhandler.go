package tracing

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/go-logr/logr"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/logging"
)

// errorRepeatInterval is the length of a pass. Passes roll over only when an
// error is reported, so an SDK error is a warning again after one to three
// intervals without it.
const errorRepeatInterval = time.Minute

// errorReporter logs the OpenTelemetry SDK's errors (span export failures
// reach otel.Handle, configuration errors the SDK's logr.Logger) at warn, and
// lowers an error that keeps recurring to debug so a dead collector is not
// one warning per span batch. SDK messages below error level stay dropped,
// as the SDK's default logger drops them.
type errorReporter struct {
	logger  *slog.Logger
	now     func() time.Time
	mu      sync.Mutex
	repeats *logging.Repeats
	passEnd time.Time
}

func newErrorReporter(logger *slog.Logger, now func() time.Time) *errorReporter {
	return &errorReporter{
		logger:  logger,
		now:     now,
		repeats: logging.NewRepeats(),
		passEnd: now().Add(errorRepeatInterval),
	}
}

// Handle implements otel.ErrorHandler.
func (r *errorReporter) Handle(err error) {
	r.report(err, "OpenTelemetry error")
}

// Init implements logr.LogSink.
func (*errorReporter) Init(logr.RuntimeInfo) {}

// Enabled implements logr.LogSink.
func (*errorReporter) Enabled(int) bool { return false }

// Info implements logr.LogSink.
func (*errorReporter) Info(int, string, ...any) {}

// Error implements logr.LogSink.
func (r *errorReporter) Error(err error, msg string, keysAndValues ...any) {
	r.report(err, "OpenTelemetry "+msg, keysAndValues...)
}

// WithValues implements logr.LogSink.
func (r *errorReporter) WithValues(...any) logr.LogSink { return r }

// WithName implements logr.LogSink.
func (r *errorReporter) WithName(string) logr.LogSink { return r }

func (r *errorReporter) report(err error, msg string, keysAndValues ...any) {
	r.mu.Lock()

	now := r.now()
	if !now.Before(r.passEnd) {
		r.repeats.NextPass()

		// Absent for a whole pass: forget it.
		if !now.Before(r.passEnd.Add(errorRepeatInterval)) {
			r.repeats.NextPass()
		}

		r.passEnd = now.Add(errorRepeatInterval)
	}

	level := r.repeats.Level(msg, err.Error(), slog.LevelWarn)

	r.mu.Unlock()

	r.logger.Log(context.Background(), level, msg, append([]any{"error", err}, keysAndValues...)...)
}
