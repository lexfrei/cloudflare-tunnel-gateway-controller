package controller

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
)

const filteredGatewayKey = "infra/gw"

var guardedProxyListener = proxy.Listener{Hostname: "abc.foo.example.com", Port: 80, Scheme: "http"}

// filteredIsolationGateway is the isolation Gateway with filters on its
// "abc-foo" listener and a status that accepts it or not.
func filteredIsolationGateway(accepted metav1.ConditionStatus) *gatewayv1.Gateway {
	gateway := isolationGateway()
	gateway.Generation = 3

	for idx := range gateway.Spec.Listeners {
		if gateway.Spec.Listeners[idx].Name == "abc-foo" {
			gateway.Spec.Listeners[idx].Filters = servableListenerFilters()
		}
	}

	gateway.Status.Listeners = []gatewayv1.ListenerStatus{{Name: "abc-foo", Conditions: []metav1.Condition{{
		Type: string(gatewayv1.ListenerConditionAccepted), Status: accepted, ObservedGeneration: 3,
	}}}}

	return gateway
}

// aloneOnItsTunnel is the plan of the plane of a Gateway the tunnel claims
// show alone on its tunnel.
func aloneOnItsTunnel(gateway *gatewayv1.Gateway) *listenerFilterPlan {
	return &listenerFilterPlan{chainGateway: gateway, exclusive: map[string]bool{gateway.Namespace + "/" + gateway.Name: true}}
}

func ruleThrough(t *testing.T, cfg *proxy.Config, listener proxy.Listener) *proxy.RouteRule {
	t.Helper()

	for idx := range cfg.Rules {
		for _, attached := range cfg.Rules[idx].Listeners[filteredGatewayKey] {
			if attached == listener {
				return &cfg.Rules[idx]
			}
		}
	}

	require.FailNow(t, "no rule attached through the listener")

	return nil
}

// TestProxySyncer_ListenerChainOnTheChainGateway pins the config for a
// Gateway whose plane runs listener chains: its accepted filtered listener
// gets a chain, and a rule attached through it is guarded by it, sent as 500
// for proxies without guard support.
func TestProxySyncer_ListenerChainOnTheChainGateway(t *testing.T) {
	t.Parallel()

	gateway := filteredIsolationGateway(metav1.ConditionTrue)
	syncer := NewProxySyncer("cluster.local", "token", "", isolationClient(t, gateway), nil)

	ctx := withListenerFilterPlan(context.Background(), aloneOnItsTunnel(gateway))
	cfg := syncer.buildProxyConfig(ctx, []*gatewayv1.HTTPRoute{
		isolationRoute("guarded", "abc-foo"), isolationRoute("wild", "wildcard"),
	}, nil, nil, nil, clientCertParents{}, nil)

	require.Len(t, cfg.ListenerChains[filteredGatewayKey], 1)
	chain := cfg.ListenerChains[filteredGatewayKey][0]
	assert.Equal(t, guardedProxyListener, chain.Listener)
	assert.Zero(t, chain.UnavailableStatus)
	require.Len(t, chain.Requests, 1)
	assert.Equal(t, "http://authz.infra.svc.cluster.local:8080", chain.Requests[0].ExternalAuth.URL)

	guarded := ruleThrough(t, cfg, guardedProxyListener)
	require.NotNil(t, guarded.Guard)
	assert.Equal(t, http.StatusInternalServerError, guarded.UnavailableStatus)
	assert.Equal(t, proxy.RuleGuard{Gateway: filteredGatewayKey, Listener: guardedProxyListener}, *guarded.Guard)

	for idx := range cfg.Rules {
		if &cfg.Rules[idx] != guarded {
			assert.Nil(t, cfg.Rules[idx].Guard, "a rule not attached through the filtered listener is not guarded")
		}
	}
}

// TestProxySyncer_GuardedRuleWithoutChainGateway pins that a rule attached
// through a filtered listener is guarded on every plane, also one that runs
// no chain for that listener, so it answers 500 there instead of being served
// unfiltered.
func TestProxySyncer_GuardedRuleWithoutChainGateway(t *testing.T) {
	t.Parallel()

	gateway := filteredIsolationGateway(metav1.ConditionTrue)
	syncer := NewProxySyncer("cluster.local", "token", "", isolationClient(t, gateway), nil)

	ctx := withListenerFilterPlan(context.Background(), &listenerFilterPlan{exclusive: map[string]bool{filteredGatewayKey: true}})
	cfg := syncer.buildProxyConfig(ctx, []*gatewayv1.HTTPRoute{isolationRoute("guarded", "abc-foo")},
		nil, nil, nil, clientCertParents{}, nil)

	assert.Empty(t, cfg.ListenerChains)

	guarded := ruleThrough(t, cfg, guardedProxyListener)
	require.NotNil(t, guarded.Guard)
	assert.Equal(t, http.StatusInternalServerError, guarded.UnavailableStatus)
}

