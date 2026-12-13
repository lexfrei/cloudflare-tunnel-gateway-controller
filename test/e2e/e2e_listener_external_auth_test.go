//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

const (
	listenerAuthGateway   = "listener-auth"
	listenerAuthAllowPort = 2053
	listenerAuthDenyPort  = 2083
)

// TestListenerExternalAuthThroughEdge drives listener-level ExternalAuth
// filters end to end on a Gateway that is alone on its own tunnel: the
// second test tunnel, served by the Gateway's dedicated plane. The allowing
// listener's service lets the request reach the backend with the header it
// returned; the denying listener's answer reaches the client in the backend's
// place. The route itself carries no filter.
func TestListenerExternalAuthThroughEdge(t *testing.T) {
	cfg := loadTestConfig(t)

	secondHostname := os.Getenv(secondTunnelHostnameEnvVar)
	if secondHostname == "" {
		skipWithoutSecondTunnel(t)
	}

	httpClient := tunnelClient()
	k8sClient := newK8sClient(t, cfg.KubeContext)
	ctx := context.Background()

	setupTestNamespace(t, k8sClient, cfg)
	setupEchoBackends(t, k8sClient, cfg)

	tokenSecret, gwConfig := secondTunnelPlane(ctx, t, k8sClient, cfg, "listener-auth-tunnel-2")
	gateway := buildListenerAuthGateway(cfg, secondHostname, gwConfig.Name)
	skipUnlessGatewayCRDAdmits(ctx, t, k8sClient, gateway)

	for _, obj := range []client.Object{tokenSecret, gwConfig, gateway} {
		applyObject(ctx, t, k8sClient, obj)

		t.Cleanup(func() { _ = k8sClient.Delete(context.WithoutCancel(ctx), obj) })
	}

	waitForPerGatewayDeploymentReady(ctx, t, k8sClient,
		types.NamespacedName{Name: "cf-proxy-" + listenerAuthGateway, Namespace: cfg.TestNamespace})
	waitForListenersAccepted(ctx, t, k8sClient, types.NamespacedName{Name: listenerAuthGateway, Namespace: cfg.TestNamespace})

	route := buildPortSchemeRoute(cfg, "listener-auth-route", listenerAuthGateway, "allow",
		portSchemeEchoRule("/listener-auth", "echo-v2"))
	route.Spec.Hostnames = []gatewayv1.Hostname{gatewayv1.Hostname(secondHostname)}
	route.Spec.ParentRefs = append(route.Spec.ParentRefs, gatewayv1.ParentReference{
		Name:        listenerAuthGateway,
		SectionName: new(gatewayv1.SectionName("deny")),
	})
	createPortSchemeRoute(t, k8sClient, route)

	t.Run("allowing listener", func(t *testing.T) {
		// The client also sends the header itself: the allowing answer's
		// value must replace it.
		headers := map[string]string{"X-Echo-Set-Header": extAuthUserHeader + ":alice", extAuthUserHeader: "mallory"}
		host := fmt.Sprintf("%s:%d", secondHostname, listenerAuthAllowPort)

		echo := waitForExternalAuthAnswer(ctx, t, httpClient, host, "/listener-auth", headers, http.StatusOK)

		assert.True(t, strings.HasPrefix(echo.Pod, "echo-v2-"), "the backend must answer, got pod %q", echo.Pod)
		assert.Equal(t, []string{"alice"}, echo.Headers[extAuthUserHeader], "the allowing answer's header must reach the backend")
	})

	t.Run("denying listener", func(t *testing.T) {
		host := fmt.Sprintf("%s:%d", secondHostname, listenerAuthDenyPort)

		echo := waitForExternalAuthAnswer(ctx, t, httpClient, host, "/listener-auth", nil, http.StatusBadRequest)

		assert.Empty(t, echo.Pod, "no backend may answer a denied request")
	})
}

// buildListenerAuthGateway returns a Gateway on the plane configName renders,
// with an allowing and a denying HTTPS listener for hostname, each guarded by
// its own ExternalAuth filter.
func buildListenerAuthGateway(cfg testConfig, hostname, configName string) *gatewayv1.Gateway {
	listener := func(name string, port gatewayv1.PortNumber, prefix string) gatewayv1.Listener {
		l := portSchemeListener(name, port, gatewayv1.HTTPSProtocolType, hostname)
		l.Filters = &gatewayv1.ListenerFilters{Requests: []gatewayv1.ListenerFilter{{
			Type:         gatewayv1.ListenerFilterExternalAuth,
			ExternalAuth: extAuthFilter(extAuthService, prefix),
		}}}

		return l
	}

	gateway := buildPortSchemeGateway(cfg, listenerAuthGateway,
		listener("allow", listenerAuthAllowPort, ""),
		listener("deny", listenerAuthDenyPort, extAuthDenyPrefix),
	)
	gateway.Spec.Infrastructure = &gatewayv1.GatewayInfrastructure{
		ParametersRef: &gatewayv1.LocalParametersReference{
			Group: "cf.k8s.lex.la", Kind: "GatewayConfig", Name: configName,
		},
	}

	return gateway
}

// skipUnlessGatewayCRDAdmits skips the test when the installed Gateway CRD
// rejects listener filters, an Experimental-channel field.
func skipUnlessGatewayCRDAdmits(ctx context.Context, t *testing.T, k8sClient client.Client, gateway *gatewayv1.Gateway) {
	t.Helper()

	err := k8sClient.Create(ctx, gateway.DeepCopy(), client.DryRunAll)
	if apierrors.IsInvalid(err) && strings.Contains(err.Error(), "filters") {
		t.Skipf("the installed Gateway CRD rejects listener filters (Experimental channel only): %v", err)
	}

	require.NoError(t, err)
}

// waitForListenersAccepted polls until every listener of the Gateway reports
// Accepted=True for its current generation. A Gateway that is not alone on its
// tunnel keeps its filtered listeners refused, so this also waits out a
// Gateway an earlier test left on the second tunnel while it is deleted.
func waitForListenersAccepted(ctx context.Context, t *testing.T, k8sClient client.Client, key types.NamespacedName) {
	t.Helper()

	var last []gatewayv1.ListenerStatus

	err := wait.PollUntilContextTimeout(ctx, 2*time.Second, 3*time.Minute, true,
		func(pollCtx context.Context) (bool, error) {
			var gateway gatewayv1.Gateway

			getErr := k8sClient.Get(pollCtx, key, &gateway)
			if getErr != nil {
				return false, nil //nolint:nilerr // a read error re-polls until the timeout
			}

			last = gateway.Status.Listeners
			if len(last) != len(gateway.Spec.Listeners) {
				return false, nil
			}

			for idx := range last {
				accepted := meta.FindStatusCondition(last[idx].Conditions, string(gatewayv1.ListenerConditionAccepted))
				if accepted == nil || accepted.Status != metav1.ConditionTrue || accepted.ObservedGeneration != gateway.Generation {
					return false, nil
				}
			}

			return true, nil
		},
	)
	require.NoError(t, err, "timed out waiting for every listener of %s to be accepted, last: %+v", key, last)
}
