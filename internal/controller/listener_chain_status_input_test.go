package controller

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/routebinding"
)

// buildFor binds the guarded route against gateway as the serving path does,
// by plan's tunnel claims, and builds the plane's config under plan.
func buildFor(t *testing.T, gateway *gatewayv1.Gateway, plan *listenerFilterPlan) (*proxy.Config, routebinding.BindingResult) {
	t.Helper()

	cli := isolationClient(t, gateway)
	route := isolationRoute("guarded", "abc-foo")
	ctx := withListenerFilterPlan(context.Background(), plan)

	result, err := servingValidator(ctx, routebinding.NewValidator(cli)).ValidateBinding(ctx, gateway,
		&routebinding.RouteInfo{Name: "guarded", Namespace: "team", Kind: routebinding.KindHTTPRoute, SectionName: route.Spec.ParentRefs[0].SectionName})
	require.NoError(t, err)

	var routes []*gatewayv1.HTTPRoute
	if result.Accepted {
		routes = append(routes, route)
	}

	syncer := NewProxySyncer("cluster.local", "token", "", cli, nil)

	return syncer.buildProxyConfig(ctx, routes, nil, nil, nil, clientCertParents{}, nil), result
}

// TestListenerChain_ForgedAcceptedStatusServesNothing pins that status cannot
// bind on the serving path: the Gateway's status accepts the filtered
// listener, but the tunnel claims say the Gateway is not alone, so no route
// binds through it, no chain is built, and neither the authorization Service
// nor the backend gets the request.
func TestListenerChain_ForgedAcceptedStatusServesNothing(t *testing.T) {
	t.Parallel()

	cfg, result := buildFor(t, filteredIsolationGateway(metav1.ConditionTrue), &listenerFilterPlan{exclusive: map[string]bool{}})
	assert.False(t, result.Accepted)
	assert.Empty(t, cfg.ListenerChains)

	auth, backend := newCountingServer(t), newCountingServer(t)
	assert.Equal(t, http.StatusNotFound, serveOnce(t, cfg, "abc.foo.example.com", "/guarded", auth, backend))
	assert.Zero(t, auth.hits.Load())
	assert.Zero(t, backend.hits.Load())
}

// TestListenerChain_ForgedRefusedStatusKeepsServing pins that status cannot
// unbind on the serving path either: the tunnel claims say the Gateway is
// alone, so its route binds and the chain runs, whatever the status says.
func TestListenerChain_ForgedRefusedStatusKeepsServing(t *testing.T) {
	t.Parallel()

	gateway := filteredIsolationGateway(metav1.ConditionFalse)
	cfg, result := buildFor(t, gateway, aloneOnItsTunnel(gateway))
	assert.True(t, result.Accepted)

	auth, backend := newCountingServer(t), newCountingServer(t)
	assert.Equal(t, http.StatusOK, serveOnce(t, cfg, "abc.foo.example.com", "/guarded", auth, backend))
	assert.Equal(t, int32(1), auth.hits.Load())
	assert.Equal(t, int32(1), backend.hits.Load())
}

// TestListenerChain_GatewayEditKeepsServing pins that an edit to the Gateway's
// spec that keeps the filters and the tunnel claims changes nothing on the
// serving path: while the status still carries the old generation, the route
// stays bound and the chain keeps running.
func TestListenerChain_GatewayEditKeepsServing(t *testing.T) {
	t.Parallel()

	gateway := filteredIsolationGateway(metav1.ConditionTrue)
	gateway.Generation++

	cfg, result := buildFor(t, gateway, aloneOnItsTunnel(gateway))
	assert.True(t, result.Accepted, "the route's status does not flip")

	auth, backend := newCountingServer(t), newCountingServer(t)
	assert.Equal(t, http.StatusOK, serveOnce(t, cfg, "abc.foo.example.com", "/guarded", auth, backend))
	assert.Equal(t, int32(1), auth.hits.Load())
}

// TestListenerChain_FiltersAddedToALiveListener walks a spec edit that adds
// filters to an accepted listener of a Gateway alone on its tunnel. Until the
// plane accepts a config built after the edit, it keeps serving the one
// before, which serves the route without filters: the documented window. The
// first config built after the edit runs the chain: the tunnel claims and the
// edited spec decide it, so the status catching up later changes nothing.
func TestListenerChain_FiltersAddedToALiveListener(t *testing.T) {
	t.Parallel()

	gateway := filteredIsolationGateway(metav1.ConditionTrue)
	for idx := range gateway.Spec.Listeners {
		gateway.Spec.Listeners[idx].Filters = nil
	}

	before, _ := buildFor(t, gateway, aloneOnItsTunnel(gateway))

	edited := filteredIsolationGateway(metav1.ConditionTrue)
	edited.Generation = 4
	afterEdit, _ := buildFor(t, edited, aloneOnItsTunnel(edited))

	edited.Status.Listeners[0].Conditions[0].ObservedGeneration = 4
	caughtUp, _ := buildFor(t, edited, aloneOnItsTunnel(edited))

	auth, backend := newCountingServer(t), newCountingServer(t)
	assert.Equal(t, http.StatusOK, serveOnce(t, before, "abc.foo.example.com", "/guarded", auth, backend))
	assert.Zero(t, auth.hits.Load(), "the config before the edit runs no chain: the window")

	for name, cfg := range map[string]*proxy.Config{"first config after the edit": afterEdit, "status caught up": caughtUp} {
		auth, backend = newCountingServer(t), newCountingServer(t)
		assert.Equal(t, http.StatusOK, serveOnce(t, cfg, "abc.foo.example.com", "/guarded", auth, backend), name)
		assert.Equal(t, int32(1), auth.hits.Load(), name)
	}
}

