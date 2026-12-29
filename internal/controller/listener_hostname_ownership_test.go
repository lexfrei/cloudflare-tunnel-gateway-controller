package controller

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/api/v1alpha1"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/cfmetrics"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/config"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/hostnameownership"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
)

const ownershipTestLabel = "cf.k8s.lex.la/hostname-suffix"

func ownershipTestPolicy(t *testing.T) *hostnameownership.Policy {
	t.Helper()

	policy, err := hostnameownership.New(ownershipTestLabel, "")
	require.NoError(t, err)

	return policy
}

func suffixNamespace(name, suffix string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{ownershipTestLabel: suffix}}}
}

// entryInNamespace is a ListenerSet in namespace under the isolation Gateway
// with one entry for hostname.
func entryInNamespace(namespace string, hostname gatewayv1.Hostname) *gatewayv1.ListenerSet {
	listenerSet := listenerSetUnder("ls", "gw", &hostname)
	listenerSet.Namespace = namespace
	listenerSet.Spec.ParentRef.Namespace = new(gatewayv1.Namespace("infra"))

	return listenerSet
}

// TestProxySyncer_ListenerIsolationSkipsEntryOutsideItsSuffix pins that, with
// the hostname-ownership policy on, a ListenerSet entry whose hostname is
// outside its namespace's suffix owns no host: the Gateway's wildcard
// listener keeps answering it. An entry inside its suffix owns its host as
// any entry does.
func TestProxySyncer_ListenerIsolationSkipsEntryOutsideItsSuffix(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name       string
		hostname   gatewayv1.Hostname
		wildAnswer bool
	}{
		{name: "entry outside its suffix", hostname: "app.team-a.example.com", wildAnswer: true},
		{name: "entry inside its suffix", hostname: "app.team-b.example.com"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			objs := []client.Object{
				isolationGateway(),
				entryInNamespace("team-b", tt.hostname),
				suffixNamespace("team-b", "team-b.example.com"),
				suffixNamespace("infra", "example.com"),
				suffixNamespace("team", "example.com"),
			}

			syncer := NewProxySyncer("cluster.local", "token", "", isolationClient(t, objs...), nil)
			syncer.HostnameOwnership = ownershipTestPolicy(t)

			cfg := syncer.buildProxyConfig(context.Background(), []*gatewayv1.HTTPRoute{
				isolationRoute("wild", "wildcard", tt.hostname),
			}, nil, nil, nil, clientCertParents{}, nil)

			want := ""
			if tt.wildAnswer {
				want = "wild"
			}

			assert.Equal(t, want, answeringRoute(t, cfg, string(tt.hostname), "wild"))
		})
	}
}

// TestProxySyncer_ListenerIsolationHostnamelessEntryYieldsToGatewayListeners
// pins that a ListenerSet entry without a hostname takes no host that an
// exact or wildcard listener of the Gateway matches.
func TestProxySyncer_ListenerIsolationHostnamelessEntryYieldsToGatewayListeners(t *testing.T) {
	t.Parallel()

	gateway := isolationGateway()
	gateway.Spec.Listeners = gateway.Spec.Listeners[1:] // drop the Gateway's own hostname-less listener

	entry := listenerSetUnder("ls", "gw", nil)
	entry.Namespace = "team-b"
	entry.Spec.ParentRef.Namespace = new(gatewayv1.Namespace("infra"))

	syncer := NewProxySyncer("cluster.local", "token", "",
		isolationClient(t, gateway, entry, suffixNamespace("team-b", "team-b.example.com"),
			suffixNamespace("infra", "example.com")), nil)
	syncer.HostnameOwnership = ownershipTestPolicy(t)

	cfg := syncer.buildProxyConfig(context.Background(), []*gatewayv1.HTTPRoute{
		isolationRoute("wild", "wildcard"),
		isolationRoute("exact", "abc-foo"),
	}, nil, nil, nil, clientCertParents{}, nil)

	assert.Equal(t, "wild", answeringRoute(t, cfg, "bar.example.com", "wild"))
	assert.Equal(t, "exact", answeringRoute(t, cfg, "abc.foo.example.com", "exact"))
}

