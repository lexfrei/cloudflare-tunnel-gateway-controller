package tunnel

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strconv"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/rs/zerolog"
	zlog "github.com/rs/zerolog/log"
)

const (
	cloudflaredComponent = "cloudflared"
	// collisionPrefix renames event keys that would duplicate a key the slog
	// handler or the bridge already writes.
	collisionPrefix = "cloudflared_"
	// slogLevelTrace sits below slog's debug as zerolog's trace sits below
	// its debug.
	slogLevelTrace = slog.LevelDebug - 4
)

var errNotJSONObject = errors.New("zerolog event is not a single JSON object")

// zerologBridge is the zerolog.LevelWriter cloudflared's loggers write to: it
// decodes each JSON event and re-emits it through the proxy's slog handler,
// which alone decides the threshold and the output format. It doubles as the
// zerolog.Sampler that keeps zerolog from building events the handler would
// discard.
type zerologBridge struct {
	handler slog.Handler
}

func newZerologBridge(logger *slog.Logger) *zerologBridge {
	return &zerologBridge{
		handler: logger.With(slog.String("component", cloudflaredComponent)).Handler(),
	}
}

// newZerologLogger returns the zerolog.Logger handed to cloudflared. It adds
// no timestamp of its own: the slog record carries the event time.
func newZerologLogger(logger *slog.Logger) zerolog.Logger {
	bridge := newZerologBridge(logger)

	return zerolog.New(bridge).Level(zerolog.TraceLevel).Sample(bridge)
}

// RouteGlobalLogs points zerolog's process-global logger, which some vendored
// cloudflared code logs through directly, at logger, and lowers zerolog's
// global level floor (debug by default) so logger's handler alone decides what
// is shown. The returned function restores the previous globals.
func RouteGlobalLogs(logger *slog.Logger) func() {
	prevLogger, prevLevel := zlog.Logger, zerolog.GlobalLevel()

	zerolog.SetGlobalLevel(zerolog.TraceLevel)

	zlog.Logger = newZerologLogger(logger)

	return func() {
		zlog.Logger = prevLogger

		zerolog.SetGlobalLevel(prevLevel)
	}
}

// Sample implements zerolog.Sampler.
func (b *zerologBridge) Sample(level zerolog.Level) bool {
	return b.handler.Enabled(context.Background(), slogLevelFromZerolog(level))
}

// Write handles an event whose level is unknown to the caller; the event's own
// level field decides.
func (b *zerologBridge) Write(payload []byte) (int, error) {
	return b.WriteLevel(zerolog.NoLevel, payload)
}

// WriteLevel never returns an error and never retains payload: zerolog
// reuses the buffer once this returns.
func (b *zerologBridge) WriteLevel(level zerolog.Level, payload []byte) (int, error) {
	ctx := context.Background()
	slogLevel := slogLevelFromZerolog(level)

	if level != zerolog.NoLevel && !b.handler.Enabled(ctx, slogLevel) {
		return len(payload), nil
	}

	event, ok := decodeEvent(payload)
	if !ok {
		b.reportUndecodable(ctx, max(slogLevel, slog.LevelWarn), payload)

		return len(payload), nil
	}

	if level == zerolog.NoLevel && event.level != nil {
		slogLevel = slogLevelFromZerolog(*event.level)
	}

	if !b.handler.Enabled(ctx, slogLevel) {
		return len(payload), nil
	}

	record := slog.NewRecord(event.time, slogLevel, event.message, 0)
	record.AddAttrs(event.attrs...)

	_ = b.handler.Handle(ctx, record)

	return len(payload), nil
}

func (b *zerologBridge) reportUndecodable(ctx context.Context, level slog.Level, payload []byte) {
	if !b.handler.Enabled(ctx, level) {
		return
	}

	record := slog.NewRecord(time.Now(), level, "undecodable cloudflared log event", 0)
	record.AddAttrs(slog.String("raw", string(bytes.TrimSuffix(payload, []byte("\n")))))

	_ = b.handler.Handle(ctx, record)
}

// slogLevelFromZerolog maps fatal and panic to error: the bridge only reports,
// and zerolog's own exit or panic for those levels happens in the caller.
func slogLevelFromZerolog(level zerolog.Level) slog.Level {
	switch level {
	case zerolog.DebugLevel:
		return slog.LevelDebug
	case zerolog.WarnLevel:
		return slog.LevelWarn
	case zerolog.ErrorLevel, zerolog.FatalLevel, zerolog.PanicLevel:
		return slog.LevelError
	case zerolog.InfoLevel, zerolog.NoLevel, zerolog.Disabled:
		return slog.LevelInfo
	case zerolog.TraceLevel:
		return slogLevelTrace
	default:
		// The numeric levels zerolog allows below trace.
		return slogLevelTrace
	}
}

