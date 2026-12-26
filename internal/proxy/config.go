// Package proxy implements a Gateway API-compliant L7 reverse proxy.
// It provides full HTTPRoute matching (path, headers, query params, method),
// filtering (header modification, redirects, rewrites, mirroring),
// and weighted backend selection.
package proxy

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/cockroachdb/errors"
)

// Sentinel validation errors.
var (
	errURLRequired       = errors.New("url is required")
	errWeightNonNegative = errors.New("weight must be non-negative")
	errRetryAttempts     = errors.New("retry attempts must be non-negative")
	errRetryBackoff      = errors.New("retry backoff must be non-negative")
	errRetryCode         = errors.New("retry code must be within 400-599")
	errUnknownPathType   = errors.New("unknown path match type")
	errUnknownHeaderType = errors.New("unknown header match type")
	errUnknownQueryType  = errors.New("unknown query param match type")
	errNameRequired      = errors.New("name is required")
	errPathValueRequired = errors.New("path: value is required")
	errUnknownFilterType = errors.New("unknown filter type")
	errStaleVersion      = errors.New("stale config version")
	// ErrLostConfigPushRace is returned by the pusher when a 409 stale-version
	// conflict is attributable to a concurrent same-process pusher having
	// already delivered a NEWER config, not to controller-restart clock skew.
	// Re-pushing the older payload would force-overwrite the newer config, so
	// the push is abandoned and this error is returned instead. It is a
	// distinguishable outcome, but it flows through the syncer's normal
	// push-failure path (recordPush): that invalidates the partition's
	// steady-state skip key so the next sync re-delivers the current desired
	// config, while leaving the cached lastCfg untouched (only a successful
	// push updates it).
	ErrLostConfigPushRace = errors.New("config push lost race to a concurrent pusher with a newer config")
	// errTLSMirrorWithoutTransportFactory is returned by Router.UpdateConfig
	// when a config carries a RequestMirror filter whose TLS is set but the
	// Router was never given a TransportFactory via SetHandler. Mirror
	// filters would otherwise fall back to the global cleartext mirrorClient
	// and silently bypass the operator's TLS expectation — the exact
	// regression the per-cert pool integration was added to prevent.
	errTLSMirrorWithoutTransportFactory = errors.New("config carries TLS-bearing RequestMirror filter but Router has no TransportFactory wired; call Router.SetHandler before UpdateConfig")
)

// Config is the top-level configuration pushed by the controller.
// It contains a version for ordering and a list of routing rules.
type Config struct {
	Version int64       `json:"version"`
	Rules   []RouteRule `json:"rules"`
	// GatewayListeners maps a Gateway ("namespace/name") to the listeners
	// routes can attach to. Together with RouteRule.Listeners it implements
	// Gateway API listener isolation.
	GatewayListeners map[string][]Listener `json:"gatewayListeners,omitempty"`
	// ListenerChains maps a Gateway to the pre-routing filter chains of its
	// listeners. The controller sends chains only for a Gateway alone on its
	// tunnel; the proxy runs none unless this config carries exactly that
	// one Gateway's listeners and every rule carries listener data.
	ListenerChains map[string][]ListenerChain `json:"listenerChains,omitempty"`
	// HasGRPCRoute is true when at least one GRPCRoute contributed to this
	// config. The proxy reads it at startup to upgrade an "auto"/unset edge
	// transport to http2: gRPC requires http2 because cloudflared drops HTTP
	// trailers over QUIC (grpc-status is lost). On the wire gRPC rules are
	// indistinguishable from HTTP rules with h2c backends, so the controller
	// marks the presence of gRPC explicitly rather than having the proxy guess.
	HasGRPCRoute bool `json:"hasGrpcRoute,omitempty"`
	// Diagnostics carries the converter's per-route findings about config it
	// will not serve exactly as written (dropped filters, unsupported app
	// protocols, fail-closed rules, benign overrides). It is a controller-side
	// concern only: the json:"-" tag keeps it off the proxy wire so the pushed
	// payload is byte-identical to before, and the proxy never reads it. The
	// controller turns each entry into a status condition or a Kubernetes Event.
	Diagnostics []RouteDiagnostic `json:"-"`
	// Provenance parallels Rules index-for-index with each rule's source-route
	// identity, feeding the cross-route shadow detection (DetectShadowedRules).
	// Controller-side only — json:"-" keeps the wire format and the push-skip
	// hash unchanged. Appenders MUST grow Rules and Provenance together.
	Provenance []RuleProvenance `json:"-"`
}

