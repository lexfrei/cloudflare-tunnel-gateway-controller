package controller

import (
	"context"
	"slices"

	"github.com/cockroachdb/errors"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/hostnameownership"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/logging"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/routebinding"
)

// listenerHostnameRefusal returns why the hostname-ownership policy refuses a
// listener hostname declared in namespace, or "" when it allows it or no
// policy is set.
func listenerHostnameRefusal(
	ctx context.Context,
	cli client.Client,
	policy *hostnameownership.Policy,
	namespace string,
	hostname *gatewayv1.Hostname,
) (string, error) {
	verdict, err := routebinding.NewValidator(cli).WithListenerHostnamePolicy(policy).
		ListenerHostnameVerdict(ctx, namespace, hostname)
	if err != nil {
		return "", errors.Wrap(err, "judging a listener hostname")
	}

	if verdict.Allowed {
		return "", nil
	}

	return verdict.Message, nil
}

// entryHostnameRefusals maps each entry of listenerSet the policy refuses to
// the reason; entries it allows are absent.
func entryHostnameRefusals(
	ctx context.Context,
	cli client.Client,
	policy *hostnameownership.Policy,
	listenerSet *gatewayv1.ListenerSet,
) (map[gatewayv1.SectionName]string, error) {
	refusals := make(map[gatewayv1.SectionName]string)

	for i := range listenerSet.Spec.Listeners {
		entry := &listenerSet.Spec.Listeners[i]

		refusal, err := listenerHostnameRefusal(ctx, cli, policy, listenerSet.Namespace, entry.Hostname)
		if err != nil {
			return nil, err
		}

		if refusal != "" {
			refusals[entry.Name] = refusal
		}
	}

	return refusals, nil
}

// gatewayHostnameRefusals names the Gateway's own listeners the policy
// refuses.
func gatewayHostnameRefusals(
	ctx context.Context,
	cli client.Client,
	policy *hostnameownership.Policy,
	gateway *gatewayv1.Gateway,
) (map[gatewayv1.SectionName]bool, error) {
	refused := make(map[gatewayv1.SectionName]bool)

	for i := range gateway.Spec.Listeners {
		refusal, err := listenerHostnameRefusal(ctx, cli, policy, gateway.Namespace, gateway.Spec.Listeners[i].Hostname)
		if err != nil {
			return nil, err
		}

		if refusal != "" {
			refused[gateway.Spec.Listeners[i].Name] = true
		}
	}

	return refused, nil
}

// refuseListenerHostname marks an otherwise accepted listener not Accepted
// when the hostname-ownership policy refuses its hostname. Such a listener
// admits no route and owns no host; Programmed follows with Invalid.
func refuseListenerHostname(accepted *metav1.Condition, refusal string) {
	if accepted.Status != metav1.ConditionTrue || refusal == "" {
		return
	}

	accepted.Status = metav1.ConditionFalse
	accepted.Reason = string(hostnameownership.ListenerReasonHostnameNotPermitted)
	accepted.Message = refusal
}

// namespaceToGateways maps a namespace event to the Gateways whose listeners
// it judges (see gatewaysJudgedIn).
func (r *GatewayReconciler) namespaceToGateways(ctx context.Context, obj client.Object) []reconcile.Request {
	gateways := gatewaysJudgedIn(ctx, r.Client, obj.GetName())

	requests := make([]reconcile.Request, 0, len(gateways))
	for _, gateway := range gateways {
		requests = append(requests, reconcile.Request{NamespacedName: gateway})
	}

	return requests
}

// namespaceToListenerSets maps a namespace event to every ListenerSet of the
// Gateways whose listeners it judges: a refused entry claims nothing in the
// merged view, so a label change can move a conflict onto a sibling
// ListenerSet in another namespace.
func (r *ListenerSetReconciler) namespaceToListenerSets(ctx context.Context, obj client.Object) []reconcile.Request {
	gateways := gatewaysJudgedIn(ctx, r.Client, obj.GetName())
	if len(gateways) == 0 {
		return nil
	}

	var listenerSets gatewayv1.ListenerSetList
	if err := r.List(ctx, &listenerSets); err != nil {
		logging.FromContext(ctx).Warn("failed to list ListenerSets for a namespace label change", "namespace", obj.GetName(), "error", err)

		return nil
	}

	var requests []reconcile.Request

	for i := range listenerSets.Items {
		if slices.Contains(gateways, listenerSetParent(&listenerSets.Items[i])) {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&listenerSets.Items[i])})
		}
	}

	return requests
}

