package proxy

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/errors"
)

// Mirror HTTP client pool configuration.
const (
	mirrorTimeout         = 5 * time.Second
	mirrorMaxIdleConns    = 100
	mirrorMaxIdlePerHost  = 10
	mirrorMaxConnsPerHost = 50
	mirrorIdleTimeout     = 30 * time.Second

	// mirrorMaxAttempts bounds the total number of dispatch attempts for a
	// single mirrored request. A 100% mirror is expected to be delivered (the
	// conformance suite sends one request and polls the mirror backend), so a
	// transient transport failure — connection reset, stale idle-conn reuse, a
	// backend that is momentarily not ready — on the first attempt must not
	// drop the only copy. Each attempt has its own mirrorTimeout context.
	mirrorMaxAttempts = 3

	// mirrorRetryBaseBackoff is the unit delay before a retried dispatch;
	// attempt N waits (N-1) × base. Short and bounded — the mirror leg is
	// cluster-internal, so the worst-case added latency stays well under both
	// mirrorTimeout and the conformance poll budget.
	mirrorRetryBaseBackoff = 100 * time.Millisecond
)

// mirrorClient is a shared HTTP client for all mirror filter instances.
// Using a single client ensures connection pooling across mirror filters.
//
//nolint:gochecknoglobals // shared client avoids unbounded transport pool creation
var mirrorClient = &http.Client{
	Timeout: mirrorTimeout,
	Transport: &http.Transport{
		MaxIdleConns:        mirrorMaxIdleConns,
		MaxIdleConnsPerHost: mirrorMaxIdlePerHost,
		MaxConnsPerHost:     mirrorMaxConnsPerHost,
		IdleConnTimeout:     mirrorIdleTimeout,
	},
}

// maxMirrorBodySize is the maximum request body size that will be buffered
// for mirroring. Bodies exceeding this limit cause mirroring to be skipped
// to avoid excessive memory usage.
const maxMirrorBodySize = 1 << 20 // 1 MiB

// matchedPrefixKey is the context key for storing the matched path prefix.
type matchedPrefixKey struct{}

// hostRewrittenHeader is an internal header set by URL rewrite filters
// to signal the rewrite not to overwrite the Host header.
// It is removed before the request is sent to the backend.
const hostRewrittenHeader = "X-Proxy-Host-Rewritten"

// originalHostHeader carries the conformance suite's intended Host past the
// Cloudflare edge, which rejects a Host not registered on the account. Trusted
// only when the handler was built with WithAllowXOriginalHost.
const originalHostHeader = "X-Original-Host"

// originalProtoHeader is originalHostHeader's twin for the scheme: the test
// zone redirects plain HTTP to HTTPS at the edge, so the suite reaches an HTTP
// listener over HTTPS and names the scheme it meant here. Same trust rule.
const originalProtoHeader = "X-Original-Proto"

// originalPortHeader carries the port the suite connected to, which a Host
// the suite sets may contradict: per the Gateway API that port, not the one
// in Host, picks the listener. Same trust rule.
const originalPortHeader = "X-Original-Port"

const (
	httpDefaultPort  = 80
	httpsDefaultPort = 443
)

// SetMatchedPrefix returns a shallow copy of req with the matched path prefix
// stored in its context. The original request is NOT modified.
// Used by URL rewrite filters for ReplacePrefixMatch.
func SetMatchedPrefix(req *http.Request, prefix string) *http.Request {
	return req.WithContext(context.WithValue(req.Context(), matchedPrefixKey{}, prefix))
}

// getMatchedPrefix retrieves the matched path prefix from the request context.
func getMatchedPrefix(req *http.Request) string {
	prefix, _ := req.Context().Value(matchedPrefixKey{}).(string)

	return prefix
}

// isHostRewritten returns true if a filter has rewritten the Host header.
func isHostRewritten(req *http.Request) bool {
	return req.Header.Get(hostRewrittenHeader) != ""
}

