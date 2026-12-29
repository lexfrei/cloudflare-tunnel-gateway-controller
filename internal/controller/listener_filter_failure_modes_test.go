package controller

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayv1beta1 "sigs.k8s.io/gateway-api/apis/v1beta1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/routebinding"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/testnet"
)

var errInjectedRead = errors.New("injected read failure")

// modeClass is what a way of setting up a listener's filters comes to.
type modeClass int

const (
	// modeRuns: the chain is built and calls its Service.
	modeRuns modeClass = iota
	// modeUnsupported: the controller refuses the filters as written.
	modeUnsupported
	// modeUnbuildable: the filters are supported, the chain cannot be built.
	modeUnbuildable
	// modeUnreachable: the chain is built, its Service does not answer.
	modeUnreachable
	// modeUndecided: an input of the chain cannot be read, so no config is
	// pushed and the plane keeps the one it has.
	modeUndecided
)

type listenerFilterMode struct {
	name     string
	class    modeClass
	filters  func() *gatewayv1.ListenerFilters
	objects  []client.Object
	failures interceptor.Funcs
}

func authFiltersWith(mutate func(*gatewayv1.HTTPExternalAuthFilter)) func() *gatewayv1.ListenerFilters {
	return func() *gatewayv1.ListenerFilters {
		filters := servableListenerFilters()
		mutate(filters.Requests[0].ExternalAuth)

		return filters
	}
}

func authzService(namespace string) client.Object {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "authz", Namespace: namespace},
		Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 8080}}},
	}
}

func toOtherNamespace(auth *gatewayv1.HTTPExternalAuthFilter) {
	auth.BackendRef.Namespace = new(gatewayv1.Namespace("auth"))
}

func extensionRefListenerFilters() *gatewayv1.ListenerFilters {
	return &gatewayv1.ListenerFilters{Requests: []gatewayv1.ListenerFilter{{
		Type: gatewayv1.ListenerFilterExtensionRef, ExtensionRef: &gatewayv1.LocalObjectReference{Group: "example.com", Kind: "Plugin", Name: "p"},
	}}}
}

func listenerFilterModes() []listenerFilterMode {
	withPath := func(path string) func() *gatewayv1.ListenerFilters {
		return authFiltersWith(func(auth *gatewayv1.HTTPExternalAuthFilter) {
			auth.HTTPAuthConfig = &gatewayv1.HTTPAuthConfig{Path: path}
		})
	}
	ownService := []client.Object{authzService("infra")}

	return []listenerFilterMode{
		{name: "runs", class: modeRuns, filters: servableListenerFilters, objects: ownService},
		{name: "ExtensionRef", class: modeUnsupported, filters: extensionRefListenerFilters, objects: ownService},
		{
			name: "ExternalAuth without its configuration", class: modeUnsupported, objects: ownService,
			filters: func() *gatewayv1.ListenerFilters {
				return &gatewayv1.ListenerFilters{Requests: []gatewayv1.ListenerFilter{{Type: gatewayv1.ListenerFilterExternalAuth}}}
			},
		},
		{
			name: "GRPC protocol", class: modeUnsupported, objects: ownService,
			filters: authFiltersWith(func(auth *gatewayv1.HTTPExternalAuthFilter) {
				auth.ExternalAuthProtocol = gatewayv1.HTTPRouteExternalAuthGRPCProtocol
			}),
		},
		{
			name: "forwarded body over the limit", class: modeUnsupported, objects: ownService,
			filters: authFiltersWith(func(auth *gatewayv1.HTTPExternalAuthFilter) {
				auth.ForwardBody = &gatewayv1.ForwardBodyConfig{MaxSize: 65537}
			}),
		},
		{
			name: "control header in allowedResponseHeaders", class: modeUnsupported, objects: ownService,
			filters: authFiltersWith(func(auth *gatewayv1.HTTPExternalAuthFilter) {
				auth.HTTPAuthConfig = &gatewayv1.HTTPAuthConfig{AllowedResponseHeaders: []string{"Content-Length"}}
			}),
		},
		{
			name: "second filter unsupported", class: modeUnsupported, objects: ownService,
			filters: func() *gatewayv1.ListenerFilters {
				filters := servableListenerFilters()
				filters.Requests = append(filters.Requests, extensionRefListenerFilters().Requests...)

				return filters
			},
		},
		{
			name: "backendRef group not core", class: modeUnsupported, objects: ownService,
			filters: authFiltersWith(func(auth *gatewayv1.HTTPExternalAuthFilter) {
				auth.BackendRef.Group = new(gatewayv1.Group("example.com"))
			}),
		},
		{
			name: "backendRef kind not Service", class: modeUnsupported, objects: ownService,
			filters: authFiltersWith(func(auth *gatewayv1.HTTPExternalAuthFilter) {
				auth.BackendRef.Kind = new(gatewayv1.Kind("ConfigMap"))
			}),
		},
		{
			name: "backendRef without port", class: modeUnsupported, objects: ownService,
			filters: authFiltersWith(func(auth *gatewayv1.HTTPExternalAuthFilter) { auth.BackendRef.Port = nil }),
		},
		{name: "path prefix with a dot segment", class: modeUnsupported, filters: withPath("/check/../admin"), objects: ownService},
		{name: "path prefix with an encoded query", class: modeUnsupported, filters: withPath("/check%3Fx=1"), objects: ownService},
		{
			name: "ReferenceGrant missing or withdrawn", class: modeUnbuildable, objects: []client.Object{authzService("auth")},
			filters: authFiltersWith(toOtherNamespace),
		},
		{name: "Service missing", class: modeUnreachable, filters: servableListenerFilters},
		{
			name: "ReferenceGrants unreadable", class: modeUndecided, objects: []client.Object{authzService("auth")},
			filters: authFiltersWith(toOtherNamespace),
			failures: interceptor.Funcs{List: func(ctx context.Context, cli client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*gatewayv1beta1.ReferenceGrantList); ok {
					return errInjectedRead
				}

				return cli.List(ctx, list, opts...)
			}},
		},
		{
			name: "Service unreadable", class: modeUndecided, filters: servableListenerFilters, objects: ownService,
			failures: interceptor.Funcs{Get: func(ctx context.Context, cli client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Service); ok && key.Name == "authz" {
					return errInjectedRead
				}

				return cli.Get(ctx, key, obj, opts...)
			}},
		},
	}
}