// Listener is what a request has to carry to reach a listener: a host the
// hostname matches ("" matches every host), the port and the scheme. The
// port of a request is the one in its Host, or 80 for http and 443 for https
// when Host names none. Port 0 matches every port, and an empty Scheme every
// scheme.
type Listener struct {
	Hostname string `json:"hostname,omitempty"`
	Port     int32  `json:"port,omitempty"`
	Scheme   string `json:"scheme,omitempty"`
}

// ListenerChain is the pre-routing filter chain of one listener. It runs, in
// order, for every request its listener owns, before routing.
// UnavailableStatus, when non-zero, answers every such request with that
// status instead, as does a chain this proxy cannot compile.
type ListenerChain struct {
	Listener          Listener      `json:"listener"`
	Requests          []RouteFilter `json:"requests,omitempty"`
	UnavailableStatus int           `json:"unavailableStatus,omitempty"`
}

// RuleGuard ties a rule to the listener chain it must pass. A guarded rule
// carries UnavailableStatus 500, which a proxy that does not know guards
// serves; this proxy answers Status instead only for a request whose owning
// listener on Gateway is Listener and whose chain allowed it.
type RuleGuard struct {
	Gateway  string   `json:"gateway"`
	Listener Listener `json:"listener"`
	Status   int      `json:"status,omitempty"`
}

// RouteRule represents a single routing rule derived from a Gateway API HTTPRoute.
// Each rule maps a set of hostnames + match conditions to a set of backends.
type RouteRule struct {
	Hostnames []string `json:"hostnames,omitempty"`
	// Listeners maps a Gateway ("namespace/name") to the listeners the rule's
	// route is attached through. When set, the rule answers a request only if,
	// on one of these Gateways, the listener owning the request's host, port
	// and scheme is attached through and as specific by hostname as the most
	// specific matching listener any Gateway in GatewayListeners owns.
	Listeners map[string][]Listener `json:"attachedListeners,omitempty"`
	Matches   []RouteMatch          `json:"matches,omitempty"`
	Filters   []RouteFilter         `json:"filters,omitempty"`
	Backends  []BackendRef          `json:"backends"`
	Timeouts  *RouteTimeouts        `json:"timeouts,omitempty"`
	Retry     *RouteRetry           `json:"retry,omitempty"`
	// UnavailableStatus, when non-zero, makes the proxy return this HTTP status
	// for every request matching the rule, short-circuiting backend selection.
	// The controller sets it when a rule cannot be served as written — for
	// example a rule carrying an unsupported filter type — so that matched
	// requests fail closed with an HTTP error instead of being served silently
	// without the dropped config, as the Gateway API spec requires. The proxy
	// router sets 500 on its own compiled copy when a rule-level filter fails
	// to compile. A gRPC request gets gRPC status UNAVAILABLE instead of the
	// HTTP status. This is the rule-level analogue of BackendRef.UnavailableStatus.
	UnavailableStatus int `json:"unavailableStatus,omitempty"`
	// DeclaredHostnames maps a served hostname to the route hostname it was
	// narrowed from ("" when the route declares none), where the two differ.
	// Rules sharing a served hostname rank by it before their matches; a
	// missing entry ranks by the served hostname.
	DeclaredHostnames map[string]string `json:"declaredHostnames,omitempty"`
	// Guard, when set, makes the rule answer only after a listener chain
	// allowed the request; see RuleGuard.
	Guard *RuleGuard `json:"guard,omitempty"`
}

