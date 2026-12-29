package controller

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
)

// The tests in this file replay the subtests of the upstream
// HTTPRouteMultipleRoutesAttachmentSameHostnameIntersection and
// GRPCRouteMultipleRoutesAttachmentSameHostnameIntersection conformance
// tests, each against a data plane that serves only that subtest's Gateway.
// The suite itself creates all of their Gateways at once with indistinct
// listeners and gives each the same address, which a shared tunnel serves as
// one merged set of listeners (see docs/gateway-api/limitations.md).

const (
	intersectionNamespace = "gateway-conformance-infra"
	intersectionBackendV1 = "infra-backend-v1"
	intersectionBackendV2 = "infra-backend-v2"
)

type intersectionRequest struct {
	path    string
	headers map[string]string
	want    string
}

type intersectionHTTPRoute struct {
	name     string
	hostname gatewayv1.Hostname
	match    *gatewayv1.HTTPRouteMatch
	backend  string
}

func intersectionGateway(listenerHostname gatewayv1.Hostname) *gatewayv1.Gateway {
	listener := isolationListener("listener", listenerHostname, gatewayv1.HTTPProtocolType)
	listener.AllowedRoutes.Namespaces.From = new(gatewayv1.NamespacesFromSame)

	return &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: intersectionNamespace},
		Spec:       gatewayv1.GatewaySpec{Listeners: []gatewayv1.Listener{listener}},
	}
}

// intersectionObjects is the Gateway of one case and the two backends.
func intersectionObjects(listenerHostname gatewayv1.Hostname) []client.Object {
	objs := make([]client.Object, 0, 3)
	objs = append(objs, intersectionGateway(listenerHostname))

	for _, name := range []string{intersectionBackendV1, intersectionBackendV2} {
		objs = append(objs, &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: intersectionNamespace},
			Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 8080}}},
		})
	}

	return objs
}

func intersectionMeta(name string, ageSeconds int) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Name: name, Namespace: intersectionNamespace,
		CreationTimestamp: metav1.NewTime(declaredEpoch.Add(time.Duration(ageSeconds) * time.Second)),
	}
}

func intersectionParent() gatewayv1.ParentReference {
	return gatewayv1.ParentReference{Name: "gw"}
}

func (spec intersectionHTTPRoute) build(ageSeconds int) *gatewayv1.HTTPRoute {
	port := gatewayv1.PortNumber(8080)
	rule := gatewayv1.HTTPRouteRule{BackendRefs: []gatewayv1.HTTPBackendRef{{BackendRef: gatewayv1.BackendRef{
		BackendObjectReference: gatewayv1.BackendObjectReference{Name: gatewayv1.ObjectName(spec.backend), Port: &port},
	}}}}

	if spec.match != nil {
		rule.Matches = []gatewayv1.HTTPRouteMatch{*spec.match}
	}

	return &gatewayv1.HTTPRoute{
		ObjectMeta: intersectionMeta(spec.name, ageSeconds),
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{intersectionParent()}},
			Hostnames:       []gatewayv1.Hostname{spec.hostname},
			Rules:           []gatewayv1.HTTPRouteRule{rule},
		},
	}
}

func prefixMatch(path string, headers ...gatewayv1.HTTPHeaderMatch) *gatewayv1.HTTPRouteMatch {
	return &gatewayv1.HTTPRouteMatch{
		Path:    &gatewayv1.HTTPPathMatch{Type: new(gatewayv1.PathMatchPathPrefix), Value: new(path)},
		Headers: headers,
	}
}

func exactHeader(name, value string) gatewayv1.HTTPHeaderMatch {
	return gatewayv1.HTTPHeaderMatch{Type: new(gatewayv1.HeaderMatchExact), Name: gatewayv1.HTTPHeaderName(name), Value: value}
}

// answeringBackend routes req through cfg and returns the Service name of the
// selected backend, or "" when nothing answers.
func answeringBackend(t *testing.T, cfg *proxy.Config, req *http.Request) string {
	t.Helper()

	router := proxy.NewRouter()
	require.NoError(t, router.UpdateConfig(cfg))

	result := router.Route(req)
	if result == nil {
		return ""
	}

	backendURL, err := url.Parse(result.Rule.Backends[result.BackendIdx].URL)
	require.NoError(t, err)

	name, _, _ := strings.Cut(backendURL.Hostname(), ".")

	return name
}