type decodedEvent struct {
	time       time.Time
	level      *zerolog.Level
	message    string
	hasMessage bool
	attrs      []slog.Attr
}

// decodeEvent reports false when payload is not a single JSON object.
func decodeEvent(payload []byte) (decodedEvent, bool) {
	attrs, err := decodeObject(payload)
	if err != nil {
		return decodedEvent{}, false
	}

	event := decodedEvent{time: time.Now(), attrs: make([]slog.Attr, 0, len(attrs))}

	for _, attr := range attrs {
		previous, hadMessage := event.message, event.hasMessage

		if !event.consume(attr) {
			event.attrs = append(event.attrs, renameReserved(attr))

			continue
		}

		// Msg writes "message" last, so a field of the same name added
		// earlier is displaced, not dropped.
		if attr.Key == zerolog.MessageFieldName && hadMessage {
			event.attrs = append(event.attrs, slog.String(collisionPrefix+zerolog.MessageFieldName, previous))
		}
	}

	return event, true
}

// consume takes the keys zerolog itself writes and reports whether attr was
// one of them.
func (e *decodedEvent) consume(attr slog.Attr) bool {
	if attr.Value.Kind() != slog.KindString {
		return false
	}

	switch attr.Key {
	case zerolog.MessageFieldName:
		e.message, e.hasMessage = attr.Value.String(), true

		return true
	case zerolog.LevelFieldName:
		parsed, err := zerolog.ParseLevel(attr.Value.String())
		if err != nil {
			return false
		}

		e.level = &parsed

		return true
	case zerolog.TimestampFieldName:
		parsed, err := time.Parse(time.RFC3339Nano, attr.Value.String())
		if err != nil {
			return false
		}

		e.time = parsed

		return true
	}

	return false
}

func renameReserved(attr slog.Attr) slog.Attr {
	switch attr.Key {
	case slog.TimeKey, slog.LevelKey, slog.MessageKey, slog.SourceKey, "component":
		attr.Key = collisionPrefix + attr.Key
	}

	return attr
}

// decodeObject decodes one JSON object into attributes in source order,
// nested objects becoming groups. Trailing bytes other than whitespace are an
// error.
func decodeObject(payload []byte) ([]slog.Attr, error) {
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()

	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, errNotJSONObject
	}

	var attrs []slog.Attr

	for dec.More() {
		attr, err := decodeMember(dec)
		if err != nil {
			return nil, err
		}

		attrs = append(attrs, attr)
	}

	_, err = dec.Token()
	if err != nil {
		return nil, errors.Wrap(err, "read object end")
	}

	_, err = dec.Token()
	if !errors.Is(err, io.EOF) {
		return nil, errNotJSONObject
	}

	return attrs, nil
}

func decodeMember(dec *json.Decoder) (slog.Attr, error) {
	tok, err := dec.Token()
	if err != nil {
		return slog.Attr{}, errors.Wrap(err, "read key")
	}

	key, _ := tok.(string)

	var raw json.RawMessage

	err = dec.Decode(&raw)
	if err != nil {
		return slog.Attr{}, errors.Wrap(err, "read value")
	}

	if raw[0] == '{' {
		members, err := decodeObject(raw)
		if err != nil {
			return slog.Attr{}, err
		}

		return slog.Attr{Key: key, Value: slog.GroupValue(members...)}, nil
	}

	value, err := decodeScalar(raw)
	if err != nil {
		return slog.Attr{}, err
	}

	return slog.Attr{Key: key, Value: value}, nil
}

func decodeScalar(raw json.RawMessage) (slog.Value, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()

	var value any

	err := dec.Decode(&value)
	if err != nil {
		return slog.Value{}, errors.Wrap(err, "decode value")
	}

	switch typed := value.(type) {
	case string:
		return slog.StringValue(typed), nil
	case bool:
		return slog.BoolValue(typed), nil
	case json.Number:
		return numberValue(typed), nil
	default:
		// null, and arrays: the JSON handler marshals json.Number elements
		// back as the original digits.
		return slog.AnyValue(typed), nil
	}
}

// numberValue keeps a number that fits no int64, uint64 or float64 as its
// digits: the JSON handler cannot encode an infinity.
func numberValue(number json.Number) slog.Value {
	integer, err := number.Int64()
	if err == nil {
		return slog.Int64Value(integer)
	}

	unsigned, err := strconv.ParseUint(number.String(), 10, 64)
	if err == nil {
		return slog.Uint64Value(unsigned)
	}

	float, err := number.Float64()
	if err == nil {
		return slog.Float64Value(float)
	}

	return slog.StringValue(number.String())
}