// Filter defines a transformation applied to matching requests or responses.
type Filter interface {
	// ProcessRequest modifies the request. Returns non-nil *http.Response to short-circuit
	// (e.g., for redirects). Returns nil to continue processing.
	ProcessRequest(req *http.Request) *http.Response

	// ProcessResponse modifies the response headers after proxying.
	ProcessResponse(resp *http.Response)
}

// requestHeaderModifier adds, sets, or removes request headers.
type requestHeaderModifier struct {
	modifier *HeaderModifier
}

// NewRequestHeaderModifier creates a filter that modifies request headers.
func NewRequestHeaderModifier(modifier *HeaderModifier) Filter {
	return &requestHeaderModifier{modifier: modifier}
}

func (f *requestHeaderModifier) ProcessRequest(req *http.Request) *http.Response {
	applyHeaderModifier(req.Header, f.modifier)

	return nil
}

func (f *requestHeaderModifier) ProcessResponse(_ *http.Response) {}

// responseHeaderModifier adds, sets, or removes response headers.
type responseHeaderModifier struct {
	modifier *HeaderModifier
}

// NewResponseHeaderModifier creates a filter that modifies response headers.
func NewResponseHeaderModifier(modifier *HeaderModifier) Filter {
	return &responseHeaderModifier{modifier: modifier}
}

func (f *responseHeaderModifier) ProcessRequest(_ *http.Request) *http.Response {
	return nil
}

func (f *responseHeaderModifier) ProcessResponse(resp *http.Response) {
	applyHeaderModifier(resp.Header, f.modifier)
}

// applyHeaderModifier applies set/add/remove operations to headers.
func applyHeaderModifier(headers http.Header, modifier *HeaderModifier) {
	for _, headerVal := range modifier.Set {
		headers.Set(headerVal.Name, headerVal.Value)
	}

	for _, headerVal := range modifier.Add {
		headers.Add(headerVal.Name, headerVal.Value)
	}

	for _, name := range modifier.Remove {
		headers.Del(name)
	}
}

// requestRedirect returns a redirect response, short-circuiting further processing.
type requestRedirect struct {
	config *RedirectConfig
}

// NewRequestRedirect creates a filter that returns an HTTP redirect response.
func NewRequestRedirect(config *RedirectConfig) Filter {
	return &requestRedirect{config: config}
}

func (f *requestRedirect) ProcessRequest(req *http.Request) *http.Response {
	location := f.buildRedirectURL(req)

	statusCode := http.StatusFound
	if f.config.StatusCode != nil {
		statusCode = *f.config.StatusCode
	}

	return &http.Response{
		StatusCode: statusCode,
		Header:     http.Header{"Location": {location}},
		Body:       http.NoBody,
	}
}

func (f *requestRedirect) ProcessResponse(_ *http.Response) {}

func (f *requestRedirect) buildRedirectURL(req *http.Request) string {
	result := buildRedirectBase(req, f.config)
	setEscapedPath(result, buildRedirectPath(req, f.config))
	result.RawQuery = req.URL.RawQuery

	return result.String()
}

// buildRedirectBase constructs the base URL (scheme + host) for a redirect.
// Per the Gateway API, an empty scheme is the scheme of the request, and with
// both scheme and port empty the port is the listener's, which is the port
// the request arrived on: listener isolation matched it by that port. A port
// that is the scheme's default is left out of Location.
func buildRedirectBase(req *http.Request, config *RedirectConfig) *url.URL {
	scheme := requestScheme(req)

	var port int32

	switch {
	case config.Port != nil:
		port = *config.Port
	case config.Scheme == nil:
		port = requestPort(req)
	}

	if config.Scheme != nil {
		scheme = *config.Scheme
	}

	hostname := req.Host
	if config.Hostname != nil {
		hostname = *config.Hostname
	}

	// Strip any existing port from hostname for clean URL construction.
	hostname = stripPort(hostname)

	host := hostname
	if port != 0 && port != defaultPort(scheme) {
		host = fmt.Sprintf("%s:%d", hostname, port)
	}

	return &url.URL{
		Scheme: scheme,
		Host:   host,
	}
}

