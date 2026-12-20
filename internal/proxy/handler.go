package proxy

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/net/http/httpguts"
)

// Handler is the main HTTP handler for the L7 proxy.
// It routes requests, applies filters, and proxies to backends.
type Handler struct {
	router *Router
	// bodyBufferBudget overrides bodyBufferBudget for the retry buffer;
	// zero keeps the default.
	bodyBufferBudget time.Duration
	// transports caches one http.RoundTripper per backend, keyed by
	// host|protocol|tlsFingerprint|headerTimeout (see transportKey). Every
	// dimension in the key is load-bearing for cache correctness:
	//   - protocol: flipping a Service's appProtocol (e.g. http -> h2c)
	//     evicts the stale HTTP/1.1 transport instead of masking the
	//     reconfiguration with a cached entry.
	//   - tlsFingerprint: adding, removing, or re-anchoring a
	//     BackendTLSPolicy (or its client-cert keypair) forces a fresh
	//     transport whose TLS config and presented identity match.
	//   - headerTimeout: ResponseHeaderTimeout is a *http.Transport field
	//     and stdlib does not let us override it per-call, so two routes
	//     with different per-rule timeouts against the same backend must
	//     not share the cached transport, or one route silently inherits
	//     the other's deadline.
	transports sync.Map // map[string]http.RoundTripper

	// wsDialTimeout bounds proxyWebSocketUpgrade's per-attempt TCP/TLS
	// dial to the backend. Zero means "use defaultWSDialTimeout". Set
	// via WithWSDialTimeout at construction time.
	wsDialTimeout time.Duration
	// wsHandshakeReadTimeout bounds proxyWebSocketUpgrade's wait for the
	// backend's 101 Switching Protocols response. Zero means "use
	// defaultWSHandshakeReadTimeout". Set via WithWSHandshakeReadTimeout.
	wsHandshakeReadTimeout time.Duration
	// wsIdleTimeout bounds an established WebSocket session that has
	// stopped carrying bytes in either direction. Zero means "use
	// defaultWSIdleTimeout". Set via WithWSIdleTimeout.
	wsIdleTimeout time.Duration

	// accessLog, when non-nil, emits a structured per-request log line
	// at the deferred tail of ServeHTTP. See maybeEmitAccessLog for the
	// exact field set. Nil = disabled = zero log volume on the happy
	// path (the wrapper, defer, and timer.Now are all gated on
	// non-nil). Set via WithAccessLog.
	accessLog *slog.Logger
	// accessLogSamplingRate is the [0,1] fraction of non-5xx requests
	// that get logged when accessLog is set. 5xx is always logged
	// regardless. Set via WithAccessLog; clamped by
	// shouldSampleAccessLog so operator typos (e.g. 50 instead of 0.5)
	// degrade to "always log" rather than "silently log nothing".
	accessLogSamplingRate float64
	// accessLogRandFn is the random source for sampling. Defaults to
	// math/rand/v2.Float64 in NewHandler. Tests don't override this
	// directly on a constructed Handler -- the per-fraction sampling
	// contract is pinned by ShouldSampleAccessLogForTest, which calls
	// shouldSampleAccessLog with a deterministic randFn argument
	// without going through the Handler at all.
	accessLogRandFn func() float64
	// accessLogStripQuery, when true, zeros the snapshot's query
	// field before it reaches the emission step. Designed for
	// operators whose applications carry tokens / signed-URL
	// credentials / PII in query strings and who can't reshape
	// upstream apps or scrub logs at the sink layer. Off by default
	// -- triage signal (?action=delete vs ?action=read) is usually
	// worth the bytes. Set via WithAccessLogStripQuery.
	accessLogStripQuery bool

	// allowXOriginalHost honours the client-supplied X-Original-Host header as
	// the routing key and backend Host. Off by default: the header is a
	// conformance-suite transport for unregistered test domains, and trusting
	// it lets any client steer to another hostname's backend. Set via
	// WithAllowXOriginalHost.
	allowXOriginalHost bool

	// metrics, when non-nil, records per-request data-plane instruments
	// (in-flight gauge, duration histogram, status-class counters, bytes,
	// backend errors). Nil = disabled = zero instrumentation cost on the hot
	// path. Set via WithMetrics.
	metrics *Metrics

	// mirrorMaxInFlight overrides the per-filter mirror dispatch limit; zero
	// keeps mirrorMaxLiveDispatches. The Router hands it to every mirror
	// filter it compiles. Set via WithMirrorMaxInFlight.
	mirrorMaxInFlight int64

	// tracingEnabled gates server-span creation in ServeHTTP. When false
	// (the default), ServeHTTP skips trace-context extraction, span start,
	// and the request-context rebuild entirely, so the disabled path stays
	// allocation-identical to before tracing existed. Set via WithTracing.
	tracingEnabled bool
	// tracer is the OpenTelemetry tracer used to start server spans. It is
	// captured from the global TracerProvider at construction; the global is
	// a delegating wrapper, so a provider installed by tracing.Setup before
	// or after NewHandler is honored at Start time. Only consulted when
	// tracingEnabled is true.
	tracer trace.Tracer
}

// HandlerOption configures a Handler at construction time. Use the
// With* helpers below to build option values; pass them to NewHandler.
type HandlerOption func(*Handler)

// WithWSDialTimeout overrides the default 30s WebSocket-backend dial
// timeout. Zero or negative values are ignored (the default stays in
// place); callers that want to disable the bound entirely should set
// a deliberately large value rather than zero.
func WithWSDialTimeout(d time.Duration) HandlerOption {
	return func(h *Handler) {
		if d > 0 {
			h.wsDialTimeout = d
		}
	}
}

// WithWSHandshakeReadTimeout overrides the default 30s WebSocket 101
// read deadline. Zero or negative values are ignored.
func WithWSHandshakeReadTimeout(d time.Duration) HandlerOption {
	return func(h *Handler) {
		if d > 0 {
			h.wsHandshakeReadTimeout = d
		}
	}
}

// WithWSIdleTimeout overrides the default 1h bound on an established
// WebSocket session that carries no bytes in either direction. Zero or
// negative values are ignored (the default stays in place); an operator
// whose sockets sit legitimately silent for longer raises this rather
// than disabling it, matching the other two WebSocket bounds.
func WithWSIdleTimeout(d time.Duration) HandlerOption {
	return func(h *Handler) {
		if d > 0 {
			h.wsIdleTimeout = d
		}
	}
}

// WithAccessLog enables structured per-request access logging on the
// handler. Nil logger disables (the option becomes a no-op) so the
// happy path stays zero-cost. samplingRate is the fraction of non-5xx
// requests to log (5xx is always logged regardless); clamped to [0,1]
// by shouldSampleAccessLog so operator typos degrade to "always log"
// rather than "silently log nothing".
//
// Emitted fields: method, host, path, query, status, bytes_written,
// duration_ms, user_agent. Route-binding context (matched hostname,
// backend URL) is NOT plumbed today -- the router result isn't
// visible to the deferred emission; a future enhancement can add a
// route_id once the router exposes a stable identifier.
func WithAccessLog(logger *slog.Logger, samplingRate float64) HandlerOption {
	return func(handler *Handler) {
		if logger == nil {
			return
		}

		handler.accessLog = logger
		handler.accessLogSamplingRate = samplingRate
	}
}

