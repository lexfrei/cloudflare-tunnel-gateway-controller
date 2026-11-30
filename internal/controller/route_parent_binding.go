package controller

import (
	"cmp"
	"context"

	"github.com/cockroachdb/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/parentref"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/routebinding"
)

// msgConflictedListeners is the binding rejection message used when every
// listener a route matched is conflicted.
const msgConflictedListeners = "Matched listener entries are conflicted with other listeners"

// parentRefBinding is the per-ref binding outcome surfaced to the route
// reconcilers. It is identical between Gateway and ListenerSet parents from
// the route reconciler's point of view — what the syncer needs is whether
// the ref selects a Gateway managed by this controller, whether the route
// was accepted, and which listener-section names it landed on.
type parentRefBinding struct {
	// ManagedByThisController is true when the ref ultimately resolves to a
	// Gateway whose GatewayClass names this controller's controllerName.
	// Routes referencing a non-managed Gateway are silently ignored.
	ManagedByThisController bool

	// Result is the binding result (Accepted, Reason, matched section names).
	// Zero value when ManagedByThisController is false.
	Result routebinding.BindingResult

	// GatewayKey is the "namespace/name" of the resolved parent Gateway (the
	// Gateway itself for a Gateway parentRef, or the ListenerSet's parent
	// Gateway). Set when ManagedByThisController is true. Drives cross-route-type
	// conflict resolution, which is scoped to routes sharing a Gateway.
	GatewayKey string
}

// resolveRouteParentBinding looks up the resource named by ref (Gateway or
// ListenerSet — anything else is silently skipped) and runs binding
// validation against it. The caller passes a route descriptor that already
// captures the route's hostnames, kind, and sectionName/port filters.
//
// Skipping unsupported ref kinds, and refs to another API group, returns
// ManagedByThisController=false so the caller's iteration can simply
// `continue`.
func resolveRouteParentBinding(
	ctx context.Context,
	cli client.Client,
	validator *routebinding.Validator,
	controllerName string,
	ref gatewayv1.ParentReference,
	routeNamespace string,
	routeInfo *routebinding.RouteInfo,
	views *listenerViewCache,
) (parentRefBinding, error) {
	if !parentref.InGatewayAPIGroup(ref) {
		return parentRefBinding{}, nil
	}

	kind := kindGateway
	if ref.Kind != nil {
		kind = string(*ref.Kind)
	}

	switch kind {
	case kindGateway:
		return resolveGatewayParentBinding(ctx, cli, validator, controllerName, ref, routeNamespace, routeInfo, views)
	case kindListenerSet:
		return resolveListenerSetParentBinding(ctx, cli, validator, controllerName, ref, routeNamespace, routeInfo, views)
	}

	return parentRefBinding{}, nil
}

func resolveGatewayParentBinding(
	ctx context.Context,
	cli client.Client,
	validator *routebinding.Validator,
	controllerName string,
	ref gatewayv1.ParentReference,
	routeNamespace string,
	routeInfo *routebinding.RouteInfo,
	views *listenerViewCache,
) (parentRefBinding, error) {
	namespace := routeNamespace
	if ref.Namespace != nil {
		namespace = string(*ref.Namespace)
	}

	var gateway gatewayv1.Gateway
	if err := cli.Get(ctx, client.ObjectKey{Name: string(ref.Name), Namespace: namespace}, &gateway); err != nil {
		// A missing referent is normal during route creation and counts as
		// absent. Any other read failure is returned, so the caller records the
		// parent as not evaluated instead of leaving it out.
		return parentRefBinding{}, errors.Wrap(client.IgnoreNotFound(err), "reading parent Gateway")
	}

	managed, err := gatewayIsManaged(ctx, cli, controllerName, &gateway)
	if err != nil || !managed {
		return parentRefBinding{}, err
	}

	bindResult, bindErr := bindGatewayListeners(ctx, cli, validator, &gateway, routeInfo, views)
	if bindErr != nil {
		return parentRefBinding{}, bindErr
	}

	return parentRefBinding{
		ManagedByThisController: true,
		Result:                  bindResult,
		GatewayKey:              gateway.Namespace + "/" + gateway.Name,
	}, nil
}