// competitorPlane is where another Gateway offering the filtered listener's
// host sits relative to the filtered listener's Gateway.
type competitorPlane int

const (
	// noCompetitor: the filtered Gateway is alone on its tunnel.
	noCompetitor competitorPlane = iota
	// sharedPlane: both Gateways are served by the shared data plane.
	sharedPlane
	// sameTunnel: both have dedicated planes on one tunnel.
	sameTunnel
)

type competitor struct {
	name     string
	plane    competitorPlane
	hostname gatewayv1.Hostname
}

var competitors = []competitor{
	{name: "alone on its tunnel"},
	{name: "less specific listener of a Gateway on the shared plane", plane: sharedPlane, hostname: "*.example.com"},
	{name: "equally specific listener of a Gateway on the shared plane", plane: sharedPlane, hostname: "foo.example.com"},
	{name: "less specific listener of a Gateway on the same tunnel", plane: sameTunnel, hostname: "*.example.com"},
	{name: "equally specific listener of a Gateway on the same tunnel", plane: sameTunnel, hostname: "foo.example.com"},
}

type countingServer struct {
	*httptest.Server

	hits atomic.Int32
}

func newCountingServer(t *testing.T) *countingServer {
	t.Helper()

	server := &countingServer{}
	server.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		server.hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	return server
}

func failureModeClient(t *testing.T, mode listenerFilterMode, objs ...client.Object) client.Client {
	t.Helper()

	scheme := runtime.NewScheme()
	require.NoError(t, gatewayv1.Install(scheme))
	require.NoError(t, gatewayv1beta1.Install(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	for _, object := range mode.objects {
		objs = append(objs, object.DeepCopyObject().(client.Object))
	}
	objs = append(objs, &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "team"},
		Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 80}}},
	})

	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithInterceptorFuncs(mode.failures).Build()
}

// failureModeCell is one Gateway pair, its routes and what the controller
// would program for the filtered Gateway's plane.
type failureModeCell struct {
	mode       listenerFilterMode
	competitor competitor
	alone      bool
}

