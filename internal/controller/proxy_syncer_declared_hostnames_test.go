package controller

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
)

var declaredEpoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// declaredGateway has an exact and a wildcard listener whose hostnames
// overlap, as in the *MultipleRoutesAttachmentSameHostnameIntersection
// conformance fixtures.
func declaredGateway() *gatewayv1.Gateway {
	return allowingListenerSets(&gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "infra"},
		Spec: gatewayv1.GatewaySpec{
			Listeners: []gatewayv1.Listener{
				isolationListener("exact", "abc.example.com", gatewayv1.HTTPProtocolType),
				isolationListener("wildcard", "*.example.com", gatewayv1.HTTPProtocolType),
			},
		},
	})
}

// declaredRoute is a route answering PathPrefix "/"+path, created ageSeconds
// after declaredEpoch.
func declaredRoute(path string, ageSeconds int, section gatewayv1.SectionName, hostnames ...gatewayv1.Hostname) *gatewayv1.HTTPRoute {
	route := isolationRoute(path, section, hostnames...)
	route.Name = "r-" + path
	route.CreationTimestamp = metav1.NewTime(declaredEpoch.Add(time.Duration(ageSeconds) * time.Second))

	return route
}

// wireConfig round-trips a built config through the JSON the config API
// carries, so a field missing from the wire format cannot pass. Provenance
// stays off the wire, so it is copied over from the built config.
func wireConfig(t *testing.T, built *proxy.Config) *proxy.Config {
	t.Helper()

	payload, err := json.Marshal(built)
	require.NoError(t, err)

	cfg, err := proxy.ParseConfig(payload)
	require.NoError(t, err)

	cfg.Provenance = built.Provenance

	return cfg
}

func ruleOf(t *testing.T, cfg *proxy.Config, name string) *proxy.RouteRule {
	t.Helper()

	require.Len(t, cfg.Provenance, len(cfg.Rules))

	for idx := range cfg.Provenance {
		if cfg.Provenance[idx].Name == name {
			return &cfg.Rules[idx]
		}
	}

	require.Failf(t, "rule not found", "no rule from route %s", name)

	return nil
}

func TestProxySyncer_DeclaredHostnamePrecedence(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		routes []*gatewayv1.HTTPRoute
		host   string
		path   string
		want   string
	}{
		{
			name: "exact declared beats an older wildcard narrowed by the exact listener despite a shorter prefix",
			routes: []*gatewayv1.HTTPRoute{
				declaredRoute("path/prefix", 0, "exact", "*.example.com"),
				declaredRoute("path", 1, "exact", "abc.example.com"),
			},
			host: "abc.example.com", path: "path/prefix/longer", want: "path",
		},
		{
			name: "longer declared wildcard beats an older shorter one narrowed by the wildcard listener",
			routes: []*gatewayv1.HTTPRoute{
				declaredRoute("path/prefix", 0, "wildcard", "*.com"),
				declaredRoute("path", 1, "wildcard", "*.example.com"),
			},
			host: "xyz.example.com", path: "path/prefix/longer", want: "path",
		},
		{
			name: "a route declaring no hostnames loses to one declaring a covering wildcard",
			routes: []*gatewayv1.HTTPRoute{
				declaredRoute("path/prefix", 0, "exact"),
				declaredRoute("path", 1, "exact", "*.example.com"),
			},
			host: "abc.example.com", path: "path/prefix/longer", want: "path",
		},
		{
			name: "the most specific of several declared hostnames decides",
			routes: []*gatewayv1.HTTPRoute{
				declaredRoute("path/prefix", 0, "exact", "*.com", "*.example.com"),
				declaredRoute("path", 1, "exact", "*.example.com"),
			},
			host: "abc.example.com", path: "path/prefix/longer", want: "path/prefix",
		},
		{
			name: "a route on both listeners keeps its wildcard host and loses the exact one",
			routes: []*gatewayv1.HTTPRoute{
				declaredRoute("path/prefix", 0, "", "*.example.com"),
				declaredRoute("path", 1, "exact", "abc.example.com"),
			},
			host: "abc.example.com", path: "path/prefix/longer", want: "path",
		},
		{
			name: "a route on both listeners still answers the wildcard listener's hosts",
			routes: []*gatewayv1.HTTPRoute{
				declaredRoute("path/prefix", 0, "", "*.example.com"),
				declaredRoute("path", 1, "exact", "abc.example.com"),
			},
			host: "xyz.example.com", path: "path/prefix/longer", want: "path/prefix",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			syncer := NewProxySyncer("cluster.local", "token", "", isolationClient(t, declaredGateway()), nil)
			cfg := wireConfig(t, syncer.buildProxyConfig(context.Background(), tt.routes, nil, nil, nil, clientCertParents{}, nil))

			assert.Equal(t, tt.want, answeringRoute(t, cfg, tt.host, tt.path))
		})
	}
}

