package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/config"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/routebinding"
)

// serveOnce serves one request for host+path from cfg, with every
// authorization call and backend sent to local counting servers.
func serveOnce(t *testing.T, cfg *proxy.Config, host, path string, auth, backend *countingServer) int {
	t.Helper()

	for _, chains := range cfg.ListenerChains {
		for idx := range chains {
			for filterIdx := range chains[idx].Requests {
				chains[idx].Requests[filterIdx].ExternalAuth.URL = auth.URL
			}
		}
	}

	for idx := range cfg.Rules {
		for backendIdx := range cfg.Rules[idx].Backends {
			cfg.Rules[idx].Backends[backendIdx].URL = backend.URL
			cfg.Rules[idx].Backends[backendIdx].UnavailableStatus = 0
		}
	}

	router := proxy.NewRouter()
	handler := proxy.NewHandler(router)
	router.SetHandler(handler)
	require.NoError(t, router.UpdateConfig(cfg))

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+host+path, nil))

	return recorder.Code
}

// TestListenerChain_OldProxyNeverServesGuardedRules pins the rollout: a proxy
// that predates listener chains reads neither the chains nor the guards, and
// answers 500 for the guarded rule instead of serving it without the chain.
func TestListenerChain_OldProxyNeverServesGuardedRules(t *testing.T) {
	t.Parallel()

	cfg := failureModeCell{mode: listenerFilterModes()[0], competitor: competitors[0], alone: true}.build(t)
	require.NotNil(t, cfg)
	require.NotEmpty(t, cfg.ListenerChains)

	cfg.ListenerChains = nil
	for idx := range cfg.Rules {
		cfg.Rules[idx].Guard = nil
	}

	auth, backend := newCountingServer(t), newCountingServer(t)

	assert.Equal(t, http.StatusInternalServerError, serveOnce(t, cfg, "foo.example.com", "/guarded", auth, backend))
	assert.Zero(t, auth.hits.Load())
	assert.Zero(t, backend.hits.Load())
}

// flipFixture is a dedicated Gateway with a filtered listener and a route
// through it, plus what the controller programs for its plane.
type flipFixture struct {
	t        *testing.T
	client   client.WithWatch
	objects  []client.Object
	route    *gatewayv1.HTTPRoute
	catchAll *gatewayv1.HTTPRoute
}

func newFlipFixture(t *testing.T) *flipFixture {
	t.Helper()

	objects := withListenerFilters(perGatewayStatusFixtures(t), servableListenerFilters())
	hostname := gatewayv1.Hostname("app.example.com")
	objects[0].(*gatewayv1.Gateway).Spec.Listeners[0].Hostname = &hostname

	route := isolationRoute("guarded", "http")
	route.Namespace = "default"
	route.Spec.ParentRefs[0].Name = "pg-gateway"
	route.Spec.ParentRefs[0].Namespace = nil

	catchAll := isolationRoute("theirs", "")
	catchAll.Namespace = "default"
	catchAll.Spec.ParentRefs[0].Name = "pg-second"
	catchAll.Spec.ParentRefs[0].Namespace = nil
	catchAll.Spec.Rules[0].Matches[0].Path.Value = new("/")

	return &flipFixture{t: t, client: setupGatewayFakeClient(objects...), objects: objects, route: route, catchAll: catchAll}
}

func (f *flipFixture) gateway(name string) *gatewayv1.Gateway {
	f.t.Helper()

	var gateway gatewayv1.Gateway
	require.NoError(f.t, f.client.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: name}, &gateway))

	return &gateway
}

func (f *flipFixture) addSecond() {
	f.t.Helper()

	second := f.objects[0].(*gatewayv1.Gateway).DeepCopy()
	second.Name, second.ResourceVersion = "pg-second", ""
	second.Spec.Listeners[0].Filters = nil
	second.Spec.Listeners[0].Hostname = nil
	second.CreationTimestamp = metav1.Now()
	require.NoError(f.t, f.client.Create(context.Background(), second))
}

func (f *flipFixture) removeSecond() {
	f.t.Helper()
	require.NoError(f.t, f.client.Delete(context.Background(), f.gateway("pg-second")))
}