// WithAccessLogStripQuery toggles query-string elision in the
// emitted access log. When true, the `query` field is set to "" on
// every line regardless of the request URL -- defence-in-depth for
// applications that ride tokens / signed-URL credentials / PII in
// query parameters. The `path` field is unaffected (operators still
// see which endpoint was hit, just not which parameters carried
// token-shaped values). False (the default) keeps the verbatim
// query for triage signal.
//
// Standalone option (not folded into WithAccessLog's signature) so
// adding it doesn't churn the existing callers. No-op when access
// logging is disabled.
func WithAccessLogStripQuery(strip bool) HandlerOption {
	return func(handler *Handler) {
		handler.accessLogStripQuery = strip
	}
}

// WithAllowXOriginalHost makes the handler honour the X-Original-Host header
// as the routing key and the backend-facing Host, instead of stripping it.
//
// The header exists for the conformance and e2e suites, whose test domains are
// not registered on the Cloudflare account: the edge rejects a Host it does not
// host, so the intended Host travels out-of-band. The edge forwards arbitrary
// X-* headers from any client, so honouring it means a client that reaches one
// hostname can be routed to another hostname's backend on the same data plane,
// with the victim hostname's edge policy never evaluated. It must stay off in
// production; only the test deployments turn it on.
func WithAllowXOriginalHost(allow bool) HandlerOption {
	return func(handler *Handler) {
		handler.allowXOriginalHost = allow
	}
}

// WithMetrics enables data-plane Prometheus instrumentation on the handler.
// A nil Metrics leaves the handler uninstrumented (no-op option), keeping the
// disabled hot path byte-identical to the pre-metrics behaviour.
func WithMetrics(metrics *Metrics) HandlerOption {
	return func(handler *Handler) {
		handler.metrics = metrics
	}
}

// WithMirrorMaxInFlight sets how many dispatches each RequestMirror filter may
// keep in flight before it drops further copies. Zero or a negative value
// keeps the built-in limit.
func WithMirrorMaxInFlight(limit int) HandlerOption {
	return func(handler *Handler) {
		if limit > 0 {
			handler.mirrorMaxInFlight = int64(limit)
		}
	}
}

// WithTracing enables OpenTelemetry server spans on the handler. When set,
// ServeHTTP extracts the inbound W3C trace context, starts a SpanKindServer
// span, and stores it on the request context so outbound backend calls link
// back and access-log lines correlate by trace ID. instrumentationName labels
// the tracer (conventionally the service name, e.g. "proxy").
//
// The flag also gates the per-request countingResponseWriter and the request-
// context rebuild, so a handler built without this option performs exactly as
// it did before tracing existed — no extraction, no span, no extra allocation.
func WithTracing(instrumentationName string) HandlerOption {
	return func(handler *Handler) {
		handler.tracingEnabled = true
		handler.tracer = otel.Tracer(instrumentationName)
	}
}

// ruleHeaderTimeout derives the *http.Transport.ResponseHeaderTimeout to
// apply for a route's per-rule timeouts. Without a retry policy both Gateway
// API knobs -- timeouts.request (total) and timeouts.backendRequest
// (per-attempt) -- collapse onto the same transport-level header-only
// timeout, since a single backend attempt is the whole request, and the
// stricter (min) value wins. With a retry policy only backendRequest stays
// here, bounding each attempt; retryTransport enforces timeouts.request
// across all attempts. When neither is set the helper returns 0, which
// leaves ResponseHeaderTimeout at its stdlib default (no timeout) --
// callers can use the zero value as a "skip this knob" signal.
//
// Streaming-response contract: ResponseHeaderTimeout bounds only the
// time to receive response headers. Once headers arrive, the body
// streams freely. SSE / chunked / large-file / gRPC-server-streaming
// responses are no longer truncated at the timeout boundary, which
// fixes the per-rule-timeouts-kill-streaming-responses bug. Tests
// TestHandler_StreamingResponseSurvivesRequestTimeout and
// TestHandler_StreamingResponseSurvivesBackendTimeout pin the
// behaviour against regression.
func ruleHeaderTimeout(rule *RouteRule) time.Duration {
	timeouts := rule.Timeouts
	if timeouts == nil {
		return 0
	}

	if rule.Retry != nil {
		return timeouts.Backend
	}

	switch {
	case timeouts.Request > 0 && timeouts.Backend > 0:
		return min(timeouts.Request, timeouts.Backend)
	case timeouts.Request > 0:
		return timeouts.Request
	case timeouts.Backend > 0:
		return timeouts.Backend
	default:
		return 0
	}
}

// transportKey forms the cache key for a backend transport. Host, protocol,
// TLS identity, AND the response-header timeout all participate so that a
// config push which adds, removes, or re-anchors a BackendTLSPolicy -- or
// changes the rule's per-route timeouts -- forces a fresh transport instead
// of reusing a stale one. tlsFingerprint hashes the CA + ServerName + SANs
// into a short stable string. The header timeout participates because it is
// set on the *http.Transport itself (ResponseHeaderTimeout) and stdlib does
// not let us override it per-call; without including it in the key, a route
// reconfigured from `Request: 5s` to `Request: 30s` would silently keep
// using the cached 5s transport.
func transportKey(host string, protocol BackendProtocol, backendTLS *BackendTLSConfig, headerTimeout time.Duration) string {
	return host + "|" + string(protocol) + "|" + tlsFingerprint(backendTLS) + "|" + headerTimeout.String()
}

// tlsFingerprint returns a stable short hash of the TLS config, or "" when nil.
// The hash covers CA + ServerName + DNS SANs + URI SANs + client keypair so
// any change to the effective trust policy or the presented client identity
// evicts the cached transport. The client cert section is hashed last so
// existing keys with no client cert keep their byte layout intact (the
// trailing separator + empty payload is collision-free with prior URI SANs).
func tlsFingerprint(backendTLS *BackendTLSConfig) string {
	if backendTLS == nil {
		return ""
	}

	hasher := sha256.New()
	hasher.Write([]byte(backendTLS.CABundlePEM))
	hasher.Write([]byte{0})
	hasher.Write([]byte(backendTLS.ServerName))
	hasher.Write([]byte{0})

	for _, san := range backendTLS.SubjectAltNames {
		hasher.Write([]byte(san))
		hasher.Write([]byte{0})
	}
	// Use a distinct separator between DNS and URI SAN sections so a config
	// with DNS "foo" + URI "" can't collide with one carrying URI "foo" + DNS "".
	hasher.Write([]byte("|uri|"))

	for _, sanURI := range backendTLS.SubjectAltNameURIs {
		hasher.Write([]byte(sanURI))
		hasher.Write([]byte{0})
	}
	// Distinct separator before the client keypair so two Gateways serving
	// the same backend host with different client certs never share a
	// transport (each would otherwise present the cached transport's cert).
	hasher.Write([]byte("|client|"))
	hasher.Write(backendTLS.ClientCertPEM)
	hasher.Write([]byte{0})
	hasher.Write(backendTLS.ClientKeyPEM)

	sum := hasher.Sum(nil)

	return hex.EncodeToString(sum[:8])
}

// NewHandler creates a new proxy Handler backed by the given Router.
// Optional HandlerOption arguments configure per-Handler knobs (WebSocket
// dial / handshake timeouts, etc.); zero options leaves the package
// defaults in place.
func NewHandler(router *Router, opts ...HandlerOption) *Handler {
	handler := &Handler{
		router:          router,
		accessLogRandFn: rand.Float64,
	}

	for _, opt := range opts {
		opt(handler)
	}

	return handler
}