// gatewaysJudgedIn names the Gateways a namespace's label judges listeners
// of: those declared in it and the parents of its ListenerSets. A list that
// fails is logged and contributes nothing.
func gatewaysJudgedIn(ctx context.Context, cli client.Client, namespace string) []types.NamespacedName {
	var gateways []types.NamespacedName

	add := func(key types.NamespacedName) {
		if !slices.Contains(gateways, key) {
			gateways = append(gateways, key)
		}
	}

	var gatewayList gatewayv1.GatewayList
	if err := cli.List(ctx, &gatewayList, client.InNamespace(namespace)); err != nil {
		logging.FromContext(ctx).Warn("failed to list Gateways for a namespace label change", "namespace", namespace, "error", err)
	}

	for i := range gatewayList.Items {
		add(client.ObjectKeyFromObject(&gatewayList.Items[i]))
	}

	var listenerSets gatewayv1.ListenerSetList
	if err := cli.List(ctx, &listenerSets, client.InNamespace(namespace)); err != nil {
		logging.FromContext(ctx).Warn("failed to list ListenerSets for a namespace label change", "namespace", namespace, "error", err)
	}

	for i := range listenerSets.Items {
		add(listenerSetParent(&listenerSets.Items[i]))
	}

	return gateways
}

// listenerSetParent is the Gateway a ListenerSet's parentRef names; the
// namespace defaults to the ListenerSet's own.
func listenerSetParent(listenerSet *gatewayv1.ListenerSet) types.NamespacedName {
	namespace := listenerSet.Namespace
	if ref := listenerSet.Spec.ParentRef.Namespace; ref != nil && *ref != "" {
		namespace = string(*ref)
	}

	return types.NamespacedName{Namespace: namespace, Name: string(listenerSet.Spec.ParentRef.Name)}
}

// namespaceOwnershipRequests maps a namespace label change to the routes it
// can change: the namespace's own routes, and every route when the namespace
// declares a Gateway or ListenerSet, whose listeners routes of any namespace
// may bind through. A list that fails counts as declaring one.
func namespaceOwnershipRequests(cli client.Client, getAll RequestsFunc) handler.MapFunc {
	scoped := namespaceScopedRequests(getAll)

	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		if declaresListeners(ctx, cli, obj.GetName()) {
			return getAll(ctx)
		}

		return scoped(ctx, obj)
	}
}

func declaresListeners(ctx context.Context, cli client.Client, namespace string) bool {
	var gateways gatewayv1.GatewayList
	if err := cli.List(ctx, &gateways, client.InNamespace(namespace), client.Limit(1)); err != nil || len(gateways.Items) > 0 {
		return true
	}

	var listenerSets gatewayv1.ListenerSetList
	if err := cli.List(ctx, &listenerSets, client.InNamespace(namespace), client.Limit(1)); err != nil || len(listenerSets.Items) > 0 {
		return true
	}

	return false
}

// listenerAcceptedCondition is a Gateway listener's Accepted condition: its
// protocol, then each refusal that keeps it from admitting routes.
func (r *GatewayReconciler) listenerAcceptedCondition(
	ctx context.Context,
	gateway *gatewayv1.Gateway,
	listener *gatewayv1.Listener,
	now metav1.Time,
) (metav1.Condition, error) {
	refusal, err := listenerHostnameRefusal(ctx, r.Client, r.HostnameOwnership, gateway.Namespace, listener.Hostname)
	if err != nil {
		return metav1.Condition{}, err
	}

	accepted := buildListenerAcceptedCondition(listener.Protocol, gateway.Generation, now)
	refuseInvalidNamespaceSelector(&accepted, listener.AllowedRoutes)
	refuseListenerHostname(&accepted, refusal)
	refuseGatewayListenerFilters(&accepted, listener.Filters, exclusiveTunnel(ctx))
	r.warnListenerLostTunnel(gateway, listener.Name, &accepted)

	return accepted, nil
}

// watchNamespaceLabels adds, while the policy is on, a watch re-evaluating
// the Gateways a namespace label change can affect: listener hostnames are
// judged by that label, which bumps no generation.
func (r *GatewayReconciler) watchNamespaceLabels(bldr *builder.Builder) *builder.Builder {
	if r.HostnameOwnership == nil {
		return bldr
	}

	return bldr.Watches(&corev1.Namespace{}, handler.EnqueueRequestsFromMapFunc(r.namespaceToGateways),
		builder.WithPredicates(predicate.LabelChangedPredicate{}))
}

// watchNamespaceLabels is the ListenerSet reconciler's twin of the
// Gateway's.
func (r *ListenerSetReconciler) watchNamespaceLabels(bldr *builder.Builder) *builder.Builder {
	if r.HostnameOwnership == nil {
		return bldr
	}

	return bldr.Watches(&corev1.Namespace{}, handler.EnqueueRequestsFromMapFunc(r.namespaceToListenerSets),
		builder.WithPredicates(predicate.LabelChangedPredicate{}))
}
