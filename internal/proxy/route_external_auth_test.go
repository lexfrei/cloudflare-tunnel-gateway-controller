package proxy_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
)

func routeWithAuth(filter gatewayv1.HTTPRouteFilter) []*gatewayv1.HTTPRoute {
	return []*gatewayv1.HTTPRoute{{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec: gatewayv1.HTTPRouteSpec{
			Hostnames: []gatewayv1.Hostname{"example.com"},
			Rules: []gatewayv1.HTTPRouteRule{{
				Filters:     []gatewayv1.HTTPRouteFilter{filter},
				BackendRefs: []gatewayv1.HTTPBackendRef{backendRef("web-svc", 80, 1)},
			}},
		},
	}}
}

func routeAuthFilter(mutate func(*gatewayv1.HTTPExternalAuthFilter)) gatewayv1.HTTPRouteFilter {
	auth := &gatewayv1.HTTPExternalAuthFilter{
		ExternalAuthProtocol: gatewayv1.HTTPRouteExternalAuthHTTPProtocol,
		BackendRef:           gatewayv1.BackendObjectReference{Name: "authz", Port: new(gatewayv1.PortNumber(9000))},
	}
	if mutate != nil {
		mutate(auth)
	}

	return gatewayv1.HTTPRouteFilter{Type: gatewayv1.HTTPRouteFilterExternalAuth, ExternalAuth: auth}
}

func TestConvertHTTPRoutes_ExternalAuthRuleFilter(t *testing.T) {
	t.Parallel()

	cfg := proxy.ConvertHTTPRoutes(context.Background(), routeWithAuth(routeAuthFilter(nil)), "cluster.local", nil, nil, nil, nil)

	require.Len(t, cfg.Rules, 1)
	assert.Zero(t, cfg.Rules[0].UnavailableStatus)
	assert.Empty(t, cfg.Diagnostics)
	require.Len(t, cfg.Rules[0].Filters, 1)
	assert.Equal(t, proxy.FilterExternalAuth, cfg.Rules[0].Filters[0].Type)
	assert.Equal(t, "http://authz.default.svc.cluster.local:9000", cfg.Rules[0].Filters[0].ExternalAuth.URL)
}

