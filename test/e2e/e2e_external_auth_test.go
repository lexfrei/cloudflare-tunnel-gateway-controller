//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// The echo backends double as the authorization service: echo-basic answers
// 200 on any path and copies the X-Echo-Set-Header list into its response
// headers, so a client can make an allowing answer carry a header. Behind the
// /status/403 prefix the path no longer matches its status handler exactly,
// which answers 400: a denial.
const (
	extAuthGateway     = "ext-auth"
	extAuthRoutePort   = 2053
	extAuthService     = "echo-v1"
	extAuthMissing     = "ext-auth-missing"
	extAuthDenyPrefix  = "/status/403"
	extAuthUserHeader  = "X-Ext-Auth-User"
	extAuthFailureBody = "external authorization failed"
)

// TestExternalAuthThroughEdge drives an HTTPRoute rule's HTTP ExternalAuth
// filter end to end on the real tunnel: an allowing service lets the request
// reach the backend with the header it returned when the filter lists it,
// with no value of it when it returns none, and without it when the list is
// empty, a denying one answers in the backend's place, and a missing one
// makes every call fail, which the proxy answers with 403.
func TestExternalAuthThroughEdge(t *testing.T) {
	cfg := loadTestConfig(t)
	httpClient := tunnelClient()
	k8sClient := newK8sClient(t, cfg.KubeContext)
	ctx := context.Background()

	setupTestNamespace(t, k8sClient, cfg)
	setupEchoBackends(t, k8sClient, cfg)

	gateway := buildPortSchemeGateway(cfg, extAuthGateway,
		portSchemeListener("routes", extAuthRoutePort, gatewayv1.HTTPSProtocolType, cfg.TunnelHostname))

	applyObject(ctx, t, k8sClient, gateway)

	t.Cleanup(func() { _ = k8sClient.Delete(context.WithoutCancel(ctx), gateway) })

	waitForGatewayProgrammed(ctx, t, k8sClient, types.NamespacedName{Name: extAuthGateway, Namespace: cfg.TestNamespace})

	route := buildPortSchemeRoute(cfg, "ext-auth-route", extAuthGateway, "routes",
		extAuthRouteRule("/ext-auth-allow", extAuthService, ""),
		extAuthRouteRule("/ext-auth-deny", extAuthService, extAuthDenyPrefix),
		extAuthRouteRule("/ext-auth-absent", extAuthMissing, ""),
		extAuthUnlistedRule("/ext-auth-unlisted"),
	)
	skipUnlessCRDAdmits(ctx, t, k8sClient, route)
	createPortSchemeRoute(t, k8sClient, route)

	// The client also sends the header itself: the allowing answer's value
	// must replace it.
	allowHeaders := map[string]string{"X-Echo-Set-Header": extAuthUserHeader + ":alice", extAuthUserHeader: "mallory"}
	routeHost := fmt.Sprintf("%s:%d", cfg.TunnelHostname, extAuthRoutePort)

	t.Run("allows", func(t *testing.T) {
		echo := waitForExternalAuthAnswer(ctx, t, httpClient, routeHost, "/ext-auth-allow", allowHeaders, http.StatusOK)

		assert.True(t, strings.HasPrefix(echo.Pod, "echo-v2-"), "the backend must answer, got pod %q", echo.Pod)
		assert.Equal(t, []string{"alice"}, echo.Headers[extAuthUserHeader], "the allowing answer's header must reach the backend")
	})

	t.Run("removes a listed header the service leaves out", func(t *testing.T) {
		echo := waitForExternalAuthAnswer(ctx, t, httpClient, routeHost, "/ext-auth-allow",
			map[string]string{extAuthUserHeader: "mallory"}, http.StatusOK)

		assert.True(t, strings.HasPrefix(echo.Pod, "echo-v2-"), "the backend must answer, got pod %q", echo.Pod)
		assert.Empty(t, echo.Headers[extAuthUserHeader], "the client's value of a listed header must not reach the backend")
	})

	t.Run("copies no unlisted header", func(t *testing.T) {
		echo := waitForExternalAuthAnswer(ctx, t, httpClient, routeHost, "/ext-auth-unlisted", allowHeaders, http.StatusOK)

		assert.True(t, strings.HasPrefix(echo.Pod, "echo-v2-"), "the backend must answer, got pod %q", echo.Pod)
		assert.Equal(t, []string{"mallory"}, echo.Headers[extAuthUserHeader],
			"with allowedResponseHeaders empty no header of the allowing answer may reach the backend")
	})

	t.Run("denies", func(t *testing.T) {
		echo := waitForExternalAuthAnswer(ctx, t, httpClient, routeHost, "/ext-auth-deny", nil, http.StatusBadRequest)

		assert.Empty(t, echo.Pod, "no backend may answer a denied request")
	})

	t.Run("service absent", func(t *testing.T) {
		waitForExternalAuthAnswer(ctx, t, httpClient, routeHost, "/ext-auth-absent", nil, http.StatusForbidden)

		body := fetchBody(ctx, t, httpClient, routeHost, "/ext-auth-absent")
		assert.Contains(t, body, extAuthFailureBody)
	})
}