// buildRedirectPath resolves the escaped redirect path from the config and
// request.
func buildRedirectPath(req *http.Request, config *RedirectConfig) string {
	if config.Path == nil {
		return req.URL.EscapedPath()
	}

	switch config.Path.Type {
	case RedirectPathFullReplace:
		return config.Path.Value
	case RedirectPathPrefixReplace:
		matchedPrefix := getMatchedPrefix(req)
		if matchedPrefix != "" {
			suffix := trimMatchedPrefix(req.URL.EscapedPath(), matchedPrefix)

			return joinPathSegments(config.Path.Value, suffix)
		}
	}

	return req.URL.EscapedPath()
}

// stripPort removes the port suffix from a host string, preserving IPv6 brackets.
func stripPort(host string) string {
	if idx := strings.LastIndex(host, ":"); idx != -1 {
		if !strings.Contains(host[idx:], "]") {
			return host[:idx]
		}
	}

	return host
}

// joinPathSegments splices a ReplacePrefixMatch replacement onto the
// part of the request path that followed the matched prefix, per the
// table on HTTPPathModifier.ReplacePrefixMatch. suffix is what is left
// after the matched prefix, which a prefix carrying its own trailing
// "/" already consumed; the single separator between the two halves is
// normalised either way, so neither a trailing "/" on the replacement
// nor a leading one on the suffix doubles it up. Both halves are escaped
// paths; a replacement that does not unescape is taken as literal.
func joinPathSegments(replacement, suffix string) string {
	replacement = escapedPathValue(replacement)

	if suffix == "" {
		// The whole path was the matched prefix. An empty replacement
		// leaves nothing to forward, and the spec's table maps that to
		// the root rather than to an empty path.
		if replacement == "" {
			return "/"
		}

		return replacement
	}

	return strings.TrimSuffix(replacement, "/") + "/" + strings.TrimPrefix(suffix, "/")
}

// urlRewriter modifies the request URL path and/or host.
type urlRewriter struct {
	config *URLRewriteConfig
}

// NewURLRewriter creates a filter that rewrites the request URL.
func NewURLRewriter(config *URLRewriteConfig) Filter {
	return &urlRewriter{config: config}
}

func (f *urlRewriter) ProcessRequest(req *http.Request) *http.Response {
	if f.config.Hostname != nil {
		req.Host = *f.config.Hostname
		// Mark host as rewritten so the rewrite does not overwrite it.
		req.Header.Set(hostRewrittenHeader, "true")
	}

	if f.config.Path != nil {
		f.rewritePath(req)
	}

	return nil
}

func (f *urlRewriter) ProcessResponse(_ *http.Response) {}

func (f *urlRewriter) rewritePath(req *http.Request) {
	switch f.config.Path.Type {
	case URLRewriteFullPath:
		if f.config.Path.ReplaceFullPath != nil {
			setEscapedPath(req.URL, *f.config.Path.ReplaceFullPath)
		}
	case URLRewritePrefixMatch:
		if f.config.Path.ReplacePrefixMatch != nil {
			matchedPrefix := getMatchedPrefix(req)
			if matchedPrefix != "" {
				suffix := trimMatchedPrefix(req.URL.EscapedPath(), matchedPrefix)
				setEscapedPath(req.URL, joinPathSegments(*f.config.Path.ReplacePrefixMatch, suffix))
			}
		}
	}
}