func (cell failureModeCell) gateways() (*gatewayv1.Gateway, *gatewayv1.Gateway) {
	guarded := isolationListener("guarded", "foo.example.com", gatewayv1.HTTPProtocolType)
	guarded.Filters = cell.mode.filters()

	filtered := isolationGateway()
	filtered.Generation = 1
	filtered.Spec.Listeners = []gatewayv1.Listener{guarded}

	if !cell.alone {
		filtered.Spec.Listeners = append(filtered.Spec.Listeners, isolationListener("wildcard", "*.example.com", gatewayv1.HTTPProtocolType))
	}

	reason, message := gatewayListenerFiltersRefusal(guarded.Filters, cell.competitor.plane == noCompetitor)
	accepted := metav1.Condition{Type: string(gatewayv1.ListenerConditionAccepted), Status: metav1.ConditionTrue, ObservedGeneration: 1}

	if reason != "" {
		accepted.Status, accepted.Reason, accepted.Message = metav1.ConditionFalse, reason, message
	}

	filtered.Status.Listeners = []gatewayv1.ListenerStatus{{Name: "guarded", Conditions: []metav1.Condition{accepted}}}

	if cell.competitor.plane == noCompetitor {
		return filtered, nil
	}

	other := isolationGateway()
	other.Name = "other"
	other.Spec.Listeners = []gatewayv1.Listener{isolationListener("theirs", cell.competitor.hostname, gatewayv1.HTTPProtocolType)}

	return filtered, other
}

// build returns the config pushed to the filtered Gateway's plane, or nil
// when an input could not be read and nothing is pushed.
func (cell failureModeCell) build(t *testing.T) *proxy.Config {
	t.Helper()

	filtered, other := cell.gateways()

	objs := []client.Object{filtered}
	routes := []*gatewayv1.HTTPRoute{}

	if other != nil {
		objs = append(objs, other)

		theirs := isolationRoute("theirs", "theirs")
		theirs.Spec.ParentRefs[0].Name = "other"
		theirs.Spec.Rules[0].Matches[0].Path.Value = new("/")
		routes = append(routes, theirs)
	}

	if !cell.alone {
		routes = append(routes, isolationRoute("wild", "wildcard"))
	}

	cli := failureModeClient(t, cell.mode, objs...)
	plan := &listenerFilterPlan{exclusive: map[string]bool{filteredGatewayKey: cell.competitor.plane == noCompetitor}}

	guardedRoute := isolationRoute("guarded", "guarded")

	result, err := servingValidator(withListenerFilterPlan(context.Background(), plan), routebinding.NewValidator(cli)).ValidateBinding(context.Background(), filtered,
		&routebinding.RouteInfo{Name: "guarded", Namespace: "team", Kind: routebinding.KindHTTPRoute, SectionName: guardedRoute.Spec.ParentRefs[0].SectionName})
	require.NoError(t, err)

	switch {
	case result.Accepted:
		routes = append(routes, guardedRoute)
	case len(result.NeedExclusiveTunnel) > 0 && cell.competitor.plane == sameTunnel:
		plan.sealed = []sealedRoute{{gateway: filteredGatewayKey, listeners: result.NeedExclusiveTunnel, http: guardedRoute}}
	}

	if cell.competitor.plane == noCompetitor {
		plan.chainGateway = filtered
	}

	syncer := NewProxySyncer("cluster.local", "token", "", cli, nil)
	ctx, readErrs := withBuildReadErrors(withListenerFilterPlan(context.Background(), plan))

	cfg := syncer.buildProxyConfig(ctx, routes, nil, nil, nil, clientCertParents{}, nil)
	if readErrs.err() != nil {
		return nil
	}

	return cfg
}

// repoint sends the config's authorization calls and backends to local
// servers: the URLs the controller builds are cluster DNS names. A mode whose
// Service does not answer gets a refused address.
func repoint(t *testing.T, cfg *proxy.Config, cell failureModeCell, auth, backendA, backendB, wild *countingServer) {
	t.Helper()

	authURL := auth.URL
	if cell.mode.class == modeUnreachable {
		authURL = testnet.RefusedURL(t)
	}

	for _, chains := range cfg.ListenerChains {
		for idx := range chains {
			for filterIdx := range chains[idx].Requests {
				if external := chains[idx].Requests[filterIdx].ExternalAuth; external != nil {
					external.URL, external.TLS = authURL, nil
				}
			}
		}
	}

	for idx := range cfg.Rules {
		url := backendA.URL

		switch {
		case cfg.Rules[idx].Listeners["infra/other"] != nil:
			url = backendB.URL
		case strings.HasSuffix(cfg.Rules[idx].Matches[0].Path.Value, "wild"):
			url = wild.URL
		}

		for backendIdx := range cfg.Rules[idx].Backends {
			cfg.Rules[idx].Backends[backendIdx].URL = url
			cfg.Rules[idx].Backends[backendIdx].UnavailableStatus = 0
		}
	}
}