// RouteMatch defines conditions that must all be true for a request to match.
// Multiple matches within a rule are ORed; conditions within a match are ANDed.
type RouteMatch struct {
	Path        *PathMatch        `json:"path,omitempty"`
	Headers     []HeaderMatch     `json:"headers,omitempty"`
	QueryParams []QueryParamMatch `json:"queryParams,omitempty"`
	Method      string            `json:"method,omitempty"`
	// GRPCMethod is set on a match converted from a GRPCRouteMatch method
	// match. Path already carries the condition; the router ranks the match
	// by these lengths, as GRPCRouteRule.Matches orders gRPC matches.
	GRPCMethod *GRPCMethodName `json:"grpcMethod,omitempty"`
}

// GRPCMethodName is the service and method a GRPCRouteMatch names, either of
// which may be empty.
type GRPCMethodName struct {
	Service string `json:"service,omitempty"`
	Method  string `json:"method,omitempty"`
}

// PathMatchType defines how path matching is performed.
type PathMatchType string

const (
	PathMatchExact             PathMatchType = "Exact"
	PathMatchPathPrefix        PathMatchType = "PathPrefix"
	PathMatchRegularExpression PathMatchType = "RegularExpression"
)

// PathMatch specifies how to match the request path.
type PathMatch struct {
	Type  PathMatchType `json:"type"`
	Value string        `json:"value"`
}

// HeaderMatchType defines how header matching is performed.
type HeaderMatchType string

const (
	HeaderMatchExact             HeaderMatchType = "Exact"
	HeaderMatchRegularExpression HeaderMatchType = "RegularExpression"
)

// HeaderMatch specifies a condition on request headers.
type HeaderMatch struct {
	Type  HeaderMatchType `json:"type"`
	Name  string          `json:"name"`
	Value string          `json:"value"`
}

// QueryParamMatchType defines how query parameter matching is performed.
type QueryParamMatchType string

const (
	QueryParamMatchExact             QueryParamMatchType = "Exact"
	QueryParamMatchRegularExpression QueryParamMatchType = "RegularExpression"
)

// QueryParamMatch specifies a condition on URL query parameters.
type QueryParamMatch struct {
	Type  QueryParamMatchType `json:"type"`
	Name  string              `json:"name"`
	Value string              `json:"value"`
}

// RouteFilterType identifies the kind of filter to apply.
type RouteFilterType string

const (
	FilterRequestHeaderModifier  RouteFilterType = "RequestHeaderModifier"
	FilterResponseHeaderModifier RouteFilterType = "ResponseHeaderModifier"
	FilterRequestRedirect        RouteFilterType = "RequestRedirect"
	FilterURLRewrite             RouteFilterType = "URLRewrite"
	FilterRequestMirror          RouteFilterType = "RequestMirror"
	FilterCORS                   RouteFilterType = "CORS"
	FilterExternalAuth           RouteFilterType = "ExternalAuth"
	// FilterExternalAuthForwardBody is ExternalAuth with a forwarded body. It
	// has its own type so a proxy that cannot forward the body fails the rule
	// closed instead of authorizing without it.
	FilterExternalAuthForwardBody RouteFilterType = "ExternalAuthForwardBody"
)

// RouteFilter defines a transformation to apply to matching requests.
type RouteFilter struct {
	Type                   RouteFilterType     `json:"type"`
	RequestHeaderModifier  *HeaderModifier     `json:"requestHeaderModifier,omitempty"`
	ResponseHeaderModifier *HeaderModifier     `json:"responseHeaderModifier,omitempty"`
	RequestRedirect        *RedirectConfig     `json:"requestRedirect,omitempty"`
	URLRewrite             *URLRewriteConfig   `json:"urlRewrite,omitempty"`
	RequestMirror          *MirrorConfig       `json:"requestMirror,omitempty"`
	CORS                   *CORSConfig         `json:"cors,omitempty"`
	ExternalAuth           *ExternalAuthConfig `json:"externalAuth,omitempty"`
}