// RecordContainedPanic counts a panic the tunnel adapter recovered from while
// this handler served a request. It implements tunnel.PanicRecorder.
func (h *Handler) RecordContainedPanic() {
	h.metrics.containedPanic(panicSiteRequest)
}

// writeRuleUnavailable handles the rule-level fail-closed path: when the
// controller marked a matched rule unservable as written (e.g. it carries an
// unsupported filter type whose effect cannot be honoured), or the router did
// because one of its filters failed to compile here, the Gateway API
// spec requires matched requests to receive an HTTP error rather than be served
// without the dropped config. Returns true when it wrote the error, so the
// caller short-circuits before backend selection, the WebSocket upgrade, and
// the filter pipeline — all of which would otherwise reach the backend.
func writeRuleUnavailable(writer http.ResponseWriter, req *http.Request, rule *RouteRule) bool {
	if rule == nil || rule.UnavailableStatus == 0 {
		return false
	}

	writeUnavailable(writer, req, rule.UnavailableStatus, http.StatusText(rule.UnavailableStatus))

	return true
}

// writeUnavailable answers a request the proxy will not or could not forward. GRPCRoute
// requires UNAVAILABLE where HTTPRoute requires an HTTP error status, and a
// gRPC client cannot read an HTTP status (it sees Unknown), so a gRPC request
// gets a trailers-only UNAVAILABLE whatever the configured status, also on an
// HTTPRoute rule, where the spec asks for the HTTP status.
func writeUnavailable(writer http.ResponseWriter, req *http.Request, status int, message string) {
	if isGRPCRequest(req) {
		if counted, ok := writer.(*countingResponseWriter); ok {
			counted.proxyGRPCFailure.Store(true)
		}

		writeGRPCStatus(writer, grpcStatusUnavailable, message)

		return
	}

	http.Error(writer, message, status)
}

// ServeHTTP implements http.Handler.
func (h *Handler) ServeHTTP(writer http.ResponseWriter, req *http.Request) {
	dropUntrustedHeaders(req, h.allowXOriginalHost)

	writer, req, finishInstrumentation, metricsState := h.instrumentRequest(writer, req)

	defer finishInstrumentation()

	// After instrumentation, so the access log and span keep the path as sent.
	canonicalizeRequestPath(req.URL)

	input := h.router.prepare(req)

	if runListenerChain(writer, req, input) {
		return
	}

	result := h.router.routeWith(req, input)
	if result == nil {
		// A gRPC client reads its status from the grpc-status trailer, not the
		// HTTP status; a bare HTTP 404 reaches it as "stream closed without
		// trailers" (Internal) over the real tunnel. The Gateway API spec
		// (v1.6.0, #4408) requires an unmatched gRPC request to surface as
		// Unimplemented, so emit a trailers-only gRPC response for it.
		if isGRPCRequest(req) {
			writeGRPCStatus(writer, grpcStatusUnimplemented, "no matching route")

			return
		}

		http.Error(writer, "no matching route", http.StatusNotFound)

		return
	}

	// Backfill the config-bounded hostname pattern for the metric labels
	// (nil-safe; "" when metrics are disabled or no hostname matched).
	metricsState.setHostname(result.MatchedHostname)

	if writeMatchedRuleUnavailable(writer, req, result, input) {
		return
	}

	// Per-rule timeouts (Request / BackendRequest) are enforced
	// downstream by the cached transport's ResponseHeaderTimeout
	// (set in newTransport from ruleHeaderTimeout) and, for a rule with a
	// retry policy, by retryTransport's request budget. No
	// context.WithTimeout wrapping here -- that would cancel the
	// body read and truncate streaming responses. See ruleHeaderTimeout
	// for the full rationale.

	// Store matched prefix in request context for URL rewrite filters.
	if result.MatchedPrefix != "" {
		//nolint:contextcheck // derived from req.Context(); contextcheck loses request provenance through instrumentRequest's returned request
		req = req.WithContext(context.WithValue(req.Context(), matchedPrefixKey{}, result.MatchedPrefix))
	}

	// Apply pre-compiled rule-level request filters.
	redirectResp := ApplyRequestFilters(result.Filters, req)
	if redirectResp != nil {
		defer redirectResp.Body.Close()

		writeRedirectResponse(writer, redirectResp)

		return
	}

	// Apply backend-specific filters (e.g., per-backend header modifiers).
	if len(result.BackendFilters) > 0 {
		redirectResp = ApplyRequestFilters(result.BackendFilters, req)
		if redirectResp != nil {
			defer redirectResp.Body.Close()

			writeRedirectResponse(writer, redirectResp)

			return
		}
	}

	h.proxyToBackend(writer, req, result)
}

// dropUntrustedHeaders removes the headers a client must not be able to set.
func dropUntrustedHeaders(req *http.Request, allowXOriginalHost bool) {
	// Stripped here rather than at each read so no downstream path — routing,
	// the backend Host, the WebSocket upgrade clone — can reintroduce trust in
	// a client-supplied header. See WithAllowXOriginalHost.
	if !allowXOriginalHost {
		req.Header.Del(originalHostHeader)
		req.Header.Del(originalProtoHeader)
		req.Header.Del(originalPortHeader)
	}

	// The rewrite marker is proxy-owned: a URLRewrite filter sets it later in
	// this same call to record that it chose the Host. Dropping any inbound
	// copy first keeps a client from forging that decision.
	req.Header.Del(hostRewrittenHeader)
}

// writeMatchedRuleUnavailable answers a matched rule that must not be served:
// a guarded rule whose listener chain did not allow this request, or a rule
// with an UnavailableStatus. It reports whether it answered.
func writeMatchedRuleUnavailable(writer http.ResponseWriter, req *http.Request, result *RouteResult, input *routeInput) bool {
	if !guardSatisfied(result.guard, input) {
		writeUnavailable(writer, req, http.StatusInternalServerError, listenerChainUnavailable)

		return true
	}

	return writeRuleUnavailable(writer, req, result.Rule)
}

// grpcStatusUnimplemented is the gRPC status code (google.golang.org/grpc/codes
// Unimplemented) for a method/route that does not exist. Kept as a plain string
// so the data plane does not depend on the grpc-go codes package for one value.
const grpcStatusUnimplemented = "12"

// grpcStatusUnavailable is codes.Unavailable.
const grpcStatusUnavailable = "14"

// isGRPCRequest reports whether req is a gRPC call, identified by its
// content type; see isGRPCContentType.
func isGRPCRequest(req *http.Request) bool {
	return isGRPCContentType(req.Header.Get("Content-Type"))
}

// isGRPCContentType leaves out gRPC-Web ("application/grpc-web..."): its
// status travels in the response body, and a browser client cannot read one
// sent as an HTTP trailer.
func isGRPCContentType(contentType string) bool {
	rest, ok := strings.CutPrefix(contentType, "application/grpc")

	return ok && (rest == "" || rest[0] == '+' || rest[0] == ';')
}

// writeGRPCStatus writes a trailers-only gRPC response: HTTP 200 with the status
// carried in the grpc-status trailer, which is where a gRPC client reads it. A
// bare HTTP error status reaches a gRPC client as "stream closed without
// trailers" (Internal). Over the tunnel the trailer bridge in
// internal/tunnel/origin.go replays the http.TrailerPrefix entries via
// cloudflared's AddTrailer; in standalone mode the Go HTTP/2 server emits them
// natively — one code path serves both.
func writeGRPCStatus(writer http.ResponseWriter, status, message string) {
	writer.Header().Set("Content-Type", "application/grpc")
	writer.WriteHeader(http.StatusOK)
	writer.Header().Set(http.TrailerPrefix+"Grpc-Status", status)
	writer.Header().Set(http.TrailerPrefix+"Grpc-Message", message)
}

