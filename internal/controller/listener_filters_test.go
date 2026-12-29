package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// externalAuthFilters is a pre-routing filter list the proxy cannot run.
func externalAuthFilters() *gatewayv1.ListenerFilters {
	return &gatewayv1.ListenerFilters{Requests: []gatewayv1.ListenerFilter{{
		Type: gatewayv1.ListenerFilterExternalAuth,
		ExternalAuth: &gatewayv1.HTTPExternalAuthFilter{
			ExternalAuthProtocol: gatewayv1.HTTPRouteExternalAuthHTTPProtocol,
			BackendRef:           gatewayv1.BackendObjectReference{Name: "authz"},
		},
	}}}
}

func extensionRefFilters() *gatewayv1.ListenerFilters {
	return &gatewayv1.ListenerFilters{Requests: []gatewayv1.ListenerFilter{{
		Type:         gatewayv1.ListenerFilterExtensionRef,
		ExtensionRef: &gatewayv1.LocalObjectReference{Group: "example.com", Kind: "Plugin", Name: "p"},
	}}}
}

// TestGatewayListenerStatus_FiltersRefused pins that a listener carrying
// pre-routing filters is refused rather than served as if the filters ran: an
// ignored ExternalAuth filter would let every request through
// unauthenticated. Every filter type is refused, since the proxy runs none.
// A sibling listener without filters is unaffected.
func TestGatewayListenerStatus_FiltersRefused(t *testing.T) {
	t.Parallel()

	for name, filters := range map[string]*gatewayv1.ListenerFilters{
		"ExternalAuth": externalAuthFilters(),
		"ExtensionRef": extensionRefFilters(),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			updated := reconcileSelectorGateway(t, []gatewayv1.Listener{
				{Name: "filtered", Port: 80, Protocol: gatewayv1.HTTPProtocolType, Filters: filters},
				{Name: "plain", Port: 8080, Protocol: gatewayv1.HTTPProtocolType},
			})

			filtered := listenerStatusNamed(t, &updated, "filtered")

			accepted := findCondition(filtered.Conditions, string(gatewayv1.ListenerConditionAccepted))
			require.NotNil(t, accepted)
			assert.Equal(t, metav1.ConditionFalse, accepted.Status)
			assert.Equal(t, string(gatewayv1.ListenerReasonUnsupportedValue), accepted.Reason)
			assert.Contains(t, accepted.Message, "filters")

			programmed := findCondition(filtered.Conditions, string(gatewayv1.ListenerConditionProgrammed))
			require.NotNil(t, programmed)
			assert.Equal(t, metav1.ConditionFalse, programmed.Status)
			assert.Equal(t, string(gatewayv1.ListenerReasonInvalid), programmed.Reason)

			plainAccepted := findCondition(listenerStatusNamed(t, &updated, "plain").Conditions,
				string(gatewayv1.ListenerConditionAccepted))
			require.NotNil(t, plainAccepted)
			assert.Equal(t, metav1.ConditionTrue, plainAccepted.Status)

			gatewayAccepted := findCondition(updated.Status.Conditions, string(gatewayv1.GatewayConditionAccepted))
			require.NotNil(t, gatewayAccepted)
			assert.Equal(t, metav1.ConditionTrue, gatewayAccepted.Status, "the plain listener still serves")
			assert.Equal(t, string(gatewayv1.GatewayReasonListenersNotValid), gatewayAccepted.Reason)
			assert.Contains(t, gatewayAccepted.Message, "filters")
		})
	}
}

// TestGatewayListenerStatus_EmptyFiltersAccepted pins that a filters stanza
// with no request filter is accepted: there is nothing to enforce.
func TestGatewayListenerStatus_EmptyFiltersAccepted(t *testing.T) {
	t.Parallel()

	updated := reconcileSelectorGateway(t, []gatewayv1.Listener{
		{Name: "empty", Port: 80, Protocol: gatewayv1.HTTPProtocolType, Filters: &gatewayv1.ListenerFilters{}},
	})

	accepted := findCondition(listenerStatusNamed(t, &updated, "empty").Conditions,
		string(gatewayv1.ListenerConditionAccepted))
	require.NotNil(t, accepted)
	assert.Equal(t, metav1.ConditionTrue, accepted.Status)
}