// TestRouteSyncer_ListenerOutsideItsSuffixAdmitsNoRoute pins that, with the
// policy on, a Gateway listener whose hostname is outside its namespace's
// suffix admits no route, while the same listener inside the suffix does.
func TestRouteSyncer_ListenerOutsideItsSuffixAdmitsNoRoute(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name          string
		gatewaySuffix string
		accepted      bool
	}{
		{name: "listener inside the Gateway namespace's suffix", gatewaySuffix: "example.com", accepted: true},
		{name: "listener outside the Gateway namespace's suffix", gatewaySuffix: "team-a.example.com"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			route := ownershipHTTPRoute("team-b", "web", "app.team-b.example.com")
			syncer := newOwnershipSyncer(t, route,
				suffixNamespace("team-b", "team-b.example.com"),
				suffixNamespace("default", tt.gatewaySuffix))

			var gateway gatewayv1.Gateway
			require.NoError(t, syncer.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "test-gateway"}, &gateway))
			gateway.Spec.Listeners[0].Hostname = new(gatewayv1.Hostname("*.example.com"))
			require.NoError(t, syncer.Update(context.Background(), &gateway))

			result, err := syncer.getRelevantHTTPRoutes(context.Background(), nil)
			require.NoError(t, err)

			if tt.accepted {
				require.Len(t, result.accepted, 1)

				return
			}

			assert.Empty(t, result.accepted)
			require.Len(t, result.rejected, 1)

			binding := result.bindings["team-b/web"]
			require.NotEmpty(t, binding.bindingResults)

			for _, bindingResult := range binding.bindingResults {
				assert.Equal(t, gatewayv1.RouteReasonNotAllowedByListeners, bindingResult.Reason)
				assert.Contains(t, bindingResult.Message, "allowed hostname suffix")
			}
		})
	}
}

// TestGatewayListenerStatus_HostnameOutsideSuffixRefused pins that, with the
// policy on, a Gateway listener whose hostname is outside its namespace's
// suffix is neither Accepted nor Programmed, and that a sibling inside the
// suffix keeps serving.
func TestGatewayListenerStatus_HostnameOutsideSuffixRefused(t *testing.T) {
	t.Parallel()

	gateway := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "test-gateway", Namespace: "default", Generation: 1},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: "cloudflare-tunnel",
			Listeners: []gatewayv1.Listener{
				{Name: "own", Port: 80, Protocol: gatewayv1.HTTPProtocolType, Hostname: new(gatewayv1.Hostname("app.team-a.example.com"))},
				{Name: "foreign", Port: 8080, Protocol: gatewayv1.HTTPProtocolType, Hostname: new(gatewayv1.Hostname("app.team-b.example.com"))},
				{
					Name: "foreign-filtered", Port: 8081, Protocol: gatewayv1.HTTPProtocolType, Hostname: new(gatewayv1.Hostname("api.team-b.example.com")),
					Filters: &gatewayv1.ListenerFilters{Requests: []gatewayv1.ListenerFilter{{Type: gatewayv1.ListenerFilterExternalAuth}}},
				},
			},
		},
	}

	fakeClient := setupGatewayFakeClient(gateway, suffixNamespace("default", "team-a.example.com"),
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "cf-credentials", Namespace: "default"},
			Data:       map[string][]byte{"api-token": []byte("test-token")},
		},
		&v1alpha1.GatewayClassConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "test-config"},
			Spec: v1alpha1.GatewayClassConfigSpec{
				CloudflareCredentialsSecretRef: &v1alpha1.SecretReference{Name: "cf-credentials", Namespace: "default"},
				TunnelID:                       "12345678-1234-1234-1234-123456789abc",
			},
		},
		&gatewayv1.GatewayClass{
			ObjectMeta: metav1.ObjectMeta{Name: "cloudflare-tunnel"},
			Spec: gatewayv1.GatewayClassSpec{
				ControllerName: "test-controller",
				ParametersRef: &gatewayv1.ParametersReference{
					Group: config.ParametersRefGroup, Kind: config.ParametersRefKind, Name: "test-config",
				},
			},
		},
	)

	reconciler := &GatewayReconciler{
		Client:            fakeClient,
		Scheme:            fakeClient.Scheme(),
		ControllerName:    "test-controller",
		ConfigResolver:    config.NewResolver(fakeClient, "default", cfmetrics.NewNoopCollector(), verifiedClaims()),
		HostnameOwnership: ownershipTestPolicy(t),
	}

	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "test-gateway", Namespace: "default"},
	})
	require.NoError(t, err)

	var updated gatewayv1.Gateway
	require.NoError(t, fakeClient.Get(context.Background(), types.NamespacedName{Name: "test-gateway", Namespace: "default"}, &updated))

	foreign := listenerStatusNamed(t, &updated, "foreign")

	accepted := findCondition(foreign.Conditions, string(gatewayv1.ListenerConditionAccepted))
	require.NotNil(t, accepted)
	assert.Equal(t, metav1.ConditionFalse, accepted.Status)
	assert.Equal(t, string(hostnameownership.ListenerReasonHostnameNotPermitted), accepted.Reason)
	assert.Contains(t, accepted.Message, "team-a.example.com")

	// A hostname refusal is reported over a filters refusal on the same listener.
	filtered := findCondition(listenerStatusNamed(t, &updated, "foreign-filtered").Conditions, string(gatewayv1.ListenerConditionAccepted))
	require.NotNil(t, filtered)
	assert.Equal(t, string(hostnameownership.ListenerReasonHostnameNotPermitted), filtered.Reason)

	programmed := findCondition(foreign.Conditions, string(gatewayv1.ListenerConditionProgrammed))
	require.NotNil(t, programmed)
	assert.Equal(t, metav1.ConditionFalse, programmed.Status)

	ownAccepted := findCondition(listenerStatusNamed(t, &updated, "own").Conditions, string(gatewayv1.ListenerConditionAccepted))
	require.NotNil(t, ownAccepted)
	assert.Equal(t, metav1.ConditionTrue, ownAccepted.Status)

	gatewayAccepted := findCondition(updated.Status.Conditions, string(gatewayv1.GatewayConditionAccepted))
	require.NotNil(t, gatewayAccepted)
	assert.Equal(t, metav1.ConditionTrue, gatewayAccepted.Status)
	assert.Equal(t, string(gatewayv1.GatewayReasonListenersNotValid), gatewayAccepted.Reason)
}

