package proxy_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
)

const conformanceGRPCService = "gateway_api_conformance.echo_basic.grpcecho.GrpcEcho"

// echoedGRPCHeaders are the request headers the conformance cases send or the
// route's filters touch; the backend reports each back as "Echo-<name>".
var echoedGRPCHeaders = []string{
	"Some-Other-Header",
	"X-Header-Set", "X-Header-Add", "X-Header-Remove",
	"X-Header-Set-1", "X-Header-Set-2",
	"X-Header-Add-1", "X-Header-Add-2",
	"X-Header-Remove-1", "X-Header-Remove-2",
}

// grpcHeaderEchoBackend answers like a unary gRPC server and reports every
// value it received for each echoedGRPCHeaders name, plus its own name.
func grpcHeaderEchoBackend(t *testing.T, name string) *httptest.Server {
	t.Helper()

	return newH2COnlyBackend(t, http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		for _, header := range echoedGRPCHeaders {
			if values := req.Header.Values(header); len(values) > 0 {
				writer.Header()["Echo-"+header] = values
			}
		}

		writer.Header().Set("X-Backend", name)
		writer.Header().Set("Content-Type", "application/grpc")
		writer.Header().Set("Trailer", "Grpc-Status")
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write([]byte{0, 0, 0, 0, 0})

		writer.Header().Set("Grpc-Status", "0")
	}))
}

func grpcHeaderFilter(modifier gatewayv1.HTTPHeaderFilter) []gatewayv1.GRPCRouteFilter {
	return []gatewayv1.GRPCRouteFilter{{
		Type:                  gatewayv1.GRPCRouteFilterRequestHeaderModifier,
		RequestHeaderModifier: &modifier,
	}}
}

func conformanceGRPCRule(method, backend string, modifier gatewayv1.HTTPHeaderFilter) gatewayv1.GRPCRouteRule {
	service := conformanceGRPCService

	return gatewayv1.GRPCRouteRule{
		Matches: []gatewayv1.GRPCRouteMatch{{Method: &gatewayv1.GRPCMethodMatch{
			Type: grpcExact(), Service: &service, Method: &method,
		}}},
		Filters:     grpcHeaderFilter(modifier),
		BackendRefs: []gatewayv1.GRPCBackendRef{grpcBackendRef(backend, 8080, 1)},
	}
}

// grpcRequestHeaderModifierRoute is the GRPCRoute of the upstream conformance
// manifest grpcroute-request-header-modifier.yaml.
func grpcRequestHeaderModifierRoute() *gatewayv1.GRPCRoute {
	return &gatewayv1.GRPCRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "grpc-request-header-modifier", Namespace: "gateway-conformance-infra"},
		Spec: gatewayv1.GRPCRouteSpec{Rules: []gatewayv1.GRPCRouteRule{
			conformanceGRPCRule("Echo", "grpc-infra-backend-v1", gatewayv1.HTTPHeaderFilter{
				Set: []gatewayv1.HTTPHeader{{Name: "X-Header-Set", Value: "set-overwrites-values"}},
			}),
			conformanceGRPCRule("Echo", "grpc-infra-backend-v1", gatewayv1.HTTPHeaderFilter{
				Add: []gatewayv1.HTTPHeader{{Name: "X-Header-Add", Value: "add-appends-values"}},
			}),
			conformanceGRPCRule("Echo", "grpc-infra-backend-v1", gatewayv1.HTTPHeaderFilter{
				Remove: []string{"X-Header-Remove"},
			}),
			conformanceGRPCRule("EchoTwo", "grpc-infra-backend-v2", gatewayv1.HTTPHeaderFilter{
				Set: []gatewayv1.HTTPHeader{
					{Name: "X-Header-Set-1", Value: "header-set-1"},
					{Name: "X-Header-Set-2", Value: "header-set-2"},
				},
				Add: []gatewayv1.HTTPHeader{
					{Name: "X-Header-Add-1", Value: "header-add-1"},
					{Name: "X-Header-Add-2", Value: "header-add-2"},
				},
				Remove: []string{"X-Header-Remove-1", "X-Header-Remove-2"},
			}),
		}},
	}
}

// newGRPCHeaderModifierHandler converts the conformance route with the real
// converter and points its two Services at local h2c backends. The handler
// honours X-Original-Host, as the conformance deployment does.
func newGRPCHeaderModifierHandler(t *testing.T) *proxy.Handler {
	t.Helper()

	backends := map[string]*httptest.Server{
		"grpc-infra-backend-v1": grpcHeaderEchoBackend(t, "grpc-infra-backend-v1"),
		"grpc-infra-backend-v2": grpcHeaderEchoBackend(t, "grpc-infra-backend-v2"),
	}

	cfg := proxy.ConvertGRPCRoutes(context.Background(),
		[]*gatewayv1.GRPCRoute{grpcRequestHeaderModifierRoute()}, "cluster.local", nil, nil, nil, nil)
	require.Len(t, cfg.Rules, 4)
	require.Empty(t, cfg.Diagnostics, "the header modifiers must not degrade the route status")

	for ruleIdx := range cfg.Rules {
		require.Len(t, cfg.Rules[ruleIdx].Backends, 1)

		backend := &cfg.Rules[ruleIdx].Backends[0]
		require.Equal(t, proxy.BackendProtocolH2C, backend.Protocol)

		for name, server := range backends {
			if strings.Contains(backend.URL, "//"+name+".") {
				backend.URL = server.URL
			}
		}

		require.True(t, strings.HasPrefix(backend.URL, "http://127.0.0.1"), "unmapped backend %q", backend.URL)
	}

	router := proxy.NewRouter()
	require.NoError(t, router.UpdateConfig(cfg))

	return proxy.NewHandler(router, proxy.WithAllowXOriginalHost(true))
}