// TestListenerSetEntryStatus_FiltersRefused is the ListenerSet twin of
// TestGatewayListenerStatus_FiltersRefused.
func TestListenerSetEntryStatus_FiltersRefused(t *testing.T) {
	t.Parallel()

	ls := reconcileSelectorListenerSet(t, []gatewayv1.ListenerEntry{
		{Name: "filtered", Port: 8080, Protocol: gatewayv1.HTTPProtocolType, Filters: externalAuthFilters()},
		{Name: "plain", Port: 8081, Protocol: gatewayv1.HTTPProtocolType},
	})

	filtered := entryStatusNamed(t, ls, "filtered")

	accepted := findCondition(filtered.Conditions, string(gatewayv1.ListenerConditionAccepted))
	require.NotNil(t, accepted)
	assert.Equal(t, metav1.ConditionFalse, accepted.Status)
	assert.Equal(t, string(gatewayv1.ListenerReasonUnsupportedValue), accepted.Reason)
	assert.Contains(t, accepted.Message, "filters")

	programmed := findCondition(filtered.Conditions, string(gatewayv1.ListenerConditionProgrammed))
	require.NotNil(t, programmed)
	assert.Equal(t, metav1.ConditionFalse, programmed.Status)
	assert.Equal(t, string(gatewayv1.ListenerReasonInvalid), programmed.Reason)

	plainAccepted := findCondition(entryStatusNamed(t, ls, "plain").Conditions, string(gatewayv1.ListenerConditionAccepted))
	require.NotNil(t, plainAccepted)
	assert.Equal(t, metav1.ConditionTrue, plainAccepted.Status)

	lsAccepted := findCondition(ls.Status.Conditions, string(gatewayv1.ListenerSetConditionAccepted))
	require.NotNil(t, lsAccepted)
	assert.Equal(t, metav1.ConditionTrue, lsAccepted.Status, "the plain entry still serves")
	assert.Equal(t, string(gatewayv1.ListenerSetReasonListenersNotValid), lsAccepted.Reason)
	assert.Contains(t, lsAccepted.Message, "filters")
}

// TestListenerSetEntriesAccepted_SkipsFilteredEntry pins that a ListenerSet
// whose only entry carries filters is not counted as attached.
func TestListenerSetEntriesAccepted_SkipsFilteredEntry(t *testing.T) {
	t.Parallel()

	ls := &gatewayv1.ListenerSet{
		ObjectMeta: metav1.ObjectMeta{Name: "ls", Namespace: "infra"},
		Spec: gatewayv1.ListenerSetSpec{Listeners: []gatewayv1.ListenerEntry{
			{Name: "only", Port: 8080, Protocol: gatewayv1.HTTPProtocolType, Filters: externalAuthFilters()},
		}},
	}

	accepted, err := listenerSetEntriesAccepted(context.Background(), buildGatewayFakeClient(t, ls), nil, ls, nil)
	require.NoError(t, err)
	assert.False(t, accepted)
}

