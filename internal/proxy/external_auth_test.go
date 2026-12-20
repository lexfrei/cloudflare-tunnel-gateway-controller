package proxy_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/testnet"
)

const guardedHost = "secure.example.com"

func backendRule(hostnames []string, url string) proxy.RouteRule {
	return proxy.RouteRule{
		Hostnames: hostnames,
		Backends:  []proxy.BackendRef{{URL: url, Weight: 1}},
	}
}

func newHandlerWith(t *testing.T, cfg *proxy.Config) http.Handler {
	t.Helper()

	router := proxy.NewRouter()
	handler := proxy.NewHandler(router)
	router.SetHandler(handler)
	require.NoError(t, router.UpdateConfig(cfg))

	return handler
}

// recordingServer answers with respond and keeps every request it saw.
type recordingServer struct {
	server *httptest.Server
	mu     sync.Mutex
	seen   []*http.Request
	bodies []string
}

func newRecordingServer(t *testing.T, respond http.HandlerFunc) *recordingServer {
	t.Helper()

	rec := &recordingServer{}
	rec.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)

		rec.mu.Lock()
		rec.seen = append(rec.seen, r.Clone(r.Context()))
		rec.bodies = append(rec.bodies, string(body))
		rec.mu.Unlock()

		respond(w, r)
	}))
	t.Cleanup(rec.server.Close)

	return rec
}

func (r *recordingServer) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()

	return len(r.seen)
}

func (r *recordingServer) request(idx int) *http.Request {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.seen[idx]
}

func (r *recordingServer) body(idx int) string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.bodies[idx]
}

func respondStatus(status int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }
}

func externalAuth(url string) proxy.RouteFilter {
	return proxy.RouteFilter{
		Type:         proxy.FilterExternalAuth,
		ExternalAuth: &proxy.ExternalAuthConfig{URL: url},
	}
}

// authConfig puts chain in front of every rule's own filters and serves
// the rules on guardedHost.
func authConfig(chain []proxy.RouteFilter, rules ...proxy.RouteRule) *proxy.Config {
	for idx := range rules {
		rules[idx].Filters = append(slices.Clone(chain), rules[idx].Filters...)

		if rules[idx].Hostnames == nil {
			rules[idx].Hostnames = []string{guardedHost}
		}
	}

	return &proxy.Config{Version: 1, Rules: rules}
}

func guardedRequest(method, target string, body io.Reader) *http.Request {
	return httptest.NewRequestWithContext(context.Background(), method, "http://"+guardedHost+target, body)
}

func do(handler http.Handler, req *http.Request) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)

	return recorder
}

func TestExternalAuth_AllowForwardsWithAuthHeaders(t *testing.T) {
	t.Parallel()

	auth := newRecordingServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-User", "alice")
		w.WriteHeader(http.StatusOK)
	})
	backend := newRecordingServer(t, respondStatus(http.StatusOK))

	filter := externalAuth(auth.server.URL)
	filter.ExternalAuth.Path = "/check"
	filter.ExternalAuth.AllowedRequestHeaders = []string{"x-tenant"}
	filter.ExternalAuth.AllowedResponseHeaders = []string{"x-user"}
	handler := newHandlerWith(t, authConfig([]proxy.RouteFilter{filter},
		backendRule(nil, backend.server.URL)))

	req := guardedRequest(http.MethodPost, "/api/items?page=2", strings.NewReader("payload"))
	req.Header.Set("Authorization", "Bearer token")
	req.Header.Set("X-Tenant", "blue")
	req.Header.Set("Cookie", "session=secret")
	req.Header.Set("X-User", "mallory")

	recorder := do(handler, req)

	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, 1, auth.count())

	seen := auth.request(0)
	assert.Equal(t, http.MethodPost, seen.Method)
	assert.Equal(t, "/check/api/items", seen.URL.Path)
	assert.Equal(t, "page=2", seen.URL.RawQuery)
	assert.Equal(t, guardedHost, seen.Host)
	assert.Equal(t, "Bearer token", seen.Header.Get("Authorization"))
	assert.Equal(t, "blue", seen.Header.Get("X-Tenant"))
	assert.Empty(t, seen.Header.Get("Cookie"), "only listed headers reach the auth service")
	assert.Empty(t, seen.Header.Get("X-User"))
	assert.Empty(t, auth.body(0), "the client body is not forwarded")
	assert.Equal(t, "0", seen.Header.Get("Content-Length"))

	require.Equal(t, 1, backend.count())
	assert.Equal(t, "alice", backend.request(0).Header.Get("X-User"), "the auth answer replaces a client value")
	assert.Equal(t, "payload", backend.body(0), "the client body reaches the backend intact")
}