// TestListenerSetEntryStatus_HostnameOutsideSuffixRefused is the ListenerSet
// twin: an entry is judged by its ListenerSet's namespace.
func TestListenerSetEntryStatus_HostnameOutsideSuffixRefused(t *testing.T) {
	t.Parallel()

	fromSame := gatewayv1.NamespacesFromSame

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
		ObjectMeta: metav1.ObjectMeta{Name: "ls", Namespace: "infra", Generation: 1},
		Spec: gatewayv1.ListenerSetSpec{
			ParentRef: gatewayv1.ParentGatewayReference{Name: gatewayv1.ObjectName(gw.Name)},
			Listeners: []gatewayv1.ListenerEntry{
				{Name: "own", Port: 8080, Protocol: gatewayv1.HTTPProtocolType, Hostname: new(gatewayv1.Hostname("app.team-a.example.com"))},
				{Name: "foreign", Port: 8081, Protocol: gatewayv1.HTTPProtocolType, Hostname: new(gatewayv1.Hostname("app.team-b.example.com"))},
				{
					Name: "foreign-filtered", Port: 8082, Protocol: gatewayv1.HTTPProtocolType, Hostname: new(gatewayv1.Hostname("api.team-b.example.com")),
					Filters: &gatewayv1.ListenerFilters{Requests: []gatewayv1.ListenerFilter{{Type: gatewayv1.ListenerFilterExternalAuth}}},
				},
			},
		},
	}

	scheme := newListenerSetScheme(t)
	require.NoError(t, corev1.AddToScheme(scheme))

	r, cli := newListenerSetReconcilerWithObjects(t, scheme, gc, gw, ls, suffixNamespace("infra", "team-a.example.com"))
	r.HostnameOwnership = ownershipTestPolicy(t)

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: ls.Name, Namespace: ls.Namespace}})
	require.NoError(t, err)

	updated := getListenerSet(t, cli, ls.Name, ls.Namespace)

	accepted := findCondition(entryStatusNamed(t, updated, "foreign").Conditions, string(gatewayv1.ListenerConditionAccepted))
	require.NotNil(t, accepted)
	assert.Equal(t, metav1.ConditionFalse, accepted.Status)
	assert.Equal(t, string(hostnameownership.ListenerReasonHostnameNotPermitted), accepted.Reason)

	programmed := findCondition(entryStatusNamed(t, updated, "foreign").Conditions, string(gatewayv1.ListenerConditionProgrammed))
	require.NotNil(t, programmed)
	assert.Equal(t, metav1.ConditionFalse, programmed.Status)

	filtered := findCondition(entryStatusNamed(t, updated, "foreign-filtered").Conditions, string(gatewayv1.ListenerConditionAccepted))
	require.NotNil(t, filtered)
	assert.Equal(t, string(hostnameownership.ListenerReasonHostnameNotPermitted), filtered.Reason)

	ownAccepted := findCondition(entryStatusNamed(t, updated, "own").Conditions, string(gatewayv1.ListenerConditionAccepted))
	require.NotNil(t, ownAccepted)
	assert.Equal(t, metav1.ConditionTrue, ownAccepted.Status)

	lsAccepted := findCondition(updated.Status.Conditions, string(gatewayv1.ListenerSetConditionAccepted))
	require.NotNil(t, lsAccepted)
	assert.Equal(t, metav1.ConditionTrue, lsAccepted.Status)
	assert.Equal(t, string(gatewayv1.ListenerSetReasonListenersNotValid), lsAccepted.Reason)
}