// program reconciles the filtered Gateway's status and builds its plane's
// config the way a sync does: claims decide exclusivity, the route binds or
// is sealed per the status, and a second Gateway on the tunnel adds its
// catch-all route to the same plane.
func (f *flipFixture) program() (*proxy.Config, *gatewayv1.Gateway) {
	f.t.Helper()

	reconcilePGGateway(f.t, f.client)

	gateway := f.gateway("pg-gateway")
	tunnel := &config.PerGatewayConfig{ResolvedConfig: config.ResolvedConfig{TunnelID: "550e8400-e29b-41d4-a716-446655440000"}}
	infra := &infraGateways{resolved: map[string]*infraGateway{"default/pg-gateway": {gateway: *gateway, perGateway: tunnel}}, broken: map[string]bool{}}

	routes := []*gatewayv1.HTTPRoute{}

	var second gatewayv1.Gateway
	if err := f.client.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "pg-second"}, &second); err == nil {
		infra.resolved["default/pg-second"] = &infraGateway{gateway: second, perGateway: tunnel}
		routes = append(routes, f.catchAll)
	}

	applyTunnelOwnership(infra, "12345678-1234-1234-1234-123456789abc", false, claimsFrom(infra))

	plan := &listenerFilterPlan{exclusive: infra.exclusive}
	if infra.exclusive["default/pg-gateway"] {
		plan.chainGateway = gateway
	}

	result, err := servingValidator(withListenerFilterPlan(context.Background(), plan), routebinding.NewValidator(f.client)).ValidateBinding(context.Background(), gateway,
		&routebinding.RouteInfo{Name: "guarded", Namespace: "default", Kind: routebinding.KindHTTPRoute, SectionName: f.route.Spec.ParentRefs[0].SectionName})
	require.NoError(f.t, err)

	switch {
	case result.Accepted:
		routes = append(routes, f.route)
	case len(result.NeedExclusiveTunnel) > 0 && !infra.exclusive["default/pg-gateway"]:
		plan.sealed = []sealedRoute{{gateway: "default/pg-gateway", listeners: result.NeedExclusiveTunnel, http: f.route}}
	}

	syncer := NewProxySyncer("cluster.local", "token", "", f.client, nil)

	return syncer.buildProxyConfig(withListenerFilterPlan(context.Background(), plan), routes, nil, nil, nil, clientCertParents{}, nil), gateway
}

// TestListenerChain_LosingExclusivityRefusesAndAnswers500 pins what happens
// when a second Gateway of the namespace starts using the filtered Gateway's
// tunnel: the listener is refused, and the guarded match answers 500 even
// though the second Gateway has a catch-all route for the host. Removing the
// second Gateway brings the chain back.
func TestListenerChain_LosingExclusivityRefusesAndAnswers500(t *testing.T) {
	t.Parallel()

	fixture := newFlipFixture(t)

	cfg, _ := fixture.program()
	auth, backend := newCountingServer(t), newCountingServer(t)
	require.Equal(t, http.StatusOK, serveOnce(t, cfg, "app.example.com", "/guarded", auth, backend))
	require.Equal(t, int32(1), auth.hits.Load(), "alone on its tunnel, the chain runs")

	fixture.addSecond()

	cfg, gateway := fixture.program()

	accepted := findCondition(listenerStatusNamed(t, gateway, "http").Conditions, string(gatewayv1.ListenerConditionAccepted))
	require.NotNil(t, accepted)
	assert.Equal(t, ListenerReasonFiltersRequireDedicatedTunnel, accepted.Reason)

	auth, backend = newCountingServer(t), newCountingServer(t)
	assert.Equal(t, http.StatusInternalServerError, serveOnce(t, cfg, "app.example.com", "/guarded", auth, backend))
	assert.Zero(t, auth.hits.Load())
	assert.Zero(t, backend.hits.Load(), "the second Gateway's catch-all never gets the guarded request")

	fixture.removeSecond()

	cfg, _ = fixture.program()
	auth, backend = newCountingServer(t), newCountingServer(t)
	assert.Equal(t, http.StatusOK, serveOnce(t, cfg, "app.example.com", "/guarded", auth, backend))
	assert.Equal(t, int32(1), auth.hits.Load())
}
