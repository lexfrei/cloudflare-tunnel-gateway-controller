package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayv1beta1 "sigs.k8s.io/gateway-api/apis/v1beta1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/api/v1alpha1"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/cfmetrics"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/config"
)

func servableListenerFilters() *gatewayv1.ListenerFilters {
	return &gatewayv1.ListenerFilters{Requests: []gatewayv1.ListenerFilter{{
		Type: gatewayv1.ListenerFilterExternalAuth,
		ExternalAuth: &gatewayv1.HTTPExternalAuthFilter{
			ExternalAuthProtocol: gatewayv1.HTTPRouteExternalAuthHTTPProtocol,
			BackendRef:           gatewayv1.BackendObjectReference{Name: "authz", Port: new(gatewayv1.PortNumber(8080))},
		},
	}}}
}

// withListenerFilters puts filters on the "http" listener of the per-Gateway
// fixture Gateway.
func withListenerFilters(objects []client.Object, filters *gatewayv1.ListenerFilters) []client.Object {
	for _, object := range objects {
		if gateway, ok := object.(*gatewayv1.Gateway); ok && gateway.Name == "pg-gateway" {
			gateway.Spec.Listeners[0].Filters = filters
		}
	}

	return objects
}

// TestGatewayListenerStatus_FiltersNeedAGatewayAloneOnItsTunnel pins the
// listener verdict for pre-routing filters: accepted on a Gateway alone on
// its tunnel, refused with ListenerFiltersRequireDedicatedTunnel when another
// Gateway shares the tunnel, and UnsupportedValue for filters the proxy
// cannot run, whatever the tunnel.
func TestGatewayListenerStatus_FiltersNeedAGatewayAloneOnItsTunnel(t *testing.T) {
	t.Parallel()

	extensionRef := &gatewayv1.ListenerFilters{Requests: []gatewayv1.ListenerFilter{{
		Type: gatewayv1.ListenerFilterExtensionRef, ExtensionRef: &gatewayv1.LocalObjectReference{Name: "p"},
	}}}

	secondOnTheSameTunnel := func(objects []client.Object) []client.Object {
		second := objects[0].(*gatewayv1.Gateway).DeepCopy()
		second.Name = "pg-second"
		second.Spec.Listeners[0].Filters = nil

		return append(objects, second)
	}

	tests := []struct {
		name       string
		filters    *gatewayv1.ListenerFilters
		extra      func([]client.Object) []client.Object
		wantStatus metav1.ConditionStatus
		wantReason string
	}{
		{
			name: "alone on its tunnel", filters: servableListenerFilters(),
			wantStatus: metav1.ConditionTrue, wantReason: string(gatewayv1.ListenerReasonAccepted),
		},
		{
			name: "another Gateway of the namespace on the tunnel", filters: servableListenerFilters(), extra: secondOnTheSameTunnel,
			wantStatus: metav1.ConditionFalse, wantReason: ListenerReasonFiltersRequireDedicatedTunnel,
		},
		{
			name: "filters the proxy cannot run", filters: extensionRef,
			wantStatus: metav1.ConditionFalse, wantReason: string(gatewayv1.ListenerReasonUnsupportedValue),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			objects := withListenerFilters(perGatewayStatusFixtures(t), tt.filters)
			if tt.extra != nil {
				objects = tt.extra(objects)
			}

			updated := reconcilePGGateway(t, setupGatewayFakeClient(objects...))

			accepted := findCondition(listenerStatusNamed(t, &updated, "http").Conditions, string(gatewayv1.ListenerConditionAccepted))
			require.NotNil(t, accepted)
			assert.Equal(t, tt.wantStatus, accepted.Status)
			assert.Equal(t, tt.wantReason, accepted.Reason)
			assert.Equal(t, updated.Generation, accepted.ObservedGeneration)

			if tt.wantStatus == metav1.ConditionFalse {
				assert.NotContains(t, accepted.Message, "pg-second", "the message names no other Gateway")
			}
		})
	}
}