// TestListenerSetEntryStatus_JudgedByListenerSetNamespaceNotParent pins that an
// entry in another namespace than its Gateway is judged by its own
// namespace's suffix, even where the Gateway namespace's suffix would allow
// the hostname.
func TestListenerSetEntryStatus_JudgedByListenerSetNamespaceNotParent(t *testing.T) {
	t.Parallel()

	fromAll := gatewayv1.NamespacesFromAll

	gc := managedGatewayClass()
	gw := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "infra"},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: gatewayv1.ObjectName(gc.Name),
			AllowedListeners: &gatewayv1.AllowedListeners{Namespaces: &gatewayv1.ListenerNamespaces{From: &fromAll}},
			Listeners:        []gatewayv1.Listener{{Name: "gw-l1", Port: 80, Protocol: gatewayv1.HTTPProtocolType}},
		},
	}
	ls := &gatewayv1.ListenerSet{
		ObjectMeta: metav1.ObjectMeta{Name: "ls", Namespace: "team-b", Generation: 1},
		Spec: gatewayv1.ListenerSetSpec{
			ParentRef: gatewayv1.ParentGatewayReference{Name: gatewayv1.ObjectName(gw.Name), Namespace: new(gatewayv1.Namespace("infra"))},
			Listeners: []gatewayv1.ListenerEntry{
				{Name: "own", Port: 8080, Protocol: gatewayv1.HTTPProtocolType, Hostname: new(gatewayv1.Hostname("app.team-b.example.com"))},
				{Name: "foreign", Port: 8081, Protocol: gatewayv1.HTTPProtocolType, Hostname: new(gatewayv1.Hostname("app.team-a.example.com"))},
			},
		},
	}

	scheme := newListenerSetScheme(t)
	require.NoError(t, corev1.AddToScheme(scheme))

	r, cli := newListenerSetReconcilerWithObjects(t, scheme, gc, gw, ls,
		suffixNamespace("infra", "example.com"), suffixNamespace("team-b", "team-b.example.com"))
	r.HostnameOwnership = ownershipTestPolicy(t)

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: ls.Name, Namespace: ls.Namespace}})
	require.NoError(t, err)

	updated := getListenerSet(t, cli, ls.Name, ls.Namespace)

	foreign := findCondition(entryStatusNamed(t, updated, "foreign").Conditions, string(gatewayv1.ListenerConditionAccepted))
	require.NotNil(t, foreign)
	assert.Equal(t, metav1.ConditionFalse, foreign.Status)
	assert.Equal(t, string(hostnameownership.ListenerReasonHostnameNotPermitted), foreign.Reason)

	own := findCondition(entryStatusNamed(t, updated, "own").Conditions, string(gatewayv1.ListenerConditionAccepted))
	require.NotNil(t, own)
	assert.Equal(t, metav1.ConditionTrue, own.Status)
}

// TestListenerSetEntriesAccepted_SkipsEntryOutsideSuffix pins that a
// ListenerSet whose only entry is outside its namespace's suffix is not
// counted in the Gateway's attachedListenerSets.
func TestListenerSetEntriesAccepted_SkipsEntryOutsideSuffix(t *testing.T) {
	t.Parallel()

	ls := &gatewayv1.ListenerSet{
		ObjectMeta: metav1.ObjectMeta{Name: "ls", Namespace: "infra"},
		Spec: gatewayv1.ListenerSetSpec{Listeners: []gatewayv1.ListenerEntry{
			{Name: "only", Port: 8080, Protocol: gatewayv1.HTTPProtocolType, Hostname: new(gatewayv1.Hostname("app.team-b.example.com"))},
		}},
	}

	cli := isolationClient(t, ls, suffixNamespace("infra", "team-a.example.com"))

	accepted, err := listenerSetEntriesAccepted(context.Background(), cli, ownershipTestPolicy(t), ls, nil)
	require.NoError(t, err)
	assert.False(t, accepted)

	accepted, err = listenerSetEntriesAccepted(context.Background(), cli, nil, ls, nil)
	require.NoError(t, err)
	assert.True(t, accepted, "without the policy the entry is accepted")
}