// TestListenerFilterFailureModes crosses every way a listener's filters can
// be set up with where another Gateway offering the same host sits. In each
// cell it checks what the client gets for the filtered listener's route and
// that no request reaches an authorization Service or backend it must not.
func TestListenerFilterFailureModes(t *testing.T) {
	t.Parallel()

	for _, mode := range listenerFilterModes() {
		for _, rival := range competitors {
			for _, alone := range []bool{true, false} {
				cell := failureModeCell{mode: mode, competitor: rival, alone: alone}

				name := mode.name + "/" + rival.name
				if !alone {
					name += "/next to a wildcard listener"
				}

				t.Run(name, func(t *testing.T) {
					t.Parallel()

					cfg := cell.build(t)
					if mode.class == modeUndecided && rival.plane == noCompetitor {
						assert.Nil(t, cfg, "an unreadable chain input pushes no config")

						return
					}

					require.NotNil(t, cfg)

					auth, backendA, backendB, wild := newCountingServer(t), newCountingServer(t), newCountingServer(t), newCountingServer(t)
					repoint(t, cfg, cell, auth, backendA, backendB, wild)

					router := proxy.NewRouter()
					handler := proxy.NewHandler(router)
					router.SetHandler(handler)
					require.NoError(t, router.UpdateConfig(cfg))

					recorder := httptest.NewRecorder()
					handler.ServeHTTP(recorder, httptest.NewRequestWithContext(context.Background(), http.MethodGet,
						"http://foo.example.com/guarded", nil))

					assertFailureModeCell(t, cell, recorder, auth, backendA, backendB)
					assert.Zero(t, wild.hits.Load(), "the wildcard listener never answers a host the filtered listener owns")
				})
			}
		}
	}
}

func assertFailureModeCell(t *testing.T, cell failureModeCell, recorder *httptest.ResponseRecorder, auth, backendA, backendB *countingServer) {
	t.Helper()

	class, plane := cell.mode.class, cell.competitor.plane
	servable := class != modeUnsupported

	switch {
	case plane == noCompetitor && class == modeRuns:
		assert.Equal(t, http.StatusOK, recorder.Code)
		assert.Equal(t, int32(1), auth.hits.Load())
		assert.Equal(t, int32(1), backendA.hits.Load())
	case plane == noCompetitor && class == modeUnsupported:
		assert.Equal(t, http.StatusNotFound, recorder.Code, "a refused listener binds no route and keeps its host")
	case plane == noCompetitor && class == modeUnbuildable:
		assert.Equal(t, http.StatusInternalServerError, recorder.Code)
		assert.Contains(t, recorder.Body.String(), "listener filters cannot run")
	case plane == noCompetitor && class == modeUnreachable:
		assert.Equal(t, http.StatusForbidden, recorder.Code)
	case plane == sameTunnel && servable:
		assert.Equal(t, http.StatusInternalServerError, recorder.Code, "the sealed route holds its match")
		assert.Zero(t, backendB.hits.Load(), "the other Gateway's route never gets the sealed request")
	case cell.competitor.hostname == "*.example.com" && !cell.alone:
		assert.Equal(t, http.StatusNotFound, recorder.Code, "the filtered listener's exact host belongs to it across Gateways")
		assert.Zero(t, backendB.hits.Load(), "a less specific listener of another Gateway does not answer it")
	default:
		assert.Equal(t, http.StatusOK, recorder.Code, "the other Gateway serves its own listener's host")
		assert.Equal(t, int32(1), backendB.hits.Load())
	}

	if plane != noCompetitor || class != modeRuns {
		assert.Zero(t, auth.hits.Load(), "no authorization Service is called where no chain runs")
		assert.Zero(t, backendA.hits.Load(), "the filtered listener's route is never served without its chain")
	}
}
