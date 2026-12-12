package proxy_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/testnet"
)

const chainGateway = "apps/gw"

var (
	guardedListener  = proxy.Listener{Hostname: guardedHost, Port: 80, Scheme: "http"}
	wildcardListener = proxy.Listener{Hostname: "*.example.com", Port: 80, Scheme: "http"}
)

// guardedRule is a rule attached through listener and guarded by it, shaped as
// the controller emits it: 500 unless that listener's chain allowed.
func guardedRule(listener proxy.Listener, backendURL string) proxy.RouteRule {
	rule := backendRule(nil, backendURL)
	rule.Listeners = map[string][]proxy.Listener{chainGateway: {listener}}
	rule.UnavailableStatus = http.StatusInternalServerError
	rule.Guard = &proxy.RuleGuard{Gateway: chainGateway, Listener: listener}

	return rule
}

// chainConfig puts chains on chainGateway's listeners, carries every listener
// the chains or rules name, and adds rules.
func chainConfig(chains []proxy.ListenerChain, rules ...proxy.RouteRule) *proxy.Config {
	listeners := []proxy.Listener{guardedListener, wildcardListener}

	return &proxy.Config{
		Version:          1,
		Rules:            rules,
		GatewayListeners: map[string][]proxy.Listener{chainGateway: listeners},
		ListenerChains:   map[string][]proxy.ListenerChain{chainGateway: chains},
	}
}

func chainOn(listener proxy.Listener, filters ...proxy.RouteFilter) proxy.ListenerChain {
	return proxy.ListenerChain{Listener: listener, Requests: filters}
}

func TestListenerChain_AllowServesAndDenyEnds(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name        string
		authStatus  int
		wantStatus  int
		wantBackend int
	}{
		{name: "allow", authStatus: http.StatusOK, wantStatus: http.StatusOK, wantBackend: 1},
		{name: "deny", authStatus: http.StatusForbidden, wantStatus: http.StatusForbidden},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			auth := newRecordingServer(t, respondStatus(tt.authStatus))
			backend := newRecordingServer(t, respondStatus(http.StatusOK))
			handler := newHandlerWith(t, chainConfig(
				[]proxy.ListenerChain{chainOn(guardedListener, externalAuth(auth.server.URL))},
				guardedRule(guardedListener, backend.server.URL)))

			recorder := do(handler, guardedRequest(http.MethodGet, "/", nil))

			assert.Equal(t, tt.wantStatus, recorder.Code)
			assert.Equal(t, 1, auth.count())
			assert.Equal(t, tt.wantBackend, backend.count())
		})
	}
}

// TestListenerChain_RunsBeforeRouting pins that routing sees what the chain
// set: a header the authorization answer adds selects the rule.
func TestListenerChain_RunsBeforeRouting(t *testing.T) {
	t.Parallel()

	auth := newRecordingServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-User", "alice")
		w.WriteHeader(http.StatusOK)
	})
	alice := newRecordingServer(t, respondStatus(http.StatusOK))
	anyone := newRecordingServer(t, respondStatus(http.StatusOK))

	byUser := guardedRule(guardedListener, alice.server.URL)
	byUser.Matches = []proxy.RouteMatch{{Headers: []proxy.HeaderMatch{{Type: proxy.HeaderMatchExact, Name: "X-User", Value: "alice"}}}}

	filter := externalAuth(auth.server.URL)
	filter.ExternalAuth.AllowedResponseHeaders = []string{"X-User"}

	handler := newHandlerWith(t, chainConfig([]proxy.ListenerChain{chainOn(guardedListener, filter)},
		byUser, guardedRule(guardedListener, anyone.server.URL)))

	recorder := do(handler, guardedRequest(http.MethodGet, "/", nil))

	require.Equal(t, http.StatusOK, recorder.Code)
	assert.Equal(t, 1, alice.count())
	assert.Zero(t, anyone.count())
}

