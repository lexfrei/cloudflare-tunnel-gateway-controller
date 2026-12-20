package proxy

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cockroachdb/errors"
	"google.golang.org/grpc/codes"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/routebinding"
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
	// externalAuthRejected is a request the filter refused before calling
	// the service: its body was too large, too slow, or a gRPC stream.
	externalAuthRejected = "rejected"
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

	errExternalAuthControlHeader = errors.New("externalAuth allowedResponseHeaders lists a control header")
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

	if cfg.Path != "" && !routebinding.ValidExternalAuthPath(cfg.Path) {
		return errors.Wrapf(errExternalAuthPath, "%q", cfg.Path)
	}

	for _, name := range cfg.AllowedResponseHeaders {
		if routebinding.ControlResponseHeader(name) {
			return errors.Wrapf(errExternalAuthControlHeader, "%q", name)
		}
	}

	return nil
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
	maxBody         int64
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
			Transport: factory(target.Host, backendProtocolExternalAuth, cfg.TLS, 0),
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		timeout: timeout,
		maxBody: cfg.ForwardBodyMaxSize,
	}

	for _, name := range cfg.AllowedRequestHeaders {
		filter.allowedRequest = append(filter.allowedRequest, http.CanonicalHeaderKey(name))
	}

	filter.allowedResponse = make(map[string]bool, len(cfg.AllowedResponseHeaders))
	for _, name := range cfg.AllowedResponseHeaders {
		filter.allowedResponse[http.CanonicalHeaderKey(name)] = true
	}

	return filter, nil
}

// ProcessRequest asks the authorization service about req. It returns nil
// only for a 200 answer, after removing the listed headers and copying the
// answer's onto req; every other outcome is a response that ends the request.
// The filter's timeout bounds receiving a forwarded body and the call.
func (f *externalAuthFilter) ProcessRequest(req *http.Request) *http.Response {
	ctx, cancel := context.WithTimeout(req.Context(), f.timeout)
	defer cancel()

	body, refused := f.forwardedBody(ctx, req)
	if refused != nil {
		return refused
	}

	answer, err := f.ask(ctx, req, body)
	if err != nil {
		slog.Debug("external authorization failed", "host", extractHost(req), "error", err)

		// A client that went away is no failure of the service.
		if req.Context().Err() == nil {
			f.record(req, externalAuthError)
		}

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

func (f *externalAuthFilter) ask(ctx context.Context, req *http.Request, body []byte) (*externalAuthAnswer, error) {
	ctx, sentOn := withConnTrace(ctx)

	var payload io.Reader = http.NoBody
	if len(body) > 0 {
		payload = bytes.NewReader(body)
	}

	// The client supplies only the path and query; scheme and host are the
	// configured service's, so the request cannot be steered elsewhere.
	//nolint:gosec // G704: see above; the path and query are forwarded because the spec requires it
	authReq, err := http.NewRequestWithContext(ctx, req.Method, f.targetFor(req).String(), payload)
	if err != nil {
		return nil, errors.Wrap(err, "build authorization request")
	}

	authReq.Host = rawRequestHost(req)
	// The spec asks for the forwarded body's length, Content-Length: 0 when
	// none is sent, on every authorization request. A body's length is always
	// sent. For an empty one, with identity encoding Go's HTTP/1.1 client sends
	// 0 for every method but GET and HEAD; its HTTP/2 client, used over TLS
	// when the service offers h2, ignores the field and sends it only for POST,
	// PUT and PATCH. Both remainders are in limitations.md.
	authReq.TransferEncoding = []string{"identity"}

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

	err = restoreConnection(resp, sentOn())
	if err != nil {
		return nil, err
	}

	if !headerWithinBounds(resp.Header) {
		return nil, errExternalAuthAnswer
	}

	answer, err := io.ReadAll(io.LimitReader(resp.Body, maxExternalAuthBody+1))
	if err != nil {
		return nil, errors.Wrap(err, "read authorization answer")
	}

	if len(answer) > maxExternalAuthBody {
		return nil, errExternalAuthAnswer
	}

	return &externalAuthAnswer{StatusCode: resp.StatusCode, Header: resp.Header, Body: answer}, nil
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

// admit gives every allowed header but those the proxy owns the answer's
// value or none. The value the request carries when the filter runs, the
// client's or one an earlier filter set, is removed first, so a header the
// answer leaves out, or nominates in its Connection header, is dropped.
func (f *externalAuthFilter) admit(req *http.Request, header http.Header) {
	for name := range req.Header {
		canonical := http.CanonicalHeaderKey(name)
		if f.allowedResponse[canonical] && !externalAuthOwnedHeader(canonical) {
			delete(req.Header, name)
		}
	}

	nominated := connectionNominated(header)

	for name, values := range header {
		canonical := http.CanonicalHeaderKey(name)

		if !f.allowedResponse[canonical] || externalAuthOwnedHeader(canonical) || nominated[canonical] {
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

	return plainResponse(http.StatusForbidden, externalAuthFailureBody)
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
		if (filters[idx].Type != FilterExternalAuth && filters[idx].Type != FilterExternalAuthForwardBody) || auth == nil {
			continue
		}

		parsed, err := url.Parse(auth.URL)
		if err != nil {
			continue
		}

		keys[transportKey(parsed.Host, backendProtocolExternalAuth, auth.TLS, 0)] = true
	}
}
