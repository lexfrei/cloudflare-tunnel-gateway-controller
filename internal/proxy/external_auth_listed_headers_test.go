package proxy_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
)

// listedHeaderAnswers are allowing answers for a filter that lists X-User:
// one sets it, one leaves it out, one sets it but names it in Connection.
var listedHeaderAnswers = []struct {
	name    string
	respond http.HandlerFunc
	want    []string
}{
	{
		name: "set by the service",
		respond: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-User", "alice")
		},
		want: []string{"alice"},
	},
	{
		name:    "left out by the service",
		respond: func(http.ResponseWriter, *http.Request) {},
	},
	{
		name: "named by the answer's Connection header",
		respond: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Connection", "x-user")
			w.Header().Set("X-User", "alice")
		},
	},
}

func spoofingRequest() *http.Request {
	req := guardedRequest(http.MethodGet, "/", nil)
	req.Header["X-User"] = []string{"admin", "root"}
	req.Header.Set("X-Other", "kept")

	return req
}

// serveEveryWriter serves newReq once through each response writer the proxy
// meets and returns the status by writer name.
func serveEveryWriter(handler http.Handler, newReq func() *http.Request) map[string]int {
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, newReq())

	statuses := map[string]int{"httptest": recorder.Code}

	for _, mode := range tunnelWriterModes {
		fake := mode.new()
		handler.ServeHTTP(fake, newReq())
		statuses[mode.name] = fake.Status()
	}

	return statuses
}

func assertListedHeaderOnBackend(t *testing.T, handler http.Handler, backend *recordingServer, want []string) {
	t.Helper()

	for writer, status := range serveEveryWriter(handler, spoofingRequest) {
		assert.Equal(t, http.StatusOK, status, writer)
	}

	require.Equal(t, 1+len(tunnelWriterModes), backend.count())

	for idx := range backend.count() {
		seen := backend.request(idx)
		assert.Equal(t, want, seen.Header.Values("X-User"))
		assert.Equal(t, "kept", seen.Header.Get("X-Other"))
	}
}

// TestExternalAuth_ListedHeaderCarriesOnlyTheServiceValue pins that a header
// the filter lists reaches the backend with the service's value or not at
// all, never with the client's.
func TestExternalAuth_ListedHeaderCarriesOnlyTheServiceValue(t *testing.T) {
	t.Parallel()

	for _, tt := range listedHeaderAnswers {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			auth := newRecordingServer(t, tt.respond)
			backend := newRecordingServer(t, respondStatus(http.StatusOK))

			filter := externalAuth(auth.server.URL)
			filter.ExternalAuth.AllowedResponseHeaders = []string{"x-user"}
			handler := newHandlerWith(t, authConfig([]proxy.RouteFilter{filter}, backendRule(nil, backend.server.URL)))

			assertListedHeaderOnBackend(t, handler, backend, tt.want)
		})
	}
}

func TestListenerChain_ListedHeaderCarriesOnlyTheServiceValue(t *testing.T) {
	t.Parallel()

	for _, tt := range listedHeaderAnswers {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			auth := newRecordingServer(t, tt.respond)
			backend := newRecordingServer(t, respondStatus(http.StatusOK))

			filter := externalAuth(auth.server.URL)
			filter.ExternalAuth.AllowedResponseHeaders = []string{"X-User"}
			handler := newHandlerWith(t, chainConfig([]proxy.ListenerChain{chainOn(guardedListener, filter)},
				guardedRule(guardedListener, backend.server.URL)))

			assertListedHeaderOnBackend(t, handler, backend, tt.want)
		})
	}
}

// TestExternalAuth_ListedOwnedHeaderKeepsTheClientValue pins that a listed
// header the proxy owns is neither removed nor copied.
func TestExternalAuth_ListedOwnedHeaderKeepsTheClientValue(t *testing.T) {
	t.Parallel()

	auth := newRecordingServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
	})
	backend := newRecordingServer(t, respondStatus(http.StatusOK))

	filter := externalAuth(auth.server.URL)
	filter.ExternalAuth.AllowedResponseHeaders = []string{"Content-Type"}
	handler := newHandlerWith(t, authConfig([]proxy.RouteFilter{filter}, backendRule(nil, backend.server.URL)))

	req := guardedRequest(http.MethodPost, "/", nil)
	req.Header.Set("Content-Type", "application/json")

	require.Equal(t, http.StatusOK, do(handler, req).Code)
	assert.Equal(t, []string{"application/json"}, backend.request(0).Header.Values("Content-Type"))
}

// TestExternalAuth_ListedHeaderReachesTheServiceOnlyWhenSent pins that the
// removal concerns the backend request: the service still receives the
// client's value of a listed header exactly when allowedHeaders sends it.
func TestExternalAuth_ListedHeaderReachesTheServiceOnlyWhenSent(t *testing.T) {
	t.Parallel()

	for _, sent := range []bool{false, true} {
		t.Run(map[bool]string{false: "not sent", true: "sent"}[sent], func(t *testing.T) {
			t.Parallel()
			assertListedHeaderSentOnlyByAllowedHeaders(t, sent)
		})
	}
}