// TestGatewayListenerStatus_FiltersOnTheSharedPlaneRefused pins that a
// Gateway served by the shared data plane never runs listener filters.
func TestGatewayListenerStatus_FiltersOnTheSharedPlaneRefused(t *testing.T) {
	t.Parallel()

	objects := withListenerFilters(perGatewayStatusFixtures(t), servableListenerFilters())
	objects[0].(*gatewayv1.Gateway).Spec.Infrastructure = nil

	updated := reconcilePGGateway(t, setupGatewayFakeClient(objects...))

	accepted := findCondition(listenerStatusNamed(t, &updated, "http").Conditions, string(gatewayv1.ListenerConditionAccepted))
	require.NotNil(t, accepted)
	assert.Equal(t, metav1.ConditionFalse, accepted.Status)
	assert.Equal(t, ListenerReasonFiltersRequireDedicatedTunnel, accepted.Reason)

	gatewayAccepted := findCondition(updated.Status.Conditions, string(gatewayv1.GatewayConditionAccepted))
	require.NotNil(t, gatewayAccepted)
	assert.Equal(t, string(gatewayv1.GatewayReasonListenersNotValid), gatewayAccepted.Reason)
}

// TestGatewayListenerStatus_LosingTheTunnelRaisesOneEvent pins that a filtered
// listener's move from accepted to ListenerFiltersRequireDedicatedTunnel
// reaches the Gateway's owner as one Warning Event, and that a later
// reconcile with the same verdict raises none.
func TestGatewayListenerStatus_LosingTheTunnelRaisesOneEvent(t *testing.T) {
	t.Parallel()

	objects := withListenerFilters(perGatewayStatusFixtures(t), servableListenerFilters())
	fakeClient := setupGatewayFakeClient(objects...)
	recorder := events.NewFakeRecorder(10)

	reconciler := &GatewayReconciler{
		Client:         fakeClient,
		Scheme:         fakeClient.Scheme(),
		ControllerName: "test-controller",
		ConfigResolver: config.NewResolver(fakeClient, "default", cfmetrics.NewNoopCollector(), verifiedClaims()),
		ProxyImage:     "ghcr.io/example/proxy:v1",
		Recorder:       recorder,
		ViewStore:      newMergeViewStore(),
	}

	ctx := context.Background()
	request := ctrl.Request{NamespacedName: types.NamespacedName{Name: "pg-gateway", Namespace: "default"}}

	_, err := reconciler.Reconcile(ctx, request)
	require.NoError(t, err)
	assert.Empty(t, drainEvents(recorder), "an accepted listener raises nothing")

	second := objects[0].(*gatewayv1.Gateway).DeepCopy()
	second.Name, second.ResourceVersion = "pg-second", ""
	second.Spec.Listeners[0].Filters = nil
	require.NoError(t, fakeClient.Create(ctx, second))

	_, err = reconciler.Reconcile(ctx, request)
	require.NoError(t, err)

	raised := drainEvents(recorder)
	require.Len(t, raised, 1)
	assert.Contains(t, raised[0], ListenerReasonFiltersRequireDedicatedTunnel)

	_, err = reconciler.Reconcile(ctx, request)
	require.NoError(t, err)
	assert.Empty(t, drainEvents(recorder))
}

// TestFilteredListenerGatewaysMapper pins the trigger behind the listener
// verdict: whether a Gateway is alone on its tunnel depends on every other
// Gateway's claim, in any namespace, and on every GatewayConfig, so an event
// on any of them wakes each managed Gateway with a filtered listener, and only
// those.
func TestFilteredListenerGatewaysMapper(t *testing.T) {
	t.Parallel()

	objects := withListenerFilters(perGatewayStatusFixtures(t), servableListenerFilters())

	plain := objects[0].(*gatewayv1.Gateway).DeepCopy()
	plain.Name = "pg-plain"
	plain.Spec.Listeners[0].Filters = nil
	objects = append(objects, plain)

	foreign := objects[0].(*gatewayv1.Gateway).DeepCopy()
	foreign.Name, foreign.Spec.GatewayClassName = "pg-foreign", "someone-elses-class"
	objects = append(objects, foreign)

	fakeClient := setupGatewayFakeClient(objects...)
	reconciler := &GatewayReconciler{Client: fakeClient, Scheme: fakeClient.Scheme(), ControllerName: "test-controller"}

	for name, event := range map[string]client.Object{
		"a Gateway in another namespace": &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "joiner", Namespace: "tenant"}},
		"a GatewayConfig":                &v1alpha1.GatewayConfig{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "tenant"}},
	} {
		assert.Equal(t, []string{"default/pg-gateway"}, requestKeys(reconciler.filteredListenerGateways(context.Background(), event)), name)
	}
}