func TestListenerChain_OrderIsListOrder(t *testing.T) {
	t.Parallel()

	first := newRecordingServer(t, respondStatus(http.StatusForbidden))
	second := newRecordingServer(t, respondStatus(http.StatusOK))
	backend := newRecordingServer(t, respondStatus(http.StatusOK))

	handler := newHandlerWith(t, chainConfig(
		[]proxy.ListenerChain{chainOn(guardedListener, externalAuth(first.server.URL), externalAuth(second.server.URL))},
		guardedRule(guardedListener, backend.server.URL)))

	recorder := do(handler, guardedRequest(http.MethodGet, "/", nil))

	assert.Equal(t, http.StatusForbidden, recorder.Code)
	assert.Equal(t, 1, first.count())
	assert.Zero(t, second.count())
	assert.Zero(t, backend.count())
}

// TestListenerChain_OnlyOwningListenerServicesCalled pins that a request
// reaches only the Services of the listener that owns it, plus the
// route-level filters of the one rule that matched it.
func TestListenerChain_OnlyOwningListenerServicesCalled(t *testing.T) {
	t.Parallel()

	owning := newRecordingServer(t, respondStatus(http.StatusOK))
	other := newRecordingServer(t, respondStatus(http.StatusOK))
	unmatchedRoute := newRecordingServer(t, respondStatus(http.StatusOK))
	backend := newRecordingServer(t, respondStatus(http.StatusOK))

	served := guardedRule(guardedListener, backend.server.URL)
	served.Matches = []proxy.RouteMatch{{Path: &proxy.PathMatch{Type: proxy.PathMatchPathPrefix, Value: "/app"}}}

	unmatched := guardedRule(guardedListener, backend.server.URL)
	unmatched.Matches = []proxy.RouteMatch{{Path: &proxy.PathMatch{Type: proxy.PathMatchPathPrefix, Value: "/other"}}}
	unmatched.Filters = []proxy.RouteFilter{externalAuth(unmatchedRoute.server.URL)}

	handler := newHandlerWith(t, chainConfig([]proxy.ListenerChain{
		chainOn(guardedListener, externalAuth(owning.server.URL)),
		chainOn(wildcardListener, externalAuth(other.server.URL)),
	}, served, unmatched))

	recorder := do(handler, guardedRequest(http.MethodGet, "/app", nil))

	require.Equal(t, http.StatusOK, recorder.Code)
	assert.Equal(t, 1, owning.count())
	assert.Zero(t, other.count())
	assert.Zero(t, unmatchedRoute.count())
}

// TestListenerChain_GuardAppliesOnlyToItsListener pins that a guard is
// satisfied only by its own listener's chain: a rule guarded by one listener
// answers 500 to a request another listener's chain allowed.
func TestListenerChain_GuardAppliesOnlyToItsListener(t *testing.T) {
	t.Parallel()

	auth := newRecordingServer(t, respondStatus(http.StatusOK))
	backend := newRecordingServer(t, respondStatus(http.StatusOK))

	rule := guardedRule(guardedListener, backend.server.URL)
	rule.Listeners = map[string][]proxy.Listener{chainGateway: {guardedListener, wildcardListener}}

	handler := newHandlerWith(t, chainConfig(
		[]proxy.ListenerChain{chainOn(wildcardListener, externalAuth(auth.server.URL))}, rule))

	recorder := do(handler, guardedRequestFor("other.example.com", http.MethodGet, "/"))

	assert.Equal(t, http.StatusInternalServerError, recorder.Code)
	assert.Equal(t, 1, auth.count())
	assert.Zero(t, backend.count())
}

// TestListenerChain_GuardDoesNotMaskFailClosed pins that a guarded rule whose
// own filter cannot compile still answers 500 after the chain allowed.
func TestListenerChain_GuardDoesNotMaskFailClosed(t *testing.T) {
	t.Parallel()

	auth := newRecordingServer(t, respondStatus(http.StatusOK))
	backend := newRecordingServer(t, respondStatus(http.StatusOK))

	rule := guardedRule(guardedListener, backend.server.URL)
	rule.Filters = []proxy.RouteFilter{{Type: "FilterThisProxyDoesNotKnow"}}

	handler := newHandlerWith(t, chainConfig(
		[]proxy.ListenerChain{chainOn(guardedListener, externalAuth(auth.server.URL))}, rule))

	recorder := do(handler, guardedRequest(http.MethodGet, "/", nil))

	assert.Equal(t, http.StatusInternalServerError, recorder.Code)
	assert.Zero(t, backend.count())
}