// requestMirror sends a copy of the request to a mirror backend asynchronously.
// percent is nil for unconditional mirroring (100%), otherwise an integer in
// 0..100 that gates whether a given request is mirrored.
//
// When tlsCfg is non-nil (a BackendTLSPolicy targets the mirror destination),
// client is built from the supplied TransportFactory so the dial reuses the
// main leg's per-cert TLS-aware pool. Otherwise the filter falls back to the
// global cleartext mirrorClient (legacy / nil-factory call sites).
type requestMirror struct {
	backendURL string
	percent    *int32
	client     *http.Client
	logger     *slog.Logger

	// live counts dispatches in flight; dropped counts what the cap refused.
	// Both are zero-value usable, so a requestMirror built by any path is
	// capped rather than silently uncapped or silently mirroring nothing.
	live    atomic.Int64
	dropped atomic.Uint64

	// limit overrides mirrorMaxLiveDispatches when positive. metrics counts
	// drops and contained panics; nil disables that.
	limit   int64
	metrics *Metrics
}

// filterEnv is what the Router hands to the filters it compiles, beyond the
// filter spec itself. Only RequestMirror reads it.
type filterEnv struct {
	factory     TransportFactory
	mirrorLimit int64
	metrics     *Metrics
}

// mirrorMaxLiveDispatches caps the dispatches one mirror filter keeps in
// flight. Each holds its buffered body (up to maxMirrorBodySize) for as long as
// it runs, which against a backend that never answers is mirrorMaxAttempts ×
// mirrorTimeout plus backoff. Uncapped, the live count is the mirrored request
// rate times that budget, so the memory held is set by traffic rather than by
// anything an operator configured. MaxConnsPerHost does not help: dispatches
// past the connection limit queue up still holding their bodies.
//
// The cap is per filter instance, so the budget scales with two things it does
// not remove: the number of mirror filters in a config, and the config push
// rate, since UpdateConfig builds fresh filters and a previous generation's
// dispatches keep their bodies until their retry budget runs out. What it does
// remove is the dependence on request rate.
//
// It is the default: WithMirrorMaxInFlight (PROXY_MIRROR_MAX_IN_FLIGHT)
// replaces it for every mirror filter the Router compiles.
const mirrorMaxLiveDispatches = 64

// NewRequestMirror creates a filter that mirrors requests to a backend URL.
//
// percent (0-100) controls the fraction of requests mirrored; nil means 100%.
//
// tlsCfg, protocol, and factory together select the dial leg. When all three
// are nil / empty, the filter uses the cleartext mirrorClient — backward-
// compatible with callers that have not threaded a factory through yet.
// When factory != nil, an http.Client is built from
// factory(parsed-host, protocol, tlsCfg, 0) so the mirror dial honors any
// BackendTLSPolicy attached to its destination instead of silently dialing
// plaintext through the shared cleartext transport.
func NewRequestMirror(backendURL string, percent *int32, tlsCfg *BackendTLSConfig, protocol BackendProtocol, factory TransportFactory) Filter {
	return newRequestMirror(backendURL, percent, tlsCfg, protocol, factory)
}

func newRequestMirror(backendURL string, percent *int32, tlsCfg *BackendTLSConfig, protocol BackendProtocol, factory TransportFactory) *requestMirror {
	client := mirrorClient
	if factory != nil {
		client = newMirrorClient(backendURL, tlsCfg, protocol, factory)
	}

	return &requestMirror{
		backendURL: backendURL,
		percent:    percent,
		client:     client,
		logger:     slog.Default(),
	}
}

// newMirrorClient borrows a RoundTripper from the supplied factory and wraps
// it in an http.Client with the mirror filter's timeout. The factory call is
// scoped to the parsed host so the per-cert pool key matches the main leg's.
// A parse failure falls back to the global cleartext client — the mirror
// destination URL has already been validated at convert time, so this is
// belt-and-suspenders defensive coding rather than a real failure mode.
func newMirrorClient(backendURL string, tlsCfg *BackendTLSConfig, protocol BackendProtocol, factory TransportFactory) *http.Client {
	parsed, err := url.Parse(backendURL)
	if err != nil || parsed.Host == "" {
		return mirrorClient
	}

	return &http.Client{
		Timeout:   mirrorTimeout,
		Transport: factory(parsed.Host, protocol, tlsCfg, 0),
	}
}