// TestNamespaceLabelMappers_ReachListenerOwners pins what a namespace label
// change re-evaluates once listener hostnames are judged by it: the Gateways
// and ListenerSets declared there, the parent Gateway of such a ListenerSet
// (its attachedListenerSets count), and every route when the namespace
// declares a listener, since routes of other namespaces bind through it.
func TestNamespaceLabelMappers_ReachListenerOwners(t *testing.T) {
	t.Parallel()

	tenant := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-b"}}
	empty := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "quiet"}}

	sibling := entryInNamespace("team-c", "app.team-c.example.com")
	sibling.Name = "sibling"

	unrelated := entryInNamespace("team-d", "app.team-d.example.com")
	unrelated.Name = "unrelated"
	unrelated.Spec.ParentRef.Name = "other-gw"

	cli := isolationClient(t, isolationGateway(), entryInNamespace("team-b", "app.team-b.example.com"), sibling, unrelated, tenant, empty)

	gateways := (&GatewayReconciler{Client: cli}).namespaceToGateways(context.Background(), tenant)
	assert.ElementsMatch(t, []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: "infra", Name: "gw"}}}, gateways,
		"the parent Gateway of a ListenerSet in the namespace")

	assert.ElementsMatch(t, []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: "infra", Name: "gw"}}},
		(&GatewayReconciler{Client: cli}).namespaceToGateways(context.Background(),
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "infra"}}),
		"a Gateway declared in the namespace")

	// A refused entry claims nothing in the merged view, so a label change
	// can move a conflict verdict onto a sibling ListenerSet of the same
	// Gateway in another namespace.
	siblings := []reconcile.Request{
		{NamespacedName: types.NamespacedName{Namespace: "team-b", Name: "ls"}},
		{NamespacedName: types.NamespacedName{Namespace: "team-c", Name: "sibling"}},
	}

	listenerSets := (&ListenerSetReconciler{Client: cli}).namespaceToListenerSets(context.Background(), tenant)
	assert.ElementsMatch(t, siblings, listenerSets, "the namespace's ListenerSets and their siblings on the same Gateway")

	assert.ElementsMatch(t, siblings, (&ListenerSetReconciler{Client: cli}).namespaceToListenerSets(context.Background(),
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "infra"}}),
		"the ListenerSets attached to a Gateway declared in the namespace")

	allRoutes := []reconcile.Request{
		{NamespacedName: types.NamespacedName{Namespace: "apps", Name: "web"}},
		{NamespacedName: types.NamespacedName{Namespace: "quiet", Name: "own"}},
	}
	getAll := func(context.Context) []reconcile.Request { return allRoutes }

	assert.ElementsMatch(t, allRoutes, namespaceOwnershipRequests(cli, getAll)(context.Background(), tenant),
		"a namespace declaring a listener re-evaluates every route")
	assert.ElementsMatch(t, allRoutes[1:], namespaceOwnershipRequests(cli, getAll)(context.Background(), empty),
		"a namespace declaring none re-evaluates its own routes")
}

// TestProxySyncer_RouteAttachesOnlyThroughAllowedListeners pins that the
// proxy config attaches a route only through the listeners the policy allows:
// a hostname-less route bound to the whole Gateway takes neither the hostname
// nor the listener of one outside the Gateway namespace's suffix.
func TestProxySyncer_RouteAttachesOnlyThroughAllowedListeners(t *testing.T) {
	t.Parallel()

	gateway := isolationGateway()
	gateway.Spec.Listeners = []gatewayv1.Listener{
		isolationListener("wildcard", "*.example.com", gatewayv1.HTTPProtocolType),
		isolationListener("wildcard-foo", "*.foo.example.com", gatewayv1.HTTPProtocolType),
	}

	syncer := NewProxySyncer("cluster.local", "token", "",
		isolationClient(t, gateway, suffixNamespace("infra", "foo.example.com")), nil)
	syncer.HostnameOwnership = ownershipTestPolicy(t)

	cfg := syncer.buildProxyConfig(context.Background(), []*gatewayv1.HTTPRoute{isolationRoute("all", "")},
		nil, nil, nil, clientCertParents{}, nil)

	require.Len(t, cfg.Rules, 1)
	assert.Equal(t, []string{"*.foo.example.com"}, cfg.Rules[0].Hostnames)

	for listeners := range maps.Values(cfg.Rules[0].Listeners) {
		assert.NotContains(t, listeners, proxy.Listener{Hostname: "*.example.com", Port: 80, Scheme: "http"})
	}
}