// TestConvertHTTPRoutes_ExternalAuthThatCannotRunFailsClosed covers every
// ExternalAuth rule filter the proxy will not run as written: the rule
// answers 500 and the route says why.
func TestConvertHTTPRoutes_ExternalAuthThatCannotRunFailsClosed(t *testing.T) {
	t.Parallel()

	denyCrossNamespace := func(context.Context, string, gatewayv1.BackendObjectReference) bool { return false }

	tests := []struct {
		name      string
		mutate    func(*gatewayv1.HTTPExternalAuthFilter)
		validator proxy.BackendRefValidator
		target    proxy.DiagnosticTarget
		reason    gatewayv1.RouteConditionReason
	}{
		{
			name: "GRPC protocol",
			mutate: func(auth *gatewayv1.HTTPExternalAuthFilter) {
				auth.ExternalAuthProtocol = gatewayv1.HTTPRouteExternalAuthGRPCProtocol
			},
			target: proxy.DiagnosticAccepted, reason: gatewayv1.RouteReasonUnsupportedValue,
		},
		{
			name: "forwarded body over the limit",
			mutate: func(auth *gatewayv1.HTTPExternalAuthFilter) {
				auth.ForwardBody = &gatewayv1.ForwardBodyConfig{MaxSize: 65537}
			},
			target: proxy.DiagnosticAccepted, reason: gatewayv1.RouteReasonUnsupportedValue,
		},
		{
			name: "control header in allowedResponseHeaders",
			mutate: func(auth *gatewayv1.HTTPExternalAuthFilter) {
				auth.HTTPAuthConfig = &gatewayv1.HTTPAuthConfig{AllowedResponseHeaders: []string{"X-User", "transfer-encoding"}}
			},
			target: proxy.DiagnosticAccepted, reason: gatewayv1.RouteReasonUnsupportedValue,
		},
		{
			name: "not a Service",
			mutate: func(auth *gatewayv1.HTTPExternalAuthFilter) {
				auth.BackendRef.Group = new(gatewayv1.Group("example.com"))
				auth.BackendRef.Kind = new(gatewayv1.Kind("Thing"))
			},
			target: proxy.DiagnosticResolvedRefs, reason: gatewayv1.RouteReasonInvalidKind,
		},
		{
			name:   "no port",
			mutate: func(auth *gatewayv1.HTTPExternalAuthFilter) { auth.BackendRef.Port = nil },
			target: proxy.DiagnosticResolvedRefs, reason: gatewayv1.RouteReasonUnsupportedValue,
		},
		{
			name: "path prefix with a dot segment",
			mutate: func(auth *gatewayv1.HTTPExternalAuthFilter) {
				auth.HTTPAuthConfig = &gatewayv1.HTTPAuthConfig{Path: "/auth/.."}
			},
			target: proxy.DiagnosticAccepted, reason: gatewayv1.RouteReasonUnsupportedValue,
		},
		{
			name: "path prefix with an encoded dot segment",
			mutate: func(auth *gatewayv1.HTTPExternalAuthFilter) {
				auth.HTTPAuthConfig = &gatewayv1.HTTPAuthConfig{Path: "/a/%2e%2e/b"}
			},
			target: proxy.DiagnosticAccepted, reason: gatewayv1.RouteReasonUnsupportedValue,
		},
		{
			name: "cross-namespace without a ReferenceGrant",
			mutate: func(auth *gatewayv1.HTTPExternalAuthFilter) {
				auth.BackendRef.Namespace = new(gatewayv1.Namespace("auth"))
			},
			validator: denyCrossNamespace,
			target:    proxy.DiagnosticResolvedRefs, reason: gatewayv1.RouteReasonRefNotPermitted,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := proxy.ConvertHTTPRoutes(context.Background(), routeWithAuth(routeAuthFilter(tt.mutate)),
				"cluster.local", tt.validator, nil, nil, nil)

			require.Len(t, cfg.Rules, 1)
			assert.Equal(t, http.StatusInternalServerError, cfg.Rules[0].UnavailableStatus)
			require.NoError(t, cfg.Validate(), "one rule's filter must not get the whole document refused")
			require.Len(t, cfg.Diagnostics, 1)
			assert.Equal(t, tt.target, cfg.Diagnostics[0].Target)
			assert.Equal(t, string(tt.reason), cfg.Diagnostics[0].Reason)
			assert.True(t, cfg.Diagnostics[0].WholeRule)
		})
	}
}

func TestConvertHTTPRoutes_ExternalAuthBackendFilterFailsClosed(t *testing.T) {
	t.Parallel()

	routes := routeWithAuth(routeAuthFilter(nil))
	rule := &routes[0].Spec.Rules[0]
	rule.BackendRefs[0].Filters = rule.Filters
	rule.Filters = nil

	cfg := proxy.ConvertHTTPRoutes(context.Background(), routes, "cluster.local", nil, nil, nil, nil)

	require.Len(t, cfg.Rules, 1)
	require.Len(t, cfg.Rules[0].Backends, 1)
	assert.Equal(t, http.StatusInternalServerError, cfg.Rules[0].Backends[0].UnavailableStatus)
}

// plainAuthConfig serves rules on app.example.com through the plain rule set.
func plainAuthConfig(rules ...proxy.RouteRule) *proxy.Config {
	return &proxy.Config{Version: 1, Rules: rules}
}

func appRequest(method, target string) *http.Request {
	return guardedRequestFor("app.example.com", method, target)
}

func guardedRequestFor(host, method, target string) *http.Request {
	req := guardedRequest(method, target, nil)
	req.Host = host

	return req
}

