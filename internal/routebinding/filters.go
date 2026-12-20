package routebinding

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/cockroachdb/errors"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/coregroup"
)

// errListenerFilters marks a listener whose pre-routing filters the proxy
// cannot run: a property of the listener, so a decided refusal.
var errListenerFilters = errors.New("pre-routing listener filters are not supported")

// errListenerFiltersNeedExclusiveTunnel marks a Gateway listener whose
// filters the proxy could run, on a Gateway that is not alone on its tunnel.
var errListenerFiltersNeedExclusiveTunnel = errors.New("pre-routing listener filters need a dedicated tunnel")

// errListenerHostnameNotPermitted marks a listener whose hostname the
// hostname-ownership policy does not allow in its namespace: a property of
// the listener, so a decided refusal.
var errListenerHostnameNotPermitted = errors.New("listener hostname is outside its namespace's allowed hostname suffix")

// externalAuthPathPattern is the HTTPAuthConfig.Path validation pattern of
// the Gateway API (httproute_types.go, HTTPAuthConfig.Path).
var externalAuthPathPattern = regexp.MustCompile(`^(?:[-A-Za-z0-9/._~!$&'()*+,;=:@]|%[0-9a-fA-F]{2})+$`)

// MaxExternalAuthForwardBody is the largest forwardBody.maxSize the proxy
// buffers.
const MaxExternalAuthForwardBody = 64 << 10

// ExternalAuthRefusalTarget is the condition an unsupported ExternalAuth
// filter is reported on.
type ExternalAuthRefusalTarget int

const (
	// ExternalAuthRefusalAccepted reports on Accepted.
	ExternalAuthRefusalAccepted ExternalAuthRefusalTarget = iota
	// ExternalAuthRefusalResolvedRefs reports on ResolvedRefs.
	ExternalAuthRefusalResolvedRefs
)

// ExternalAuthRefusal says why the proxy cannot run an ExternalAuth filter as
// written, without reading anything from the cluster.
type ExternalAuthRefusal struct {
	Target ExternalAuthRefusalTarget
	Reason gatewayv1.RouteConditionReason
	Detail string
}

// UnsupportedExternalAuth returns why the proxy cannot run auth as written, or
// nil when nothing in the filter itself prevents it. Route and listener
// filters share it, so the two never disagree about what runs.
func UnsupportedExternalAuth(auth *gatewayv1.HTTPExternalAuthFilter) *ExternalAuthRefusal {
	accepted := func(detail string) *ExternalAuthRefusal {
		return &ExternalAuthRefusal{Target: ExternalAuthRefusalAccepted, Reason: gatewayv1.RouteReasonUnsupportedValue, Detail: detail}
	}

	switch {
	case auth == nil:
		return accepted("has no externalAuth configuration")
	case auth.ExternalAuthProtocol != gatewayv1.HTTPRouteExternalAuthHTTPProtocol:
		return accepted("protocol " + string(auth.ExternalAuthProtocol) + " is not supported; use HTTP")
	case auth.ForwardBody != nil && auth.ForwardBody.MaxSize > MaxExternalAuthForwardBody:
		return accepted(fmt.Sprintf("forwardBody.maxSize %d exceeds the %d bytes the proxy buffers", auth.ForwardBody.MaxSize, MaxExternalAuthForwardBody))
	case (auth.BackendRef.Group != nil && !coregroup.Is(string(*auth.BackendRef.Group))) ||
		(auth.BackendRef.Kind != nil && *auth.BackendRef.Kind != "Service"):
		return &ExternalAuthRefusal{
			Target: ExternalAuthRefusalResolvedRefs, Reason: gatewayv1.RouteReasonInvalidKind, Detail: "backendRef must be a core Service",
		}
	case auth.BackendRef.Port == nil || *auth.BackendRef.Port < 1 || *auth.BackendRef.Port > 65535:
		return &ExternalAuthRefusal{
			Target: ExternalAuthRefusalResolvedRefs, Reason: gatewayv1.RouteReasonUnsupportedValue, Detail: "backendRef must set a valid port",
		}
	}

	if detail := unsupportedHTTPAuthConfig(auth.HTTPAuthConfig); detail != "" {
		return accepted(detail)
	}

	return nil
}

func unsupportedHTTPAuthConfig(cfg *gatewayv1.HTTPAuthConfig) string {
	if cfg == nil {
		return ""
	}

	if cfg.Path != "" && !ValidExternalAuthPath(cfg.Path) {
		return "http.path is not a usable path prefix: it may not contain a dot segment, an encoded '?' or '#'"
	}

	for _, name := range cfg.AllowedResponseHeaders {
		if ControlResponseHeader(name) {
			return "http.allowedResponseHeaders may not list the control header " + name
		}
	}

	return ""
}

// ControlResponseHeader reports whether an ExternalAuth filter that lists name
// in allowedResponseHeaders must be rejected, to prevent request smuggling
// (HTTPAuthConfig.AllowedResponseHeaders). Header names are case-insensitive.
func ControlResponseHeader(name string) bool {
	switch strings.ToLower(name) {
	case "content-length", "transfer-encoding", "te", "connection", "keep-alive",
		"upgrade", "proxy-connection", "trailer", "http2-settings", "expect",
		"host", "authority", ":authority", "proxy-authenticate", "proxy-authorization":
		return true
	default:
		return false
	}
}

// ValidExternalAuthPath accepts the spec's character set and refuses a dot
// segment, which would let the prefix step outside itself on the service.
func ValidExternalAuthPath(prefix string) bool {
	if !externalAuthPathPattern.MatchString(prefix) {
		return false
	}

	decoded, err := url.PathUnescape(prefix)
	if err != nil {
		return false
	}

	for segment := range strings.SplitSeq(decoded, "/") {
		if segment == "." || segment == ".." {
			return false
		}
	}

	return !strings.ContainsAny(decoded, "?#")
}

// ListenerFiltersSet reports whether a listener carries pre-routing request
// filters.
func ListenerFiltersSet(filters *gatewayv1.ListenerFilters) bool {
	return filters != nil && len(filters.Requests) > 0
}

// UnsupportedListenerFilter names the first filter the proxy cannot run, or
// returns "" when it can run them all: HTTP ExternalAuth that
// UnsupportedExternalAuth accepts is the one supported form.
func UnsupportedListenerFilter(filters *gatewayv1.ListenerFilters) string {
	if filters == nil {
		return ""
	}

	for idx := range filters.Requests {
		filter := &filters.Requests[idx]
		prefix := fmt.Sprintf("filters.requests[%d]: ", idx)

		if filter.Type != gatewayv1.ListenerFilterExternalAuth {
			return prefix + string(filter.Type) + " is not supported by this controller"
		}

		if refusal := UnsupportedExternalAuth(filter.ExternalAuth); refusal != nil {
			return prefix + "ExternalAuth " + refusal.Detail
		}
	}

	return ""
}