// TestProxySyncer_FilteredListenerKeepsItsHostname drives the built config
// through the proxy router: a listener refused for its filters admits no
// route but still owns its hostname, so a wildcard sibling's route does not
// serve that hostname without the filter. Without filters the listener serves
// its own route again.
func TestProxySyncer_FilteredListenerKeepsItsHostname(t *testing.T) {
	t.Parallel()

	guarded := gatewayv1.Hostname("foo.example.com")

	for name, filtered := range map[string]bool{"filters set": true, "filters removed": false} {
		for _, parent := range []string{kindGateway, kindListenerSet} {
			t.Run(name+"/"+parent, func(t *testing.T) {
				t.Parallel()

				var filters *gatewayv1.ListenerFilters
				if filtered {
					filters = externalAuthFilters()
				}

				gateway := isolationGateway()
				gateway.Spec.Listeners = []gatewayv1.Listener{isolationListener("wildcard", "*.example.com", gatewayv1.HTTPProtocolType)}

				objs := []client.Object{gateway}
				guardedRoute := isolationRoute("guarded", "guarded")

				if parent == kindGateway {
					listener := isolationListener("guarded", guarded, gatewayv1.HTTPProtocolType)
					listener.Filters = filters
					gateway.Spec.Listeners = append(gateway.Spec.Listeners, listener)
				} else {
					listenerSet := listenerSetUnder("ls", "gw", &guarded)
					listenerSet.Spec.Listeners[0].Name = "guarded"
					listenerSet.Spec.Listeners[0].Filters = filters
					objs = append(objs, listenerSet)

					lsKind := gatewayv1.Kind(kindListenerSet)
					guardedRoute.Spec.ParentRefs[0].Kind = &lsKind
					guardedRoute.Spec.ParentRefs[0].Name = "ls"
				}

				// The route syncer hands the proxy only routes binding accepted,
				// and binding refuses a route on the filtered listener.
				routes := []*gatewayv1.HTTPRoute{isolationRoute("wild", "wildcard")}
				if !filtered {
					routes = append(routes, guardedRoute)
				}

				syncer := NewProxySyncer("cluster.local", "token", "", isolationClient(t, objs...), nil)
				cfg := syncer.buildProxyConfig(context.Background(), routes, nil, nil, nil, clientCertParents{}, nil)

				assert.Empty(t, answeringRoute(t, cfg, "foo.example.com", "wild"),
					"the wildcard's route must not serve the guarded hostname")
				assert.Equal(t, "wild", answeringRoute(t, cfg, "bar.example.com", "wild"))

				want := ""
				if !filtered {
					want = "guarded"
				}

				assert.Equal(t, want, answeringRoute(t, cfg, "foo.example.com", "guarded"))
			})
		}
	}
}

// TestWithEffectiveHostnames_FilteredListenerLendsNothing pins that a
// hostname-less route attached to a Gateway is served only through the
// listener without filters: the filtered listener's hostname is not served.
func TestWithEffectiveHostnames_FilteredListenerLendsNothing(t *testing.T) {
	t.Parallel()

	guarded := gatewayv1.Hostname("guarded.example.com")
	open := gatewayv1.Hostname("open.example.com")
	allowAll := &gatewayv1.AllowedRoutes{Namespaces: &gatewayv1.RouteNamespaces{From: namespacesFromAllPtr()}}

	gw := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "infra"},
		Spec: gatewayv1.GatewaySpec{Listeners: []gatewayv1.Listener{
			{
				Name: "guarded", Port: 80, Protocol: gatewayv1.HTTPProtocolType, Hostname: &guarded,
				AllowedRoutes: allowAll, Filters: externalAuthFilters(),
			},
			{Name: "open", Port: 80, Protocol: gatewayv1.HTTPProtocolType, Hostname: &open, AllowedRoutes: allowAll},
		}},
	}

	gwKind := gatewayv1.Kind(kindGateway)
	gwNS := gatewayv1.Namespace("infra")
	route := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: "team"},
		Spec: gatewayv1.HTTPRouteSpec{CommonRouteSpec: gatewayv1.CommonRouteSpec{
			ParentRefs: []gatewayv1.ParentReference{{Kind: &gwKind, Name: "gw", Namespace: &gwNS}},
		}},
	}

	out, _, _ := withEffectiveHostnames(context.Background(), buildGatewayFakeClient(t, gw), "", nil,
		[]*gatewayv1.HTTPRoute{route}, nil, nil)
	require.Len(t, out, 1)
	assert.Equal(t, []gatewayv1.Hostname{open}, out[0].Spec.Hostnames)
}