func TestProxySyncer_SameHostnameIntersectionHTTP(t *testing.T) {
	t.Parallel()

	headerA, headerB := exactHeader("Header-A", "A"), exactHeader("Header-B", "B")
	bothHeaders := map[string]string{"Header-A": "A", "Header-B": "B"}
	onlyB := map[string]string{"Header-B": "B"}

	tests := []struct {
		name     string
		listener gatewayv1.Hostname
		older    intersectionHTTPRoute
		newer    intersectionHTTPRoute
		requests []intersectionRequest
	}{
		{
			name:     "exact hostname match takes precedence over wildcard hostname match despite newer creation timestamp",
			listener: "abc.example.com",
			older:    intersectionHTTPRoute{name: "httproute-wc-hostname-x-older", hostname: "*.example.com", backend: intersectionBackendV1},
			newer:    intersectionHTTPRoute{name: "httproute-exact-hostname-x-newer", hostname: "abc.example.com", backend: intersectionBackendV2},
			requests: []intersectionRequest{{path: "/", want: intersectionBackendV2}},
		},
		{
			name:     "exact hostname match takes precedence despite less specific PathPrefix match",
			listener: "abc.example.com",
			older: intersectionHTTPRoute{
				name: "httproute-wc-hostname-x-path-older", hostname: "*.example.com",
				match: prefixMatch("/path/prefix"), backend: intersectionBackendV1,
			},
			newer: intersectionHTTPRoute{
				name: "httproute-exact-hostname-x-path-newer", hostname: "abc.example.com",
				match: prefixMatch("/path"), backend: intersectionBackendV2,
			},
			requests: []intersectionRequest{{path: "/path/prefix/longer", want: intersectionBackendV2}},
		},
		{
			name:     "exact hostname match passes unmatched traffic to wildcard hostname match",
			listener: "abc.example.com",
			older: intersectionHTTPRoute{
				name: "httproute-wc-hostname-x-path-header-older", hostname: "*.example.com",
				match: prefixMatch("/path/prefix", headerB), backend: intersectionBackendV1,
			},
			newer: intersectionHTTPRoute{
				name: "httproute-exact-hostname-x-path-header-newer", hostname: "abc.example.com",
				match: prefixMatch("/path", headerA), backend: intersectionBackendV2,
			},
			requests: []intersectionRequest{
				{path: "/path/prefix/longer", headers: bothHeaders, want: intersectionBackendV2},
				{path: "/path/prefix/longer", headers: onlyB, want: intersectionBackendV1},
			},
		},
		{
			name:     "more specific wildcard hostname match takes precedence despite newer creation timestamp",
			listener: "*.example.com",
			older:    intersectionHTTPRoute{name: "httproute-less-specific-wc-hostname-x-older", hostname: "*.com", backend: intersectionBackendV1},
			newer:    intersectionHTTPRoute{name: "httproute-more-specific-wc-hostname-x-newer", hostname: "*.example.com", backend: intersectionBackendV2},
			requests: []intersectionRequest{{path: "/", want: intersectionBackendV2}},
		},
		{
			name:     "more specific wildcard hostname match takes precedence despite less specific PathPrefix match",
			listener: "*.example.com",
			older: intersectionHTTPRoute{
				name: "httproute-less-specific-wc-hostname-x-path-older", hostname: "*.com",
				match: prefixMatch("/path/prefix"), backend: intersectionBackendV1,
			},
			newer: intersectionHTTPRoute{
				name: "httproute-more-specific-wc-hostname-x-path-newer", hostname: "*.example.com",
				match: prefixMatch("/path"), backend: intersectionBackendV2,
			},
			requests: []intersectionRequest{{path: "/path/prefix/longer", want: intersectionBackendV2}},
		},
		{
			name:     "more specific wildcard hostname match passes unmatched traffic to less specific wildcard hostname match",
			listener: "*.example.com",
			older: intersectionHTTPRoute{
				name: "httproute-less-specific-wc-hostname-x-path-header-older", hostname: "*.com",
				match: prefixMatch("/path/prefix", headerB), backend: intersectionBackendV1,
			},
			newer: intersectionHTTPRoute{
				name: "httproute-more-specific-wc-hostname-x-path-header-newer", hostname: "*.example.com",
				match: prefixMatch("/path", headerA), backend: intersectionBackendV2,
			},
			requests: []intersectionRequest{
				{path: "/path/prefix/longer", headers: bothHeaders, want: intersectionBackendV2},
				{path: "/path/prefix/longer", headers: onlyB, want: intersectionBackendV1},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			syncer := NewProxySyncer("cluster.local", "token", "", isolationClient(t, intersectionObjects(tt.listener)...), nil)
			cfg := wireConfig(t, syncer.buildProxyConfig(context.Background(),
				[]*gatewayv1.HTTPRoute{tt.older.build(0), tt.newer.build(1)}, nil, nil, nil, clientCertParents{}, nil))

			for _, request := range tt.requests {
				header := http.Header{}
				for name, value := range request.headers {
					header.Set(name, value)
				}

				req := &http.Request{
					Method: http.MethodGet, Host: "abc.example.com", URL: &url.URL{Path: request.path}, Header: header,
				}
				assert.Equal(t, request.want, answeringBackend(t, cfg, req), "%s %v", request.path, request.headers)
			}
		})
	}
}