// TestProxySyncer_DeclaredHostnamesOnlyWhereNarrowed pins what reaches the
// wire: an entry for each served hostname narrowed from a different declared
// one, and nothing for a route the narrowing left as declared.
func TestProxySyncer_DeclaredHostnamesOnlyWhereNarrowed(t *testing.T) {
	t.Parallel()

	syncer := NewProxySyncer("cluster.local", "token", "", isolationClient(t, declaredGateway()), nil)
	cfg := wireConfig(t, syncer.buildProxyConfig(context.Background(), []*gatewayv1.HTTPRoute{
		declaredRoute("both", 0, "", "*.example.com"),
		declaredRoute("exact", 1, "exact", "abc.example.com"),
		declaredRoute("bare", 2, "exact"),
	}, nil, nil, nil, clientCertParents{}, nil))

	assert.Equal(t, map[string]string{"abc.example.com": "*.example.com"}, ruleOf(t, cfg, "r-both").DeclaredHostnames)
	assert.Nil(t, ruleOf(t, cfg, "r-exact").DeclaredHostnames)
	assert.Equal(t, map[string]string{"abc.example.com": ""}, ruleOf(t, cfg, "r-bare").DeclaredHostnames)
}

// TestProxySyncer_DeclaredHostnamesThroughListenerSet pins the same
// precedence for routes narrowed by a ListenerSet entry.
func TestProxySyncer_DeclaredHostnamesThroughListenerSet(t *testing.T) {
	t.Parallel()

	entry := gatewayv1.Hostname("abc.example.com")
	lsKind := gatewayv1.Kind(kindListenerSet)

	toEntry := func(route *gatewayv1.HTTPRoute) *gatewayv1.HTTPRoute {
		route.Spec.ParentRefs[0].Kind = &lsKind
		route.Spec.ParentRefs[0].Name = "ls"

		return route
	}

	syncer := NewProxySyncer("cluster.local", "token", "",
		isolationClient(t, isolationGateway(), listenerSetUnder("ls", "gw", &entry)), nil)
	cfg := wireConfig(t, syncer.buildProxyConfig(context.Background(), []*gatewayv1.HTTPRoute{
		toEntry(declaredRoute("path/prefix", 0, "", "*.example.com")),
		toEntry(declaredRoute("path", 1, "", "abc.example.com")),
	}, nil, nil, nil, clientCertParents{}, nil))

	assert.Equal(t, map[string]string{"abc.example.com": "*.example.com"}, ruleOf(t, cfg, "r-path/prefix").DeclaredHostnames)
	assert.Equal(t, "path", answeringRoute(t, cfg, "abc.example.com", "path/prefix/longer"))
}

func declaredGRPCRoute(name string, ageSeconds int, section gatewayv1.SectionName, hostnames ...gatewayv1.Hostname) *gatewayv1.GRPCRoute {
	ref := parentRefsToGateways("gw")[0]
	ref.SectionName = &section
	port := gatewayv1.PortNumber(80)

	return &gatewayv1.GRPCRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "team", CreationTimestamp: metav1.NewTime(declaredEpoch.Add(time.Duration(ageSeconds) * time.Second)),
		},
		Spec: gatewayv1.GRPCRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{ref}},
			Hostnames:       hostnames,
			Rules: []gatewayv1.GRPCRouteRule{{
				BackendRefs: []gatewayv1.GRPCBackendRef{{BackendRef: gatewayv1.BackendRef{
					BackendObjectReference: gatewayv1.BackendObjectReference{Name: "svc", Port: &port},
				}}},
			}},
		},
	}
}

// TestProxySyncer_DeclaredHostnamePrecedenceGRPC replays both subtests of
// GRPCRouteMultipleRoutesAttachmentSameHostnameIntersection.
func TestProxySyncer_DeclaredHostnamePrecedenceGRPC(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		section gatewayv1.SectionName
		host    string
		older   gatewayv1.Hostname
		newer   gatewayv1.Hostname
	}{
		{name: "exact over wildcard", section: "exact", host: "abc.example.com", older: "*.example.com", newer: "abc.example.com"},
		{name: "longer wildcard over shorter", section: "wildcard", host: "xyz.example.com", older: "*.com", newer: "*.example.com"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			syncer := NewProxySyncer("cluster.local", "token", "", isolationClient(t, declaredGateway()), nil)
			cfg := wireConfig(t, syncer.buildProxyConfig(context.Background(), nil, []*gatewayv1.GRPCRoute{
				declaredGRPCRoute("older", 0, tt.section, tt.older),
				declaredGRPCRoute("newer", 1, tt.section, tt.newer),
			}, nil, nil, clientCertParents{}, nil))

			router := proxy.NewRouter()
			require.NoError(t, router.UpdateConfig(cfg))

			result := router.Route(&http.Request{
				Method: http.MethodPost, Host: tt.host, URL: &url.URL{Path: "/grpc.Echo/Echo"},
				Header: http.Header{"Content-Type": {"application/grpc"}},
			})
			require.NotNil(t, result)
			assert.Empty(t, result.Rule.DeclaredHostnames, "the newer route, declaring the more specific hostname, must answer")
			assert.NotEmpty(t, ruleOf(t, cfg, "older").DeclaredHostnames)
		})
	}
}