// TestGRPCRouteRequestHeaderModifier_ConformanceCases replays every case of
// the upstream GRPCRouteRequestHeaderModifier conformance test through the
// cloudflared response writers, the way TunnelGRPCClient reaches the proxy:
// Host is the edge hostname, the test's authority rides in X-Original-Host.
//
// The suite's compareResponse checks only the gRPC status, the method, the
// namespace and the serving backend, so those are what the claim rests on. The header values
// below are what the route asks for per the spec, not the suite's expected
// metadata: the three Echo rules carry identical matches, so the first rule
// wins and its Set filter is the only one applied to an Echo call.
func TestGRPCRouteRequestHeaderModifier_ConformanceCases(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		method   string
		metadata map[string]string
		backend  string
		want     map[string][]string
	}{
		{
			name:     "set adds the header",
			method:   "Echo",
			metadata: map[string]string{"Some-Other-Header": "this-header-should-be-set"},
			backend:  "grpc-infra-backend-v1",
			want: map[string][]string{
				"Some-Other-Header": {"this-header-should-be-set"},
				"X-Header-Set":      {"set-overwrites-values"},
			},
		},
		{
			name:   "set overwrites the header",
			method: "Echo",
			metadata: map[string]string{
				"Some-Other-Header": "this-header-should-be-set",
				"X-Header-Set":      "this-value-should-be-overwritten",
			},
			backend: "grpc-infra-backend-v1",
			want: map[string][]string{
				"Some-Other-Header": {"this-header-should-be-set"},
				"X-Header-Set":      {"set-overwrites-values"},
			},
		},
		{
			name:     "add case reaches the first Echo rule",
			method:   "Echo",
			metadata: map[string]string{"Some-Other-Header": "this-header-should-be-set"},
			backend:  "grpc-infra-backend-v1",
			want: map[string][]string{
				"Some-Other-Header": {"this-header-should-be-set"},
				"X-Header-Set":      {"set-overwrites-values"},
				"X-Header-Add":      nil,
			},
		},
		{
			name:   "append case reaches the first Echo rule",
			method: "Echo",
			metadata: map[string]string{
				"Some-Other-Header": "this-header-should-be-set",
				"X-Header-Add":      "this-value-should-be-appended",
			},
			backend: "grpc-infra-backend-v1",
			want: map[string][]string{
				"X-Header-Set": {"set-overwrites-values"},
				"X-Header-Add": {"this-value-should-be-appended"},
			},
		},
		{
			name:     "remove case reaches the first Echo rule",
			method:   "Echo",
			metadata: map[string]string{"X-Header-Remove": "this-should-be-removed"},
			backend:  "grpc-infra-backend-v1",
			want: map[string][]string{
				"X-Header-Set":    {"set-overwrites-values"},
				"X-Header-Remove": {"this-should-be-removed"},
			},
		},
		{
			name:   "multiple operations",
			method: "EchoTwo",
			metadata: map[string]string{
				"X-Header-Set-2":    "set-header-2",
				"X-Header-Add-2":    "add-header-2",
				"X-Header-Remove-2": "should-be-removed-2",
				"Some-Other-Header": "another-header-val",
			},
			backend: "grpc-infra-backend-v2",
			want: map[string][]string{
				"X-Header-Set-1":    {"header-set-1"},
				"X-Header-Set-2":    {"header-set-2"},
				"X-Header-Add-1":    {"header-add-1"},
				"X-Header-Add-2":    {"add-header-2", "header-add-2"},
				"X-Header-Remove-2": nil,
				"Some-Other-Header": {"another-header-val"},
			},
		},
		{
			name:   "lowercase request header names",
			method: "EchoTwo",
			metadata: map[string]string{
				"x-header-set-1":    "original-set-1",
				"x-header-add-1":    "existing-add-1",
				"x-header-remove-1": "should-be-removed-1",
			},
			backend: "grpc-infra-backend-v2",
			want: map[string][]string{
				"X-Header-Set-1":    {"header-set-1"},
				"X-Header-Set-2":    {"header-set-2"},
				"X-Header-Add-1":    {"existing-add-1", "header-add-1"},
				"X-Header-Add-2":    {"header-add-2"},
				"X-Header-Remove-1": nil,
			},
		},
	}

	for _, mode := range tunnelWriterModes {
		handler := newGRPCHeaderModifierHandler(t)

		for _, tt := range tests {
			t.Run(mode.name+"/"+tt.name, func(t *testing.T) {
				t.Parallel()

				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
					"http://edge.example.com/"+conformanceGRPCService+"/"+tt.method, http.NoBody)
				req.ProtoMajor, req.ProtoMinor, req.Proto = 2, 0, "HTTP/2.0"
				req.Header.Set("Content-Type", "application/grpc")
				req.Header.Set("TE", "trailers")
				req.Header.Set("X-Original-Host", conformanceGRPCService)

				for name, value := range tt.metadata {
					// Both cloudflared transports build the request with
					// Header.Add, which canonicalises the lower-case HTTP/2 names.
					req.Header.Add(name, value)
				}

				fake := mode.new()
				handler.ServeHTTP(fake, req)

				require.Equal(t, http.StatusOK, fake.Status())
				assert.Equal(t, "0", fake.Header().Get("Grpc-Status"))
				assert.Equal(t, tt.backend, fake.Header().Get("X-Backend"))

				for name, want := range tt.want {
					assert.Equal(t, want, fake.Header().Values("Echo-"+name), name)
				}
			})
		}
	}
}
