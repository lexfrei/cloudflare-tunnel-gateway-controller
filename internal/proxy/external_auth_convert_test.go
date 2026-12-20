package proxy_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
)

func TestExternalAuthFilter(t *testing.T) {
	t.Parallel()

	policy := &proxy.BackendTLSConfig{ServerName: "authz.auth.svc"}
	tlsFor := func(_ context.Context, namespace, name string, port int32, isService bool) *proxy.BackendTLSConfig {
		if namespace == "auth" && name == "authz" && port == 8443 && isService {
			return policy
		}

		return nil
	}

	tests := []struct {
		name string
		ref  gatewayv1.BackendObjectReference
		http *gatewayv1.HTTPAuthConfig
		want proxy.ExternalAuthConfig
	}{
		{
			name: "a Service in the declaring namespace",
			ref:  gatewayv1.BackendObjectReference{Name: "authz", Port: new(gatewayv1.PortNumber(9000))},
			want: proxy.ExternalAuthConfig{URL: "http://authz.infra.svc.cluster.local:9000"},
		},
		{
			name: "a BackendTLSPolicy makes the call TLS",
			ref: gatewayv1.BackendObjectReference{
				Name: "authz", Namespace: new(gatewayv1.Namespace("auth")), Port: new(gatewayv1.PortNumber(8443)),
			},
			want: proxy.ExternalAuthConfig{URL: "https://authz.auth.svc.cluster.local:8443", TLS: policy},
		},
		{
			name: "the HTTP settings carry over",
			ref:  gatewayv1.BackendObjectReference{Name: "authz", Port: new(gatewayv1.PortNumber(9000))},
			http: &gatewayv1.HTTPAuthConfig{
				Path:                   "/check",
				AllowedRequestHeaders:  []string{"X-Tenant"},
				AllowedResponseHeaders: []string{"X-User"},
			},
			want: proxy.ExternalAuthConfig{
				URL:                    "http://authz.infra.svc.cluster.local:9000",
				Path:                   "/check",
				AllowedRequestHeaders:  []string{"X-Tenant"},
				AllowedResponseHeaders: []string{"X-User"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			filter := proxy.ExternalAuthFilter(t.Context(), &gatewayv1.HTTPExternalAuthFilter{
				ExternalAuthProtocol: gatewayv1.HTTPRouteExternalAuthHTTPProtocol,
				BackendRef:           tt.ref,
				HTTPAuthConfig:       tt.http,
			}, "infra", "cluster.local", tlsFor)

			assert.Equal(t, proxy.FilterExternalAuth, filter.Type)
			require.NotNil(t, filter.ExternalAuth)
			assert.Equal(t, tt.want, *filter.ExternalAuth)
		})
	}
}

// TestExternalAuthFilter_ForwardBody pins that a forwarded body travels as
// its own filter type, which a proxy that predates it fails closed, while a
// filter without one keeps the document an older proxy already serves.
func TestExternalAuthFilter_ForwardBody(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		forward  *gatewayv1.ForwardBodyConfig
		wantType proxy.RouteFilterType
		wantSize int64
	}{
		{wantType: proxy.FilterExternalAuth},
		{forward: &gatewayv1.ForwardBodyConfig{}, wantType: proxy.FilterExternalAuth},
		{forward: &gatewayv1.ForwardBodyConfig{MaxSize: 1024}, wantType: proxy.FilterExternalAuthForwardBody, wantSize: 1024},
	} {
		filter := proxy.ExternalAuthFilter(t.Context(), &gatewayv1.HTTPExternalAuthFilter{
			ExternalAuthProtocol: gatewayv1.HTTPRouteExternalAuthHTTPProtocol,
			BackendRef:           gatewayv1.BackendObjectReference{Name: "authz", Port: new(gatewayv1.PortNumber(9000))},
			ForwardBody:          tt.forward,
		}, "infra", "cluster.local", nil)

		assert.Equal(t, tt.wantType, filter.Type)
		require.NotNil(t, filter.ExternalAuth)
		assert.Equal(t, tt.wantSize, filter.ExternalAuth.ForwardBodyMaxSize)
	}
}