func TestRouteExternalAuth_AllowAndDeny(t *testing.T) {
	t.Parallel()

	allow := newRecordingServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-User", "alice")
		w.WriteHeader(http.StatusOK)
	})
	deny := newRecordingServer(t, respondStatus(http.StatusUnauthorized))
	backend := newRecordingServer(t, respondStatus(http.StatusOK))

	allowed := backendRule(nil, backend.server.URL)
	allowed.Matches = []proxy.RouteMatch{{Path: &proxy.PathMatch{Type: proxy.PathMatchPathPrefix, Value: "/open"}}}
	allowFilter := externalAuth(allow.server.URL)
	allowFilter.ExternalAuth.AllowedResponseHeaders = []string{"X-User"}
	allowed.Filters = []proxy.RouteFilter{allowFilter}

	denied := backendRule(nil, backend.server.URL)
	denied.Filters = []proxy.RouteFilter{externalAuth(deny.server.URL)}

	handler := newHandlerWith(t, plainAuthConfig(allowed, denied))

	assert.Equal(t, http.StatusOK, do(handler, appRequest(http.MethodGet, "/open")).Code)
	assert.Equal(t, "alice", backend.request(0).Header.Get("X-User"))

	assert.Equal(t, http.StatusUnauthorized, do(handler, appRequest(http.MethodGet, "/closed")).Code)
	assert.Equal(t, 1, backend.count())
}

// TestRouteExternalAuth_MirrorFollowsListOrder pins that a RequestMirror runs
// where the route lists it relative to an ExternalAuth filter: listed before
// it, the mirror receives a request the service then denies; listed after it,
// the mirror receives nothing on a denial. The backend never gets a denied
// request. Both ways run through the plain writer and the cloudflared writers.
func TestRouteExternalAuth_MirrorFollowsListOrder(t *testing.T) {
	t.Parallel()

	type writer struct {
		name  string
		serve func(handler http.Handler, req *http.Request) int
	}

	writers := make([]writer, 0, 1+len(tunnelWriterModes))
	writers = append(writers, writer{name: "plain", serve: func(handler http.Handler, req *http.Request) int { return do(handler, req).Code }})

	for _, mode := range tunnelWriterModes {
		writers = append(writers, writer{name: mode.name, serve: func(handler http.Handler, req *http.Request) int {
			fake := mode.new()
			handler.ServeHTTP(fake, req)

			return fake.Status()
		}})
	}

	for _, mirrorFirst := range []bool{true, false} {
		for _, writer := range writers {
			name := "mirror after auth/" + writer.name
			if mirrorFirst {
				name = "mirror before auth/" + writer.name
			}

			t.Run(name, func(t *testing.T) {
				t.Parallel()

				deny := newRecordingServer(t, respondStatus(http.StatusForbidden))
				mirror := newRecordingServer(t, respondStatus(http.StatusOK))
				backend := newRecordingServer(t, respondStatus(http.StatusOK))

				mirrored := proxy.RouteFilter{Type: proxy.FilterRequestMirror, RequestMirror: &proxy.MirrorConfig{BackendURL: mirror.server.URL}}
				filters := []proxy.RouteFilter{externalAuth(deny.server.URL), mirrored}

				if mirrorFirst {
					filters = []proxy.RouteFilter{mirrored, externalAuth(deny.server.URL)}
				}

				rule := backendRule(nil, backend.server.URL)
				rule.Filters = filters

				handler := newHandlerWith(t, plainAuthConfig(rule))

				assert.Equal(t, http.StatusForbidden, writer.serve(handler, appRequest(http.MethodGet, "/")))
				assert.Equal(t, 1, deny.count())
				assert.Zero(t, backend.count())

				if mirrorFirst {
					assert.Eventually(t, func() bool { return mirror.count() == 1 }, 2*time.Second, 20*time.Millisecond,
						"a mirror listed first copies the request before the decision")

					return
				}

				assert.Never(t, func() bool { return mirror.count() > 0 }, 200*time.Millisecond, 20*time.Millisecond)
			})
		}
	}
}

