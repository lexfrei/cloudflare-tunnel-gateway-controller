package routebinding

import (
	"context"
	"log/slog"

	"github.com/cockroachdb/errors"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/hostnameownership"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/logging"
)

// Validator performs route binding validation against Gateway listeners.
type Validator struct {
	client client.Client
	// listenerPolicy, when set, refuses a listener whose hostname the
	// hostname-ownership policy does not allow in its namespace.
	listenerPolicy *hostnameownership.Policy
	// claims, when set, names the Gateways ("namespace/name") the tunnel
	// claims show alone on their tunnel; only their filtered listeners admit
	// routes, and status is not read. Unset, the Gateway's status decides.
	claims *map[string]bool
	// unevaluatedLevel is the level listeners whose allowedRoutes cannot be
	// evaluated are logged at. Several passes of one sync evaluate the same
	// listeners, so only the route binding pass warns.
	unevaluatedLevel slog.Level
	repeats          *logging.Repeats
}

// NewValidator creates a new Validator with the given client. It logs
// listeners it cannot evaluate at debug level.
func NewValidator(cli client.Client) *Validator {
	return &Validator{client: cli, unevaluatedLevel: slog.LevelDebug}
}

// NewReportingValidator is NewValidator for the route binding pass: it logs
// listeners whose allowedRoutes it cannot evaluate as warnings, repeats of
// which repeats lowers to debug.
func NewReportingValidator(cli client.Client, repeats *logging.Repeats) *Validator {
	return &Validator{client: cli, unevaluatedLevel: slog.LevelWarn, repeats: repeats}
}

// WithListenerHostnamePolicy returns a copy of v that judges every listener
// hostname by the hostname-ownership policy as well; nil judges none. v is
// left as it was, so a shared Validator can be specialised per call.
func (v *Validator) WithListenerHostnamePolicy(policy *hostnameownership.Policy) *Validator {
	if v == nil {
		return nil
	}

	judged := *v
	judged.listenerPolicy = policy

	return &judged
}

// WithExclusiveGateways returns a copy of v that decides filtered Gateway
// listeners by exclusive, the tunnel claims' verdict, instead of by status.
// The serving path uses it; a Gateway exclusive does not name is not alone.
func (v *Validator) WithExclusiveGateways(exclusive map[string]bool) *Validator {
	if v == nil {
		return nil
	}

	judged := *v
	judged.claims = &exclusive

	return &judged
}

// ListenerHostnameVerdict judges a listener hostname declared in namespace.
// It allows everything when no policy is set.
func (v *Validator) ListenerHostnameVerdict(
	ctx context.Context,
	namespace string,
	hostname *gatewayv1.Hostname,
) (hostnameownership.Verdict, error) {
	if v == nil || v.listenerPolicy == nil || hostname == nil {
		return hostnameownership.Verdict{Allowed: true}, nil
	}

	var declaring corev1.Namespace

	// A namespace that is gone carries no label, so a hostname in it is refused.
	err := v.client.Get(ctx, client.ObjectKey{Name: namespace}, &declaring)
	if err != nil && !apierrors.IsNotFound(err) {
		return hostnameownership.Verdict{}, errors.Wrapf(err, "reading namespace %s for its hostname-ownership label", namespace)
	}

	return v.listenerPolicy.EvaluateListener(declaring.Labels, hostname), nil
}

// IsNamespaceAllowed checks if a route from routeNamespace is allowed to attach
// to a listener based on its allowedRoutes configuration.
// Per Gateway API spec:
//   - nil/empty allowedRoutes defaults to Same namespace.
//   - Same: only routes from the same namespace as the Gateway.
//   - All: routes from any namespace.
//   - Selector: routes from namespaces matching the label selector.
func (v *Validator) IsNamespaceAllowed(
	ctx context.Context,
	allowedRoutes *gatewayv1.AllowedRoutes,
	gatewayNamespace string,
	routeNamespace string,
) (bool, error) {
	from := getNamespaceFrom(allowedRoutes)

	switch from {
	case gatewayv1.NamespacesFromSame:
		return gatewayNamespace == routeNamespace, nil

	case gatewayv1.NamespacesFromAll:
		return true, nil

	case gatewayv1.NamespacesFromSelector:
		return v.namespaceMatchesSelector(ctx, allowedRoutes, routeNamespace)

	case gatewayv1.NamespacesFromNone:
		return false, nil
	}

	return gatewayNamespace == routeNamespace, nil
}

// NamespaceSelectorInvalid reports whether allowedRoutes admits routes by a
// namespace label selector that is missing or does not parse. Such a listener
// admits no route. A selector is read only when From is Selector, so one set
// beside any other From does not count.
func NamespaceSelectorInvalid(allowedRoutes *gatewayv1.AllowedRoutes) bool {
	if getNamespaceFrom(allowedRoutes) != gatewayv1.NamespacesFromSelector {
		return false
	}

	return selectorInvalid(allowedRoutes.Namespaces.Selector)
}

// selectorInvalid reports whether a selector that From: Selector requires is
// missing or does not parse. The CRD does not enforce its presence.
func selectorInvalid(selector *metav1.LabelSelector) bool {
	if selector == nil {
		return true
	}

	_, err := metav1.LabelSelectorAsSelector(selector)

	return err != nil
}

// getNamespaceFrom extracts the From field from allowedRoutes, defaulting to Same.
func getNamespaceFrom(allowedRoutes *gatewayv1.AllowedRoutes) gatewayv1.FromNamespaces {
	if allowedRoutes == nil {
		return gatewayv1.NamespacesFromSame
	}

	if allowedRoutes.Namespaces == nil {
		return gatewayv1.NamespacesFromSame
	}

	if allowedRoutes.Namespaces.From == nil {
		return gatewayv1.NamespacesFromSame
	}

	return *allowedRoutes.Namespaces.From
}

// errInvalidSelector marks a selector that does not parse: a property of the
// listener, unlike a failed namespace read, which decides nothing.
var errInvalidSelector = errors.New("invalid label selector")

// namespaceMatchesSelector checks if the route namespace matches the selector.
// A namespace that does not exist does not match.
func (v *Validator) namespaceMatchesSelector(
	ctx context.Context,
	allowedRoutes *gatewayv1.AllowedRoutes,
	routeNamespace string,
) (bool, error) {
	if allowedRoutes.Namespaces.Selector == nil {
		return false, nil
	}

	selector, err := metav1.LabelSelectorAsSelector(allowedRoutes.Namespaces.Selector)
	if err != nil {
		return false, errors.Wrap(errors.Mark(err, errInvalidSelector), "invalid label selector")
	}

	var namespace corev1.Namespace

	err = v.client.Get(ctx, client.ObjectKey{Name: routeNamespace}, &namespace)
	if err != nil {
		return false, errors.Wrapf(client.IgnoreNotFound(err), "reading namespace %s", routeNamespace)
	}

	return selector.Matches(labels.Set(namespace.Labels)), nil
}