// skipUnlessCRDAdmits skips the test when the installed HTTPRoute CRD rejects
// the route: ExternalAuth is an Experimental-channel filter type, so a
// Standard-channel install refuses it at admission.
func skipUnlessCRDAdmits(ctx context.Context, t *testing.T, k8sClient client.Client, route *gatewayv1.HTTPRoute) {
	t.Helper()

	err := k8sClient.Create(ctx, route.DeepCopy(), client.DryRunAll)
	if apierrors.IsInvalid(err) && strings.Contains(err.Error(), "ExternalAuth") {
		t.Skipf("the installed HTTPRoute CRD rejects ExternalAuth (Experimental channel only): %v", err)
	}

	require.NoError(t, err)
}

func extAuthFilter(service, prefix string) *gatewayv1.HTTPExternalAuthFilter {
	auth := &gatewayv1.HTTPExternalAuthFilter{
		ExternalAuthProtocol: gatewayv1.HTTPRouteExternalAuthHTTPProtocol,
		BackendRef:           gatewayv1.BackendObjectReference{Name: gatewayv1.ObjectName(service), Port: new(gatewayv1.PortNumber(80))},
		HTTPAuthConfig: &gatewayv1.HTTPAuthConfig{
			AllowedRequestHeaders:  []string{"X-Echo-Set-Header"},
			AllowedResponseHeaders: []string{extAuthUserHeader},
		},
	}
	if prefix != "" {
		auth.HTTPAuthConfig.Path = prefix
	}

	return auth
}

func extAuthRouteRule(path, service, prefix string) gatewayv1.HTTPRouteRule {
	rule := portSchemeEchoRule(path, "echo-v2")
	rule.Filters = []gatewayv1.HTTPRouteFilter{{
		Type:         gatewayv1.HTTPRouteFilterExternalAuth,
		ExternalAuth: extAuthFilter(service, prefix),
	}}

	return rule
}

// extAuthUnlistedRule is an allowing rule whose filter leaves
// allowedResponseHeaders empty.
func extAuthUnlistedRule(path string) gatewayv1.HTTPRouteRule {
	rule := extAuthRouteRule(path, extAuthService, "")
	rule.Filters[0].ExternalAuth.HTTPAuthConfig.AllowedResponseHeaders = nil

	return rule
}

// waitForExternalAuthAnswer polls until host+path answers with want, which
// takes a config push after the routes are created.
func waitForExternalAuthAnswer(
	ctx context.Context, t *testing.T, httpClient *http.Client, host, path string, headers map[string]string, want int,
) *echoResponse {
	t.Helper()

	var (
		echo    *echoResponse
		outcome pollOutcome
	)

	err := wait.PollUntilContextTimeout(ctx, 2*time.Second, 90*time.Second, true,
		func(pollCtx context.Context) (bool, error) {
			got, resp, reqErr := makeRequest(pollCtx, t, httpClient, host, http.MethodGet, path, headers)
			outcome.recordHTTP(got, resp, reqErr)

			if reqErr != nil || resp.StatusCode != want {
				return false, nil //nolint:nilerr // transient edge errors and config not yet pushed both re-poll
			}

			echo = got

			return true, nil
		},
	)
	require.NoError(t, err, "timed out waiting for %s%s to answer %d (%s)", host, path, want, &outcome)

	return echo
}

func fetchBody(ctx context.Context, t *testing.T, httpClient *http.Client, host, path string) string {
	t.Helper()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+path, nil)
	require.NoError(t, err)

	resp, err := doWithTransportRetry(httpClient, req)
	require.NoError(t, err)

	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	return string(body)
}