// TestProgrammedListeners_UnreadableNamespaceDropsOnlyItsListeners pins that
// a namespace the policy cannot read costs only the listeners it declares:
// they own no host, and the Gateway stays isolated by the rest.
func TestProgrammedListeners_UnreadableNamespaceDropsOnlyItsListeners(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, gatewayv1.Install(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	cli := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(isolationGateway(), entryInNamespace("team-b", "app.team-b.example.com"), suffixNamespace("infra", "example.com")).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cli client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Namespace); ok && key.Name == "team-b" {
					return errListListenerSets
				}

				return cli.Get(ctx, key, obj, opts...)
			},
		}).Build()

	listeners, ok := programmedListeners(context.Background(), cli, nil, ownershipTestPolicy(t), isolationGatewayKey)
	require.True(t, ok, "the Gateway stays isolated")
	assert.Contains(t, listeners, proxy.Listener{Hostname: "*.example.com", Port: 80, Scheme: "http"})
	assert.NotContains(t, listeners, proxy.Listener{Hostname: "app.team-b.example.com", Port: 80, Scheme: "http"})
}

// TestListenerSetReconciler_UnreadableNamespaceForOwnershipIsPending pins
// that, with the policy on, a ListenerSet whose namespace cannot be read to
// judge its entries is Pending and retried, and an earlier Accepted=True does
// not stand.
func TestListenerSetReconciler_UnreadableNamespaceForOwnershipIsPending(t *testing.T) {
	t.Parallel()

	fromAll := gatewayv1.NamespacesFromAll
	gc := managedGatewayClass()
	gw := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "infra"},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: gatewayv1.ObjectName(gc.Name),
			AllowedListeners: &gatewayv1.AllowedListeners{Namespaces: &gatewayv1.ListenerNamespaces{From: &fromAll}},
		},
	}
	ls := entryInNamespace("team-b", "app.team-b.example.com")
	ls.Spec.ParentRef.Name = gatewayv1.ObjectName(gw.Name)
	ls.Status.Conditions = []metav1.Condition{{
		Type: string(gatewayv1.ListenerSetConditionAccepted), Status: metav1.ConditionTrue,
		Reason: string(gatewayv1.ListenerSetReasonAccepted), LastTransitionTime: metav1.Now(),
	}}

	scheme := newListenerSetScheme(t)
	require.NoError(t, corev1.AddToScheme(scheme))

	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(gc, gw, ls).
		WithStatusSubresource(&gatewayv1.ListenerSet{}, &gatewayv1.Gateway{}).
		WithInterceptorFuncs(failReads[*corev1.Namespace]("team-b", failing())).Build()

	r := &ListenerSetReconciler{
		Client: cli, Scheme: scheme, ControllerName: testListenerSetController,
		HostnameOwnership: ownershipTestPolicy(t),
	}

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: ls.Name, Namespace: ls.Namespace}})
	require.Error(t, err, "the reconcile must be retried")

	accepted := findCondition(getListenerSet(t, cli, ls.Name, ls.Namespace).Status.Conditions, string(gatewayv1.ListenerSetConditionAccepted))
	require.NotNil(t, accepted)
	assert.Equal(t, metav1.ConditionFalse, accepted.Status)
	assert.Equal(t, string(gatewayv1.ListenerSetReasonPending), accepted.Reason)
	assert.Contains(t, accepted.Message, "hostname-ownership")
}