// TestListenerChain_GuardServesTheRuleStatus pins that a guarded rule answers
// with its own status once the chain allowed: served when it has none, its
// status when the controller marked it unavailable.
func TestListenerChain_GuardServesTheRuleStatus(t *testing.T) {
	t.Parallel()

	auth := newRecordingServer(t, respondStatus(http.StatusOK))
	backend := newRecordingServer(t, respondStatus(http.StatusOK))

	rule := guardedRule(guardedListener, backend.server.URL)
	rule.Guard.Status = http.StatusServiceUnavailable

	handler := newHandlerWith(t, chainConfig(
		[]proxy.ListenerChain{chainOn(guardedListener, externalAuth(auth.server.URL))}, rule))

	recorder := do(handler, guardedRequest(http.MethodGet, "/", nil))

	assert.Equal(t, http.StatusServiceUnavailable, recorder.Code)
	assert.Zero(t, backend.count())
}

// TestListenerChain_UnavailableChainAnswers500 pins that a chain marked
// unavailable, or one this proxy cannot compile, answers 500 for every
// request its listener owns, matched or not, without calling anything.
func TestListenerChain_UnavailableChainAnswers500(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name  string
		chain func(url string) proxy.ListenerChain
	}{
		{name: "marked unavailable", chain: func(url string) proxy.ListenerChain {
			chain := chainOn(guardedListener, externalAuth(url))
			chain.UnavailableStatus = http.StatusInternalServerError

			return chain
		}},
		{name: "cannot compile", chain: func(url string) proxy.ListenerChain {
			return chainOn(guardedListener, externalAuth(url), proxy.RouteFilter{Type: "FilterThisProxyDoesNotKnow"})
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			auth := newRecordingServer(t, respondStatus(http.StatusOK))
			backend := newRecordingServer(t, respondStatus(http.StatusOK))

			handler := newHandlerWith(t, chainConfig([]proxy.ListenerChain{tt.chain(auth.server.URL)},
				guardedRule(guardedListener, backend.server.URL)))

			for _, target := range []string{"/", "/nothing-matches-this"} {
				recorder := do(handler, guardedRequest(http.MethodGet, target, nil))
				assert.Equal(t, http.StatusInternalServerError, recorder.Code, target)
			}

			assert.Zero(t, auth.count())
			assert.Zero(t, backend.count())
		})
	}
}

// TestListenerChain_RunsForUnmatchedRequests pins the spec order on a listener
// with no matching rule: the chain runs, then the request gets 404.
func TestListenerChain_RunsForUnmatchedRequests(t *testing.T) {
	t.Parallel()

	auth := newRecordingServer(t, respondStatus(http.StatusOK))

	handler := newHandlerWith(t, chainConfig([]proxy.ListenerChain{chainOn(guardedListener, externalAuth(auth.server.URL))}))

	recorder := do(handler, guardedRequest(http.MethodGet, "/", nil))

	assert.Equal(t, http.StatusNotFound, recorder.Code)
	assert.Equal(t, 1, auth.count())
}

// TestListenerChain_DefensiveChecks pins that a config the proxy cannot trust
// to carry one Gateway's listeners runs no chain at all, so every guarded
// rule answers 500 and no authorization Service is called.
func TestListenerChain_DefensiveChecks(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name   string
		mutate func(cfg *proxy.Config, backendURL string)
	}{
		{name: "two Gateways carry listeners", mutate: func(cfg *proxy.Config, _ string) {
			cfg.GatewayListeners["apps/other"] = []proxy.Listener{wildcardListener}
		}},
		{name: "chains for a Gateway with no listener in the config", mutate: func(cfg *proxy.Config, _ string) {
			cfg.ListenerChains["apps/other"] = cfg.ListenerChains[chainGateway]
			delete(cfg.ListenerChains, chainGateway)
		}},
		{name: "a rule without listener data", mutate: func(cfg *proxy.Config, backendURL string) {
			cfg.Rules = append(cfg.Rules, backendRule([]string{"unrelated.example.org"}, backendURL))
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			auth := newRecordingServer(t, respondStatus(http.StatusOK))
			backend := newRecordingServer(t, respondStatus(http.StatusOK))

			cfg := chainConfig([]proxy.ListenerChain{chainOn(guardedListener, externalAuth(auth.server.URL))},
				guardedRule(guardedListener, backend.server.URL))
			tt.mutate(cfg, backend.server.URL)

			recorder := do(newHandlerWith(t, cfg), guardedRequest(http.MethodGet, "/", nil))

			assert.Equal(t, http.StatusInternalServerError, recorder.Code)
			assert.Zero(t, auth.count())
			assert.Zero(t, backend.count())
		})
	}
}

