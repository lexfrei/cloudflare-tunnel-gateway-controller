package controller

import (
	"context"
	"slices"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayv1beta1 "sigs.k8s.io/gateway-api/apis/v1beta1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/api/v1alpha1"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/logging"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/routebinding"
)

// ListenerReasonFiltersRequireDedicatedTunnel is the Accepted=False reason of
// a Gateway listener whose filters the proxy could run, on a Gateway that is
// not alone on its tunnel. The Listener Accepted condition allows
// implementation-specific reasons; UnsupportedValue would send the user
// looking for a bad field when the fix is the Gateway's tunnel.
const ListenerReasonFiltersRequireDedicatedTunnel = "ListenerFiltersRequireDedicatedTunnel"

const listenerMsgFiltersNeedTunnel = "filters (pre-routing listener filters) run only on a Gateway with a dedicated " +
	"data plane whose tunnel no other Gateway uses; give this Gateway its own GatewayConfig and tunnel, " +
	"until then the listener admits no route"

// exclusiveTunnelKey carries, through one Gateway reconcile, whether the
// Gateway is alone on its tunnel.
type exclusiveTunnelKey struct{}

func withExclusiveTunnel(ctx context.Context, exclusive bool) context.Context {
	return context.WithValue(ctx, exclusiveTunnelKey{}, exclusive)
}

// exclusiveTunnel reports what withExclusiveTunnel recorded; false when
// nothing was, so a path that did not judge the tunnel runs no filters.
func exclusiveTunnel(ctx context.Context) bool {
	exclusive, _ := ctx.Value(exclusiveTunnelKey{}).(bool)

	return exclusive
}

// gatewayListenerFiltersRefusal returns the Accepted=False reason and message
// for a Gateway listener's filters, or "" when the listener may run them:
// filters the proxy can run, on a Gateway alone on its tunnel.
func gatewayListenerFiltersRefusal(filters *gatewayv1.ListenerFilters, exclusive bool) (string, string) {
	switch {
	case !routebinding.ListenerFiltersSet(filters):
		return "", ""
	case routebinding.UnsupportedListenerFilter(filters) != "":
		return string(gatewayv1.ListenerReasonUnsupportedValue),
			listenerMsgFilters + ": " + routebinding.UnsupportedListenerFilter(filters)
	case !exclusive:
		return ListenerReasonFiltersRequireDedicatedTunnel, listenerMsgFiltersNeedTunnel
	default:
		return "", ""
	}
}

// refuseGatewayListenerFilters marks an otherwise accepted Gateway listener
// not Accepted when its filters may not run; Programmed follows with Invalid.
func refuseGatewayListenerFilters(accepted *metav1.Condition, filters *gatewayv1.ListenerFilters, exclusive bool) {
	reason, message := gatewayListenerFiltersRefusal(filters, exclusive)
	if accepted.Status != metav1.ConditionTrue || reason == "" {
		return
	}

	accepted.Status = metav1.ConditionFalse
	accepted.Reason = reason
	accepted.Message = message
}

// eventActionProgramListenerFilters labels the Warning Event of a filtered
// listener that stopped running its filters.
const eventActionProgramListenerFilters = "ProgramListenerFilters"

// warnListenerLostTunnel raises a Warning Event when a filtered listener the
// Gateway's last status accepted is now refused because its Gateway is no
// longer alone on its tunnel: its routes stop being served, with no change
// to this Gateway. A verdict already reported raises nothing.
func (r *GatewayReconciler) warnListenerLostTunnel(gateway *gatewayv1.Gateway, name gatewayv1.SectionName, accepted *metav1.Condition) {
	if r.Recorder == nil || accepted.Reason != ListenerReasonFiltersRequireDedicatedTunnel || !listenerWasAccepted(gateway, name) {
		return
	}

	r.Recorder.Eventf(gateway, nil, corev1.EventTypeWarning, ListenerReasonFiltersRequireDedicatedTunnel,
		eventActionProgramListenerFilters, "listener %q: %s", name, accepted.Message)
}