// TestGatewayReconciler_UnreadableNamespaceForOwnershipIsRetried pins that,
// with the policy on, a Gateway whose namespace cannot be read to judge its
// listener hostnames is retried and none of its listeners is written as
// accepted.
func TestGatewayReconciler_UnreadableNamespaceForOwnershipIsRetried(t *testing.T) {
	t.Parallel()

	gateway := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "default"},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: "cloudflare-tunnel",
			Listeners: []gatewayv1.Listener{
				{Name: "web", Port: 80, Protocol: gatewayv1.HTTPProtocolType, Hostname: new(gatewayv1.Hostname("app.example.com"))},
			},
		},
	}

	base := setupGatewayFakeClient(gateway,
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "cf-credentials", Namespace: "default"},
			Data:       map[string][]byte{"api-token": []byte("test-token")},
		},
		&v1alpha1.GatewayClassConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "test-config"},
			Spec: v1alpha1.GatewayClassConfigSpec{
				CloudflareCredentialsSecretRef: &v1alpha1.SecretReference{Name: "cf-credentials", Namespace: "default"},
				TunnelID:                       "12345678-1234-1234-1234-123456789abc",
			},
		},
		&gatewayv1.GatewayClass{
			ObjectMeta: metav1.ObjectMeta{Name: "cloudflare-tunnel"},
			Spec: gatewayv1.GatewayClassSpec{
				ControllerName: "test-controller",
				ParametersRef:  &gatewayv1.ParametersReference{Group: config.ParametersRefGroup, Kind: config.ParametersRefKind, Name: "test-config"},
			},
		},
	)
	cli := interceptor.NewClient(base, failReads[*corev1.Namespace]("default", failing()))

	reconciler := &GatewayReconciler{
		Client:            cli,
		Scheme:            base.Scheme(),
		ControllerName:    "test-controller",
		ConfigResolver:    config.NewResolver(cli, "default", cfmetrics.NewNoopCollector(), verifiedClaims()),
		HostnameOwnership: ownershipTestPolicy(t),
	}

	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "gw", Namespace: "default"}})
	require.Error(t, err)

	var stored gatewayv1.Gateway
	require.NoError(t, base.Get(context.Background(), types.NamespacedName{Name: "gw", Namespace: "default"}, &stored))

	for _, listener := range stored.Status.Listeners {
		accepted := findCondition(listener.Conditions, string(gatewayv1.ListenerConditionAccepted))
		if accepted != nil {
			assert.NotEqual(t, metav1.ConditionTrue, accepted.Status, "listener %s must not be written as accepted", listener.Name)
		}
	}
}

// TestListenerSetReconciler_RefusedEntryDoesNotWinConflict pins that an entry
// the policy refuses claims nothing in the merged view: an older refused
// entry with the same hostname and port does not leave a newer allowed entry
// conflicted. The verdict follows the namespace label through the shared
// view store.
func TestListenerSetReconciler_RefusedEntryDoesNotWinConflict(t *testing.T) {
	t.Parallel()

	fromAll := gatewayv1.NamespacesFromAll
	gc := managedGatewayClass()
	gw := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "infra"},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: gatewayv1.ObjectName(gc.Name),
			AllowedListeners: &gatewayv1.AllowedListeners{Namespaces: &gatewayv1.ListenerNamespaces{From: &fromAll}},
			Listeners:        []gatewayv1.Listener{{Name: "gw-l1", Port: 80, Protocol: gatewayv1.HTTPProtocolType}},
		},
	}

	entrySet := func(name, namespace string, created time.Time) *gatewayv1.ListenerSet {
		return &gatewayv1.ListenerSet{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Generation: 1, CreationTimestamp: metav1.NewTime(created)},
			Spec: gatewayv1.ListenerSetSpec{
				ParentRef: gatewayv1.ParentGatewayReference{Name: "gw", Namespace: new(gatewayv1.Namespace("infra"))},
				Listeners: []gatewayv1.ListenerEntry{{
					Name: "web", Port: 8080, Protocol: gatewayv1.HTTPProtocolType,
					Hostname: new(gatewayv1.Hostname("app.team-a.example.com")),
				}},
			},
		}
	}

	older := entrySet("older", "team-b", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	newer := entrySet("newer", "team-a", time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC))

	scheme := newListenerSetScheme(t)
	require.NoError(t, corev1.AddToScheme(scheme))

	teamB := suffixNamespace("team-b", "team-b.example.com")

	r, cli := newListenerSetReconcilerWithObjects(t, scheme, gc, gw, older, newer,
		suffixNamespace("team-a", "team-a.example.com"), teamB, suffixNamespace("infra", "example.com"))
	r.HostnameOwnership = ownershipTestPolicy(t)
	r.ViewStore = newMergeViewStore()
	r.ViewStore.policy = r.HostnameOwnership

	reconcileEntry := func() *metav1.Condition {
		_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "newer", Namespace: "team-a"}})
		require.NoError(t, err)

		return findCondition(entryStatusNamed(t, getListenerSet(t, cli, "newer", "team-a"), "web").Conditions,
			string(gatewayv1.ListenerConditionAccepted))
	}

	accepted := reconcileEntry()
	require.NotNil(t, accepted)
	assert.Equal(t, metav1.ConditionTrue, accepted.Status, "the refused older entry must not win the hostname")

	// Once the older entry's namespace owns the hostname, it is the earlier
	// claimant again and the newer entry conflicts.
	teamB.Labels[ownershipTestLabel] = "example.com"
	require.NoError(t, cli.Update(context.Background(), teamB))

	accepted = reconcileEntry()
	require.NotNil(t, accepted)
	assert.Equal(t, metav1.ConditionFalse, accepted.Status, "a label change must not be served from a stale cached view")
	assert.Equal(t, string(gatewayv1.ListenerReasonHostnameConflict), accepted.Reason)
}