// ExternalAuthConfig is an ExternalAuth filter with the HTTP protocol: every
// request is sent to an authorization service first, and only a 200 answer
// lets it continue.
type ExternalAuthConfig struct {
	// URL is the authorization service as scheme://host:port.
	URL string `json:"url"`
	// Path is prefixed to the request path on the authorization request.
	Path string `json:"path,omitempty"`
	// AllowedRequestHeaders are sent to the service besides Authorization.
	AllowedRequestHeaders []string `json:"allowedRequestHeaders,omitempty"`
	// AllowedResponseHeaders are removed from the request and copied from an
	// allowing answer onto it, except headers the proxy owns; empty removes
	// and copies none.
	AllowedResponseHeaders []string          `json:"allowedResponseHeaders,omitempty"`
	TLS                    *BackendTLSConfig `json:"tls,omitempty"`
	// ForwardBodyMaxSize is the most bytes of the request body sent to the
	// service; a larger body is answered 413. Only FilterExternalAuthForwardBody
	// sets it. The filter buffers up to this many bytes per request, at most
	// 64 KiB, and the retry buffer may copy them once more.
	ForwardBodyMaxSize int64 `json:"forwardBodyMaxSize,omitempty"`
}

// HeaderModifier describes modifications to HTTP headers.
type HeaderModifier struct {
	Set    []HeaderValue `json:"set,omitempty"`
	Add    []HeaderValue `json:"add,omitempty"`
	Remove []string      `json:"remove,omitempty"`
}

// HeaderValue is a name-value pair for a header.
type HeaderValue struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// RedirectConfig describes an HTTP redirect response.
type RedirectConfig struct {
	Scheme     *string       `json:"scheme,omitempty"`
	Hostname   *string       `json:"hostname,omitempty"`
	Port       *int32        `json:"port,omitempty"`
	Path       *RedirectPath `json:"path,omitempty"`
	StatusCode *int          `json:"statusCode,omitempty"`
}

// RedirectPathType defines the redirect path strategy.
type RedirectPathType string

const (
	// RedirectPathFullReplace replaces the entire path.
	RedirectPathFullReplace RedirectPathType = "ReplaceFullPath"
	// RedirectPathPrefixReplace replaces only the matched prefix portion.
	RedirectPathPrefixReplace RedirectPathType = "ReplacePrefixMatch"
)

// RedirectPath specifies how to modify the path in a redirect.
type RedirectPath struct {
	Type  RedirectPathType `json:"type"`
	Value string           `json:"value"`
}

// URLRewriteConfig describes how to rewrite the request URL.
type URLRewriteConfig struct {
	Hostname *string         `json:"hostname,omitempty"`
	Path     *URLRewritePath `json:"path,omitempty"`
}

// URLRewritePathType defines the rewrite strategy.
type URLRewritePathType string

const (
	URLRewriteFullPath    URLRewritePathType = "ReplaceFullPath"
	URLRewritePrefixMatch URLRewritePathType = "ReplacePrefixMatch"
)

// URLRewritePath specifies how to rewrite the path.
type URLRewritePath struct {
	Type               URLRewritePathType `json:"type"`
	ReplaceFullPath    *string            `json:"replaceFullPath,omitempty"`
	ReplacePrefixMatch *string            `json:"replacePrefixMatch,omitempty"`
}

// MirrorConfig describes where to mirror requests and at what rate.
type MirrorConfig struct {
	BackendURL string `json:"backendUrl"`
	// Percent is the percentage of requests to mirror to the backend
	// (0-100 inclusive). nil means 100% (mirror every request). A Fraction
	// on the Gateway API filter is normalized into Percent at conversion
	// time so the proxy speaks one shape.
	Percent *int32 `json:"percent,omitempty"`
	// TLS, when non-nil, indicates that a BackendTLSPolicy targets the
	// mirror destination Service. The filter borrows a per-cert TLS-aware
	// RoundTripper from the Handler's transport pool — same shape the main
	// leg uses — instead of dialing cleartext through the global
	// mirrorClient. Without this, a TLS-only mirror backend would refuse
	// the connection and the mirrored copy would be silently lost.
	TLS *BackendTLSConfig `json:"tls,omitempty"`
	// Protocol mirrors BackendRef.Protocol for the mirror destination so
	// the transport pool key (host, protocol, TLS, headerTimeout) matches
	// what the main leg would build for the same backend. Empty (default
	// BackendProtocolHTTP) for every mirror destination today; carried as
	// a field so future protocol marker additions to BackendRef
	// automatically extend to the mirror leg.
	Protocol BackendProtocol `json:"protocol,omitempty"`
}