func assertListedHeaderSentOnlyByAllowedHeaders(t *testing.T, sent bool) {
	t.Helper()

	auth := newRecordingServer(t, respondStatus(http.StatusOK))
	backend := newRecordingServer(t, respondStatus(http.StatusOK))

	filter := externalAuth(auth.server.URL)
	filter.ExternalAuth.AllowedResponseHeaders = []string{"X-User"}

	if sent {
		filter.ExternalAuth.AllowedRequestHeaders = []string{"X-User"}
	}

	handler := newHandlerWith(t, authConfig([]proxy.RouteFilter{filter}, backendRule(nil, backend.server.URL)))

	require.Equal(t, http.StatusOK, do(handler, spoofingRequest()).Code)

	var want []string
	if sent {
		want = []string{"admin", "root"}
	}

	assert.Equal(t, want, auth.request(0).Header.Values("X-User"))
	assert.Empty(t, backend.request(0).Header.Values("X-User"))
}

// TestExternalAuth_FiltersAroundTheListedHeaderRunInListOrder pins that a
// RequestHeaderModifier before the filter loses to it, and one after the
// filter sets the header again, as the route's author wrote.
func TestExternalAuth_FiltersAroundTheListedHeaderRunInListOrder(t *testing.T) {
	t.Parallel()

	modifier := proxy.RouteFilter{
		Type:                  proxy.FilterRequestHeaderModifier,
		RequestHeaderModifier: &proxy.HeaderModifier{Set: []proxy.HeaderValue{{Name: "X-User", Value: "route"}}},
	}

	for _, tt := range []struct {
		name  string
		after bool
		want  []string
	}{
		{name: "modifier first"},
		{name: "modifier after", after: true, want: []string{"route"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			auth := newRecordingServer(t, respondStatus(http.StatusOK))
			backend := newRecordingServer(t, respondStatus(http.StatusOK))

			filter := externalAuth(auth.server.URL)
			filter.ExternalAuth.AllowedResponseHeaders = []string{"X-User"}

			chain := []proxy.RouteFilter{modifier, filter}
			if tt.after {
				chain = []proxy.RouteFilter{filter, modifier}
			}

			handler := newHandlerWith(t, authConfig(chain, backendRule(nil, backend.server.URL)))

			require.Equal(t, http.StatusOK, do(handler, spoofingRequest()).Code)
			assert.Equal(t, tt.want, backend.request(0).Header.Values("X-User"))
		})
	}
}

// TestExternalAuthRollout_ListedHeaderDocumentIsUnchanged pins that the
// removal is the proxy's alone: the controller sends the same document as
// before, so a v6.0 proxy still serves the client's value while it runs.
func TestExternalAuthRollout_ListedHeaderDocumentIsUnchanged(t *testing.T) {
	t.Parallel()

	cfg := proxy.ConvertHTTPRoutes(context.Background(), routeWithAuth(routeAuthFilter(func(auth *gatewayv1.HTTPExternalAuthFilter) {
		auth.HTTPAuthConfig = &gatewayv1.HTTPAuthConfig{AllowedResponseHeaders: []string{"X-User"}}
	})), "cluster.local", nil, nil, nil, nil)
	require.Len(t, cfg.Rules, 1)
	require.Len(t, cfg.Rules[0].Filters, 1)

	raw, err := json.Marshal(cfg.Rules[0].Filters[0].ExternalAuth)
	require.NoError(t, err)

	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &fields))
	assert.ElementsMatch(t, []string{"url", "allowedResponseHeaders"}, keys(fields))
	assert.JSONEq(t, `["X-User"]`, string(fields["allowedResponseHeaders"]))
}

func keys(fields map[string]json.RawMessage) []string {
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}

	return names
}

// TestExternalAuth_LaterListingFilterOwnsTheHeader pins the rule for stacked
// filters: an ExternalAuth filter that lists a header decides its value at its
// point in the chain, so a later one that lists it and leaves it out removes
// the value an earlier filter set, and a later one that does not list it
// leaves that value alone.
func TestExternalAuth_LaterListingFilterOwnsTheHeader(t *testing.T) {
	t.Parallel()

	alice := func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("X-User", "alice") }

	listing := func(url string, lists bool) proxy.RouteFilter {
		filter := externalAuth(url)
		if lists {
			filter.ExternalAuth.AllowedResponseHeaders = []string{"X-User"}
		}

		return filter
	}

	for _, tt := range []struct {
		name       string
		onListener bool
		laterLists bool
		want       []string
	}{
		{name: "listener then a rule filter that lists it", onListener: true, laterLists: true},
		{name: "listener then a rule filter that does not list it", onListener: true, want: []string{"alice"}},
		{name: "two rule filters, the later lists it", laterLists: true},
		{name: "two rule filters, the later does not list it", want: []string{"alice"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			first := newRecordingServer(t, alice)
			later := newRecordingServer(t, respondStatus(http.StatusOK))
			backend := newRecordingServer(t, respondStatus(http.StatusOK))

			var cfg *proxy.Config

			if tt.onListener {
				rule := guardedRule(guardedListener, backend.server.URL)
				rule.Filters = []proxy.RouteFilter{listing(later.server.URL, tt.laterLists)}
				cfg = chainConfig([]proxy.ListenerChain{chainOn(guardedListener, listing(first.server.URL, true))}, rule)
			} else {
				cfg = authConfig([]proxy.RouteFilter{listing(first.server.URL, true), listing(later.server.URL, tt.laterLists)},
					backendRule(nil, backend.server.URL))
			}

			handler := newHandlerWith(t, cfg)

			require.Equal(t, http.StatusOK, do(handler, spoofingRequest()).Code)
			require.Equal(t, 1, later.count())
			assert.Equal(t, tt.want, backend.request(0).Header.Values("X-User"))
		})
	}
}