// TestExternalAuth_ContentLengthZeroOnBodilessMethods pins the spec's
// Content-Length: 0 on authorization requests for methods that may carry a
// body; Go never sends one for GET and HEAD.
func TestExternalAuth_ContentLengthZeroOnBodilessMethods(t *testing.T) {
	t.Parallel()

	for _, method := range []string{http.MethodDelete, http.MethodOptions, http.MethodPost} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()

			auth := newRecordingServer(t, respondStatus(http.StatusOK))
			backend := newRecordingServer(t, respondStatus(http.StatusOK))
			handler := newHandlerWith(t, authConfig([]proxy.RouteFilter{externalAuth(auth.server.URL)},
				backendRule(nil, backend.server.URL)))

			recorder := do(handler, guardedRequest(method, "/", nil))

			require.Equal(t, http.StatusOK, recorder.Code)
			require.Equal(t, 1, auth.count())
			assert.Equal(t, "0", auth.request(0).Header.Get("Content-Length"))
		})
	}
}

func TestExternalAuth_AllowedResponseHeadersLimitWhatIsCopied(t *testing.T) {
	t.Parallel()

	auth := newRecordingServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-User", "alice")
		w.Header().Set("X-Groups", "admin")
		w.WriteHeader(http.StatusOK)
	})
	backend := newRecordingServer(t, respondStatus(http.StatusOK))

	filter := externalAuth(auth.server.URL)
	filter.ExternalAuth.AllowedResponseHeaders = []string{"x-user"}
	handler := newHandlerWith(t, authConfig([]proxy.RouteFilter{filter},
		backendRule(nil, backend.server.URL)))

	require.Equal(t, http.StatusOK, do(handler, guardedRequest(http.MethodGet, "/", nil)).Code)

	assert.Equal(t, "alice", backend.request(0).Header.Get("X-User"))
	assert.Empty(t, backend.request(0).Header.Get("X-Groups"))
}