// BackendProtocol identifies the application protocol the proxy must speak to a
// backend. It is derived from the Service port's appProtocol field.
type BackendProtocol string

const (
	// BackendProtocolHTTP is the default: HTTP/1.1 (and TLS when the URL scheme is https).
	BackendProtocolHTTP BackendProtocol = ""
	// BackendProtocolH2C is HTTP/2 over cleartext (prior knowledge), selected by
	// the Service port appProtocol kubernetes.io/h2c.
	BackendProtocolH2C BackendProtocol = "h2c"
)

// isKnownBackendProtocol reports whether p is one of the protocols the proxy
// recognises. Used by Config.Validate to reject pushed configs with unknown
// values rather than silently falling through to the default-transport path.
func isKnownBackendProtocol(p BackendProtocol) bool {
	switch p {
	case BackendProtocolHTTP, BackendProtocolH2C:
		return true
	case backendProtocolExternalAuth:
		return false
	default:
		return false
	}
}

// BackendTLSConfig captures the per-backend TLS verification settings derived
// from a Gateway API BackendTLSPolicy that targets the Service this BackendRef
// points at. The proxy uses it to build a TLS transport that validates the
// backend's server certificate against the supplied CA bundle and hostname.
type BackendTLSConfig struct {
	// CABundlePEM is the concatenated PEM-encoded CA certificate bundle the
	// proxy uses as the trust anchor when verifying the backend's certificate.
	CABundlePEM string `json:"caBundle,omitempty"`
	// ServerName is used both as the TLS SNI value and as the expected
	// hostname during certificate verification (DNS SAN match).
	ServerName string `json:"serverName,omitempty"`
	// SubjectAltNames lists hostnames (DNS SAN) that the backend cert may
	// present to satisfy this policy. Empty when only URI SANs are required.
	// When SubjectAltNames or SubjectAltNameURIs is non-empty, ServerName is
	// used for SNI only and NOT for authentication (per Gateway API spec).
	SubjectAltNames []string `json:"subjectAltNames,omitempty"`
	// SubjectAltNameURIs lists URI SANs (e.g. SPIFFE IDs) that the backend
	// cert may present to satisfy this policy. Matched by exact string
	// equality against each URI in the leaf cert's URIs field.
	SubjectAltNameURIs []string `json:"subjectAltNameUris,omitempty"`
	// ClientCertPEM is the PEM-encoded client certificate (optionally a chain
	// of leaf + intermediates) the proxy presents during the backend TLS
	// handshake. Sourced from gateway.spec.tls.backend.clientCertificateRef.
	// Empty when the Gateway does not configure a backend client certificate.
	ClientCertPEM []byte `json:"clientCertPem,omitempty"`
	// ClientKeyPEM is the PEM-encoded private key matching ClientCertPEM.
	// Must be set together with ClientCertPEM; either both or neither.
	ClientKeyPEM []byte `json:"clientKeyPem,omitempty"`
	// Unenforceable, when set, says why the policy targeting this backend
	// cannot be met. The config then fails every handshake; the converter
	// reports the message on the route's ResolvedRefs condition. Never pushed.
	Unenforceable string `json:"-"`
}

// ReasonInvalidBackendTLSPolicy is the ResolvedRefs reason for a backendRef
// whose BackendTLSPolicy cannot be met. The spec makes such a backendRef
// invalid without naming a reason (HTTPBackendRef godoc).
const ReasonInvalidBackendTLSPolicy = "InvalidBackendTLSPolicy"

// HasSANConstraints reports whether the policy requires SAN-list verification
// (any of DNS or URI). When true, the proxy disables stdlib hostname
// verification and runs the manual chain + OR-match path.
func (c *BackendTLSConfig) HasSANConstraints() bool {
	if c == nil {
		return false
	}

	return len(c.SubjectAltNames) > 0 || len(c.SubjectAltNameURIs) > 0
}