// TestRouteExternalAuth_FiltersOtherwiseKeepTheirOrder covers the filters
// that send nothing anywhere: a header set before the ExternalAuth filter
// reaches the service, and one set after it does not.
func TestRouteExternalAuth_FiltersOtherwiseKeepTheirOrder(t *testing.T) {
	t.Parallel()

	auth := newRecordingServer(t, respondStatus(http.StatusOK))
	backend := newRecordingServer(t, respondStatus(http.StatusOK))

	filter := externalAuth(auth.server.URL)
	filter.ExternalAuth.AllowedRequestHeaders = []string{"X-Before", "X-After"}

	setHeader := func(name string) proxy.RouteFilter {
		return proxy.RouteFilter{
			Type:                  proxy.FilterRequestHeaderModifier,
			RequestHeaderModifier: &proxy.HeaderModifier{Set: []proxy.HeaderValue{{Name: name, Value: "1"}}},
		}
	}

	rule := backendRule(nil, backend.server.URL)
	rule.Filters = []proxy.RouteFilter{setHeader("X-Before"), filter, setHeader("X-After")}

	handler := newHandlerWith(t, plainAuthConfig(rule))

	require.Equal(t, http.StatusOK, do(handler, appRequest(http.MethodGet, "/")).Code)
	assert.Equal(t, "1", auth.request(0).Header.Get("X-Before"))
	assert.Empty(t, auth.request(0).Header.Get("X-After"))
	assert.Equal(t, "1", backend.request(0).Header.Get("X-After"))
}

// TestConvertHTTPRoutes_ExternalAuthPresentsGatewayClientCert pins that the
// call to an authorization Service under a BackendTLSPolicy presents the
// parent Gateway's backend client certificate, as a backend or mirror call
// does, and that a cleartext call carries none.
func TestConvertHTTPRoutes_ExternalAuthPresentsGatewayClientCert(t *testing.T) {
	t.Parallel()

	cert := &proxy.ClientCertConfig{CertPEM: []byte("cert"), KeyPEM: []byte("key")}
	certs := func(context.Context, types.NamespacedName, types.NamespacedName, gatewayv1.Kind) *proxy.ClientCertConfig {
		return cert
	}

	for _, tt := range []struct {
		name   string
		policy *proxy.BackendTLSConfig
	}{
		{name: "under a BackendTLSPolicy", policy: &proxy.BackendTLSConfig{ServerName: "authz"}},
		{name: "cleartext"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			tlsFor := func(_ context.Context, _, name string, _ int32, _ bool) *proxy.BackendTLSConfig {
				if name == "authz" {
					return tt.policy
				}

				return nil
			}

			routes := routeWithAuth(routeAuthFilter(nil))
			routes[0].Spec.ParentRefs = []gatewayv1.ParentReference{{Name: "gw"}}

			cfg := proxy.ConvertHTTPRoutes(context.Background(), routes, "cluster.local", nil, nil, tlsFor, certs)

			require.Len(t, cfg.Rules, 1)
			require.Len(t, cfg.Rules[0].Filters, 1)
			auth := cfg.Rules[0].Filters[0].ExternalAuth

			if tt.policy == nil {
				assert.Nil(t, auth.TLS)

				return
			}

			require.NotNil(t, auth.TLS)
			assert.Equal(t, cert.CertPEM, auth.TLS.ClientCertPEM)
			assert.Equal(t, cert.KeyPEM, auth.TLS.ClientKeyPEM)
			assert.Nil(t, tt.policy.ClientCertPEM, "the resolver's policy is not mutated")
		})
	}
}

