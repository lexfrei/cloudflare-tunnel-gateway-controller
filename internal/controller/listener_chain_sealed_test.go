package controller

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/config"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/routebinding"
)

// needsExclusiveTunnel is a binding refused only because the Gateway is not
// alone on its tunnel.
func needsExclusiveTunnel(gatewayKey string, listener gatewayv1.SectionName) routeBindingInfo {
	return routeBindingInfo{
		bindingResults: map[int]routebinding.BindingResult{0: {
			RefusedListeners: []gatewayv1.SectionName{listener}, NeedExclusiveTunnel: []gatewayv1.SectionName{listener},
		}},
		parentGateways:   map[int]string{0: gatewayKey},
		acceptedGateways: map[string]bool{},
	}
}

// TestSealedRoutes pins when a refused route behind a filtered listener is
// kept as a 500 rule: only for a Gateway with a dedicated plane that is not
// alone on its tunnel, and only when the route's own hostnames pass the
// hostname-ownership policy.
func TestSealedRoutes(t *testing.T) {
	t.Parallel()

	route := *isolationRoute("guarded", "abc-foo")
	planed := &infraGateways{resolved: map[string]*infraGateway{"infra/gw": {}}, exclusive: map[string]bool{}}

	tests := []struct {
		name      string
		infra     *infraGateways
		binding   routeBindingInfo
		hostnames bool
		want      bool
	}{
		{
			name: "dedicated plane, tunnel shared", infra: planed, binding: needsExclusiveTunnel("infra/gw", "abc-foo"),
			hostnames: true, want: true,
		},
		{name: "route hostnames outside the policy", infra: planed, binding: needsExclusiveTunnel("infra/gw", "abc-foo")},
		{
			name: "Gateway alone on its tunnel", hostnames: true, binding: needsExclusiveTunnel("infra/gw", "abc-foo"),
			infra: &infraGateways{resolved: map[string]*infraGateway{"infra/gw": {}}, exclusive: map[string]bool{"infra/gw": true}},
		},
		{name: "shared plane", hostnames: true, binding: needsExclusiveTunnel("infra/gw", "abc-foo"), infra: &infraGateways{}},
		{name: "refused for another reason", infra: planed, hostnames: true, binding: routeBindingInfo{
			bindingResults: map[int]routebinding.BindingResult{0: {RefusedListeners: []gatewayv1.SectionName{"abc-foo"}}},
			parentGateways: map[int]string{0: "infra/gw"},
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			httpResult := &httpRouteResult{
				rejected: []gatewayv1.HTTPRoute{route},
				bindings: map[string]routeBindingInfo{"team/guarded": tt.binding},
			}
			allowed := func(string, []gatewayv1.Hostname) bool { return tt.hostnames }

			sealed := sealedRoutes(httpResult, &grpcRouteResult{}, tt.infra, allowed)

			if !tt.want {
				assert.Empty(t, sealed)

				return
			}

			require.Len(t, sealed["infra/gw"], 1)
			assert.Equal(t, []gatewayv1.SectionName{"abc-foo"}, sealed["infra/gw"][0].listeners)
		})
	}
}

// TestProxySyncer_SealedRouteOutranksAnotherGatewaysCatchAll pins the point
// of a sealed route: its own matches answer 500 on the listener it was
// refused through, ahead of another Gateway's less specific route on the same
// host, and nothing is forwarded.
func TestProxySyncer_SealedRouteOutranksAnotherGatewaysCatchAll(t *testing.T) {
	t.Parallel()

	gateway := filteredIsolationGateway(metav1.ConditionFalse)

	other := isolationGateway()
	other.Name = "other"
	other.Spec.Listeners = []gatewayv1.Listener{isolationListener("theirs", "*.example.com", gatewayv1.HTTPProtocolType)}

	catchAll := isolationRoute("theirs", "theirs")
	catchAll.Spec.ParentRefs[0].Name = "other"
	catchAll.Spec.Rules[0].Matches[0].Path.Value = new("/")

	syncer := NewProxySyncer("cluster.local", "token", "", isolationClient(t, gateway, other), nil)

	ctx := withListenerFilterPlan(context.Background(), &listenerFilterPlan{sealed: []sealedRoute{
		{gateway: filteredGatewayKey, listeners: []gatewayv1.SectionName{"abc-foo"}, http: isolationRoute("guarded", "abc-foo")},
	}})
	cfg := syncer.buildProxyConfig(ctx, []*gatewayv1.HTTPRoute{catchAll}, nil, nil, nil, clientCertParents{}, nil)

	assert.Contains(t, cfg.GatewayListeners[filteredGatewayKey], guardedProxyListener)

	sealed := ruleThrough(t, cfg, guardedProxyListener)
	assert.Equal(t, http.StatusInternalServerError, sealed.UnavailableStatus)
	assert.Empty(t, sealed.Backends)
	assert.Nil(t, sealed.Guard)

	assert.Equal(t, "guarded", answeringRoute(t, cfg, "abc.foo.example.com", "guarded"))
	assert.Equal(t, "", answeringRoute(t, cfg, "abc.foo.example.com", "elsewhere"),
		"only the sealed route's own matches are held; the other Gateway keeps the rest only through its own listener")
}