// HasClientCert reports whether the config carries a non-empty client cert
// keypair that should be attached to the outgoing TLS handshake. Both PEM
// blocks must be set; either alone is treated as "no client cert" so that a
// half-configured policy never silently flips an mTLS connection to one-way.
func (c *BackendTLSConfig) HasClientCert() bool {
	if c == nil {
		return false
	}

	return len(c.ClientCertPEM) > 0 && len(c.ClientKeyPEM) > 0
}

// BackendRef identifies a backend service with a weight for traffic splitting.
type BackendRef struct {
	URL      string            `json:"url"`
	Weight   int32             `json:"weight"`
	Protocol BackendProtocol   `json:"protocol,omitempty"`
	TLS      *BackendTLSConfig `json:"tls,omitempty"`
	Filters  []RouteFilter     `json:"filters,omitempty"`
	// WebSocket flags this backend as WebSocket-capable per the operator's
	// `Service.spec.ports[].appProtocol: kubernetes.io/ws` (or `wss`) hint.
	// It is the sole input to the upgrade-aware timeout-skip in Handler:
	// requests carrying `Connection: Upgrade` headers bypass
	// `timeouts.request`/`timeouts.backend` only when this flag is true.
	// Gating on a client-controlled header alone would let any request
	// claim upgrade and bypass operator-declared deadlines, opening a
	// slow-loris vector and violating the Gateway API timeout contract
	// for non-WebSocket routes.
	WebSocket bool `json:"websocket,omitempty"`
	// UnavailableStatus, when non-zero, makes the proxy return this HTTP status
	// for requests routed to this backend instead of dialing it. The backend
	// stays in the weighted pool so its traffic fraction is preserved per the
	// Gateway API spec. The controller sets 500 for an invalid backendRef (a
	// nonexistent Service) and 503 for a Service that exists but has no ready
	// endpoints, applied to the proportion of requests that would otherwise have
	// been routed to this backend. The proxy router sets 500 on its own compiled
	// copy when one of the backend's filters fails to compile. A gRPC request
	// gets gRPC status UNAVAILABLE instead of the HTTP status.
	UnavailableStatus int `json:"unavailableStatus,omitempty"`
}

// RouteTimeouts configures timeout durations for proxied requests.
// Custom JSON marshal/unmarshal serializes durations as human-readable strings
// (e.g. "10s") instead of nanosecond integers.
type RouteTimeouts struct {
	Request time.Duration `json:"request,omitempty"`
	Backend time.Duration `json:"backend,omitempty"`
}

// routeTimeoutsJSON is the JSON wire format for RouteTimeouts.
type routeTimeoutsJSON struct {
	Request string `json:"request,omitempty"`
	Backend string `json:"backend,omitempty"`
}

// MarshalJSON serializes durations as human-readable strings.
func (rt RouteTimeouts) MarshalJSON() ([]byte, error) {
	aux := routeTimeoutsJSON{}

	if rt.Request != 0 {
		aux.Request = rt.Request.String()
	}

	if rt.Backend != 0 {
		aux.Backend = rt.Backend.String()
	}

	result, err := json.Marshal(aux)
	if err != nil {
		return nil, errors.Wrap(err, "failed to marshal route timeouts")
	}

	return result, nil
}

// UnmarshalJSON deserializes durations from human-readable strings.
func (rt *RouteTimeouts) UnmarshalJSON(data []byte) error {
	var aux routeTimeoutsJSON

	err := json.Unmarshal(data, &aux)
	if err != nil {
		return errors.Wrap(err, "failed to unmarshal route timeouts")
	}

	if aux.Request != "" {
		d, err := time.ParseDuration(aux.Request)
		if err != nil {
			return errors.Wrapf(err, "invalid request timeout %q", aux.Request)
		}

		rt.Request = d
	}

	if aux.Backend != "" {
		d, err := time.ParseDuration(aux.Backend)
		if err != nil {
			return errors.Wrapf(err, "invalid backend timeout %q", aux.Backend)
		}

		rt.Backend = d
	}

	return nil
}

// DefaultRetryAttempts and DefaultRetryBackoff fill a retry stanza's
// unspecified fields, which the Gateway API leaves implementation-specific.
const (
	DefaultRetryAttempts = 1
	DefaultRetryBackoff  = 25 * time.Millisecond
)