// startServerSpan extracts the inbound W3C trace context and starts a
// SpanKindServer span, returning the request re-based onto the span's context
// plus the span itself. The span name is the HTTP method (low cardinality — no
// route template is available at this layer).
//
// The returned span is ended by the caller via endServerSpan in a deferred
// call; spancheck cannot follow that cross-function lifecycle.
//
//nolint:spancheck // span is ended by the caller's deferred endServerSpan
func startServerSpan(tracer trace.Tracer, req *http.Request) (*http.Request, trace.Span) {
	ctx := otel.GetTextMapPropagator().Extract(req.Context(), propagation.HeaderCarrier(req.Header))

	ctx, span := tracer.Start(ctx, req.Method,
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(
			attribute.String("http.request.method", req.Method),
			attribute.String("url.path", req.URL.Path),
			attribute.String("server.address", req.Host),
		),
	)

	return req.WithContext(ctx), span
}

// endServerSpan records the response outcome on the server span and ends it.
// When counted is nil (no status captured) it just ends the span.
//
// The status 101 carve-out mirrors maybeEmitAccessLog: a WebSocket upgrade
// hijacks the connection and the span's duration spans the whole session, so
// recording latency-shaped status attributes would mislead — instead the span
// is tagged as an upgrade. A 5xx status marks the span as an error so it
// surfaces in trace-backend error views.
func endServerSpan(span trace.Span, counted *countingResponseWriter) {
	if counted != nil {
		switch status := counted.Status(); {
		case status == http.StatusSwitchingProtocols:
			span.SetAttributes(attribute.Bool("http.connection.upgrade", true))
		case status != 0:
			span.SetAttributes(attribute.Int("http.response.status_code", status))

			switch {
			case status >= http.StatusInternalServerError:
				span.SetStatus(codes.Error, http.StatusText(status))
			case counted.serverFailure():
				span.SetStatus(codes.Error, "grpc-status UNAVAILABLE")
			}
		}
	}

	span.End()
}

// PruneTransports removes cached transports whose composite key
// (host|protocol|tlsFingerprint|headerTimeout) is no longer present in
// activeKeys, closing their idle connections to prevent resource
// leaks. Keys are formed by transportKey; activeKeys is derived from
// the current config by extractActiveTransportKeys, which mirrors the
// exact key composition used by getTransport so a config change in
// any of those four dimensions cleanly evicts the stale entry.
func (h *Handler) PruneTransports(activeKeys map[string]bool) {
	h.transports.Range(func(rawKey, value any) bool {
		key, ok := rawKey.(string)
		if !ok {
			return true
		}

		if activeKeys[key] {
			return true
		}

		h.transports.Delete(key)

		if closer, castOK := value.(interface{ CloseIdleConnections() }); castOK {
			closer.CloseIdleConnections()
		}

		return true
	})
}

// TransportFactory hands out RoundTrippers from the Handler's shared
// per-cert pool. Used by filters that need their own dial leg with the
// same TLS / protocol / header-timeout semantics as the main backend
// dial: the RequestMirror filter, which would otherwise dial cleartext
// through the global mirrorClient and silently bypass any BackendTLSPolicy
// attached to its destination, and the ExternalAuth filter.
type TransportFactory func(host string, protocol BackendProtocol, backendTLS *BackendTLSConfig, headerTimeout time.Duration) http.RoundTripper

// TransportFactory returns a closure over Handler.getTransport so
// filters can borrow the same per-cert pool the main leg uses. The
// returned function is a thin adapter — calling it has identical
// semantics to a direct getTransport call, including pool sharing,
// PruneTransports eviction, and the headerTimeout-as-part-of-key rule.
//
// Pure method: the Handler's hot-path is unchanged; no internal state
// is mutated, no new fields are introduced.
func (h *Handler) TransportFactory() TransportFactory {
	return h.getTransport
}

// instrumentRequest assembles the per-request observability pipeline shared
// by metrics, tracing, and access logging:
//
//   - countingResponseWriter: created only when at least one consumer is
//     enabled, so the fully-disabled path skips the wrapper entirely. The
//     wrapper delegates Hijack / Flush / ReadFrom, staying transparent to the
//     tunnel-mode WebSocket hijack and gRPC trailer bridge.
//   - metrics: in-flight accounting starts here; the hostname label is
//     backfilled by ServeHTTP right after routing via the returned state.
//   - tracing: the server span is started before the access-log snapshot so
//     the emitted line sees the traced context.
//   - access log: the snapshot is taken before filters run so a URL rewrite
//     cannot hide the client-observable original path from the log.
//
// Returns the (possibly wrapped) writer and (possibly span-rebased) request
// plus a single tail the caller MUST defer; the tail preserves the historic
// emission order (access log, then span end) and releases the metrics gauges
// last.
func (h *Handler) instrumentRequest(
	writer http.ResponseWriter,
	req *http.Request,
) (http.ResponseWriter, *http.Request, func(), *metricsRequestState) {
	var counted *countingResponseWriter
	if h.accessLog != nil || h.tracingEnabled || h.metrics != nil {
		counted = newCountingResponseWriter(writer)
		writer = counted
		req = req.WithContext(context.WithValue(req.Context(), countedWriterKey{}, counted))
	}

	var metricsState *metricsRequestState
	if h.metrics != nil {
		metricsState = h.metrics.beginRequest(counted, req)
	}

	var span trace.Span
	if h.tracingEnabled {
		req, span = startServerSpan(h.tracer, req)
	}

	var (
		snapshot *accessLogSnapshot
		start    time.Time
		auth     *externalAuthOutcome
	)

	if h.accessLog != nil {
		snapshot, start = newAccessLogSnapshot(req, h.accessLogStripQuery)
		req, auth = withExternalAuthOutcome(req)
	}

	finish := func() {
		if h.accessLog != nil {
			h.maybeEmitAccessLog(counted, req, snapshot, start, auth)
		}

		if h.tracingEnabled {
			endServerSpan(span, counted)
		}

		if metricsState != nil {
			metricsState.finish()
		}
	}

	return writer, req, finish, metricsState
}

// effectiveWSDialTimeout returns the configured WebSocket-backend dial
// timeout or the package default when none was set. Method (not field
// access) so the zero-value fallback lives next to the field rather
// than at every call site.
func (h *Handler) effectiveWSDialTimeout() time.Duration {
	if h.wsDialTimeout > 0 {
		return h.wsDialTimeout
	}

	return defaultWSDialTimeout
}

// effectiveWSHandshakeReadTimeout returns the configured 101-read
// deadline or the package default when none was set.
func (h *Handler) effectiveWSHandshakeReadTimeout() time.Duration {
	if h.wsHandshakeReadTimeout > 0 {
		return h.wsHandshakeReadTimeout
	}

	return defaultWSHandshakeReadTimeout
}

// effectiveWSIdleTimeout returns the configured idle bound for an
// established WebSocket session, or the package default when unset.
func (h *Handler) effectiveWSIdleTimeout() time.Duration {
	if h.wsIdleTimeout > 0 {
		return h.wsIdleTimeout
	}

	return defaultWSIdleTimeout
}