func (f *requestMirror) ProcessRequest(req *http.Request) *http.Response {
	if !f.shouldMirror() {
		return nil
	}

	// Cheap bail before the body is buffered and the request cloned. The
	// authoritative check is the Add below, which is what makes the cap exact;
	// this one only keeps the overload path from allocating a copy of every
	// request it is about to throw away.
	if f.live.Load() >= f.maxLive() {
		f.noteMirrorDrop()

		return nil
	}

	// RequestURI() (path + query), not Path: the mirror is a faithful copy of
	// the original request, and dropping the query would make it useless — the
	// conformance suite identifies a mirrored request by a query param.
	mirrorURL, err := req.URL.Parse(f.backendURL + req.URL.RequestURI())
	if err != nil {
		slog.Warn("mirror: failed to parse backend URL", "error", err)

		return nil
	}

	bodyBuf, ok, failed := bufferMirrorBody(req)
	if !ok {
		return failed
	}

	// Build a template for the mirror leg before returning: the primary handler
	// will consume and mutate req, so the mirror must snapshot what it needs
	// now (URL, Host, and any headers a preceding modify-headers filter set).
	// Each dispatch attempt derives its own context and body from this template
	// inside dispatchWithRetry, so a retry never reuses a consumed body or a
	// cancelled context. The context is detached (Background) so the mirror is
	// fire-and-forget — not cancelled when the original request completes.
	tmpl := req.Clone(context.Background())
	tmpl.URL = mirrorURL
	tmpl.Host = mirrorURL.Host
	tmpl.RequestURI = ""
	// Clone copies the proxy's own headers -- the marker a preceding URLRewrite
	// filter set, and the host carrier where the deployment trusts it. The
	// mirror backend is a backend like any other and must see neither, matching
	// the plain and upgrade legs.
	tmpl.Header.Del(hostRewrittenHeader)
	tmpl.Header.Del(originalHostHeader)
	tmpl.Header.Del(originalProtoHeader)
	tmpl.Header.Del(originalPortHeader)
	// The client's hop-by-hop headers describe its connection to this proxy,
	// not the mirror leg's; the primary leg drops them too. Like the primary
	// leg, set the forwarding headers afterwards, so a client naming them in
	// Connection cannot strip them.
	removeHopByHopHeaders(tmpl.Header)
	restoreForwardingHeaders(tmpl.Header, req.Header, req.RemoteAddr)

	// After Clone, req and the template share the same body reader. Give the
	// primary leg its own independent reader from the buffered data; each
	// mirror attempt gets a fresh reader inside dispatchWithRetry.
	if bodyBuf != nil {
		req.Body = io.NopCloser(bytes.NewReader(bodyBuf))
		req.ContentLength = int64(len(bodyBuf))
	}

	client := f.client
	if client == nil {
		client = mirrorClient
	}

	if f.live.Add(1) > f.maxLive() {
		f.live.Add(-1)

		// Mirroring is best-effort by spec, so refusing the copy is the correct
		// answer once the cap is reached. Queueing instead would reintroduce the
		// growth the cap exists to stop.
		f.noteMirrorDrop()

		return nil
	}

	go func() {
		defer f.live.Add(-1)

		f.dispatchWithRetry(client, tmpl, bodyBuf)
	}()

	return nil
}

