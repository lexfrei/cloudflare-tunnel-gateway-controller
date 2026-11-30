package logging

import (
	"log/slog"

	"github.com/cockroachdb/errors"
)

// DebugV is the logr verbosity that the controller's logr-to-slog sink
// renders at exactly slog.LevelDebug: it maps V(n) to slog level -n.
const DebugV = 4

// ErrUnknownLevel is returned by ParseLevel for a value outside
// debug, info, warn and error.
var ErrUnknownLevel = errors.New("unknown log level")

// ParseLevel maps a log-level setting to its slog level. An empty value means
// info; any other value must be one of debug, info, warn or error, exactly.
func ParseLevel(value string) (slog.Level, error) {
	switch value {
	case "", "info":
		return slog.LevelInfo, nil
	case "debug":
		return slog.LevelDebug, nil
	case "warn":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	}

	return slog.LevelInfo, errors.Wrapf(ErrUnknownLevel, "%q, want one of debug, info, warn, error", value)
}