func TestExternalAuth_DenialReachesTheClient(t *testing.T) {
	t.Parallel()

	auth := newRecordingServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="app"`)
		w.Header().Set("Set-Cookie", "state=1")
		w.Header().Set("Connection", "X-Private")
		w.Header().Set("X-Private", "hop")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, "login required")
	})
	backend := newRecordingServer(t, respondStatus(http.StatusOK))
	handler := newHandlerWith(t, authConfig([]proxy.RouteFilter{externalAuth(auth.server.URL)},
		backendRule(nil, backend.server.URL)))

	recorder := do(handler, guardedRequest(http.MethodGet, "/", nil))

	assert.Equal(t, http.StatusUnauthorized, recorder.Code)
	assert.Equal(t, `Bearer realm="app"`, recorder.Header().Get("WWW-Authenticate"))
	assert.Equal(t, "state=1", recorder.Header().Get("Set-Cookie"))
	assert.Empty(t, recorder.Header().Get("X-Private"), "headers the auth response nominates as hop-by-hop stay behind")
	assert.Equal(t, "login required", recorder.Body.String())
	assert.Zero(t, backend.count())
}

func TestExternalAuth_RedirectIsADenialAndIsNotFollowed(t *testing.T) {
	t.Parallel()

	var followed atomic.Int32

	auth := newRecordingServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/login" {
			followed.Add(1)

			return
		}

		http.Redirect(w, r, "/login", http.StatusFound)
	})
	backend := newRecordingServer(t, respondStatus(http.StatusOK))
	handler := newHandlerWith(t, authConfig([]proxy.RouteFilter{externalAuth(auth.server.URL)},
		backendRule(nil, backend.server.URL)))

	recorder := do(handler, guardedRequest(http.MethodGet, "/", nil))

	assert.Equal(t, http.StatusFound, recorder.Code)
	assert.Equal(t, "/login", recorder.Header().Get("Location"))
	assert.Zero(t, followed.Load())
	assert.Zero(t, backend.count())
}

// TestExternalAuth_FailuresAnswer403 covers every answer the proxy cannot
// read as a decision: each one is a failure, and a failure denies.
func TestExternalAuth_FailuresAnswer403(t *testing.T) {
	t.Parallel()

	manyHeaders := func(w http.ResponseWriter, _ *http.Request) {
		for idx := range 200 {
			w.Header().Add("X-Many", strings.Repeat("v", idx%8+1))
		}

		w.WriteHeader(http.StatusOK)
	}

	tests := []struct {
		name    string
		respond http.HandlerFunc
		refused bool
	}{
		{name: "unreachable", refused: true},
		{name: "2xx other than 200", respond: respondStatus(http.StatusNoContent)},
		{name: "oversize body", respond: func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, strings.Repeat("x", 1<<20))
		}},
		{name: "too many headers", respond: manyHeaders},
		{name: "oversize header", respond: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Big", strings.Repeat("v", 20<<10))
			w.WriteHeader(http.StatusOK)
		}},
		{name: "connection cut mid-answer", respond: func(w http.ResponseWriter, _ *http.Request) {
			conn, buf, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}

			_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 10\r\n\r\nabc")
			_ = buf.Flush()
			_ = conn.Close()
		}},
		{name: "garbage", respond: func(w http.ResponseWriter, _ *http.Request) {
			conn, buf, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}

			_, _ = buf.WriteString("not http at all\r\n\r\n")
			_ = buf.Flush()
			_ = conn.Close()
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			authURL := testnet.RefusedURL(t)
			if !tt.refused {
				authURL = newRecordingServer(t, tt.respond).server.URL
			}

			backend := newRecordingServer(t, respondStatus(http.StatusOK))
			handler := newHandlerWith(t, authConfig([]proxy.RouteFilter{externalAuth(authURL)},
				backendRule(nil, backend.server.URL)))

			recorder := do(handler, guardedRequest(http.MethodGet, "/", nil))

			assert.Equal(t, http.StatusForbidden, recorder.Code)
			assert.Equal(t, "external authorization failed\n", recorder.Body.String())
			assert.Zero(t, backend.count())
		})
	}
}

// TestExternalAuth_ResponseCannotOverwriteProxyHeaders covers every header
// the proxy sets, trusts or frames the request with. An allowing answer
// carrying any of them leaves the request as it was, also when the filter
// lists every one of them a valid filter may list.
func TestExternalAuth_ResponseCannotOverwriteProxyHeaders(t *testing.T) {
	t.Parallel()

	// The framing and connection headers a real answer cannot carry with an
	// arbitrary value are covered by TestExternalAuthAdmit_SkipsOwnedHeaders;
	// a filter listing a control header does not build at all.
	protected := []string{
		"Host", "Authority",
		"X-Original-Host", "X-Original-Proto", "X-Original-Port", "X-Proxy-Host-Rewritten",
		"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto",
		"Content-Type", "Content-Encoding", "Proxy-Authenticate", "Proxy-Authorization",
		"Upgrade", "X-Nominated",
	}
	listable := []string{
		"X-Original-Host", "X-Original-Proto", "X-Original-Port", "X-Proxy-Host-Rewritten",
		"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto",
		"Content-Type", "Content-Encoding", "X-Nominated",
	}

	for _, allowList := range [][]string{nil, listable} {
		auth := newRecordingServer(t, func(w http.ResponseWriter, _ *http.Request) {
			for _, name := range protected {
				w.Header()[name] = []string{"from-auth"}
			}

			w.Header()["Connection"] = []string{"X-Nominated"}
			w.WriteHeader(http.StatusOK)
		})
		backend := newRecordingServer(t, respondStatus(http.StatusOK))

		filter := externalAuth(auth.server.URL)
		filter.ExternalAuth.AllowedResponseHeaders = allowList
		handler := newHandlerWith(t, authConfig([]proxy.RouteFilter{filter},
			backendRule(nil, backend.server.URL)))

		req := guardedRequest(http.MethodPost, "/", strings.NewReader("body"))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-Proto", "https")

		require.Equal(t, http.StatusOK, do(handler, req).Code)

		seen := backend.request(0)
		assert.Equal(t, guardedHost, seen.Host)
		assert.Equal(t, "application/json", seen.Header.Get("Content-Type"))
		assert.Equal(t, "https", seen.Header.Get("X-Forwarded-Proto"))
		assert.Equal(t, "body", backend.body(0))

		for _, name := range protected {
			assert.NotContains(t, seen.Header.Values(name), "from-auth", "%s must not come from the auth service", name)
		}
	}
}

func TestExternalAuth_ChainRunsInOrderAndStopsAtADenial(t *testing.T) {
	t.Parallel()

	first := newRecordingServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Step", "one")
		w.WriteHeader(http.StatusOK)
	})
	denying := newRecordingServer(t, respondStatus(http.StatusForbidden))
	never := newRecordingServer(t, respondStatus(http.StatusOK))
	backend := newRecordingServer(t, respondStatus(http.StatusOK))

	second := externalAuth(denying.server.URL)
	second.ExternalAuth.AllowedRequestHeaders = []string{"X-Step"}

	firstFilter := externalAuth(first.server.URL)
	firstFilter.ExternalAuth.AllowedResponseHeaders = []string{"X-Step"}

	handler := newHandlerWith(t, authConfig(
		[]proxy.RouteFilter{firstFilter, second, externalAuth(never.server.URL)},
		backendRule(nil, backend.server.URL)))

	recorder := do(handler, guardedRequest(http.MethodGet, "/", nil))

	assert.Equal(t, http.StatusForbidden, recorder.Code)
	require.Equal(t, 1, denying.count())
	assert.Equal(t, "one", denying.request(0).Header.Get("X-Step"), "a filter sees what the one before it set")
	assert.Zero(t, never.count())
	assert.Zero(t, backend.count())
}

// TestExternalAuth_NothingLeavesBeforeTheDecision covers the rule features
// that send the request, or a copy of it, somewhere, listed after the chain:
// none acts before the chain decided, and a denial stops all of them.
func TestExternalAuth_NothingLeavesBeforeTheDecision(t *testing.T) {
	t.Parallel()

	deny := newRecordingServer(t, respondStatus(http.StatusForbidden))
	mirror := newRecordingServer(t, respondStatus(http.StatusOK))
	backend := newRecordingServer(t, respondStatus(http.StatusServiceUnavailable))

	mirrored := backendRule(nil, backend.server.URL)
	mirrored.Matches = []proxy.RouteMatch{{Path: &proxy.PathMatch{Type: proxy.PathMatchPathPrefix, Value: "/mirror"}}}
	mirrored.Filters = []proxy.RouteFilter{{
		Type: proxy.FilterRequestMirror, RequestMirror: &proxy.MirrorConfig{BackendURL: mirror.server.URL},
	}}

	redirected := proxy.RouteRule{
		Matches: []proxy.RouteMatch{{Path: &proxy.PathMatch{Type: proxy.PathMatchPathPrefix, Value: "/redirect"}}},
		Filters: []proxy.RouteFilter{{
			Type: proxy.FilterRequestRedirect, RequestRedirect: &proxy.RedirectConfig{StatusCode: new(http.StatusFound)},
		}},
	}

	retried := backendRule(nil, backend.server.URL)
	retried.Retry = &proxy.RouteRetry{Attempts: 2, Codes: []int{http.StatusServiceUnavailable}}

	handler := newHandlerWith(t, authConfig([]proxy.RouteFilter{externalAuth(deny.server.URL)},
		mirrored, redirected, retried))

	for _, target := range []string{"/mirror", "/redirect", "/retry"} {
		recorder := do(handler, guardedRequest(http.MethodGet, target, nil))
		assert.Equal(t, http.StatusForbidden, recorder.Code, target)
		assert.Empty(t, recorder.Header().Get("Location"), target)
	}

	assert.Equal(t, 3, deny.count())
	assert.Never(t, func() bool { return mirror.count() > 0 }, 200*time.Millisecond, 20*time.Millisecond)
	assert.Zero(t, backend.count())
}

// TestExternalAuth_RetryDoesNotRerunTheChain covers a retried backend call:
// the chain decided once for the request, and retries reuse that decision.
func TestExternalAuth_RetryDoesNotRerunTheChain(t *testing.T) {
	t.Parallel()

	allow := newRecordingServer(t, respondStatus(http.StatusOK))
	backend := newRecordingServer(t, respondStatus(http.StatusServiceUnavailable))

	retried := backendRule(nil, backend.server.URL)
	retried.Retry = &proxy.RouteRetry{Attempts: 2, Codes: []int{http.StatusServiceUnavailable}}

	handler := newHandlerWith(t, authConfig([]proxy.RouteFilter{externalAuth(allow.server.URL)}, retried))

	assert.Equal(t, http.StatusServiceUnavailable, do(handler, guardedRequest(http.MethodGet, "/", nil)).Code)
	assert.Equal(t, 1, allow.count())
	assert.Equal(t, 3, backend.count())
}

func TestExternalAuth_GRPCDenialIsAGRPCStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		authURL func(t *testing.T) string
		want    string
	}{
		{name: "401 is UNAUTHENTICATED", want: "16", authURL: func(t *testing.T) string {
			t.Helper()

			return newRecordingServer(t, respondStatus(http.StatusUnauthorized)).server.URL
		}},
		{name: "403 is PERMISSION_DENIED", want: "7", authURL: func(t *testing.T) string {
			t.Helper()

			return newRecordingServer(t, respondStatus(http.StatusForbidden)).server.URL
		}},
		{name: "a failure is PERMISSION_DENIED", want: "7", authURL: func(t *testing.T) string {
			t.Helper()

			return testnet.RefusedURL(t)
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			handler := newHandlerWith(t, authConfig([]proxy.RouteFilter{externalAuth(tt.authURL(t))},
				backendRule(nil, testnet.RefusedURL(t))))

			for _, mode := range tunnelWriterModes {
				fake := mode.new()
				req := guardedRequest(http.MethodPost, "/pkg.Svc/Get", http.NoBody)
				req.ProtoMajor, req.ProtoMinor, req.Proto = 2, 0, "HTTP/2.0"
				req.Header.Set("Content-Type", "application/grpc")

				handler.ServeHTTP(fake, req)

				assert.Equal(t, http.StatusOK, fake.Status(), mode.name)
				assert.Equal(t, "application/grpc", fake.Header().Get("Content-Type"), mode.name)
				assert.Equal(t, tt.want, fake.Header().Get(http.TrailerPrefix+"Grpc-Status"), mode.name)
			}
		})
	}
}

func TestExternalAuth_AllowedGRPCCallThroughTheTunnel(t *testing.T) {
	t.Parallel()

	var proto atomic.Value

	allow := newRecordingServer(t, respondStatus(http.StatusOK))
	backend := grpcTrailerBackend(t, &proto)

	rule := backendRule(nil, backend.URL)
	rule.Backends[0].Protocol = proxy.BackendProtocolH2C

	handler := newHandlerWith(t, authConfig([]proxy.RouteFilter{externalAuth(allow.server.URL)}, rule))

	for _, mode := range tunnelWriterModes {
		fake := mode.new()
		req := guardedRequest(http.MethodPost, "/pkg.Svc/Get", http.NoBody)
		req.ProtoMajor, req.ProtoMinor, req.Proto = 2, 0, "HTTP/2.0"
		req.Header.Set("Content-Type", "application/grpc")
		req.Header.Set("TE", "trailers")

		handler.ServeHTTP(fake, req)

		assert.Equal(t, http.StatusOK, fake.Status(), mode.name)
		assert.Equal(t, "5", fake.Header().Get("Grpc-Status"), mode.name)
	}

	assert.Equal(t, len(tunnelWriterModes), allow.count())
}

func wsUpgradeRequest(t *testing.T) *http.Request {
	t.Helper()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+guardedHost+"/ws", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", rfc6455SampleWSKey)

	return req
}

func TestExternalAuth_DeniedWebSocketUpgradeIsNotHijacked(t *testing.T) {
	t.Parallel()

	deny := newRecordingServer(t, respondStatus(http.StatusForbidden))
	backend := newWSEchoBackend(t, false)

	rule := backendRule(nil, backend.URL)
	rule.Backends[0].WebSocket = true

	handler := newHandlerWith(t, authConfig([]proxy.RouteFilter{externalAuth(deny.server.URL)}, rule))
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

	select {
	case <-handlerDone:
	case <-time.After(5 * time.Second):
		_ = fake.serverSide.Close()
		_ = fake.clientSide.Close()

		t.Fatal("a denied upgrade must return, not hold a hijacked connection")
	}

	assert.Equal(t, http.StatusForbidden, fake.Status())
	assert.False(t, fake.Hijacked())

	seen := deny.request(0)
	assert.Empty(t, seen.Header.Get("Upgrade"), "the auth call is a plain request")
	assert.Empty(t, seen.Header.Get("Connection"))
}

func TestExternalAuth_AllowedWebSocketUpgradeThroughTheTunnel(t *testing.T) {
	t.Parallel()

	allow := newRecordingServer(t, respondStatus(http.StatusOK))
	backend := newWSEchoBackend(t, false)

	rule := backendRule(nil, backend.URL)
	rule.Backends[0].WebSocket = true

	handler := newHandlerWith(t, authConfig([]proxy.RouteFilter{externalAuth(allow.server.URL)}, rule))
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

	require.Eventually(t, fake.Hijacked, 5*time.Second, 25*time.Millisecond)
	assert.Equal(t, http.StatusOK, fake.Status(), "101 is written before the hijack and translated by the writer")
	assert.Equal(t, 1, allow.count())

	_ = fake.HijackedClient().Close()
	<-handlerDone
}