// Header names used in more than one place in this package.
const (
	headerConnection = "Connection"
	headerUpgrade    = "Upgrade"
	headerTE         = "TE"
	headerForwarded  = "Forwarded"
	headerXFF        = "X-Forwarded-For"
	headerXFHost     = "X-Forwarded-Host"
	headerXFProto    = "X-Forwarded-Proto"

	headerHost               = "Host"
	headerContentLength      = "Content-Length"
	headerContentType        = "Content-Type"
	headerContentEncoding    = "Content-Encoding"
	headerTransferEncoding   = "Transfer-Encoding"
	headerTrailer            = "Trailer"
	headerKeepAlive          = "Keep-Alive"
	headerProxyConnection    = "Proxy-Connection"
	headerProxyAuthenticate  = "Proxy-Authenticate"
	headerProxyAuthorization = "Proxy-Authorization"
)

// removeHopByHopHeaders deletes the headers the Connection header names and
// the fixed RFC 7230 section 6.1 set, the same one httputil.ReverseProxy
// drops, keeping "TE: trailers" as it does, since gRPC needs it end to end.
func removeHopByHopHeaders(header http.Header) {
	keepTrailers := headerHasToken(header, headerTE, "trailers")

	for _, value := range header.Values(headerConnection) {
		for name := range strings.SplitSeq(value, ",") {
			if name = strings.TrimSpace(name); name != "" {
				header.Del(name)
			}
		}
	}

	for _, name := range [...]string{
		headerConnection,
		headerProxyConnection,
		headerKeepAlive,
		headerProxyAuthenticate,
		headerProxyAuthorization,
		headerTE,
		headerTrailer,
		headerTransferEncoding,
		headerUpgrade,
	} {
		header.Del(name)
	}

	if keepTrailers {
		header.Set(headerTE, "trailers")
	}
}

// headerHasToken reports whether any comma-separated element of the named
// header equals token, ignoring case.
func headerHasToken(header http.Header, name, token string) bool {
	for _, value := range header.Values(name) {
		for element := range strings.SplitSeq(value, ",") {
			if strings.EqualFold(strings.TrimSpace(element), token) {
				return true
			}
		}
	}

	return false
}

// bufferMirrorBody reads the request body into memory for the mirror and
// puts it back on req for the backend. The read is bounded by bodyBufferBudget
// and maxMirrorBodySize: a body that takes longer or is larger skips the
// mirror and goes on to the backend whole, as the primary leg must not wait
// on a best-effort copy. A body that fails to read ends the request with the
// returned response, so a cut-off upload never reaches the backend as a
// shorter body that looks complete.
func bufferMirrorBody(req *http.Request) ([]byte, bool, *http.Response) {
	if req.Body == nil || req.Body == http.NoBody {
		return nil, true, nil
	}

	ctx, cancel := context.WithTimeout(req.Context(), bodyBufferBudget)
	defer cancel()

	bodyBuf, rest, err := bufferBodyWithin(ctx, req.Body, maxMirrorBodySize)

	switch {
	case err == nil:
		req.Body = io.NopCloser(bytes.NewReader(bodyBuf))
		req.ContentLength = int64(len(bodyBuf))

		return bodyBuf, true, nil
	case rest != nil:
		if errors.Is(err, errBodyTooLarge) {
			slog.Warn("mirror: request body exceeds maximum mirror size, skipping mirror",
				"max_bytes", maxMirrorBodySize)
		} else {
			// Debug: a client that uploads slowly is ordinary, and many of them
			// must not flood the log.
			slog.Debug("mirror: request body not received within the mirror budget, skipping mirror",
				"budget", bodyBufferBudget)
		}

		// The reassembled body yields exactly the client's bytes, so a
		// declared length still holds and the backend gets it.
		req.Body = rest

		return nil, false, nil
	default:
		if req.Context().Err() == nil {
			slog.Debug("mirror: failed to read request body, ending the request", "error", err)
		}

		return nil, false, plainResponse(http.StatusBadRequest, "request body could not be read\n")
	}
}

func (f *requestMirror) ProcessResponse(_ *http.Response) {}

