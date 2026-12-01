package proxy

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cockroachdb/errors"
	"google.golang.org/grpc/codes"
)

const (
	// externalAuthTimeout bounds one authorization call, connect to last
	// body byte. It is mirrorTimeout, the bound the proxy already puts on its
	// other call to an in-cluster service besides the backend; a backend
	// rule has no default timeout to borrow.
	externalAuthTimeout = mirrorTimeout

	// The answer of an authorization service is buffered and may be relayed
	// to the client, so its size is bounded. An answer past a bound is a
	// failure, never a truncated decision.
	maxExternalAuthBody         = 64 << 10
	maxExternalAuthHeaderValues = 64
	maxExternalAuthHeaderBytes  = 16 << 10

	externalAuthFailureBody = "external authorization failed\n"
)

// Outcomes of one authorization call, for the metric and the access log.
const (
	externalAuthAllowed = "allowed"
	externalAuthDenied  = "denied"
	externalAuthError   = "error"
)

// externalAuthOutcomeKey carries an *externalAuthOutcome in a request's
// context when the access log is on.
type externalAuthOutcomeKey struct{}

// externalAuthOutcome is the last authorization outcome of a request; a
// denial or a failure ends the request, so it is the deciding one.
type externalAuthOutcome struct {
	value string
}

func withExternalAuthOutcome(req *http.Request) (*http.Request, *externalAuthOutcome) {
	outcome := &externalAuthOutcome{}

	return req.WithContext(context.WithValue(req.Context(), externalAuthOutcomeKey{}, outcome)), outcome
}

var (
	errExternalAuthURL      = errors.New("externalAuth url must be http(s)://host[:port]")
	errExternalAuthPath     = errors.New("externalAuth path is not a valid path prefix")
	errExternalAuthAnswer   = errors.New("authorization answer exceeds the proxy's bounds")
	errExternalAuthNoDialer = errors.New("externalAuth needs the handler's transport pool")

	// externalAuthPathPattern is the HTTPAuthConfig.Path validation pattern
	// of the Gateway API (httproute_types.go, HTTPAuthConfig.Path).
	externalAuthPathPattern = regexp.MustCompile(`^(?:[-A-Za-z0-9/._~!$&'()*+,;=:@]|%[0-9a-fA-F]{2})+$`)
)

// externalAuthOwnedHeader reports a header never copied from an
// authorization answer onto the request. The Host family decides the listener
// and the backend Host; X-Original-* stand in for it under the conformance
// opt-in; the rewrite marker is the proxy's own; the forwarding headers carry
// what the edge observed; Content-* and the hop-by-hop set describe the
// answer's own body and connection, not the request's.
func externalAuthOwnedHeader(canonical string) bool {
	switch canonical {
	case headerHost, "Authority",
		originalHostHeader, originalProtoHeader, originalPortHeader, hostRewrittenHeader,
		headerForwarded, headerXFF, headerXFHost, headerXFProto,
		headerContentType, headerContentEncoding:
		return true
	default:
		return externalAuthUnrelayed(canonical)
	}
}

// externalAuthUnrelayed reports a header not relayed from a denial to the
// client, and not sent to the service: the proxy frames the body it writes,
// and hop-by-hop headers end at the proxy.
func externalAuthUnrelayed(canonical string) bool {
	switch canonical {
	case headerContentLength, headerTransferEncoding, headerConnection, headerProxyConnection, headerKeepAlive,
		headerProxyAuthenticate, headerProxyAuthorization, headerTrailer, headerUpgrade:
		return true
	default:
		return canonical == http.CanonicalHeaderKey(headerTE)
	}
}