// TestRouteExternalAuth_InvalidFilterFailsOnlyItsRule pins that an
// ExternalAuth filter the proxy cannot build costs only the rule carrying
// it: the pushed document is accepted and every other rule keeps serving.
func TestRouteExternalAuth_InvalidFilterFailsOnlyItsRule(t *testing.T) {
	t.Parallel()

	backend := newRecordingServer(t, respondStatus(http.StatusOK))

	broken := backendRule([]string{"app.example.com"}, backend.server.URL)
	broken.Matches = []proxy.RouteMatch{{Path: &proxy.PathMatch{Type: proxy.PathMatchPathPrefix, Value: "/broken"}}}
	broken.Filters = []proxy.RouteFilter{{
		Type:         proxy.FilterExternalAuth,
		ExternalAuth: &proxy.ExternalAuthConfig{URL: "http://authz:9000", Path: "/auth/.."},
	}}

	cfg := plainAuthConfig(broken, backendRule([]string{"app.example.com"}, backend.server.URL))
	require.NoError(t, cfg.Validate())

	handler := newHandlerWith(t, cfg)

	assert.Equal(t, http.StatusInternalServerError, do(handler, appRequest(http.MethodGet, "/broken")).Code)
	assert.Equal(t, http.StatusOK, do(handler, appRequest(http.MethodGet, "/other")).Code)
	assert.Equal(t, 1, backend.count())
}

// TestRouteExternalAuth_TLSAppProtocolWithoutPolicyFailsClosed pins that an
// authorization Service whose port declares a TLS appProtocol, with no
// BackendTLSPolicy to verify it, is never called in cleartext: the rule fails
// closed and says why, as a backend in that state does. With a policy the call
// is made.
func TestRouteExternalAuth_TLSAppProtocolWithoutPolicyFailsClosed(t *testing.T) {
	t.Parallel()

	for _, appProtocol := range []string{"https", "HTTPS", "kubernetes.io/wss"} {
		t.Run(appProtocol, func(t *testing.T) {
			t.Parallel()

			protocols := func(_ context.Context, _, name string, _ int32) string {
				if name == "authz" {
					return appProtocol
				}

				return ""
			}

			cfg := proxy.ConvertHTTPRoutes(context.Background(), routeWithAuth(routeAuthFilter(nil)),
				"cluster.local", nil, protocols, nil, nil)

			require.Len(t, cfg.Rules, 1)

			authz := newRecordingServer(t, respondStatus(http.StatusOK))
			backend := newRecordingServer(t, respondStatus(http.StatusOK))

			for idx := range cfg.Rules[0].Filters {
				if auth := cfg.Rules[0].Filters[idx].ExternalAuth; auth != nil {
					auth.URL = authz.server.URL
				}
			}

			for idx := range cfg.Rules[0].Backends {
				cfg.Rules[0].Backends[idx].URL = backend.server.URL
			}

			req := guardedRequestFor("example.com", http.MethodGet, "/")
			req.Header.Set("Authorization", "Bearer secret")

			assert.Equal(t, http.StatusInternalServerError, do(newHandlerWith(t, cfg), req).Code)
			assert.Zero(t, authz.count(), "the client's Authorization must not reach the service in cleartext")
			assert.Zero(t, backend.count())

			assert.Equal(t, http.StatusInternalServerError, cfg.Rules[0].UnavailableStatus)
			require.Len(t, cfg.Diagnostics, 1)
			assert.Equal(t, string(gatewayv1.RouteReasonUnsupportedProtocol), cfg.Diagnostics[0].Reason)
		})
	}

	t.Run("under a BackendTLSPolicy", func(t *testing.T) {
		t.Parallel()

		protocols := func(context.Context, string, string, int32) string { return "https" }
		tlsFor := func(_ context.Context, _, name string, _ int32, _ bool) *proxy.BackendTLSConfig {
			if name == "authz" {
				return &proxy.BackendTLSConfig{ServerName: "authz"}
			}

			return nil
		}

		cfg := proxy.ConvertHTTPRoutes(context.Background(), routeWithAuth(routeAuthFilter(nil)),
			"cluster.local", nil, protocols, tlsFor, nil)

		require.Len(t, cfg.Rules, 1)
		require.Len(t, cfg.Rules[0].Filters, 1)
		require.NotNil(t, cfg.Rules[0].Filters[0].ExternalAuth.TLS)
		assert.Zero(t, cfg.Rules[0].UnavailableStatus)
	})
}