// TestGatewayAttachedRoutes_CountsOnFilteredListener pins the AttachedRoutes
// rule for a listener refused for its filters: attachment follows
// allowedRoutes and parentRefs whatever the listener's status, so a route
// Accepted through a sibling and selecting the whole Gateway counts on the
// refused listener too.
func TestGatewayAttachedRoutes_CountsOnFilteredListener(t *testing.T) {
	t.Parallel()

	allowAll := &gatewayv1.AllowedRoutes{Namespaces: &gatewayv1.RouteNamespaces{From: namespacesFromAllPtr()}}
	gateway := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "default"},
		Spec: gatewayv1.GatewaySpec{GatewayClassName: "cloudflare-tunnel", Listeners: []gatewayv1.Listener{
			{Name: "filtered", Port: 80, Protocol: gatewayv1.HTTPProtocolType, AllowedRoutes: allowAll, Filters: externalAuthFilters()},
			{Name: "plain", Port: 8080, Protocol: gatewayv1.HTTPProtocolType, AllowedRoutes: allowAll},
		}},
	}
	ref := gatewayv1.ParentReference{Name: "gw"}
	route := attachedRoute("r", nil, ref)
	route.Status.Parents = []gatewayv1.RouteParentStatus{
		parentStatusFor(ref, "default", "test-controller", metav1.ConditionTrue, string(gatewayv1.RouteReasonAccepted)),
	}

	cli := setupGatewayFakeClient(gateway, route)
	reconciler := &GatewayReconciler{Client: cli, Scheme: cli.Scheme(), ControllerName: "test-controller"}

	assert.Equal(t, map[gatewayv1.SectionName]int32{"filtered": 1, "plain": 1},
		mustCountAttachedRoutes(context.Background(), t, reconciler, gateway))
}

// TestListenerSetAttachedRoutes_CountsOnFilteredEntry is the ListenerSet
// twin of TestGatewayAttachedRoutes_CountsOnFilteredListener.
func TestListenerSetAttachedRoutes_CountsOnFilteredEntry(t *testing.T) {
	t.Parallel()

	fromAll := &gatewayv1.AllowedRoutes{Namespaces: &gatewayv1.RouteNamespaces{From: namespacesFromAllPtr()}}
	fromSame := gatewayv1.NamespacesFromSame
	lsKind := gatewayv1.Kind(kindListenerSet)

	gc := managedGatewayClass()
	gw := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "infra"},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: gatewayv1.ObjectName(gc.Name),
			AllowedListeners: &gatewayv1.AllowedListeners{Namespaces: &gatewayv1.ListenerNamespaces{From: &fromSame}},
			Listeners:        []gatewayv1.Listener{{Name: "gw-l1", Port: 80, Protocol: gatewayv1.HTTPProtocolType}},
		},
	}
	ls := &gatewayv1.ListenerSet{
		ObjectMeta: metav1.ObjectMeta{Name: "ls", Namespace: "infra"},
		Spec: gatewayv1.ListenerSetSpec{
			ParentRef: gatewayv1.ParentGatewayReference{Name: gatewayv1.ObjectName(gw.Name)},
			Listeners: []gatewayv1.ListenerEntry{
				{Name: "filtered", Port: 8080, Protocol: gatewayv1.HTTPProtocolType, AllowedRoutes: fromAll, Filters: externalAuthFilters()},
				{Name: "plain", Port: 8081, Protocol: gatewayv1.HTTPProtocolType, AllowedRoutes: fromAll},
			},
		},
	}
	route := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: "infra"},
		Spec: gatewayv1.HTTPRouteSpec{CommonRouteSpec: gatewayv1.CommonRouteSpec{
			ParentRefs: []gatewayv1.ParentReference{{Kind: &lsKind, Name: gatewayv1.ObjectName(ls.Name)}},
		}},
	}

	stampAccepted(testListenerSetController, metav1.ConditionTrue, route)

	r, cli := newListenerSetReconcilerWithObjects(t, newListenerSetScheme(t), gc, gw, ls, route)

	_, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ls.Name, Namespace: ls.Namespace},
	})
	require.NoError(t, err)

	counts := map[gatewayv1.SectionName]int32{}
	for _, entry := range getListenerSet(t, cli, ls.Name, ls.Namespace).Status.Listeners {
		counts[entry.Name] = entry.AttachedRoutes
	}

	assert.Equal(t, map[gatewayv1.SectionName]int32{"filtered": 1, "plain": 1}, counts)
}