// proxyToBackend selects the backend from the route result and proxies the request.
func (h *Handler) proxyToBackend(writer http.ResponseWriter, req *http.Request, result *RouteResult) {
	// No backend available — this happens when all backend refs are invalid
	// (unsupported Kind, missing ReferenceGrant, non-existent Service),
	// when all backends have zero weight, or for redirect-only rules where
	// the redirect filter did not fire.
	// Per Gateway API spec: return 500 when backend refs cannot be resolved.
	if result.BackendIdx < 0 || result.BackendIdx >= len(result.Rule.Backends) {
		if len(result.Rule.Backends) > 0 {
			slog.Warn("all backends have zero weight; no traffic routed per Gateway API spec",
				slog.Int("backend_count", len(result.Rule.Backends)))
		}

		writeUnavailable(writer, req, http.StatusInternalServerError, "no backend available for this route")

		return
	}

	backend := result.Rule.Backends[result.BackendIdx]

	// An invalid backendRef stays in the weighted pool (so its traffic
	// fraction is preserved) but must not be dialed: return the marked status
	// — 500 for an invalid ref per the Gateway API spec — instead of dialing a
	// dead address and surfacing a 502. See BackendRef.UnavailableStatus.
	if backend.UnavailableStatus != 0 {
		writeUnavailable(writer, req, backend.UnavailableStatus, "backend unavailable")

		return
	}

	backendURL, err := url.Parse(backend.URL)
	if err != nil {
		writeUnavailable(writer, req, http.StatusInternalServerError, "invalid backend URL")

		return
	}

	// A backend URL still carrying the ExternalBackend sentinel scheme means it
	// escaped resolveExternalBackends with UnavailableStatus == 0 (only reachable
	// via a future ordering regression in buildProxyConfig). Return a clean 500
	// here rather than letting the unknown scheme reach a dial and surface an
	// opaque 502 — this is what makes the "never dialed" guarantee on
	// externalBackendScheme literally true.
	if backendURL.Scheme == externalBackendScheme {
		writeUnavailable(writer, req, http.StatusInternalServerError, "backend unavailable")

		return
	}

	// Merge rule-level and backend-specific filters for response processing.
	// slices.Concat allocates a fresh slice; using append on result.Filters
	// would alias its backing array if cap > len and races against concurrent
	// requests reading the same compiled rule. Computed once and shared
	// between the WS upgrade and non-upgrade branches so both paths apply
	// the same ResponseFilter pipeline, consistent with the non-upgrade
	// path's httputil.ReverseProxy.ModifyResponse callback.
	allFilters := slices.Concat(result.Filters, result.BackendFilters)

	// WebSocket upgrade: bypass httputil.ReverseProxy. ReverseProxy's
	// handleUpgradeResponse calls Hijack() on the writer BEFORE writing
	// the 101 status, then writes the raw HTTP/1.1 status line onto the
	// hijacked conn. That fails over cloudflared's HTTP/2 transport
	// because http2RespWriter.Hijack requires statusWritten=true and the
	// raw HTTP/1.1 bytes don't translate into HTTP/2 DATA frames the edge
	// can re-frame back to a client 101 — the client sees 403 / 502
	// instead of a successful upgrade. proxyWebSocketUpgrade does the
	// dial/handshake/hijack/pipe sequence directly; see the comment on
	// that method for the protocol-level details.
	if shouldUseWebSocketUpgradePath(req, backend.WebSocket) {
		h.proxyWebSocketUpgrade(writer, req, backendURL, backend.TLS, allFilters, result.MatchedHostname)

		return
	}

	// Per-rule Backend timeout flows into the transport's
	// ResponseHeaderTimeout (alongside the Request timeout unless the
	// rule retries; see ruleHeaderTimeout). The header-only timing isolates the
	// header phase from the body phase, so streaming responses are
	// not killed at the timeout boundary. See ServeHTTP's per-rule
	// timeout comment for the rationale.
	headerTimeout := ruleHeaderTimeout(result.Rule)

	proxy := h.createReverseProxy(backendURL, backend.Protocol, backend.TLS, allFilters, headerTimeout, result.MatchedHostname)
	if result.Rule.Retry != nil {
		proxy.Transport = &retryTransport{
			next:           proxy.Transport,
			policy:         result.Rule.Retry,
			requestTimeout: ruleRequestTimeout(result.Rule),
			metrics:        h.metrics,
			hostname:       result.MatchedHostname,
			bufferBudget:   h.bodyBufferBudget,
		}
	}

	proxy.ServeHTTP(writer, req)
}

// createReverseProxy builds an httputil.ReverseProxy for the given backend.
// headerTimeout (the rule-derived response-header deadline; see
// ruleHeaderTimeout) becomes part of the transport cache key and the
// resulting transport's ResponseHeaderTimeout. Zero means "no header
// deadline". hostname is the matched config pattern used to label
// backend-error metrics.
func (h *Handler) createReverseProxy(backendURL *url.URL, protocol BackendProtocol, backendTLS *BackendTLSConfig, filters []Filter, headerTimeout time.Duration, hostname string) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite: func(proxyReq *httputil.ProxyRequest) {
			req := proxyReq.Out
			restoreForwardingHeaders(req.Header, proxyReq.In.Header, proxyReq.In.RemoteAddr)

			// Upgrades are served only by proxyWebSocketUpgrade, for
			// backends with WebSocket enabled; everything reaching
			// ReverseProxy is forwarded as plain HTTP. ReverseProxy has
			// already dropped the client's hop-by-hop headers and re-added
			// exactly "Connection: Upgrade" plus Upgrade, so deleting both
			// leaves no other Connection token behind. Without this the
			// backend could answer 101 and ReverseProxy would hijack before
			// writing a status: the HTTP/2 tunnel writer refuses that with a
			// 502, and the QUIC one allows it, so the raw 101 lands on the
			// stream before any response metadata reaches the edge.
			req.Header.Del("Upgrade")
			req.Header.Del("Connection")

			// Undo stdlib's pre-Rewrite query normalization (url.ParseQuery
			// re-encode: drops semicolon-separated params, reorders the
			// rest). Route matching — query matches included — already ran
			// on the inbound request, so the outbound query is pure backend
			// payload and belongs to it byte-for-byte.
			req.URL.RawQuery = proxyReq.In.URL.RawQuery

			req.URL.Scheme = backendURL.Scheme
			req.URL.Host = backendURL.Host
			applyBackendBasePath(req.URL, backendURL.Path, backendURL.RawQuery)

			// Preserve the original Host header per Gateway API spec.
			// Only override it if a URLRewrite filter explicitly set a new host.
			hostRewritten := isHostRewritten(req)
			if hostRewritten {
				req.Header.Del(hostRewrittenHeader)
			}

			// When X-Original-Host is present (set by TunnelRoundTripper to
			// bypass Cloudflare edge Host validation), restore it as the
			// request Host so the backend sees the intended hostname.
			// Skip restoration if a URL rewrite filter has explicitly set
			// a new host — the filter's host takes precedence.
			if !hostRewritten {
				if origHost := req.Header.Get(originalHostHeader); origHost != "" {
					req.Host = origHost
				}
			}

			req.Header.Del(originalHostHeader)
			req.Header.Del(originalProtoHeader)
			req.Header.Del(originalPortHeader)
		},
		Transport:    h.backendTransport(backendURL.Host, protocol, backendTLS, headerTimeout),
		ErrorHandler: h.proxyErrorHandler(hostname),
		ModifyResponse: func(resp *http.Response) error {
			// Rewrite strips the upgrade, so a 101 here was never asked
			// for. Failing it makes ReverseProxy close the switched
			// connection, which its own upgrade-mismatch path leaves open,
			// and still answer 502.
			if resp.StatusCode == http.StatusSwitchingProtocols {
				return errUnrequestedSwitch
			}

			if isGRPCRequest(resp.Request) && !isGRPCResponse(resp) {
				replaceWithGRPCStatus(resp)
			}

			ApplyResponseFilters(filters, resp)

			return nil
		},
	}
}