// TestProxySyncer_ChainGatewayWithoutRoutesCarriesItsListeners pins that a
// chain Gateway with no route still has its listeners in the config, so its
// chain runs for every request it owns.
func TestProxySyncer_ChainGatewayWithoutRoutesCarriesItsListeners(t *testing.T) {
	t.Parallel()

	gateway := filteredIsolationGateway(metav1.ConditionTrue)
	syncer := NewProxySyncer("cluster.local", "token", "", isolationClient(t, gateway), nil)

	ctx := withListenerFilterPlan(context.Background(), aloneOnItsTunnel(gateway))
	cfg := syncer.buildProxyConfig(ctx, nil, nil, nil, nil, clientCertParents{}, nil)

	assert.Contains(t, cfg.GatewayListeners[filteredGatewayKey], guardedProxyListener)
	assert.Len(t, cfg.ListenerChains[filteredGatewayKey], 1)
}

// TestProxySyncer_ChainIgnoresTheListenerStatus pins that the chain plane's
// filtered listener gets its chain from the tunnel claims alone: a status that
// refuses the listener changes nothing on the serving path.
func TestProxySyncer_ChainIgnoresTheListenerStatus(t *testing.T) {
	t.Parallel()

	gateway := filteredIsolationGateway(metav1.ConditionFalse)
	syncer := NewProxySyncer("cluster.local", "token", "", isolationClient(t, gateway), nil)

	ctx := withListenerFilterPlan(context.Background(), aloneOnItsTunnel(gateway))
	cfg := syncer.buildProxyConfig(ctx, nil, nil, nil, nil, clientCertParents{}, nil)

	assert.Len(t, cfg.ListenerChains[filteredGatewayKey], 1)
}

// TestProxySyncer_ChainThatCannotBeBuiltAnswers500 pins that a filtered
// listener whose chain the controller cannot build, here a cross-namespace
// reference no ReferenceGrant from the Gateway permits, gets a chain marked
// unavailable rather than none.
func TestProxySyncer_ChainThatCannotBeBuiltAnswers500(t *testing.T) {
	t.Parallel()

	gateway := filteredIsolationGateway(metav1.ConditionTrue)
	for idx := range gateway.Spec.Listeners {
		if filters := gateway.Spec.Listeners[idx].Filters; filters != nil {
			filters.Requests[0].ExternalAuth.BackendRef.Namespace = new(gatewayv1.Namespace("auth"))
		}
	}

	syncer := NewProxySyncer("cluster.local", "token", "", isolationClient(t, gateway), nil)

	ctx := withListenerFilterPlan(context.Background(), aloneOnItsTunnel(gateway))
	cfg := syncer.buildProxyConfig(ctx, nil, nil, nil, nil, clientCertParents{}, nil)

	require.Len(t, cfg.ListenerChains[filteredGatewayKey], 1)
	assert.Equal(t, http.StatusInternalServerError, cfg.ListenerChains[filteredGatewayKey][0].UnavailableStatus)
	assert.Empty(t, cfg.ListenerChains[filteredGatewayKey][0].Requests)
}

// TestGuardFilteredRules_UnreadableGatewayGuardsEveryListener pins that a
// Gateway whose spec cannot be read for the guard pass has every listener
// treated as filtered, so a rule attached through it is guarded rather than
// sent out unguarded.
func TestGuardFilteredRules_UnreadableGatewayGuardsEveryListener(t *testing.T) {
	t.Parallel()

	rules := []proxy.RouteRule{{Listeners: map[string][]proxy.Listener{filteredGatewayKey: {guardedProxyListener}}}}

	failing := fake.NewClientBuilder().WithScheme(isolationClient(t).Scheme()).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return errInjectedRead
		},
	}).Build()

	cfg := &proxy.Config{Rules: rules}
	guardFilteredRules(cfg, filteredListeners(context.Background(), failing, cfg.Rules))

	require.Len(t, cfg.Rules, 1)
	require.NotNil(t, cfg.Rules[0].Guard)
	assert.Equal(t, http.StatusInternalServerError, cfg.Rules[0].UnavailableStatus)
}