func validateExternalAuth(cfg *ExternalAuthConfig) error {
	if cfg == nil {
		return errors.New("externalAuth config is required")
	}

	parsed, err := url.Parse(cfg.URL)
	if err != nil || (parsed.Scheme != schemeHTTP && parsed.Scheme != schemeHTTPS) || parsed.Host == "" ||
		(parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || parsed.User != nil {
		return errors.Wrapf(errExternalAuthURL, "%q", cfg.URL)
	}

	if cfg.Path != "" && !validExternalAuthPath(cfg.Path) {
		return errors.Wrapf(errExternalAuthPath, "%q", cfg.Path)
	}

	return nil
}

// validExternalAuthPath accepts the spec's character set and refuses a dot
// segment, which would let the prefix step outside itself on the service.
func validExternalAuthPath(prefix string) bool {
	if !externalAuthPathPattern.MatchString(prefix) {
		return false
	}

	decoded, err := url.PathUnescape(prefix)
	if err != nil {
		return false
	}

	for segment := range strings.SplitSeq(decoded, "/") {
		if segment == dotSegment || segment == dotDotSegment {
			return false
		}
	}

	return !strings.ContainsAny(decoded, "?#")
}

// externalAuthFilter runs one HTTP ExternalAuth filter.
type externalAuthFilter struct {
	target          *url.URL
	prefix          string
	rawPrefix       string
	allowedRequest  []string
	allowedResponse map[string]bool
	client          *http.Client
	timeout         time.Duration
	metrics         *Metrics
}

func newExternalAuthFilter(cfg *ExternalAuthConfig, factory TransportFactory, timeout time.Duration) (*externalAuthFilter, error) {
	err := validateExternalAuth(cfg)
	if err != nil {
		return nil, err
	}

	if factory == nil {
		return nil, errExternalAuthNoDialer
	}

	target, _ := url.Parse(cfg.URL)
	rawPrefix := "/" + strings.Trim(cfg.Path, "/")

	if rawPrefix == "/" {
		rawPrefix = ""
	}

	prefix, _ := url.PathUnescape(rawPrefix)

	filter := &externalAuthFilter{
		target:    target,
		prefix:    prefix,
		rawPrefix: rawPrefix,
		client: &http.Client{
			Transport: factory(target.Host, BackendProtocolHTTP, cfg.TLS, 0),
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		timeout: timeout,
	}

	for _, name := range cfg.AllowedRequestHeaders {
		filter.allowedRequest = append(filter.allowedRequest, http.CanonicalHeaderKey(name))
	}

	if len(cfg.AllowedResponseHeaders) > 0 {
		filter.allowedResponse = make(map[string]bool, len(cfg.AllowedResponseHeaders))
		for _, name := range cfg.AllowedResponseHeaders {
			filter.allowedResponse[http.CanonicalHeaderKey(name)] = true
		}
	}

	return filter, nil
}

// ProcessRequest asks the authorization service about req. It returns nil
// only for a 200 answer, after copying the answer's headers onto req; every
// other outcome is a response that ends the request.
func (f *externalAuthFilter) ProcessRequest(req *http.Request) *http.Response {
	answer, err := f.ask(req)
	if err != nil {
		slog.Debug("external authorization failed", "host", extractHost(req), "error", err)
		f.record(req, externalAuthError)

		return externalAuthFailure(req)
	}

	switch {
	case answer.StatusCode == http.StatusOK:
		f.record(req, externalAuthAllowed)
		f.admit(req, answer.Header)

		return nil
	case answer.StatusCode < http.StatusMultipleChoices:
		f.record(req, externalAuthError)

		return externalAuthFailure(req)
	default:
		f.record(req, externalAuthDenied)

		return externalAuthDenial(req, answer)
	}
}

func (*externalAuthFilter) ProcessResponse(*http.Response) {}

func (f *externalAuthFilter) record(req *http.Request, outcome string) {
	f.metrics.externalAuthDecided(outcome)

	if recorded, ok := req.Context().Value(externalAuthOutcomeKey{}).(*externalAuthOutcome); ok {
		recorded.value = outcome
	}
}

type externalAuthAnswer struct {
	StatusCode int
	Header     http.Header
	Body       []byte
}

func (f *externalAuthFilter) ask(req *http.Request) (*externalAuthAnswer, error) {
	ctx, cancel := context.WithTimeout(req.Context(), f.timeout)
	defer cancel()

	// The client supplies only the path and query; scheme and host are the
	// configured service's, so the request cannot be steered elsewhere.
	//nolint:gosec // G704: see above; the path and query are forwarded because the spec requires it
	authReq, err := http.NewRequestWithContext(ctx, req.Method, f.targetFor(req).String(), http.NoBody)
	if err != nil {
		return nil, errors.Wrap(err, "build authorization request")
	}

	authReq.Host = rawRequestHost(req)

	for _, name := range append([]string{"Authorization"}, f.allowedRequest...) {
		if externalAuthUnrelayed(name) || name == headerHost {
			continue
		}

		if values := req.Header.Values(name); len(values) > 0 {
			authReq.Header[name] = slices.Clone(values)
		}
	}

	resp, err := f.client.Do(authReq) //nolint:gosec // G704: the destination is the configured service, as above
	if err != nil {
		return nil, errors.Wrap(err, "call authorization service")
	}
	defer resp.Body.Close()

	if !headerWithinBounds(resp.Header) {
		return nil, errExternalAuthAnswer
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxExternalAuthBody+1))
	if err != nil {
		return nil, errors.Wrap(err, "read authorization answer")
	}

	if len(body) > maxExternalAuthBody {
		return nil, errExternalAuthAnswer
	}

	return &externalAuthAnswer{StatusCode: resp.StatusCode, Header: resp.Header, Body: body}, nil
}

func (f *externalAuthFilter) targetFor(req *http.Request) *url.URL {
	target := *f.target
	target.Path = f.prefix + req.URL.Path
	target.RawPath = f.rawPrefix + req.URL.EscapedPath()
	target.RawQuery = req.URL.RawQuery

	return &target
}

func headerWithinBounds(header http.Header) bool {
	values, size := 0, 0

	for name, list := range header {
		for _, value := range list {
			values++
			size += len(name) + len(value)
		}
	}

	return values <= maxExternalAuthHeaderValues && size <= maxExternalAuthHeaderBytes
}

// admit copies an allowing answer's headers onto req, replacing the client's
// values of the same name, except the headers the proxy owns and any the
// answer's Connection header nominates.
func (f *externalAuthFilter) admit(req *http.Request, header http.Header) {
	nominated := connectionNominated(header)

	for name, values := range header {
		canonical := http.CanonicalHeaderKey(name)

		if externalAuthOwnedHeader(canonical) || nominated[canonical] {
			continue
		}

		if f.allowedResponse != nil && !f.allowedResponse[canonical] {
			continue
		}

		req.Header[canonical] = slices.Clone(values)
	}
}

func connectionNominated(header http.Header) map[string]bool {
	nominated := make(map[string]bool)

	for _, value := range header.Values(headerConnection) {
		for name := range strings.SplitSeq(value, ",") {
			if name = strings.TrimSpace(name); name != "" {
				nominated[http.CanonicalHeaderKey(name)] = true
			}
		}
	}

	return nominated
}

// externalAuthDenial relays a denial to the client: its status, its headers
// but the hop-by-hop ones, and its body. A gRPC client cannot read an HTTP
// status, so it gets the matching gRPC status instead.
func externalAuthDenial(req *http.Request, answer *externalAuthAnswer) *http.Response {
	if isGRPCRequest(req) {
		return grpcStatusResponse(grpcCodeForHTTPStatus(answer.StatusCode), http.StatusText(answer.StatusCode))
	}

	nominated := connectionNominated(answer.Header)
	header := make(http.Header, len(answer.Header))

	for name, values := range answer.Header {
		canonical := http.CanonicalHeaderKey(name)
		if externalAuthUnrelayed(canonical) || nominated[canonical] {
			continue
		}

		header[canonical] = slices.Clone(values)
	}

	return &http.Response{
		StatusCode: answer.StatusCode,
		Header:     header,
		Body:       io.NopCloser(bytes.NewReader(answer.Body)),
	}
}

func externalAuthFailure(req *http.Request) *http.Response {
	if isGRPCRequest(req) {
		return grpcStatusResponse(codes.PermissionDenied, "external authorization failed")
	}

	return &http.Response{
		StatusCode: http.StatusForbidden,
		Header: http.Header{
			headerContentType:        {"text/plain; charset=utf-8"},
			"X-Content-Type-Options": {"nosniff"},
		},
		Body: io.NopCloser(strings.NewReader(externalAuthFailureBody)),
	}
}

// grpcStatusResponse is writeGRPCStatus as a response a filter can return.
func grpcStatusResponse(code codes.Code, message string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			headerContentType:                   {grpcContentType},
			http.TrailerPrefix + "Grpc-Status":  {strconv.Itoa(int(code))},
			http.TrailerPrefix + "Grpc-Message": {message},
		},
		Body: http.NoBody,
	}
}