// MaxRetryAttempts and MinRetryBackoff bound what one route can make the
// shared proxy do to a failing backend: at most this many retries per
// request, never closer together than this. The spec words attempts as a
// maximum and backoff as a minimum, so retrying less and waiting longer both
// stay within it.
const (
	MaxRetryAttempts = 10
	MinRetryBackoff  = 10 * time.Millisecond
)

// RouteRetry configures backend retries for a rule. Attempts counts the
// retries the proxy makes after the first try; net/http's own replays of a
// request are outside it. Codes lists the response statuses that trigger a
// retry; a transport error does only when the backend cannot have received
// the request (see retryTransport.shouldRetry).
type RouteRetry struct {
	Codes    []int         `json:"codes,omitempty"`
	Attempts int           `json:"attempts"`
	Backoff  time.Duration `json:"backoff,omitempty"`
}

// routeRetryJSON is the JSON wire format for RouteRetry.
type routeRetryJSON struct {
	Codes    []int  `json:"codes,omitempty"`
	Attempts int    `json:"attempts"`
	Backoff  string `json:"backoff,omitempty"`
}

// MarshalJSON serializes the backoff as a human-readable duration string.
func (rr RouteRetry) MarshalJSON() ([]byte, error) {
	aux := routeRetryJSON{Codes: rr.Codes, Attempts: rr.Attempts}

	if rr.Backoff != 0 {
		aux.Backoff = rr.Backoff.String()
	}

	result, err := json.Marshal(aux)
	if err != nil {
		return nil, errors.Wrap(err, "failed to marshal route retry")
	}

	return result, nil
}

// UnmarshalJSON deserializes the backoff from a human-readable duration string.
func (rr *RouteRetry) UnmarshalJSON(data []byte) error {
	var aux routeRetryJSON

	err := json.Unmarshal(data, &aux)
	if err != nil {
		return errors.Wrap(err, "failed to unmarshal route retry")
	}

	rr.Codes = aux.Codes
	rr.Attempts = aux.Attempts

	if aux.Backoff != "" {
		d, err := time.ParseDuration(aux.Backoff)
		if err != nil {
			return errors.Wrapf(err, "invalid retry backoff %q", aux.Backoff)
		}

		rr.Backoff = d
	}

	return nil
}

// Validate checks that the Config is well-formed.
func (c *Config) Validate() error {
	if c.Version < 0 {
		return errors.New("version must be non-negative")
	}

	for idx := range c.Rules {
		err := c.Rules[idx].validate()
		if err != nil {
			return errors.Wrapf(err, "rule[%d]", idx)
		}
	}

	return nil
}

func validateRetry(retry *RouteRetry) error {
	switch {
	case retry.Attempts < 0:
		return errRetryAttempts
	case retry.Backoff < 0:
		return errRetryBackoff
	case slices.ContainsFunc(retry.Codes, func(code int) bool { return code < 400 || code > 599 }):
		return errRetryCode
	default:
		return nil
	}
}

func (r *RouteRule) validate() error {
	if r.Retry != nil {
		err := validateRetry(r.Retry)
		if err != nil {
			return err
		}
	}

	// Rules with empty backends and no redirect filter are valid —
	// per Gateway API spec, the proxy handler returns HTTP 500 for
	// routes with unresolvable backend refs.
	for idx, backend := range r.Backends {
		if backend.URL == "" {
			return errors.Wrapf(errURLRequired, "backend[%d]", idx)
		}

		if backend.Weight < 0 {
			return errors.Wrapf(errWeightNonNegative, "backend[%d]", idx)
		}

		if !isKnownBackendProtocol(backend.Protocol) {
			return errors.Errorf("backend[%d]: unknown protocol %q", idx, string(backend.Protocol))
		}

		for filterIdx, filter := range backend.Filters {
			err := filter.validate()
			if err != nil {
				return errors.Wrapf(err, "backend[%d].filter[%d]", idx, filterIdx)
			}
		}
	}

	for idx, match := range r.Matches {
		err := match.validate()
		if err != nil {
			return errors.Wrapf(err, "match[%d]", idx)
		}
	}

	for idx, filter := range r.Filters {
		err := filter.validate()
		if err != nil {
			return errors.Wrapf(err, "filter[%d]", idx)
		}
	}

	return nil
}