// errUnrequestedSwitch fails a 101 from a backend on the plain leg.
var errUnrequestedSwitch = errors.New("backend switched protocols without an upgrade request")

// restoreForwardingHeaders puts the inbound Forwarded / X-Forwarded-* headers
// from src on an outbound header dst and appends the immediate peer,
// remoteAddr, to X-Forwarded-For. Every leg to a backend calls it after its
// hop-by-hop pass, so a client naming these headers in Connection cannot strip
// them. httputil.ReverseProxy strips all four from pr.Out before
// calling Rewrite — anti-spoofing for proxies that mint their own values via
// SetXForwarded. This proxy's upstream hop is the Cloudflare edge (or an
// in-cluster hop), whose forwarding headers carry the real client IP and
// scheme, so they must reach the backend intact. SetXForwarded is the wrong
// tool here: it discards the inbound chain and invents X-Forwarded-Host/Proto
// from the local request.
func restoreForwardingHeaders(dst, src http.Header, remoteAddr string) {
	for _, name := range []string{headerForwarded, headerXFHost, headerXFProto} {
		if vals := src.Values(name); len(vals) > 0 {
			dst[name] = slices.Clone(vals)
		}
	}

	xff := strings.Join(src.Values(headerXFF), ", ")

	clientIP, _, err := net.SplitHostPort(remoteAddr)
	if err == nil {
		if xff != "" {
			xff += ", "
		}

		xff += clientIP
	}

	if xff != "" {
		dst.Set(headerXFF, xff)
	}
}

// applyBackendBasePath prepends a backend base path (e.g. an ExternalBackend's
// spec.path) to target's path, joining with exactly one slash — the single-host
// join httputil.NewSingleHostReverseProxy performs that the hand-written
// Rewrite func (and the WebSocket upgrade builder) otherwise skip. It also merges
// the base path's query parameters (the "x=1" in a spec.path of "/v1?x=1") into
// target's query via mergeBackendBaseQuery. A base of "" or "/" with no query —
// the form every Service / ServiceImport backend URL takes — is a no-op, so only
// an ExternalBackend with a declared base path or query is affected.
func applyBackendBasePath(target *url.URL, base, baseRawQuery string) {
	if base != "" && base != "/" {
		target.Path = joinBackendBasePath(base, target.Path)
		if target.RawPath != "" {
			target.RawPath = joinBackendBasePath(base, target.RawPath)
		}
	}

	if baseRawQuery != "" {
		target.RawQuery = mergeBackendBaseQuery(baseRawQuery, target.RawQuery)
	}
}

// mergeBackendBaseQuery merges a backend base path's query parameters into the
// request's query. Request parameters take precedence: a key present in the
// request keeps its request value(s), and only base keys absent from the request
// are appended. The request's RawQuery is preserved verbatim (order and
// encoding) so an order-sensitive backend sees the client's parameters
// unchanged, with the base defaults appended after, sorted among themselves.
func mergeBackendBaseQuery(baseRawQuery, reqRawQuery string) string {
	// A malformed base query yields whatever ParseQuery could decode; an empty
	// result simply leaves the request query untouched.
	baseValues, _ := url.ParseQuery(baseRawQuery)
	if len(baseValues) == 0 {
		return reqRawQuery
	}

	reqValues, _ := url.ParseQuery(reqRawQuery)

	extra := url.Values{}

	for key, vals := range baseValues {
		if _, present := reqValues[key]; !present {
			extra[key] = vals
		}
	}

	if len(extra) == 0 {
		return reqRawQuery
	}

	if reqRawQuery == "" {
		return extra.Encode()
	}

	return reqRawQuery + "&" + extra.Encode()
}

// joinBackendBasePath joins a base path and a request path with exactly one
// slash, mirroring net/http/httputil's unexported singleJoiningSlash.
func joinBackendBasePath(base, reqPath string) string {
	baseSlash := strings.HasSuffix(base, "/")
	reqSlash := strings.HasPrefix(reqPath, "/")

	switch {
	case baseSlash && reqSlash:
		return base + reqPath[1:]
	case !baseSlash && !reqSlash:
		return base + "/" + reqPath
	default:
		return base + reqPath
	}
}

// backendTransport returns the round tripper for a backend dial. When tracing
// is enabled it wraps the cached transport with otelhttp.NewTransport so the
// proxy emits a SpanKindClient span per backend call and injects the server
// span's W3C trace context (traceparent / tracestate) into the outbound
// request, giving the backend a parent that points at the proxy's client span.
//
// The wrap is applied here at the use site, NOT stored in the pool: the pool
// caches the underlying *http.Transport, which is what
// PruneTransports needs to reach for CloseIdleConnections. The otelhttp wrapper
// does not expose CloseIdleConnections, so caching the wrapper would leak idle
// connections on eviction.
func (h *Handler) backendTransport(host string, protocol BackendProtocol, backendTLS *BackendTLSConfig, headerTimeout time.Duration) http.RoundTripper {
	rt := h.getTransport(host, protocol, backendTLS, headerTimeout)
	if !h.tracingEnabled {
		return rt
	}

	return otelhttp.NewTransport(rt)
}

// getTransport returns a shared transport for the given backend host /
// protocol / TLS / header-timeout tuple. The cache key includes the
// header timeout because ResponseHeaderTimeout is a *http.Transport
// field, not per-call -- two routes with different per-rule timeouts
// against the same backend must NOT share the cached transport, or one
// route silently inherits the other's deadline.
func (h *Handler) getTransport(host string, protocol BackendProtocol, backendTLS *BackendTLSConfig, headerTimeout time.Duration) http.RoundTripper {
	key := transportKey(host, protocol, backendTLS, headerTimeout)

	if transport, ok := h.transports.Load(key); ok {
		if rt, castOK := transport.(http.RoundTripper); castOK {
			return rt
		}
	}

	var transport http.RoundTripper
	if protocol == backendProtocolExternalAuth {
		transport = newExternalAuthTransport(host, backendTLS)
	} else {
		transport = newTransport(protocol, backendTLS, headerTimeout)
	}

	actual, _ := h.transports.LoadOrStore(key, transport)

	if rt, ok := actual.(http.RoundTripper); ok {
		return rt
	}

	return transport
}

// h2cSendPingTimeout sends an HTTP/2 PING on the multiplexed connection after
// this much idle time so a dead TCP connection (NodePort flap, kube-proxy
// churn, NAT timeout) gets evicted instead of blocking new requests.
const h2cSendPingTimeout = 30 * time.Second

// h2cPingTimeout bounds how long the transport waits for a PING ACK before
// declaring the connection dead and closing it.
const h2cPingTimeout = 15 * time.Second

// h2cDialTimeout caps the time spent on a single TCP SYN to an h2c backend.
// Without this, a SYN against a gone pod hangs on kernel TCP defaults
// (often >1 min), stalling the request goroutine well past any sensible
// request budget. The value mirrors http.DefaultTransport's dialer.
const h2cDialTimeout = 30 * time.Second

