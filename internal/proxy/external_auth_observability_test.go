package proxy_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/testnet"
)

const externalAuthMetric = "cftunnel_proxy_external_auth_total"

func TestExternalAuth_OutcomeMetric(t *testing.T) {
	t.Parallel()

	allow := newRecordingServer(t, respondStatus(http.StatusOK))
	deny := newRecordingServer(t, respondStatus(http.StatusForbidden))
	backend := newRecordingServer(t, respondStatus(http.StatusOK))

	reg := prometheus.NewRegistry()
	router := proxy.NewRouter()
	handler := proxy.NewHandler(router, proxy.WithMetrics(proxy.NewMetrics(reg)))
	router.SetHandler(handler)

	rule := func(path, authURL string) proxy.RouteRule {
		r := backendRule(nil, backend.server.URL)
		r.Matches = []proxy.RouteMatch{{Path: &proxy.PathMatch{Type: proxy.PathMatchPathPrefix, Value: path}}}
		r.Filters = []proxy.RouteFilter{externalAuth(authURL)}

		return r
	}

	require.NoError(t, router.UpdateConfig(plainAuthConfig(
		rule("/allow", allow.server.URL), rule("/deny", deny.server.URL), rule("/error", testnet.RefusedURL(t)),
	)))

	for _, target := range []string{"/allow", "/allow", "/deny", "/error"} {
		do(handler, appRequest(http.MethodGet, target))
	}

	assert.InDelta(t, 2, gatherValue(t, reg, externalAuthMetric, map[string]string{"outcome": "allowed"}), 0)
	assert.InDelta(t, 1, gatherValue(t, reg, externalAuthMetric, map[string]string{"outcome": "denied"}), 0)
	assert.InDelta(t, 1, gatherValue(t, reg, externalAuthMetric, map[string]string{"outcome": "error"}), 0)
}

// TestExternalAuth_ClientCancelIsNotAnError pins that a call cut short by
// the client going away counts under no outcome and forces no access-log
// line: the error outcome is the service's failure, not the client's.
func TestExternalAuth_ClientCancelIsNotAnError(t *testing.T) {
	t.Parallel()

	auth := newRecordingServer(t, respondStatus(http.StatusOK))
	backend := newRecordingServer(t, respondStatus(http.StatusOK))

	var buf bytes.Buffer

	reg := prometheus.NewRegistry()
	router := proxy.NewRouter()
	handler := proxy.NewHandler(router, proxy.WithMetrics(proxy.NewMetrics(reg)),
		proxy.WithAccessLog(slog.New(slog.NewJSONHandler(&buf, nil)), 0))
	router.SetHandler(handler)

	rule := backendRule(nil, backend.server.URL)
	rule.Filters = []proxy.RouteFilter{externalAuth(auth.server.URL)}
	require.NoError(t, router.UpdateConfig(plainAuthConfig(rule)))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	do(handler, appRequest(http.MethodGet, "/").WithContext(ctx))

	assert.Zero(t, gatherValue(t, reg, externalAuthMetric, map[string]string{"outcome": "error"}))
	assert.Zero(t, backend.count())
	assert.NotContains(t, buf.String(), `"external_auth"`)
}

func TestExternalAuth_MetricSeriesExistBeforeAnyCall(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	proxy.NewMetrics(reg)

	families, err := reg.Gather()
	require.NoError(t, err)

	outcomes := map[string]bool{}

	for _, family := range families {
		if family.GetName() != externalAuthMetric {
			continue
		}

		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				outcomes[label.GetValue()] = true
			}
		}
	}

	assert.Equal(t, map[string]bool{"allowed": true, "denied": true, "error": true, "rejected": true}, outcomes)
}

// TestExternalAuth_AccessLogCarriesTheOutcome covers the access log: a line
// for a request an ExternalAuth filter decided names the outcome, and a
// failed call is logged whatever the sampling rate.
func TestExternalAuth_AccessLogCarriesTheOutcome(t *testing.T) {
	t.Parallel()

	deny := newRecordingServer(t, respondStatus(http.StatusUnauthorized))
	backend := newRecordingServer(t, respondStatus(http.StatusOK))

	tests := []struct {
		name    string
		authURL string
		rate    float64
		want    string
	}{
		{name: "denied", authURL: deny.server.URL, rate: 1, want: "denied"},
		{name: "failure logged at zero sampling", authURL: testnet.RefusedURL(t), rate: 0, want: "error"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var buf bytes.Buffer

			logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
			router := proxy.NewRouter()
			handler := proxy.NewHandler(router, proxy.WithAccessLog(logger, tt.rate))
			router.SetHandler(handler)

			rule := backendRule(nil, backend.server.URL)
			rule.Filters = []proxy.RouteFilter{externalAuth(tt.authURL)}
			require.NoError(t, router.UpdateConfig(plainAuthConfig(rule)))

			do(handler, appRequest(http.MethodGet, "/"))

			line := strings.TrimSpace(buf.String())
			require.NotEmpty(t, line)

			var entry map[string]any
			require.NoError(t, json.Unmarshal([]byte(line), &entry))
			assert.Equal(t, tt.want, entry["external_auth"])
		})
	}
}