func intersectionGRPCRoute(name string, ageSeconds int, hostname gatewayv1.Hostname, backend string) *gatewayv1.GRPCRoute {
	port := gatewayv1.PortNumber(8080)

	return &gatewayv1.GRPCRoute{
		ObjectMeta: intersectionMeta(name, ageSeconds),
		Spec: gatewayv1.GRPCRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{intersectionParent()}},
			Hostnames:       []gatewayv1.Hostname{hostname},
			Rules: []gatewayv1.GRPCRouteRule{{BackendRefs: []gatewayv1.GRPCBackendRef{{BackendRef: gatewayv1.BackendRef{
				BackendObjectReference: gatewayv1.BackendObjectReference{Name: gatewayv1.ObjectName(backend), Port: &port},
			}}}}},
		},
	}
}

func TestProxySyncer_SameHostnameIntersectionGRPC(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		listener gatewayv1.Hostname
		older    *gatewayv1.GRPCRoute
		newer    *gatewayv1.GRPCRoute
	}{
		{
			name:     "exact hostname match takes precedence over wildcard hostname match despite newer creation timestamp",
			listener: "abc.example.com",
			older:    intersectionGRPCRoute("grpcroute-wc-hostname-x-older", 0, "*.example.com", intersectionBackendV1),
			newer:    intersectionGRPCRoute("grpcroute-exact-hostname-x-newer", 1, "abc.example.com", intersectionBackendV2),
		},
		{
			name:     "more specific wildcard hostname match takes precedence despite newer creation timestamp",
			listener: "*.example.com",
			older:    intersectionGRPCRoute("grpcroute-less-specific-wc-hostname-x-older", 0, "*.com", intersectionBackendV1),
			newer:    intersectionGRPCRoute("grpcroute-more-specific-wc-hostname-x-newer", 1, "*.example.com", intersectionBackendV2),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			syncer := NewProxySyncer("cluster.local", "token", "", isolationClient(t, intersectionObjects(tt.listener)...), nil)
			cfg := wireConfig(t, syncer.buildProxyConfig(context.Background(), nil,
				[]*gatewayv1.GRPCRoute{tt.older, tt.newer}, nil, nil, clientCertParents{}, nil))

			req := &http.Request{
				Method: http.MethodPost, Host: "abc.example.com",
				URL:    &url.URL{Path: "/gateway_api_conformance.echo_basic.grpcecho.GrpcEcho/Echo"},
				Header: http.Header{"Content-Type": {"application/grpc"}},
			}
			assert.Equal(t, intersectionBackendV2, answeringBackend(t, cfg, req))
		})
	}
}

// TestProxySyncer_ExactHostnameBeatsEquallyLongWildcard covers what the
// upstream cases cannot: there the exact hostname is always the longer one.
// "a.example.com" and "*.example.com" have the same length, so only the
// count of non-wildcard characters ranks the exact one first.
func TestProxySyncer_ExactHostnameBeatsEquallyLongWildcard(t *testing.T) {
	t.Parallel()

	older := intersectionHTTPRoute{name: "wildcard-older", hostname: "*.example.com", backend: intersectionBackendV1}
	newer := intersectionHTTPRoute{name: "exact-newer", hostname: "a.example.com", backend: intersectionBackendV2}

	syncer := NewProxySyncer("cluster.local", "token", "", isolationClient(t, intersectionObjects("a.example.com")...), nil)
	cfg := wireConfig(t, syncer.buildProxyConfig(context.Background(),
		[]*gatewayv1.HTTPRoute{older.build(0), newer.build(1)}, nil, nil, nil, clientCertParents{}, nil))

	req := &http.Request{Method: http.MethodGet, Host: "a.example.com", URL: &url.URL{Path: "/"}, Header: http.Header{}}
	assert.Equal(t, intersectionBackendV2, answeringBackend(t, cfg, req))
}
