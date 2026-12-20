package proxy_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
)

// serveThroughEveryWriter runs one request per response writer the proxy
// meets in production and in tests, and returns each status by writer name.
func serveThroughEveryWriter(t *testing.T, handler http.Handler, newReq func() *http.Request) map[string]int {
	t.Helper()

	statuses := make(map[string]int, len(tunnelWriterModes)+1)

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, newReq())
	statuses["httptest"] = recorder.Code

	for _, mode := range tunnelWriterModes {
		fake := mode.new()
		handler.ServeHTTP(fake, newReq())
		statuses[mode.name] = fake.Status()
	}

	return statuses
}

// TestExternalAuth_ResponseHeadersCopiedOnlyWhenListed pins the HTTPAuthConfig
// rule that an empty allowedResponseHeaders copies no header of the
// authorization answer, and a list copies only the names it holds.
func TestExternalAuth_ResponseHeadersCopiedOnlyWhenListed(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		allowList []string
		wantUser  string
	}{
		{name: "unset list", allowList: nil, wantUser: "mallory"},
		{name: "empty list", allowList: []string{}, wantUser: "mallory"},
		{name: "listed in another case", allowList: []string{"x-user"}, wantUser: "alice"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			auth := newRecordingServer(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("X-User", "alice")
				w.Header().Set("X-Groups", "admin")
				w.Header().Set("Set-Cookie", "session=from-auth")
				w.WriteHeader(http.StatusOK)
			})
			backend := newRecordingServer(t, respondStatus(http.StatusOK))

			filter := externalAuth(auth.server.URL)
			filter.ExternalAuth.AllowedResponseHeaders = tt.allowList
			handler := newHandlerWith(t, authConfig([]proxy.RouteFilter{filter}, backendRule(nil, backend.server.URL)))

			statuses := serveThroughEveryWriter(t, handler, func() *http.Request {
				req := guardedRequest(http.MethodGet, "/", nil)
				req.Header.Set("X-User", "mallory")

				return req
			})

			for writer, status := range statuses {
				assert.Equal(t, http.StatusOK, status, writer)
			}

			require.Equal(t, len(statuses), backend.count())

			for idx := range backend.count() {
				seen := backend.request(idx)
				assert.Equal(t, []string{tt.wantUser}, seen.Header.Values("X-User"))
				assert.Empty(t, seen.Header.Values("X-Groups"))
				assert.Empty(t, seen.Header.Values("Set-Cookie"))
			}
		})
	}
}

// TestExternalAuth_ConnectionNominatedHeadersAreNotCopied pins that a header
// the authorization answer's Connection header names is not copied, even
// when allowedResponseHeaders lists it.
func TestExternalAuth_ConnectionNominatedHeadersAreNotCopied(t *testing.T) {
	t.Parallel()

	auth := newRecordingServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header()["Connection"] = []string{"x-private, x-other", "X-Session"}
		w.Header().Set("X-Private", "from-auth")
		w.Header().Set("X-Session", "from-auth")
		w.Header().Set("X-User", "alice")
		w.WriteHeader(http.StatusOK)
	})
	backend := newRecordingServer(t, respondStatus(http.StatusOK))

	filter := externalAuth(auth.server.URL)
	filter.ExternalAuth.AllowedResponseHeaders = []string{"X-User", "X-PRIVATE", "x-session"}
	handler := newHandlerWith(t, authConfig([]proxy.RouteFilter{filter}, backendRule(nil, backend.server.URL)))

	statuses := serveThroughEveryWriter(t, handler, func() *http.Request {
		return guardedRequest(http.MethodGet, "/", nil)
	})

	for writer, status := range statuses {
		assert.Equal(t, http.StatusOK, status, writer)
	}

	require.Equal(t, len(statuses), backend.count())

	for idx := range backend.count() {
		seen := backend.request(idx)
		assert.Equal(t, "alice", seen.Header.Get("X-User"))
		assert.Empty(t, seen.Header.Values("X-Private"))
		assert.Empty(t, seen.Header.Values("X-Session"))
	}
}

// TestExternalAuth_ControlHeaderInListFailsTheRuleClosed covers a document
// from a controller that did not reject a control header in
// allowedResponseHeaders: the rule answers 500 without calling the service
// or the backend.
func TestExternalAuth_ControlHeaderInListFailsTheRuleClosed(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"Transfer-Encoding", "expect", "HTTP2-Settings", ":authority"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			auth := newRecordingServer(t, respondStatus(http.StatusOK))
			backend := newRecordingServer(t, respondStatus(http.StatusOK))

			filter := externalAuth(auth.server.URL)
			filter.ExternalAuth.AllowedResponseHeaders = []string{"X-User", name}
			handler := newHandlerWith(t, authConfig([]proxy.RouteFilter{filter}, backendRule(nil, backend.server.URL)))

			statuses := serveThroughEveryWriter(t, handler, func() *http.Request {
				return guardedRequest(http.MethodGet, "/", nil)
			})

			for writer, status := range statuses {
				assert.Equal(t, http.StatusInternalServerError, status, writer)
			}

			assert.Zero(t, auth.count())
			assert.Zero(t, backend.count())
		})
	}
}

// TestExternalAuth_ConnectionNominationBesideCloseIsLost pins a known gap:
// when an authorization answer's Connection header also carries "close",
// Go's HTTP/1.1 client drops the whole header before the proxy sees it, so a
// listed header it nominates is copied. Gateway API v1.7.1 requires it be
// rejected; tracked as
// https://github.com/lexfrei/cloudflare-tunnel-gateway-controller/issues/1150,
// whose fix flips the assertion.
func TestExternalAuth_ConnectionNominationBesideCloseIsLost(t *testing.T) {
	t.Parallel()

	auth := newRecordingServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Connection", "x-private, close")
		w.Header().Set("X-Private", "from-auth")
		w.WriteHeader(http.StatusOK)
	})
	backend := newRecordingServer(t, respondStatus(http.StatusOK))

	filter := externalAuth(auth.server.URL)
	filter.ExternalAuth.AllowedResponseHeaders = []string{"X-Private"}
	handler := newHandlerWith(t, authConfig([]proxy.RouteFilter{filter}, backendRule(nil, backend.server.URL)))

	require.Equal(t, http.StatusOK, do(handler, guardedRequest(http.MethodGet, "/", nil)).Code)
	assert.Equal(t, []string{"from-auth"}, backend.request(0).Header.Values("X-Private"))
}