// TestUnionPartitionRoutes_SharesSealedRoutes pins that every plane on a
// tunnel gets the sealed routes of every Gateway on it: the edge spreads a
// tunnel's requests over all its connectors, so a plane without them would
// let a sealed request through.
func TestUnionPartitionRoutes_SharesSealedRoutes(t *testing.T) {
	t.Parallel()

	const tunnel = "22222222-2222-2222-2222-222222222222"

	onTunnel := &config.PerGatewayConfig{ResolvedConfig: config.ResolvedConfig{TunnelID: tunnel}}
	sealed := sealedRoute{gateway: "team/first", listeners: []gatewayv1.SectionName{"l"}, http: isolationRoute("guarded", "l")}

	partitions := unionPartitionRoutes([]routePartition{
		{Key: "team/first", PerGateway: onTunnel, Sealed: []sealedRoute{sealed}},
		{Key: "team/second", PerGateway: onTunnel},
		{Key: sharedPartitionKey},
	}, "11111111-1111-1111-1111-111111111111")

	for _, partition := range partitions {
		if partition.Key == sharedPartitionKey {
			assert.Empty(t, partition.Sealed)

			continue
		}

		assert.Equal(t, []sealedRoute{sealed}, partition.Sealed, partition.Key)
	}
}

// TestProxySyncer_SealedRouteWithoutCommonHostnameAddsNothing pins that a
// sealed route whose hostnames the listener does not cover adds no rule,
// rather than one with no hostnames, which would match every host.
func TestProxySyncer_SealedRouteWithoutCommonHostnameAddsNothing(t *testing.T) {
	t.Parallel()

	gateway := filteredIsolationGateway(metav1.ConditionFalse)
	syncer := NewProxySyncer("cluster.local", "token", "", isolationClient(t, gateway), nil)

	ctx := withListenerFilterPlan(context.Background(), &listenerFilterPlan{sealed: []sealedRoute{{
		gateway: filteredGatewayKey, listeners: []gatewayv1.SectionName{"abc-foo"},
		http: isolationRoute("guarded", "abc-foo", "unrelated.example.org"),
	}}})
	cfg := syncer.buildProxyConfig(ctx, nil, nil, nil, nil, clientCertParents{}, nil)

	assert.Empty(t, cfg.Rules)
}

// TestProxySyncer_SealedRouteRanksByItsDeclaredHostname pins that a sealed
// rule carries the hostname its route declared, so it ranks as that route
// would once accepted and never ahead of a route declaring the served
// hostname exactly.
func TestProxySyncer_SealedRouteRanksByItsDeclaredHostname(t *testing.T) {
	t.Parallel()

	declared := gatewayv1.Hostname("*.foo.example.com")

	grpcRoute := grpcRouteFor("team", "guarded-grpc", "gw", "svc")
	grpcRoute.Spec.ParentRefs[0].SectionName = new(gatewayv1.SectionName("abc-foo"))
	grpcRoute.Spec.Hostnames = []gatewayv1.Hostname{declared}
	grpcRoute.Spec.Rules[0].BackendRefs[0].Port = new(gatewayv1.PortNumber(80))

	tests := []struct {
		name   string
		sealed sealedRoute
	}{
		{name: "HTTPRoute", sealed: sealedRoute{http: isolationRoute("guarded", "abc-foo", declared)}},
		{name: "GRPCRoute", sealed: sealedRoute{grpc: grpcRoute}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			gateway := filteredIsolationGateway(metav1.ConditionFalse)
			syncer := NewProxySyncer("cluster.local", "token", "", isolationClient(t, gateway), nil)

			sealed := tt.sealed
			sealed.gateway, sealed.listeners = filteredGatewayKey, []gatewayv1.SectionName{"abc-foo"}

			ctx := withListenerFilterPlan(context.Background(), &listenerFilterPlan{sealed: []sealedRoute{sealed}})
			cfg := syncer.buildProxyConfig(ctx, nil, nil, nil, nil, clientCertParents{}, nil)

			require.NotEmpty(t, cfg.Rules)

			for idx := range cfg.Rules {
				assert.Equal(t, map[string]string{"abc.foo.example.com": string(declared)}, cfg.Rules[idx].DeclaredHostnames)
			}
		})
	}
}