// maxLive returns the filter's dispatch limit: its own when set, otherwise
// mirrorMaxLiveDispatches, which is what a filter built by a literal gets.
func (f *requestMirror) maxLive() int64 {
	if f.limit > 0 {
		return f.limit
	}

	return mirrorMaxLiveDispatches
}

// shouldMirror returns true when the configured percent admits the current
// request. nil percent means mirror every request. 0 means never. Otherwise
// flip a fair coin biased by percent.
func (f *requestMirror) shouldMirror() bool {
	if f.percent == nil {
		return true
	}

	pct := *f.percent
	if pct <= 0 {
		return false
	}

	if pct >= 100 {
		return true
	}
	//nolint:gosec // math/rand is fine for traffic mirroring sampling
	return rand.Int32N(100) < pct
}

// log returns the filter's logger, or the package default when it has none.
// NewRequestMirror always sets one, but a requestMirror built by a literal does
// not, and every log line this filter writes is on a path where a nil
// dereference would be swallowed: the drop counter runs under overload, and the
// terminal dispatch warning sits inside dispatchWithRetry's own recover.
func (f *requestMirror) log() *slog.Logger {
	if f.logger == nil {
		return slog.Default()
	}

	return f.logger
}

// noteMirrorDrop records a refused dispatch. The metric counts every drop. The
// log samples at each power of ten so a backend that is down does not produce
// one line per dropped request, which at the rate that triggers the cap is its
// own problem; its count is per filter, so it restarts with every config push.
func (f *requestMirror) noteMirrorDrop() {
	f.metrics.mirrorDropped()

	count := f.dropped.Add(1)

	for boundary := uint64(1); boundary > 0 && boundary <= count; boundary *= 10 {
		if boundary == count {
			f.log().Warn("mirror: dropped request, dispatch limit reached",
				"backend", f.backendURL, "limit", f.maxLive(), "dropped", count)

			return
		}
	}
}

// dispatchWithRetry delivers the mirrored request, retrying a transient
// transport failure up to mirrorMaxAttempts times. Mirroring is fire-and-forget
// and best-effort, but a 100% mirror is expected to be delivered (the
// conformance suite sends one request and polls the mirror backend), so a
// transient dial failure on the first attempt must not drop the only copy.
//
// Retrying changes delivery from at-most-once to bounded at-least-once: a copy
// whose request reached the backend but whose response was lost may be sent
// twice. That is acceptable for mirror (shadow) traffic and is what the
// conformance "copy arrived" assertion expects. Only transport-level failures
// retry — an HTTP error status is a delivered copy and is left alone.
func (f *requestMirror) dispatchWithRetry(client *http.Client, tmpl *http.Request, bodyBuf []byte) {
	defer func() {
		if recovered := recover(); recovered != nil {
			f.metrics.containedPanic(panicSiteMirror)
			f.log().Error("mirror: panic in mirror request goroutine",
				"panic", recovered,
				"stack", string(debug.Stack()))
		}
	}()

	var lastErr error

	for attempt := 1; attempt <= mirrorMaxAttempts; attempt++ {
		if attempt > 1 {
			time.Sleep(time.Duration(attempt-1) * mirrorRetryBaseBackoff)
		}

		err := dispatchMirrorOnce(client, tmpl, bodyBuf)
		if err != nil {
			lastErr = err

			continue
		}

		return
	}

	// All attempts failed — fire-and-forget, so this never affects the primary
	// leg, but it must be visible: a mirror-delivery problem is otherwise
	// undiagnosable from the proxy.
	f.log().Warn("mirror: request dispatch failed after retries",
		"backend", f.backendURL, "attempts", mirrorMaxAttempts, "error", lastErr)
}