func (m *RouteMatch) validate() error {
	if m.Path != nil {
		switch m.Path.Type {
		case PathMatchExact, PathMatchPathPrefix, PathMatchRegularExpression:
			// valid
		default:
			return errors.Wrapf(errUnknownPathType, "%q", m.Path.Type)
		}

		if m.Path.Value == "" {
			return errPathValueRequired
		}
	}

	for idx, header := range m.Headers {
		switch header.Type {
		case HeaderMatchExact, HeaderMatchRegularExpression:
			// valid
		default:
			return errors.Wrapf(errUnknownHeaderType, "header[%d]: %q", idx, header.Type)
		}

		if header.Name == "" {
			return errors.Wrapf(errNameRequired, "header[%d]", idx)
		}
	}

	for idx, query := range m.QueryParams {
		switch query.Type {
		case QueryParamMatchExact, QueryParamMatchRegularExpression:
			// valid
		default:
			return errors.Wrapf(errUnknownQueryType, "queryParam[%d]: %q", idx, query.Type)
		}

		if query.Name == "" {
			return errors.Wrapf(errNameRequired, "queryParam[%d]", idx)
		}
	}

	return nil
}

func (f *RouteFilter) validate() error {
	switch f.Type {
	case FilterRequestHeaderModifier:
		if f.RequestHeaderModifier == nil {
			return errors.New("requestHeaderModifier config is required")
		}

		return nil
	case FilterResponseHeaderModifier:
		if f.ResponseHeaderModifier == nil {
			return errors.New("responseHeaderModifier config is required")
		}

		return nil
	case FilterRequestRedirect:
		if f.RequestRedirect == nil {
			return errors.New("requestRedirect config is required")
		}

		return nil
	case FilterURLRewrite:
		if f.URLRewrite == nil {
			return errors.New("urlRewrite config is required")
		}

		return nil
	case FilterRequestMirror:
		return validateMirrorFilter(f.RequestMirror)
	case FilterCORS:
		return validateCORSFilter(f.CORS)
	case FilterExternalAuth, FilterExternalAuthForwardBody:
		// Checked when the filter is built instead, like an unknown type:
		// the values are tenant-authored, and refusing the document over one
		// of them would hold every rule on this data plane at the previous
		// config. A filter that does not build fails its own rule closed.
		return nil
	default:
		// Not refused here: an unknown type means a controller newer than
		// this proxy, and refusing the document would hold every rule at the
		// previous config. compileFilter refuses it, and the router fails
		// closed on just the rule or backend carrying it.
		return nil
	}
}

// validateMirrorFilter checks per-spec invariants on a RequestMirror filter
// payload. Extracted so RouteFilter.validate stays under the cyclomatic budget
// as new filter types land.
func validateMirrorFilter(m *MirrorConfig) error {
	if m == nil {
		return errors.New("requestMirror config is required")
	}

	if pct := m.Percent; pct != nil && (*pct < 0 || *pct > 100) {
		return errors.Errorf("requestMirror percent must be in [0,100], got %d", *pct)
	}

	return nil
}

// validateCORSFilter checks per-spec invariants on a CORS filter payload.
// MaxAge is signed at the wire level so a negative value would emit a
// nonsensical Access-Control-Max-Age; reject at validate time.
func validateCORSFilter(c *CORSConfig) error {
	if c == nil {
		return errors.New("cors config is required")
	}

	if c.MaxAge < 0 {
		return errors.Errorf("cors maxAge must be non-negative, got %d", c.MaxAge)
	}

	return nil
}

// ParseConfig deserializes and validates a Config from JSON.
func ParseConfig(data []byte) (*Config, error) {
	var cfg Config

	err := json.Unmarshal(data, &cfg)
	if err != nil {
		return nil, errors.Wrap(err, "failed to parse config JSON")
	}

	err = cfg.Validate()
	if err != nil {
		return nil, errors.Wrap(err, "invalid config")
	}

	return &cfg, nil
}