// listenerWasAccepted reports whether the Gateway's current status, before
// this reconcile writes it, has the listener Accepted=True for the spec being
// reconciled. A verdict from an earlier generation judged another spec, such
// as the listener before filters were added, so it does not count.
func listenerWasAccepted(gateway *gatewayv1.Gateway, name gatewayv1.SectionName) bool {
	for idx := range gateway.Status.Listeners {
		if gateway.Status.Listeners[idx].Name != name {
			continue
		}

		for _, condition := range gateway.Status.Listeners[idx].Conditions {
			if condition.Type == string(gatewayv1.ListenerConditionAccepted) {
				return condition.Status == metav1.ConditionTrue && condition.ObservedGeneration == gateway.Generation
			}
		}
	}

	return false
}

// filteredListenerGateways maps any Gateway or GatewayConfig event to every
// managed Gateway with a filtered listener. Whether such a Gateway is alone on
// its tunnel depends on every other Gateway's claim, in any namespace and
// under any GatewayConfig, and none of those writes the Gateway itself.
func (r *GatewayReconciler) filteredListenerGateways(ctx context.Context, _ client.Object) []reconcile.Request {
	var gateways gatewayv1.GatewayList
	if err := r.List(ctx, &gateways); err != nil {
		logging.FromContext(ctx).Warn("failed to list Gateways for filtered listeners", "error", err)

		return nil
	}

	classNames, err := managedClassNames(ctx, r.Client, r.ControllerName)
	if err != nil {
		logging.FromContext(ctx).Warn("failed to get managed class names for filtered listeners", "error", err)

		return nil
	}

	var requests []reconcile.Request

	for idx := range gateways.Items {
		gateway := &gateways.Items[idx]

		if classNames[string(gateway.Spec.GatewayClassName)] && slices.ContainsFunc(gateway.Spec.Listeners,
			func(listener gatewayv1.Listener) bool { return routebinding.ListenerFiltersSet(listener.Filters) }) {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(gateway)})
		}
	}

	return requests
}

// listenerChainInputRoutes runs the full route sync when a ReferenceGrant or
// Service that a managed Gateway's filtered listener chain reads changes: the
// chain is built in the route sync, and neither object is a route's own
// reference, so the route watches would otherwise miss it.
func listenerChainInputRoutes(cli client.Client, controllerName string, getAll RequestsFunc) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		var gateways gatewayv1.GatewayList
		if err := cli.List(ctx, &gateways); err != nil {
			return nil
		}

		for idx := range gateways.Items {
			gateway := &gateways.Items[idx]
			if listenerChainReads(gateway, obj) && isGatewayManagedByController(ctx, cli, gateway, controllerName) {
				return getAll(ctx)
			}
		}

		return nil
	}
}

// listenerChainReads reports whether a filtered listener of gateway resolves
// an authorization backendRef through obj: a ReferenceGrant in the namespace
// a cross-namespace reference points into, or the Service it names.
func listenerChainReads(gateway *gatewayv1.Gateway, obj client.Object) bool {
	for idx := range gateway.Spec.Listeners {
		filters := gateway.Spec.Listeners[idx].Filters
		if !routebinding.ListenerFiltersSet(filters) {
			continue
		}

		for filterIdx := range filters.Requests {
			auth := filters.Requests[filterIdx].ExternalAuth
			if auth == nil {
				continue
			}

			namespace := gateway.Namespace
			if auth.BackendRef.Namespace != nil {
				namespace = string(*auth.BackendRef.Namespace)
			}

			switch obj.(type) {
			case *gatewayv1beta1.ReferenceGrant:
				if namespace != gateway.Namespace && namespace == obj.GetNamespace() {
					return true
				}
			case *corev1.Service:
				if namespace == obj.GetNamespace() && string(auth.BackendRef.Name) == obj.GetName() {
					return true
				}
			}
		}
	}

	return false
}

// watchFilteredListenerTunnels adds the watches behind a filtered listener's
// verdict: whether its Gateway is alone on its tunnel can change with any
// other Gateway or any GatewayConfig.
func (r *GatewayReconciler) watchFilteredListenerTunnels(bldr *builder.Builder) *builder.Builder {
	return bldr.
		Watches(
			&gatewayv1.Gateway{},
			handler.EnqueueRequestsFromMapFunc(r.filteredListenerGateways),
			builder.WithPredicates(predicate.GenerationChangedPredicate{}),
		).
		Watches(
			&v1alpha1.GatewayConfig{},
			handler.EnqueueRequestsFromMapFunc(r.filteredListenerGateways),
		)
}