// h2cDialKeepAlive matches http.DefaultTransport's dialer KeepAlive so TCP
// keepalives evict half-closed connections from the pool.
const h2cDialKeepAlive = 30 * time.Second

// newH2CDialer constructs the net.Dialer used for h2c backend connections.
// Exported indirectly via export_test.go so tests can assert the timeout fields.
func newH2CDialer() *net.Dialer {
	return &net.Dialer{
		Timeout:   h2cDialTimeout,
		KeepAlive: h2cDialKeepAlive,
	}
}

// newTransport builds a backend transport for the given protocol and optional
// TLS policy. Precedence: when backendTLS is set, the proxy dials TLS (HTTPS,
// with HTTP/2 auto-negotiated via ALPN) — h2c (cleartext) cannot coexist with
// TLS, so the protocol marker is intentionally ignored in that path. Otherwise
// h2c uses an HTTP/2 plaintext transport; default is a clone of the stdlib
// transport.
//
// headerTimeout (zero = unbounded) becomes the resulting *http.Transport's
// ResponseHeaderTimeout on every path; net/http applies it to HTTP/2
// streams as well as HTTP/1.1.
func newTransport(protocol BackendProtocol, backendTLS *BackendTLSConfig, headerTimeout time.Duration) http.RoundTripper {
	if backendTLS != nil {
		return newTLSTransport(backendTLS, headerTimeout)
	}

	if protocol == BackendProtocolH2C {
		return newH2CTransport(headerTimeout)
	}

	if defaultTransport, ok := http.DefaultTransport.(*http.Transport); ok {
		cloned := defaultTransport.Clone()
		cloned.ResponseHeaderTimeout = headerTimeout

		return cloned
	}

	return http.DefaultTransport
}

// newH2CTransport speaks HTTP/2 with prior knowledge over cleartext TCP.
// Leaving HTTP1 out of Protocols is what makes http:// URLs use h2c. Proxy
// stays nil: an HTTP forward proxy from the environment cannot carry a
// prior-knowledge h2c connection.
func newH2CTransport(headerTimeout time.Duration) *http.Transport {
	var protocols http.Protocols

	protocols.SetUnencryptedHTTP2(true)

	return &http.Transport{
		DialContext: newH2CDialer().DialContext,
		Protocols:   &protocols,
		HTTP2: &http.HTTP2Config{
			SendPingTimeout: h2cSendPingTimeout,
			PingTimeout:     h2cPingTimeout,
		},
		ResponseHeaderTimeout: headerTimeout,
	}
}

// Sentinel errors for backend TLS verification so wrappers can be matched with errors.Is.
var (
	errBackendTLSNoPeerCert  = errors.New("backend tls: no peer certificates presented")
	errBackendTLSSANMissing  = errors.New("backend tls: required SAN not present in cert SANs")
	errBackendTLSChainVerify = errors.New("backend tls: chain verification failed")
)

// newTLSTransport wires a BackendTLSConfig into an http.Transport that
// validates the backend cert chain against the policy's CA bundle.
//
// Two verification modes, per Gateway API BackendTLSPolicy spec:
//
//   - SubjectAltNames empty: stdlib hostname verification against ServerName
//     (i.e. policy Hostname is the authentication identity). ServerName is
//     also used as SNI.
//   - SubjectAltNames non-empty: Hostname is used ONLY for SNI/selection, NOT
//     authentication. We disable the default ServerName-vs-cert match and
//     manually verify the chain + OR-match the leaf against the policy's SAN
//     list using x509.VerifyHostname so RFC 6125 wildcards work.
//
// In both modes a CA pool that fails to parse any PEM block is treated as a
// hard failure so misconfigured operators see a TLS handshake error instead of
// silently trusting nothing (gosec G402-safe path).
func newTLSTransport(backendTLS *BackendTLSConfig, headerTimeout time.Duration) http.RoundTripper {
	rootCAs := x509.NewCertPool()
	if ok := rootCAs.AppendCertsFromPEM([]byte(backendTLS.CABundlePEM)); !ok {
		slog.Error("BackendTLSPolicy CA bundle did not parse — all backend TLS handshakes will fail",
			"serverName", backendTLS.ServerName,
		)
	}

	tlsConfig := buildBackendTLSConfig(backendTLS, rootCAs)

	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		// stdlib's DefaultTransport is always *http.Transport; fall back is
		// defensive only.
		return http.DefaultTransport
	}

	transport := base.Clone()
	transport.TLSClientConfig = tlsConfig
	transport.ResponseHeaderTimeout = headerTimeout

	return transport
}

// buildBackendTLSConfig assembles the *tls.Config for the two backend-TLS
// verification modes. Split from newTLSTransport for testability and to keep
// per-function complexity within the funlen budget.
func buildBackendTLSConfig(backendTLS *BackendTLSConfig, rootCAs *x509.CertPool) *tls.Config {
	var tlsConfig *tls.Config

	if !backendTLS.HasSANConstraints() {
		// Mode 1: Hostname-based authentication via ServerName.
		tlsConfig = &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    rootCAs,
			ServerName: backendTLS.ServerName,
		}
	} else {
		// Mode 2: SAN-list authentication. ServerName drives SNI only.
		expectedHostnames := slices.Clone(backendTLS.SubjectAltNames)
		expectedURIs := slices.Clone(backendTLS.SubjectAltNameURIs)
		tlsConfig = &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    rootCAs,
			ServerName: backendTLS.ServerName,
			// Hostname matching is intentionally bypassed — VerifyConnection
			// performs full chain validation AND the SAN OR-match below.
			// gosec G402: this is the documented Gateway API SAN-only verification
			// path; chain validation is preserved via leaf.Verify().
			InsecureSkipVerify: true, //nolint:gosec // see comment above
			VerifyConnection:   verifyBackendChainAndSANs(rootCAs, expectedHostnames, expectedURIs),
		}
	}

	attachClientCert(tlsConfig, backendTLS)

	return tlsConfig
}

// attachClientCert loads the Gateway-level client keypair into tlsConfig so
// the proxy can present it during the backend TLS handshake (mTLS). A parse
// failure is logged and the cert is left unattached so the handshake fails
// closed — a server that requires a client cert will reject the connection
// rather than silently fall back to one-way authentication. tls.X509KeyPair
// accepts a PEM chain (leaf + intermediates) in ClientCertPEM and pairs it
// with the single private key in ClientKeyPEM.
func attachClientCert(tlsConfig *tls.Config, backendTLS *BackendTLSConfig) {
	if !backendTLS.HasClientCert() {
		return
	}

	cert, err := tls.X509KeyPair(backendTLS.ClientCertPEM, backendTLS.ClientKeyPEM)
	if err != nil {
		slog.Error("backend client certificate keypair failed to parse — handshake will fail closed",
			"error", err,
			"serverName", backendTLS.ServerName,
		)

		return
	}

	tlsConfig.Certificates = []tls.Certificate{cert}
}