// bindGatewayListeners validates a route's binding to a Gateway and drops the
// conflicted listeners it matched. A route attached to a conflicted
// Gateway-owned listener MUST NOT be accepted — the spec says conflicted
// listeners are not processed (gateway_types.go:181-184) — so binding and every
// pass that derives data-plane config from the matched listeners go through
// here.
func bindGatewayListeners(
	ctx context.Context,
	cli client.Client,
	validator *routebinding.Validator,
	gateway *gatewayv1.Gateway,
	routeInfo *routebinding.RouteInfo,
	views *listenerViewCache,
) (routebinding.BindingResult, error) {
	result, err := validator.ValidateBinding(ctx, gateway, routeInfo)
	if err != nil {
		return routebinding.BindingResult{}, errors.Wrap(err, "failed to validate route binding against gateway")
	}

	if result.Accepted {
		result = filterMatchedGatewayListenersByConflict(ctx, cli, gateway, &result, views)
	}

	return result, nil
}

// filterMatchedGatewayListenersByConflict drops any matched Gateway-owned
// listener whose merged-view counterpart is conflicted. When every match is
// filtered out the binding flips to NoMatchingParent. The Gateway analogue of
// filterMatchedListenersByConflict.
func filterMatchedGatewayListenersByConflict(
	ctx context.Context,
	cli client.Client,
	gateway *gatewayv1.Gateway,
	result *routebinding.BindingResult,
	views *listenerViewCache,
) routebinding.BindingResult {
	view, err := views.orNew(cli).forGateway(ctx, gateway)
	if err != nil {
		// Best-effort: if we can't compute the merge view, leave the binding
		// as-is. A later reconcile will retry.
		return *result
	}

	kept := make([]gatewayv1.SectionName, 0, len(result.MatchedListeners))

	for _, section := range result.MatchedListeners {
		if gatewayListenerConflictReason(view, section) != "" {
			continue
		}

		kept = append(kept, section)
	}

	if len(kept) == 0 {
		return routebinding.BindingResult{
			Accepted:   false,
			Incomplete: result.Incomplete,
			Reason:     gatewayv1.RouteReasonNoMatchingParent,
			Message:    msgConflictedListeners,
		}
	}

	result.MatchedListeners = kept

	return *result
}

func resolveListenerSetParentBinding(
	ctx context.Context,
	cli client.Client,
	validator *routebinding.Validator,
	controllerName string,
	ref gatewayv1.ParentReference,
	routeNamespace string,
	routeInfo *routebinding.RouteInfo,
	views *listenerViewCache,
) (parentRefBinding, error) {
	namespace := routeNamespace
	if ref.Namespace != nil {
		namespace = string(*ref.Namespace)
	}

	var listenerSet gatewayv1.ListenerSet
	if err := cli.Get(ctx, client.ObjectKey{Name: string(ref.Name), Namespace: namespace}, &listenerSet); err != nil {
		return parentRefBinding{}, errors.Wrap(client.IgnoreNotFound(err), "reading parent ListenerSet")
	}

	parent, err := getListenerSetParentGateway(ctx, cli, &listenerSet)
	if err != nil {
		return parentRefBinding{}, errors.Wrap(client.IgnoreNotFound(err), "resolving the ListenerSet parent")
	}

	managed, err := gatewayIsManaged(ctx, cli, controllerName, parent)
	if err != nil || !managed {
		return parentRefBinding{}, err
	}

	// The parent Gateway must also allow this ListenerSet to attach; routes
	// targeting a not-allowed ListenerSet are rejected.
	allowed, err := validator.EvaluateListenerSetAcceptance(ctx, parent, &listenerSet)
	if err != nil {
		return parentRefBinding{}, errors.Wrap(err, "failed to evaluate listenerset acceptance")
	}

	if !allowed.Accepted {
		return parentRefBinding{
			ManagedByThisController: true,
			GatewayKey:              parent.Namespace + "/" + parent.Name,
			Result: routebinding.BindingResult{
				Accepted: false,
				Reason:   gatewayv1.RouteReasonNoMatchingParent,
				Message:  cmp.Or(allowed.Message, "Parent ListenerSet is not allowed by the Gateway"),
			},
		}, nil
	}

	bindResult, bindErr := validator.ValidateBindingForListenerSet(ctx, &listenerSet, routeInfo)
	if bindErr != nil {
		return parentRefBinding{}, errors.Wrap(bindErr, "failed to validate route binding against listenerset")
	}

	// The merge view marks listener entries that conflict with a higher-
	// precedence listener (hostname or protocol). Routes attached to such an
	// entry MUST NOT be accepted, otherwise we'd program a rule the spec
	// says should not exist. Filter the matched sections through the merge
	// view; if every match is conflicted, surface NoMatchingParent.
	if bindResult.Accepted {
		bindResult = filterMatchedListenersByConflict(ctx, cli, &listenerSet, parent, &bindResult, views)
	}

	return parentRefBinding{
		ManagedByThisController: true,
		Result:                  bindResult,
		GatewayKey:              parent.Namespace + "/" + parent.Name,
	}, nil
}

