package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestExternalAuthAdmit_SkipsOwnedHeaders lists, independently of the
// production table, every header an allowing answer must not set on the
// request: the ones the proxy sets or trusts, and the ones that frame a body
// or a connection.
func TestExternalAuthAdmit_SkipsOwnedHeaders(t *testing.T) {
	t.Parallel()

	owned := []string{
		"Host", "Authority",
		"X-Original-Host", "X-Original-Proto", "X-Original-Port", "X-Proxy-Host-Rewritten",
		"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto",
		"Content-Length", "Content-Type", "Content-Encoding", "Transfer-Encoding",
		"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
		"Te", "Trailer", "Upgrade",
	}

	for _, allowList := range []map[string]bool{nil, {}} {
		filter := &externalAuthFilter{allowedResponse: allowList}
		if allowList != nil {
			for _, name := range owned {
				filter.allowedResponse[name] = true
			}
		}

		answer := http.Header{"X-User": {"alice"}}
		for _, name := range owned {
			answer[name] = []string{"from-auth"}
		}

		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "http://app.example.com/", nil)
		filter.admit(req, answer)

		for _, name := range owned {
			assert.NotContains(t, req.Header.Values(name), "from-auth", name)
		}

		if allowList == nil {
			assert.Equal(t, "alice", req.Header.Get("X-User"))
		}
	}
}

// TestExternalAuthAdmit_SkipsConnectionNominatedHeaders pins that a header the
// answer's own Connection header names is not copied, even when the allow list
// names it.
func TestExternalAuthAdmit_SkipsConnectionNominatedHeaders(t *testing.T) {
	t.Parallel()

	for _, allowList := range []map[string]bool{nil, {"X-Hop": true, "X-User": true}} {
		filter := &externalAuthFilter{allowedResponse: allowList}
		answer := http.Header{
			"Connection": {"x-hop"},
			"X-Hop":      {"from-auth"},
			"X-User":     {"alice"},
		}

		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "http://app.example.com/", nil)
		filter.admit(req, answer)

		assert.Empty(t, req.Header.Values("X-Hop"))
		// An empty allow list still copies everything here; v1.7.1 asks for
		// nothing (#1149), so this nil-case assertion flips with that fix.
		assert.Equal(t, "alice", req.Header.Get("X-User"))
	}
}

// TestExternalAuth_SlowServiceTimesOut covers an authorization service that
// never answers: the call ends at the filter's timeout and denies.
func TestExternalAuth_SlowServiceTimesOut(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		select {
		case <-release:
		case <-time.After(6 * time.Second):
		}
	}))
	t.Cleanup(func() {
		close(release)
		slow.Close()
	})

	factory := func(string, BackendProtocol, *BackendTLSConfig, time.Duration) http.RoundTripper {
		return http.DefaultTransport
	}

	filter, err := newExternalAuthFilter(&ExternalAuthConfig{URL: slow.URL}, factory, 100*time.Millisecond)
	require.NoError(t, err)

	start := time.Now()
	resp := filter.ProcessRequest(httptest.NewRequestWithContext(context.Background(), http.MethodGet, "http://app.example.com/", nil))

	require.NotNil(t, resp)

	defer resp.Body.Close()

	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	assert.Less(t, time.Since(start), 5*time.Second)
}

func TestExternalAuthTimeout_IsTheMirrorBound(t *testing.T) {
	t.Parallel()

	assert.Equal(t, mirrorTimeout, externalAuthTimeout)
}

func TestValidateExternalAuth(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		cfg  *ExternalAuthConfig
		ok   bool
	}{
		{name: "plain service", cfg: &ExternalAuthConfig{URL: "http://auth.ns.svc.cluster.local:8080"}, ok: true},
		{name: "tls service with prefix", cfg: &ExternalAuthConfig{URL: "https://auth:8443", Path: "/v1/check"}, ok: true},
		{name: "missing", cfg: nil},
		{name: "other scheme", cfg: &ExternalAuthConfig{URL: "ftp://auth:21"}},
		{name: "url with path", cfg: &ExternalAuthConfig{URL: "http://auth:80/check"}},
		{name: "url with query", cfg: &ExternalAuthConfig{URL: "http://auth:80?x=1"}},
		{name: "url with credentials", cfg: &ExternalAuthConfig{URL: "http://user:pw@auth:80"}},
		{name: "dot-dot prefix", cfg: &ExternalAuthConfig{URL: "http://auth:80", Path: "/check/../admin"}},
		{name: "encoded dot-dot prefix", cfg: &ExternalAuthConfig{URL: "http://auth:80", Path: "/check/%2e%2e/admin"}},
		{name: "encoded query in prefix", cfg: &ExternalAuthConfig{URL: "http://auth:80", Path: "/check%3Fx=1"}},
		{name: "space in prefix", cfg: &ExternalAuthConfig{URL: "http://auth:80", Path: "/a b"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := validateExternalAuth(tt.cfg)
			if tt.ok {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
}

// TestExternalAuthTransportSurvivesThePrune pins that the transport an
// ExternalAuth filter borrows from the Handler's pool stays pooled after the
// prune that follows a config push.
func TestExternalAuthTransportSurvivesThePrune(t *testing.T) {
	t.Parallel()

	plain := &ExternalAuthConfig{URL: "http://rule-auth:9000"}
	tls := &ExternalAuthConfig{URL: "https://tls-auth:9443", TLS: &BackendTLSConfig{ServerName: "tls-auth"}}

	router := NewRouter()
	handler := NewHandler(router)
	router.SetHandler(handler)

	require.NoError(t, router.UpdateConfig(&Config{
		Version: 1,
		Rules: []RouteRule{{
			Backends: []BackendRef{{URL: "http://backend:80", Weight: 1}},
			Filters: []RouteFilter{
				{Type: FilterExternalAuth, ExternalAuth: plain},
				{Type: FilterExternalAuth, ExternalAuth: tls},
			},
		}},
	}))

	for _, key := range []string{
		transportKey("rule-auth:9000", BackendProtocolHTTP, nil, 0),
		transportKey("tls-auth:9443", BackendProtocolHTTP, tls.TLS, 0),
	} {
		_, pooled := handler.transports.Load(key)
		assert.True(t, pooled, key)
	}
}