// TestHashProxyConfig_DeclaredHostnames pins that a change of declared
// hostname alone defeats the steady-state skip, and that a multi-entry map
// hashes the same every time (encoding/json sorts map keys).
func TestHashProxyConfig_DeclaredHostnames(t *testing.T) {
	t.Parallel()

	build := func(declared map[string]string) *proxy.Config {
		return &proxy.Config{Rules: []proxy.RouteRule{{
			Hostnames: []string{"abc.example.com", "*.a.example.com", "*.b.example.com"}, DeclaredHostnames: declared,
		}}}
	}

	narrowed := map[string]string{"abc.example.com": "*.example.com", "*.a.example.com": "*.com", "*.b.example.com": ""}
	reference := hashProxyConfig(build(narrowed))

	assert.NotEqual(t, reference, hashProxyConfig(build(nil)))
	assert.NotEqual(t, reference, hashProxyConfig(build(map[string]string{
		"abc.example.com": "*.com", "*.a.example.com": "*.com", "*.b.example.com": "",
	})))

	for range 50 {
		assert.Equal(t, reference, hashProxyConfig(build(maps.Clone(narrowed))))
	}
}

// TestSyncPartition_DeclaredHostnamesReachADedicatedPlane pins that a
// per-Gateway partition push carries the declared hostnames, and that a
// change of declared hostname alone, with the served hostnames unchanged, is
// pushed rather than skipped as steady state.
func TestSyncPartition_DeclaredHostnamesReachADedicatedPlane(t *testing.T) {
	t.Parallel()

	var (
		mu     sync.Mutex
		pushed []proxy.Config
	)

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		var cfg proxy.Config
		if req.Method == http.MethodPut && json.NewDecoder(req.Body).Decode(&cfg) == nil {
			mu.Lock()
			pushed = append(pushed, cfg)
			mu.Unlock()
		}

		writer.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	pushes := func() []proxy.Config {
		mu.Lock()
		defer mu.Unlock()

		return slices.Clone(pushed)
	}

	syncer := NewProxySyncer("cluster.local", "", "", isolationClient(t, declaredGateway()), nil)
	syncWith := func(older gatewayv1.Hostname) {
		routes := []*gatewayv1.HTTPRoute{
			declaredRoute("path/prefix", 0, "exact", older),
			declaredRoute("path", 1, "exact", "abc.example.com"),
		}

		parents := clientCertParents{}
		for _, route := range routes {
			parents.http = addGatewayKeys(parents.http, client.ObjectKeyFromObject(route).String(), isolationGatewayKey)
		}

		_, err := syncer.syncPartition(context.Background(), 0, isolationGatewayKey, "tenant-token",
			[]string{server.URL + "/config"}, routes, nil, nil, nil, parents, nil)
		require.NoError(t, err)
	}

	syncWith("*.example.com")
	require.Len(t, pushes(), 1)
	assert.Equal(t, map[string]string{"abc.example.com": "*.example.com"}, pushes()[0].Rules[0].DeclaredHostnames)

	syncWith("*.example.com")
	require.Len(t, pushes(), 1, "an unchanged config is skipped")

	syncWith("*.com")
	require.Len(t, pushes(), 2, "a changed declared hostname is pushed")
	assert.Equal(t, pushes()[0].Rules[0].Hostnames, pushes()[1].Rules[0].Hostnames)
	assert.Equal(t, map[string]string{"abc.example.com": "*.com"}, pushes()[1].Rules[0].DeclaredHostnames)
}

// TestProxySyncer_DeclaredHostnamePrecedenceAcrossGateways pins that routes
// of two Gateways on one data plane that serve the same hostname are ranked
// by their declared hostnames as well: both Gateways' listeners for the host
// have the same specificity, so both routes land in the exact bucket and
// compete there.
func TestProxySyncer_DeclaredHostnamePrecedenceAcrossGateways(t *testing.T) {
	t.Parallel()

	gw1 := allowingListenerSets(&gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gw1", Namespace: "infra"},
		Spec: gatewayv1.GatewaySpec{Listeners: []gatewayv1.Listener{
			isolationListener("exact", "abc.example.com", gatewayv1.HTTPProtocolType),
		}},
	})
	gw2 := allowingListenerSets(&gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gw2", Namespace: "infra"},
		Spec: gatewayv1.GatewaySpec{Listeners: []gatewayv1.Listener{
			isolationListener("exact", "abc.example.com", gatewayv1.HTTPProtocolType),
		}},
	})

	older := declaredRoute("path/prefix", 0, "")
	older.Spec.ParentRefs[0].Name = "gw2"
	newer := declaredRoute("path", 1, "", "abc.example.com")
	newer.Spec.ParentRefs[0].Name = "gw1"

	syncer := NewProxySyncer("cluster.local", "token", "", isolationClient(t, gw1, gw2), nil)
	cfg := wireConfig(t, syncer.buildProxyConfig(context.Background(), []*gatewayv1.HTTPRoute{older, newer},
		nil, nil, nil, clientCertParents{}, nil))

	assert.Equal(t, "path", answeringRoute(t, cfg, "abc.example.com", "path/prefix/longer"))
}