// filterMatchedListenersByConflict drops any matched section from the
// binding result whose merged-view counterpart is conflicted. When every
// match is filtered out the binding flips to NoMatchingParent.
func filterMatchedListenersByConflict(
	ctx context.Context,
	cli client.Client,
	listenerSet *gatewayv1.ListenerSet,
	parent *gatewayv1.Gateway,
	result *routebinding.BindingResult,
	views *listenerViewCache,
) routebinding.BindingResult {
	view, err := views.orNew(cli).forGateway(ctx, parent)
	if err != nil {
		// Best-effort: if we can't compute the merge view, leave the binding
		// as-is. A later reconcile will retry.
		return *result
	}

	// A sibling left out of the view because it could not be evaluated may
	// outrank these entries once it is read. Any such sibling marks the
	// binding incomplete, including a newer one that cannot outrank them.
	result.Incomplete = result.Incomplete || view.undecided != nil

	kept := make([]gatewayv1.SectionName, 0, len(result.MatchedListeners))

	for _, section := range result.MatchedListeners {
		if view.conflictReason(listenerSet, section) != "" {
			continue
		}

		kept = append(kept, section)
	}

	if len(kept) == 0 {
		return routebinding.BindingResult{
			Accepted:   false,
			Incomplete: result.Incomplete,
			Reason:     gatewayv1.RouteReasonNoMatchingParent,
			Message:    msgConflictedListeners,
		}
	}

	result.MatchedListeners = kept

	return *result
}

// listenerSetParentGateway loads the Gateway referenced by a ListenerSet's
// spec.parentRef. Returns found=false (without error) when the Gateway has
// not been created yet or has been deleted.
func listenerSetParentGateway(
	ctx context.Context,
	cli client.Client,
	listenerSet *gatewayv1.ListenerSet,
) (*gatewayv1.Gateway, bool) {
	gateway, err := getListenerSetParentGateway(ctx, cli, listenerSet)

	return gateway, err == nil
}

// listenerSetParentKey names the ListenerSet's parent Gateway; a ParentRef
// without a namespace points into the ListenerSet's own.
func listenerSetParentKey(listenerSet *gatewayv1.ListenerSet) client.ObjectKey {
	parentNamespace := listenerSet.Namespace
	if listenerSet.Spec.ParentRef.Namespace != nil && *listenerSet.Spec.ParentRef.Namespace != "" {
		parentNamespace = string(*listenerSet.Spec.ParentRef.Namespace)
	}

	return client.ObjectKey{Name: string(listenerSet.Spec.ParentRef.Name), Namespace: parentNamespace}
}

// getListenerSetParentGateway reads the ListenerSet's parent Gateway and
// returns the read error, so a caller can tell an absent parent from one that
// could not be read.
func getListenerSetParentGateway(
	ctx context.Context,
	cli client.Client,
	listenerSet *gatewayv1.ListenerSet,
) (*gatewayv1.Gateway, error) {
	var gateway gatewayv1.Gateway

	if err := cli.Get(ctx, listenerSetParentKey(listenerSet), &gateway); err != nil {
		return nil, errors.Wrap(err, "reading ListenerSet parent Gateway")
	}

	return &gateway, nil
}

// gatewayIsManaged is route acceptance's reading of classifyGatewayClass: only
// a class of ours is managed, and a class that cannot be read is an error,
// which the binding pass records as Pending on that parentRef.
func gatewayIsManaged(
	ctx context.Context,
	cli client.Client,
	controllerName string,
	gateway *gatewayv1.Gateway,
) (bool, error) {
	state, err := classifyGatewayClass(ctx, cli, gateway, controllerName)
	if err != nil {
		return false, err
	}

	return state == gatewayClassManaged, nil
}