// TestListenerChain_GRPCOutcomesThroughTheTunnel covers the chain's answers to
// a gRPC call on the cloudflared writers: a denial is a trailers-only gRPC
// status, and a chain that cannot run is UNAVAILABLE.
func TestListenerChain_GRPCOutcomesThroughTheTunnel(t *testing.T) {
	t.Parallel()

	deny := newRecordingServer(t, respondStatus(http.StatusForbidden))

	unavailable := chainOn(guardedListener, externalAuth(deny.server.URL))
	unavailable.UnavailableStatus = http.StatusInternalServerError

	for _, tt := range []struct {
		name  string
		chain proxy.ListenerChain
		want  string
	}{
		{name: "denied", chain: chainOn(guardedListener, externalAuth(deny.server.URL)), want: "7"},
		{name: "cannot run", chain: unavailable, want: "14"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			handler := newHandlerWith(t, chainConfig([]proxy.ListenerChain{tt.chain},
				guardedRule(guardedListener, testnet.RefusedURL(t))))

			for _, mode := range tunnelWriterModes {
				fake := mode.new()
				req := guardedRequest(http.MethodPost, "/pkg.Svc/Get", http.NoBody)
				req.ProtoMajor, req.ProtoMinor, req.Proto = 2, 0, "HTTP/2.0"
				req.Header.Set("Content-Type", "application/grpc")

				handler.ServeHTTP(fake, req)

				assert.Equal(t, http.StatusOK, fake.Status(), mode.name)
				assert.Equal(t, tt.want, fake.Header().Get(http.TrailerPrefix+"Grpc-Status"), mode.name)
			}
		})
	}
}

func TestListenerChain_WebSocketThroughTheTunnel(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name       string
		authStatus int
	}{
		{name: "denied upgrade is not hijacked", authStatus: http.StatusForbidden},
		{name: "allowed upgrade is hijacked", authStatus: http.StatusOK},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			auth := newRecordingServer(t, respondStatus(tt.authStatus))
			backend := newWSEchoBackend(t, false)

			rule := guardedRule(guardedListener, backend.URL)
			rule.Backends[0].WebSocket = true

			handler := newHandlerWith(t, chainConfig(
				[]proxy.ListenerChain{chainOn(guardedListener, externalAuth(auth.server.URL))}, rule))
			fake := newFakeCloudflaredRespWriter()

			t.Cleanup(func() {
				_ = fake.serverSide.Close()
				_ = fake.clientSide.Close()
			})

			handlerDone := make(chan struct{})

			go func() {
				defer close(handlerDone)
				handler.ServeHTTP(fake, wsUpgradeRequest(t))
			}()

			if tt.authStatus != http.StatusOK {
				select {
				case <-handlerDone:
				case <-time.After(5 * time.Second):
					t.Fatal("a denied upgrade must return, not hold a hijacked connection")
				}

				assert.Equal(t, tt.authStatus, fake.Status())
				assert.False(t, fake.Hijacked())

				return
			}

			require.Eventually(t, fake.Hijacked, 5*time.Second, 25*time.Millisecond)
			assert.Equal(t, 1, auth.count())

			_ = fake.HijackedClient().Close()
			<-handlerDone
		})
	}
}