// dispatchMirrorOnce performs a single mirror dispatch with its own
// mirrorTimeout context and a fresh body reader from bodyBuf, so it is safe to
// call repeatedly for retries. It returns a non-nil error only on a
// transport-level failure; a delivered response (any status) is drained and
// reported as success.
func dispatchMirrorOnce(client *http.Client, tmpl *http.Request, bodyBuf []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), mirrorTimeout)
	defer cancel()

	mirrorReq := tmpl.Clone(ctx)
	if bodyBuf != nil {
		mirrorReq.Body = io.NopCloser(bytes.NewReader(bodyBuf))
		mirrorReq.ContentLength = int64(len(bodyBuf))
	}

	resp, err := client.Do(mirrorReq)
	if err != nil {
		return errors.Wrap(err, "mirror dispatch")
	}

	resp.Body.Close()

	return nil
}

// CompileFilters converts RouteFilter specs into executable Filter instances.
// factory lends the RequestMirror and ExternalAuth filters a RoundTripper
// from the Handler's shared transport pool. A nil factory falls every mirror
// back to the global cleartext mirrorClient, and makes an ExternalAuth filter
// fail to compile, which fails its rule closed.
func CompileFilters(filters []RouteFilter, factory TransportFactory) ([]Filter, error) {
	return compileFilters(filters, filterEnv{factory: factory})
}

func compileFilters(filters []RouteFilter, env filterEnv) ([]Filter, error) {
	compiled := make([]Filter, 0, len(filters))

	for idx, filter := range filters {
		compiledFilter, err := compileFilter(filter, env)
		if err != nil {
			return nil, errors.Wrapf(err, "filter[%d]", idx)
		}

		compiled = append(compiled, compiledFilter)
	}

	return compiled, nil
}

func compileFilter(filter RouteFilter, env filterEnv) (Filter, error) {
	// CompileFilters is exported, so it cannot assume its caller ran
	// Config.Validate; the constructors below dereference the payload.
	err := filter.validate()
	if err != nil {
		return nil, err
	}

	switch filter.Type {
	case FilterRequestHeaderModifier:
		return NewRequestHeaderModifier(filter.RequestHeaderModifier), nil
	case FilterResponseHeaderModifier:
		return NewResponseHeaderModifier(filter.ResponseHeaderModifier), nil
	case FilterRequestRedirect:
		return NewRequestRedirect(filter.RequestRedirect), nil
	case FilterURLRewrite:
		return NewURLRewriter(filter.URLRewrite), nil
	case FilterRequestMirror:
		return compileMirror(filter.RequestMirror, env), nil
	case FilterCORS:
		return NewCORSFilter(filter.CORS), nil
	case FilterExternalAuth, FilterExternalAuthForwardBody:
		err := validateForwardBody(filter.Type, filter.ExternalAuth)
		if err != nil {
			return nil, err
		}

		auth, err := newExternalAuthFilter(filter.ExternalAuth, env.factory, externalAuthTimeout)
		if err != nil {
			return nil, err
		}

		auth.metrics = env.metrics

		return auth, nil
	default:
		return nil, errors.Wrapf(errUnknownFilterType, "%q", filter.Type)
	}
}

// compileMirror builds a RequestMirror filter carrying the Router's dispatch
// limit and metrics.
func compileMirror(cfg *MirrorConfig, env filterEnv) Filter {
	mirror := newRequestMirror(cfg.BackendURL, cfg.Percent, cfg.TLS, cfg.Protocol, env.factory)
	mirror.limit = env.mirrorLimit
	mirror.metrics = env.metrics

	return mirror
}

// ApplyRequestFilters runs all filters' ProcessRequest in order.
// Returns non-nil *http.Response if a filter short-circuits (e.g., redirect).
func ApplyRequestFilters(filters []Filter, req *http.Request) *http.Response {
	for _, filter := range filters {
		resp := filter.ProcessRequest(req)
		if resp != nil {
			return resp
		}
	}

	return nil
}

// ApplyResponseFilters runs all filters' ProcessResponse in order.
func ApplyResponseFilters(filters []Filter, resp *http.Response) {
	for _, filter := range filters {
		filter.ProcessResponse(resp)
	}
}
