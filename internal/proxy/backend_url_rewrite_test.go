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

func backendRewrite(modifier gatewayv1.HTTPPathModifier) []gatewayv1.HTTPRouteFilter {
	return []gatewayv1.HTTPRouteFilter{{
		Type:       gatewayv1.HTTPRouteFilterURLRewrite,
		URLRewrite: &gatewayv1.HTTPURLRewriteFilter{Path: &modifier},
	}}
}

func fullPathRewrite(path string) []gatewayv1.HTTPRouteFilter {
	return backendRewrite(gatewayv1.HTTPPathModifier{Type: gatewayv1.FullPathHTTPPathModifier, ReplaceFullPath: &path})
}

func prefixRewrite(prefix string) []gatewayv1.HTTPRouteFilter {
	return backendRewrite(gatewayv1.HTTPPathModifier{
		Type: gatewayv1.PrefixMatchHTTPPathModifier, ReplacePrefixMatch: &prefix,
	})
}

func rewrittenBackendRef(name string, weight int32, filters []gatewayv1.HTTPRouteFilter) gatewayv1.HTTPBackendRef {
	port := gatewayv1.PortNumber(8080)

	return gatewayv1.HTTPBackendRef{
		BackendRef: gatewayv1.BackendRef{
			BackendObjectReference: gatewayv1.BackendObjectReference{Name: gatewayv1.ObjectName(name), Port: &port},
			Weight:                 &weight,
		},
		Filters: filters,
	}
}

func prefixRule(prefix string, backends ...gatewayv1.HTTPBackendRef) gatewayv1.HTTPRouteRule {
	pathPrefix := gatewayv1.PathMatchPathPrefix

	return gatewayv1.HTTPRouteRule{
		Matches:     []gatewayv1.HTTPRouteMatch{{Path: &gatewayv1.HTTPPathMatch{Type: &pathPrefix, Value: &prefix}}},
		BackendRefs: backends,
	}
}

// newBackendRewriteHandler converts the route with the real converter and
// points every Service at a local backend named after it.
func newBackendRewriteHandler(t *testing.T, route *gatewayv1.HTTPRoute) *proxy.Handler {
	t.Helper()

	cfg := proxy.ConvertHTTPRoutes(context.Background(),
		[]*gatewayv1.HTTPRoute{route}, "cluster.local", nil, nil, nil, nil)
	require.Len(t, cfg.Rules, len(route.Spec.Rules))
	require.Empty(t, cfg.Diagnostics, "a backend-level URLRewrite must not degrade the route status")

	for ruleIdx := range cfg.Rules {
		for backendIdx := range cfg.Rules[ruleIdx].Backends {
			backend := &cfg.Rules[ruleIdx].Backends[backendIdx]
			name, _, found := strings.Cut(strings.TrimPrefix(backend.URL, "http://"), ".")
			require.True(t, found, "unexpected backend URL %q", backend.URL)

			backend.URL = newBackend(t, name).URL
		}
	}

	router := proxy.NewRouter()
	require.NoError(t, router.UpdateConfig(cfg))

	return proxy.NewHandler(router)
}

// TestHTTPRouteBackendURLRewrite_ConformanceCases replays the upstream
// HTTPRouteBackendURLRewrite conformance test (route of
// httproute-backend-url-rewrite.yaml) on both the httptest writer and the
// cloudflared response writers. The suite asserts the path the backend sees.
func TestHTTPRouteBackendURLRewrite_ConformanceCases(t *testing.T) {
	t.Parallel()

	route := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "backend-url-rewrite", Namespace: "gateway-conformance-infra"},
		Spec: gatewayv1.HTTPRouteSpec{Rules: []gatewayv1.HTTPRouteRule{
			prefixRule("/full", rewrittenBackendRef("infra-backend-v1", 1, fullPathRewrite("/rewritten-full"))),
			prefixRule("/prefix", rewrittenBackendRef("infra-backend-v1", 1, prefixRewrite("/rewritten-prefix"))),
		}},
	}

	tests := []struct {
		path string
		want string
	}{
		{path: "/full/original", want: "/rewritten-full"},
		{path: "/prefix/original", want: "/rewritten-prefix/original"},
	}

	handler := newBackendRewriteHandler(t, route)

	for _, tt := range tests {
		t.Run("httptest"+tt.path, func(t *testing.T) {
			t.Parallel()

			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, httptest.NewRequestWithContext(
				t.Context(), http.MethodGet, "http://app.example.com"+tt.path, nil))

			require.Equal(t, http.StatusOK, recorder.Code)
			assert.Equal(t, "infra-backend-v1", recorder.Header().Get("X-Backend"))
			assert.Equal(t, tt.want, recorder.Header().Get("X-Received-Path"))
		})

		for _, mode := range tunnelWriterModes {
			t.Run(mode.name+tt.path, func(t *testing.T) {
				t.Parallel()

				fake := mode.new()
				handler.ServeHTTP(fake, httptest.NewRequestWithContext(
					t.Context(), http.MethodGet, "http://app.example.com"+tt.path, nil))

				require.Equal(t, http.StatusOK, fake.Status())
				assert.Equal(t, "infra-backend-v1", fake.Header().Get("X-Backend"))
				assert.Equal(t, tt.want, fake.Header().Get("X-Received-Path"))
			})
		}
	}
}

// TestHTTPRouteBackendURLRewrite_PerWeightedBackend splits one rule across
// backends that carry different rewrites, and one that carries none. A
// backendRef's filters run if and only if the request is forwarded to that
// backend, so every response must pair a backend with its own path.
func TestHTTPRouteBackendURLRewrite_PerWeightedBackend(t *testing.T) {
	t.Parallel()

	handler := newBackendRewriteHandler(t, &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "split", Namespace: "default"},
		Spec: gatewayv1.HTTPRouteSpec{Rules: []gatewayv1.HTTPRouteRule{
			prefixRule("/split",
				rewrittenBackendRef("full", 1, fullPathRewrite("/full-only")),
				rewrittenBackendRef("prefix", 1, prefixRewrite("/moved")),
				rewrittenBackendRef("plain", 1, nil),
			),
		}},
	})

	want := map[string]string{
		"full":   "/full-only",
		"prefix": "/moved/tail",
		"plain":  "/split/tail",
	}
	seen := map[string]bool{}

	// A backend goes unpicked with probability below 3*(2/3)^90.
	for range 90 {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequestWithContext(
			t.Context(), http.MethodGet, "http://app.example.com/split/tail", nil))

		require.Equal(t, http.StatusOK, recorder.Code)

		backend := recorder.Header().Get("X-Backend")
		require.Contains(t, want, backend)
		assert.Equal(t, want[backend], recorder.Header().Get("X-Received-Path"), backend)

		seen[backend] = true
	}

	assert.Len(t, seen, len(want), "every weighted backend must be selected")
}