func TestConvertListenerChain(t *testing.T) {
	t.Parallel()

	chain := func(mutate func(*gatewayv1.HTTPExternalAuthFilter)) *gatewayv1.ListenerFilters {
		return &gatewayv1.ListenerFilters{Requests: []gatewayv1.ListenerFilter{
			{Type: gatewayv1.ListenerFilterExternalAuth, ExternalAuth: routeAuthFilter(mutate).ExternalAuth},
		}}
	}
	denyAll := func(context.Context, string, gatewayv1.BackendObjectReference) bool { return false }

	requests, ok := proxy.ConvertListenerChain(context.Background(), chain(nil), "default", "cluster.local", denyAll, nil, nil, nil)
	require.True(t, ok)
	require.Len(t, requests, 1)
	assert.Equal(t, "http://authz.default.svc.cluster.local:9000", requests[0].ExternalAuth.URL)

	for name, filters := range map[string]*gatewayv1.ListenerFilters{
		"GRPC protocol": chain(func(auth *gatewayv1.HTTPExternalAuthFilter) {
			auth.ExternalAuthProtocol = gatewayv1.HTTPRouteExternalAuthGRPCProtocol
		}),
		"cross-namespace reference without a ReferenceGrant": chain(func(auth *gatewayv1.HTTPExternalAuthFilter) {
			auth.BackendRef.Namespace = new(gatewayv1.Namespace("other"))
		}),
		"ExtensionRef": {Requests: []gatewayv1.ListenerFilter{{
			Type: gatewayv1.ListenerFilterExtensionRef, ExtensionRef: &gatewayv1.LocalObjectReference{Name: "p"},
		}}},
		// The CRD's CEL rejects this pair; a cluster with an older CRD may not.
		"ExtensionRef carrying an externalAuth": {Requests: []gatewayv1.ListenerFilter{{
			Type: gatewayv1.ListenerFilterExtensionRef, ExternalAuth: routeAuthFilter(nil).ExternalAuth,
		}}},
	} {
		_, ok := proxy.ConvertListenerChain(context.Background(), filters, "default", "cluster.local", denyAll, nil, nil, nil)
		assert.False(t, ok, name)
	}
}

// TestListenerChain_RetryDoesNotRerunChain pins that the chain runs once per
// request: a retried backend attempt happens after routing, past the chain.
func TestListenerChain_RetryDoesNotRerunChain(t *testing.T) {
	t.Parallel()

	auth := newRecordingServer(t, respondStatus(http.StatusOK))
	backend := newRecordingServer(t, respondStatus(http.StatusServiceUnavailable))

	rule := guardedRule(guardedListener, backend.server.URL)
	rule.Retry = &proxy.RouteRetry{Attempts: 2, Codes: []int{http.StatusServiceUnavailable}}

	handler := newHandlerWith(t, chainConfig([]proxy.ListenerChain{chainOn(guardedListener, externalAuth(auth.server.URL))}, rule))

	assert.Equal(t, http.StatusServiceUnavailable, do(handler, guardedRequest(http.MethodGet, "/", nil)).Code)
	assert.Equal(t, 1, auth.count())
	assert.Equal(t, 3, backend.count())
}

// TestListenerChain_MirrorAfterDecision pins that a rule's RequestMirror sends
// no copy of a request the listener's chain denied.
func TestListenerChain_MirrorAfterDecision(t *testing.T) {
	t.Parallel()

	deny := newRecordingServer(t, respondStatus(http.StatusForbidden))
	mirror := newRecordingServer(t, respondStatus(http.StatusOK))
	backend := newRecordingServer(t, respondStatus(http.StatusOK))

	rule := guardedRule(guardedListener, backend.server.URL)
	rule.Filters = []proxy.RouteFilter{{
		Type: proxy.FilterRequestMirror, RequestMirror: &proxy.MirrorConfig{BackendURL: mirror.server.URL},
	}}

	handler := newHandlerWith(t, chainConfig([]proxy.ListenerChain{chainOn(guardedListener, externalAuth(deny.server.URL))}, rule))

	assert.Equal(t, http.StatusForbidden, do(handler, guardedRequest(http.MethodGet, "/", nil)).Code)
	assert.Never(t, func() bool { return mirror.count() > 0 }, 200*time.Millisecond, 20*time.Millisecond)
	assert.Zero(t, backend.count())
}