// TestListenerSetReconciler_UnreadableNamespaceKeepsGatewayClaim pins that a
// Gateway listener whose namespace cannot be read keeps its claim in the
// merged view: a ListenerSet entry with the same hostname and port stays
// conflicted instead of taking the hostname while the read fails.
func TestListenerSetReconciler_UnreadableNamespaceKeepsGatewayClaim(t *testing.T) {
	t.Parallel()

	fromAll := gatewayv1.NamespacesFromAll
	gc := managedGatewayClass()
	gw := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "infra"},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: gatewayv1.ObjectName(gc.Name),
			AllowedListeners: &gatewayv1.AllowedListeners{Namespaces: &gatewayv1.ListenerNamespaces{From: &fromAll}},
			Listeners: []gatewayv1.Listener{{
				Name: "gw-web", Port: 8080, Protocol: gatewayv1.HTTPProtocolType,
				Hostname: new(gatewayv1.Hostname("app.team-a.example.com")),
			}},
		},
	}
	ls := &gatewayv1.ListenerSet{
		ObjectMeta: metav1.ObjectMeta{Name: "ls", Namespace: "team-a", Generation: 1},
		Spec: gatewayv1.ListenerSetSpec{
			ParentRef: gatewayv1.ParentGatewayReference{Name: "gw", Namespace: new(gatewayv1.Namespace("infra"))},
			Listeners: []gatewayv1.ListenerEntry{{
				Name: "web", Port: 8080, Protocol: gatewayv1.HTTPProtocolType,
				Hostname: new(gatewayv1.Hostname("app.team-a.example.com")),
			}},
		},
	}

	scheme := newListenerSetScheme(t)
	require.NoError(t, corev1.AddToScheme(scheme))

	cli := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(gc, gw, ls, suffixNamespace("team-a", "team-a.example.com"), suffixNamespace("infra", "example.com")).
		WithStatusSubresource(&gatewayv1.ListenerSet{}, &gatewayv1.Gateway{}).
		WithInterceptorFuncs(failReads[*corev1.Namespace]("infra", failing())).Build()

	r := &ListenerSetReconciler{
		Client: cli, Scheme: scheme, ControllerName: testListenerSetController,
		HostnameOwnership: ownershipTestPolicy(t), ViewStore: newMergeViewStore(),
	}
	r.ViewStore.policy = r.HostnameOwnership

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "ls", Namespace: "team-a"}})
	require.NoError(t, err)

	accepted := findCondition(entryStatusNamed(t, getListenerSet(t, cli, "ls", "team-a"), "web").Conditions,
		string(gatewayv1.ListenerConditionAccepted))
	require.NotNil(t, accepted)
	assert.Equal(t, metav1.ConditionFalse, accepted.Status)
	assert.Equal(t, string(gatewayv1.ListenerReasonHostnameConflict), accepted.Reason)
}

// TestProxySyncer_DeclaredHostnamesWithListenerOwnership pins the two passes
// over one config together: rules keep the declared hostname each served
// hostname was narrowed from, while a ListenerSet entry outside its
// namespace's suffix owns no host, so the Gateway's wildcard listener keeps
// answering that host through the route bound to it.
func TestProxySyncer_DeclaredHostnamesWithListenerOwnership(t *testing.T) {
	t.Parallel()

	objs := []client.Object{
		isolationGateway(),
		entryInNamespace("team-b", "app.team-a.example.com"),
		suffixNamespace("team-b", "team-b.example.com"),
		suffixNamespace("infra", "example.com"),
		suffixNamespace("team", "example.com"),
	}

	syncer := NewProxySyncer("cluster.local", "token", "", isolationClient(t, objs...), nil)
	syncer.HostnameOwnership = ownershipTestPolicy(t)

	cfg := syncer.buildProxyConfig(context.Background(), []*gatewayv1.HTTPRoute{
		isolationRoute("wild", "wildcard"),
		isolationRoute("narrowed", "abc-foo", "*.example.com"),
	}, nil, nil, nil, clientCertParents{}, nil)

	assert.Equal(t, map[string]string{"abc.foo.example.com": "*.example.com"}, ruleOf(t, cfg, "narrowed").DeclaredHostnames)
	assert.Equal(t, map[string]string{"*.example.com": ""}, ruleOf(t, cfg, "wild").DeclaredHostnames)
	assert.Equal(t, "wild", answeringRoute(t, cfg, "app.team-a.example.com", "wild"))
}