// collectExternalAuthTransportKeys adds the pool key of every ExternalAuth
// filter's transport, the one newExternalAuthFilter borrows.
func collectExternalAuthTransportKeys(keys map[string]bool, filters []RouteFilter) {
	for idx := range filters {
		auth := filters[idx].ExternalAuth
		if filters[idx].Type != FilterExternalAuth || auth == nil {
			continue
		}

		parsed, err := url.Parse(auth.URL)
		if err != nil {
			continue
		}

		keys[transportKey(parsed.Host, BackendProtocolHTTP, auth.TLS, 0)] = true
	}
}

// mirrorsAfterExternalAuth returns filters in list order, except that a
// RequestMirror listed before an ExternalAuth filter moves to just after the
// last one, keeping the mirrors' own order. A mirror sends a copy of the
// request away as it runs, which before the authorization decision would
// deliver a request the service may deny. The other filters only change the
// request or answer it, so they keep the position the spec asks to honour.
func mirrorsAfterExternalAuth(filters []RouteFilter) []RouteFilter {
	lastAuth := -1

	for idx := range filters {
		if filters[idx].Type == FilterExternalAuth {
			lastAuth = idx
		}
	}

	var held []RouteFilter

	out := make([]RouteFilter, 0, len(filters))

	for idx := range filters {
		if idx < lastAuth && filters[idx].Type == FilterRequestMirror {
			held = append(held, filters[idx])

			continue
		}

		out = append(out, filters[idx])

		if idx == lastAuth {
			out = append(out, held...)
		}
	}

	return out
}