// TestListenerChainInputRoutes pins the route sync's trigger for a listener
// chain's inputs: a ReferenceGrant in the namespace a filtered listener's
// backendRef points into, or the Service it names, runs the full route sync,
// and an unrelated grant or Service does not.
func TestListenerChainInputRoutes(t *testing.T) {
	t.Parallel()

	filters := servableListenerFilters()
	filters.Requests[0].ExternalAuth.BackendRef.Namespace = new(gatewayv1.Namespace("auth"))

	objects := withListenerFilters(perGatewayStatusFixtures(t), filters)

	foreign := objects[0].(*gatewayv1.Gateway).DeepCopy()
	foreign.Name, foreign.Spec.GatewayClassName = "pg-foreign", "someone-elses-class"
	foreign.Spec.Listeners[0].Filters = servableListenerFilters()
	foreign.Spec.Listeners[0].Filters.Requests[0].ExternalAuth.BackendRef.Namespace = new(gatewayv1.Namespace("foreign-auth"))

	fakeClient := setupGatewayFakeClient(append(objects, foreign)...)
	everything := []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: "team", Name: "route"}}}
	mapper := listenerChainInputRoutes(fakeClient, "test-controller", func(context.Context) []reconcile.Request { return everything })

	grant := func(namespace string) client.Object {
		return &gatewayv1beta1.ReferenceGrant{ObjectMeta: metav1.ObjectMeta{Name: "g", Namespace: namespace}}
	}
	service := func(namespace, name string) client.Object {
		return &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
	}

	assert.Equal(t, everything, mapper(context.Background(), grant("auth")))
	assert.Equal(t, everything, mapper(context.Background(), service("auth", "authz")))
	assert.Empty(t, mapper(context.Background(), grant("elsewhere")))
	assert.Empty(t, mapper(context.Background(), grant("foreign-auth")), "another controller's Gateway runs no chain here")
	assert.Empty(t, mapper(context.Background(), service("auth", "other")))
	assert.Empty(t, mapper(context.Background(), service("default", "authz")))
}

// TestGatewayListenerStatus_AddingFiltersOnTheSharedPlaneRaisesNoEvent pins
// that the lost-tunnel Warning Event fires only for a listener whose filters
// were already accepted: adding filters to an accepted unfiltered listener of
// a shared-plane Gateway is a spec change, refused in status, with no event
// claiming a tunnel was lost.
func TestGatewayListenerStatus_AddingFiltersOnTheSharedPlaneRaisesNoEvent(t *testing.T) {
	t.Parallel()

	objects := perGatewayStatusFixtures(t)
	objects[0].(*gatewayv1.Gateway).Spec.Infrastructure = nil
	fakeClient := setupGatewayFakeClient(objects...)
	recorder := events.NewFakeRecorder(10)

	reconciler := &GatewayReconciler{
		Client:         fakeClient,
		Scheme:         fakeClient.Scheme(),
		ControllerName: "test-controller",
		ConfigResolver: config.NewResolver(fakeClient, "default", cfmetrics.NewNoopCollector(), verifiedClaims()),
		ProxyImage:     "ghcr.io/example/proxy:v1",
		Recorder:       recorder,
		ViewStore:      newMergeViewStore(),
	}

	ctx := context.Background()
	request := ctrl.Request{NamespacedName: types.NamespacedName{Name: "pg-gateway", Namespace: "default"}}

	_, err := reconciler.Reconcile(ctx, request)
	require.NoError(t, err)
	drainEvents(recorder)

	var gateway gatewayv1.Gateway
	require.NoError(t, fakeClient.Get(ctx, request.NamespacedName, &gateway))
	gateway.Spec.Listeners[0].Filters = servableListenerFilters()
	gateway.Generation++
	require.NoError(t, fakeClient.Update(ctx, &gateway))

	_, err = reconciler.Reconcile(ctx, request)
	require.NoError(t, err)
	assert.Empty(t, drainEvents(recorder))
}