// TestGatewayListenerStatus_FirstReconcileAcceptsFilteredListener pins that the
// Gateway reconciler decides a filtered listener's Accepted from the tunnel
// claims, not from its own earlier status: with no status at all, one
// reconcile accepts it. AttachedRoutes counts a route once the route's own
// status accepts it on this parent, which the route sync writes after that
// first verdict wakes it; the second reconcile counts it.
func TestGatewayListenerStatus_FirstReconcileAcceptsFilteredListener(t *testing.T) {
	t.Parallel()

	objects := withListenerFilters(perGatewayStatusFixtures(t), servableListenerFilters())

	route := isolationRoute("guarded", "http")
	route.Namespace = "default"
	route.Spec.ParentRefs[0].Name = "pg-gateway"
	route.Spec.ParentRefs[0].Namespace = nil
	objects = append(objects, route)

	fakeClient := setupGatewayFakeClient(objects...)

	updated := reconcilePGGateway(t, fakeClient)
	listener := listenerStatusNamed(t, &updated, "http")

	accepted := findCondition(listener.Conditions, string(gatewayv1.ListenerConditionAccepted))
	require.NotNil(t, accepted)
	assert.Equal(t, metav1.ConditionTrue, accepted.Status, "accepted on the first reconcile")
	assert.Equal(t, updated.Generation, accepted.ObservedGeneration)
	assert.Zero(t, listener.AttachedRoutes, "the route's own status does not accept it yet")

	result, err := routebinding.NewValidator(fakeClient).ValidateBinding(context.Background(), &updated,
		&routebinding.RouteInfo{Name: "guarded", Namespace: "default", Kind: routebinding.KindHTTPRoute, SectionName: route.Spec.ParentRefs[0].SectionName})
	require.NoError(t, err)
	require.True(t, result.Accepted, "the route sync woken by the first verdict binds the route")

	var stored gatewayv1.HTTPRoute
	require.NoError(t, fakeClient.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "guarded"}, &stored))

	stored.Status.Parents = []gatewayv1.RouteParentStatus{{
		ParentRef:      statusParentRef(route.Spec.ParentRefs[0], "default"),
		ControllerName: "test-controller",
		Conditions: []metav1.Condition{{
			Type: string(gatewayv1.RouteConditionAccepted), Status: metav1.ConditionTrue, Reason: string(gatewayv1.RouteReasonAccepted),
			LastTransitionTime: metav1.Now(),
		}},
	}}
	require.NoError(t, fakeClient.Update(context.Background(), &stored))

	updated = reconcilePGGateway(t, fakeClient)
	assert.Equal(t, int32(1), listenerStatusNamed(t, &updated, "http").AttachedRoutes)
}

// TestRouteSyncer_BindingPassTakesExclusivityFromClaims pins the route sync's
// own binding: with the tunnel claims in the sync's plan saying the Gateway is
// alone, a route behind its filtered listener is accepted although the
// listener's status refuses it, and without that verdict it is refused.
func TestRouteSyncer_BindingPassTakesExclusivityFromClaims(t *testing.T) {
	t.Parallel()

	objects := withListenerFilters(perGatewayStatusFixtures(t), servableListenerFilters())
	objects[0].(*gatewayv1.Gateway).Status.Listeners = []gatewayv1.ListenerStatus{{Name: "http", Conditions: []metav1.Condition{{
		Type: string(gatewayv1.ListenerConditionAccepted), Status: metav1.ConditionFalse, Reason: ListenerReasonFiltersRequireDedicatedTunnel,
		LastTransitionTime: metav1.Now(),
	}}}}

	route := isolationRoute("guarded", "http")
	route.Namespace = "default"
	route.Spec.ParentRefs[0].Name = "pg-gateway"
	route.Spec.ParentRefs[0].Namespace = nil

	fakeClient := setupGatewayFakeClient(append(objects, route)...)
	syncer := &RouteSyncer{Client: fakeClient, ControllerName: "test-controller", bindingValidator: routebinding.NewValidator(fakeClient)}

	for name, exclusive := range map[string]bool{"alone on its tunnel": true, "not alone": false} {
		ctx := withListenerFilterPlan(context.Background(), &listenerFilterPlan{exclusive: map[string]bool{"default/pg-gateway": exclusive}})

		result, err := syncer.getRelevantHTTPRoutes(ctx, nil)
		require.NoError(t, err, name)
		assert.Len(t, result.accepted, map[bool]int{true: 1, false: 0}[exclusive], name)
	}
}