// verifyBackendChainAndSANs returns a VerifyConnection callback that runs both
// on fresh and resumed handshakes (per gosec G123). It manually verifies the
// chain against rootCAs (since InsecureSkipVerify=true disables the default
// path) and asserts the leaf cert matches at least one of the expected SANs.
// DNS SANs honour RFC 6125 wildcards via x509.Certificate.VerifyHostname;
// URI SANs are matched by exact string equality against leaf.URIs per the
// SPIFFE convention used by the Gateway API conformance suite.
func verifyBackendChainAndSANs(
	rootCAs *x509.CertPool,
	expectedHostnames []string,
	expectedURIs []string,
) func(tls.ConnectionState) error {
	return func(state tls.ConnectionState) error {
		if len(state.PeerCertificates) == 0 {
			return errBackendTLSNoPeerCert
		}

		leaf := state.PeerCertificates[0]

		intermediates := x509.NewCertPool()
		for _, intermediate := range state.PeerCertificates[1:] {
			intermediates.AddCert(intermediate)
		}

		// DNSName intentionally empty: hostname auth happens via the SAN
		// OR-match below per BackendTLSPolicy semantics.
		_, verifyErr := leaf.Verify(x509.VerifyOptions{
			Roots:         rootCAs,
			Intermediates: intermediates,
		})
		if verifyErr != nil {
			return fmt.Errorf("%w: %w", errBackendTLSChainVerify, verifyErr)
		}

		if matchAnyDNSSan(leaf, expectedHostnames) {
			return nil
		}

		if matchAnyURISan(leaf, expectedURIs) {
			return nil
		}

		certURIs := make([]string, 0, len(leaf.URIs))
		for _, certURI := range leaf.URIs {
			certURIs = append(certURIs, certURI.String())
		}

		return fmt.Errorf("%w: required one of DNS%v / URI%v, cert DNS%v / cert URIs%v",
			errBackendTLSSANMissing, expectedHostnames, expectedURIs, leaf.DNSNames, certURIs)
	}
}

// matchAnyDNSSan reports whether the leaf cert satisfies at least one of the
// expected DNS SAN values via x509.Certificate.VerifyHostname (RFC 6125,
// wildcard-aware). Empty expected list reports false.
func matchAnyDNSSan(leaf *x509.Certificate, expected []string) bool {
	for _, want := range expected {
		hostErr := leaf.VerifyHostname(want)
		if hostErr == nil {
			return true
		}
	}

	return false
}

// matchAnyURISan reports whether the leaf cert presents at least one URI SAN
// (as carried in leaf.URIs) that exactly matches one of the expected URI
// strings. Empty expected list reports false. Matching is plain string
// equality on the URI's canonical String() form — this is the convention
// used by SPIFFE and the Gateway API conformance suite.
func matchAnyURISan(leaf *x509.Certificate, expected []string) bool {
	if len(expected) == 0 {
		return false
	}

	for _, certURI := range leaf.URIs {
		if slices.Contains(expected, certURI.String()) {
			return true
		}
	}

	return false
}

// errorHandler handles proxy errors with appropriate HTTP status codes.
// Returns 504 Gateway Timeout for context-deadline AND transport-level
// header-timeout errors (the latter is how ResponseHeaderTimeout surfaces
// when a slow backend doesn't send response headers in time -- the
// returned error is not a wrapped context.DeadlineExceeded, just an
// internal *timeoutError that satisfies a Timeout() bool interface).
// Returns 502 Bad Gateway otherwise. A gRPC request gets UNAVAILABLE for
// both: the gRPC HTTP-to-status mapping
// (https://github.com/grpc/grpc/blob/master/doc/http-grpc-status-mapping.md)
// sends 502 and 504 there, and a proxy-side timeout is not the client's own
// deadline, so DEADLINE_EXCEEDED would misreport it.
func errorHandler(writer http.ResponseWriter, req *http.Request, err error) {
	if err == nil {
		return
	}

	if errors.Is(err, context.Canceled) {
		// Client disconnected — no point writing a response.
		return
	}

	if errors.Is(err, context.DeadlineExceeded) {
		writeUnavailable(writer, req, http.StatusGatewayTimeout, "gateway timeout")

		return
	}

	// http.Transport.ResponseHeaderTimeout returns a sentinel that
	// satisfies the Timeout() bool method but is NOT a wrapped
	// context.DeadlineExceeded -- check the interface explicitly so a
	// header-timeout fires 504 just like a request-context deadline.
	// Every backend path, HTTP/1.1 and HTTP/2 alike, lands here.
	var timeoutErr interface{ Timeout() bool }
	if errors.As(err, &timeoutErr) && timeoutErr.Timeout() {
		writeUnavailable(writer, req, http.StatusGatewayTimeout, "gateway timeout")

		return
	}

	writeUnavailable(writer, req, http.StatusBadGateway, "bad gateway")
}

// shouldUseWebSocketUpgradePath combines the two predicates that
// decide whether a request goes through the dedicated
// proxyWebSocketUpgrade path instead of httputil.ReverseProxy: the
// client must actually be attempting an HTTP/1.1 upgrade AND the
// selected backend must have been declared WebSocket-capable by the
// operator via `appProtocol: kubernetes.io/ws[s]`. Gating on the
// client header alone would let any request hijack non-WS routes;
// gating on the operator declaration alone would force plain HTTP
// requests on a WS-marked route through the upgrade path.
//
// The function was historically named shouldSkipUpgradeTimeout
// because it ALSO governed a context.WithTimeout skip in the handler
// (per-rule deadlines used to be wrapped around the whole request,
// which broke WebSockets). That skip was removed when per-rule
// timeouts moved to *http.Transport.ResponseHeaderTimeout -- the
// upgrade path bypasses the cached transport entirely now, so no
// explicit skip is needed. The predicate's only remaining job is
// upgrade-path selection.
func shouldUseWebSocketUpgradePath(req *http.Request, operatorAllowsUpgrade bool) bool {
	return operatorAllowsUpgrade && isHTTPUpgradeRequest(req)
}

// isHTTPUpgradeRequest reports whether the request is an HTTP/1.1 upgrade
// per RFC 7230 §6.1 — a non-empty Upgrade header AND a Connection header
// containing the "upgrade" token. WebSocket is the most common case but the
// same predicate covers any upgrade (HTTP/2 prior knowledge over h2c
// originally negotiated by Upgrade, etc.).
//
// Used together with `BackendRef.WebSocket` to gate the upgrade-path
// selection: a client-controlled header alone is not enough — the
// operator must also have marked the relevant backend as WS-capable.
//
// Connection header parsing delegates to httpguts.HeaderValuesContainsToken
// — the same helper stdlib's net/http uses internally for the same RFC 7230
// token rules — instead of a hand-rolled SplitSeq + EqualFold loop. Single
// source of truth: any future tightening of RFC 7230 token parsing
// (whitespace, quoted-string handling, etc.) lands in httpguts and we
// inherit it for free.
func isHTTPUpgradeRequest(req *http.Request) bool {
	if req == nil || req.Header == nil {
		return false
	}

	if req.Header.Get("Upgrade") == "" {
		return false
	}

	return httpguts.HeaderValuesContainsToken(req.Header.Values("Connection"), "upgrade")
}

// writeRedirectResponse writes a response a filter short-circuited with.
func writeRedirectResponse(writer http.ResponseWriter, resp *http.Response) {
	copyHeaderValues(writer.Header(), resp.Header)
	writer.WriteHeader(resp.StatusCode)

	if resp.Body != nil {
		_, _ = io.Copy(writer, resp.Body)
	}
}

// copyHeaderValues performs a shallow copy of src into dst, preserving
// multi-value headers. Single shared helper for the package — used by
// both the redirect short-circuit path here and the WebSocket upgrade
// path in handler_websocket.go. Mirrors stdlib's internal `copyHeader`
// (`net/http/httputil/reverseproxy.go`) without taking a `httputil`
// import dependency in this file.
func copyHeaderValues(dst, src http.Header) {
	for key, values := range src {
		for _, value := range values {
			dst.Add(key, value)
		}
	}
}
