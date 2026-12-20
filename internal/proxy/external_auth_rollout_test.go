package proxy_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
)

// TestExternalAuthRollout_ControllerDocument pins what a controller sends a
// proxy of any version. An empty allowedResponseHeaders leaves the field out,
// which a proxy that predates the empty-copies-none reading serves by copying
// every header it does not own, as it did before the upgrade. A filter
// listing a control header never reaches any proxy: its rule goes out as a
// bare 500, which every proxy version serves.
func TestExternalAuthRollout_ControllerDocument(t *testing.T) {
	t.Parallel()

	encode := func(mutate func(*gatewayv1.HTTPExternalAuthFilter)) (proxy.RouteRule, string) {
		cfg := proxy.ConvertHTTPRoutes(context.Background(), routeWithAuth(routeAuthFilter(mutate)), "cluster.local", nil, nil, nil, nil)
		require.Len(t, cfg.Rules, 1)

		raw, err := json.Marshal(cfg.Rules[0])
		require.NoError(t, err)

		return cfg.Rules[0], string(raw)
	}

	for _, list := range [][]string{nil, {}} {
		rule, raw := encode(func(auth *gatewayv1.HTTPExternalAuthFilter) {
			auth.HTTPAuthConfig = &gatewayv1.HTTPAuthConfig{AllowedResponseHeaders: list}
		})
		assert.Zero(t, rule.UnavailableStatus)
		assert.Contains(t, raw, `"externalAuth"`)
		assert.NotContains(t, raw, "allowedResponseHeaders")
	}

	rule, raw := encode(func(auth *gatewayv1.HTTPExternalAuthFilter) {
		auth.HTTPAuthConfig = &gatewayv1.HTTPAuthConfig{AllowedResponseHeaders: []string{"X-User", "Connection"}}
	})
	assert.Equal(t, http.StatusInternalServerError, rule.UnavailableStatus)
	assert.NotContains(t, raw, `"externalAuth"`)
}

// TestExternalAuthRollout_OlderControllerDocument decodes a document a
// controller that predates the control-header rejection can send: a filter
// without allowedResponseHeaders copies nothing, and one listing a control
// header fails its rule closed.
func TestExternalAuthRollout_OlderControllerDocument(t *testing.T) {
	t.Parallel()

	auth := newRecordingServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-User", "alice")
		w.WriteHeader(http.StatusOK)
	})
	backend := newRecordingServer(t, respondStatus(http.StatusOK))

	document := fmt.Sprintf(`{"version":1,"rules":[
		{"hostnames":[%[1]q],"matches":[{"path":{"type":"PathPrefix","value":"/unlisted"}}],
		 "filters":[{"type":"ExternalAuth","externalAuth":{"url":%[2]q}}],"backends":[{"url":%[3]q,"weight":1}]},
		{"hostnames":[%[1]q],"matches":[{"path":{"type":"PathPrefix","value":"/control"}}],
		 "filters":[{"type":"ExternalAuth","externalAuth":{"url":%[2]q,"allowedResponseHeaders":["X-User","Upgrade"]}}],
		 "backends":[{"url":%[3]q,"weight":1}]}]}`, guardedHost, auth.server.URL, backend.server.URL)

	var cfg proxy.Config
	require.NoError(t, json.Unmarshal([]byte(document), &cfg))

	handler := newHandlerWith(t, &cfg)

	unlisted := guardedRequest(http.MethodGet, "/unlisted", nil)
	unlisted.Header.Set("X-User", "mallory")
	require.Equal(t, http.StatusOK, do(handler, unlisted).Code)
	require.Equal(t, 1, backend.count())
	assert.Equal(t, []string{"mallory"}, backend.request(0).Header.Values("X-User"))

	assert.Equal(t, http.StatusInternalServerError, do(handler, guardedRequest(http.MethodGet, "/control", nil)).Code)
	assert.Equal(t, 1, auth.count(), "a rule whose filter does not build calls no service")
	assert.Equal(t, 1, backend.count())
}
