//go:build e2e

package e2e

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/hostnameownership"
)

// listenerPolicyGatewayClass names no installed class, so nothing reconciles
// what the dry runs below would have created.
const listenerPolicyGatewayClass = "e2e-listener-hostname-policy"

// TestListenerHostnameOwnershipPolicyEndToEnd applies the chart-rendered
// listener-hostname admission policy, scoped to marker-labelled namespaces,
// and drives the shared ListenerVectors through real admission for a Gateway
// and a ListenerSet. The writes are dry runs: admission policies run for them,
// and no object is left for a controller to act on.
func TestListenerHostnameOwnershipPolicyEndToEnd(t *testing.T) {
	cfg := loadTestConfig(t)
	k8sClient := newK8sClient(t, cfg.KubeContext)
	ctx := context.Background()

	applyHostnamePolicyFromChart(t, k8sClient, "validatingadmissionpolicy-listener-hostname-ownership.yaml")

	policedNamespace := func(suffix string) *corev1.Namespace {
		labels := map[string]string{hostnamePolicyMarkerLabel: "enforced"}
		if suffix != "" {
			labels[hostnamePolicySuffixLabel] = suffix
		}

		return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "e2e-listener-policy-", Labels: labels}}
	}

	warmup := policedNamespace("team-a.example.com")
	require.NoError(t, k8sClient.Create(ctx, warmup))
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), warmup) })

	waitForListenerPolicyEnforcement(ctx, t, k8sClient, warmup.Name)

	for _, vector := range hostnameownership.ListenerVectors() {
		t.Run(vector.Name, func(t *testing.T) {
			namespace := policedNamespace(vector.Suffix)
			require.NoError(t, k8sClient.Create(ctx, namespace))

			//nolint:contextcheck // cleanup runs after the test context may be done
			t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), namespace) })

			for _, object := range []client.Object{
				listenerPolicyGateway(namespace.Name, vector.Hostname),
				listenerPolicyListenerSet(namespace.Name, vector.Hostname),
			} {
				err := k8sClient.Create(ctx, object, client.DryRunAll)

				if vector.WantAllowed {
					require.NoError(t, err, "vector %q must be admitted for %T", vector.Name, object)

					continue
				}

				require.Error(t, err, "vector %q must be denied at admission for %T", vector.Name, object)
				assert.True(t, apierrors.IsInvalid(err) || apierrors.IsForbidden(err),
					"denial must come from admission, got: %v", err)
			}
		})
	}
}

func waitForListenerPolicyEnforcement(ctx context.Context, t *testing.T, k8sClient client.Client, namespace string) {
	t.Helper()

	err := wait.PollUntilContextTimeout(ctx, 2*time.Second, 90*time.Second, true,
		func(pollCtx context.Context) (bool, error) {
			createErr := k8sClient.Create(pollCtx, listenerPolicyGateway(namespace, "outside.example.net"), client.DryRunAll)

			return createErr != nil && (apierrors.IsInvalid(createErr) || apierrors.IsForbidden(createErr)), nil
		},
	)
	require.NoError(t, err, "listener hostname-ownership policy never started enforcing")
}

func listenerPolicyGateway(namespace, hostname string) *gatewayv1.Gateway {
	listener := gatewayv1.Listener{Name: "web", Port: 80, Protocol: gatewayv1.HTTPProtocolType}
	if hostname != "" {
		listener.Hostname = new(gatewayv1.Hostname(hostname))
	}

	return &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "listener-policy-", Namespace: namespace},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: listenerPolicyGatewayClass,
			Listeners:        []gatewayv1.Listener{listener},
		},
	}
}

func listenerPolicyListenerSet(namespace, hostname string) *gatewayv1.ListenerSet {
	entry := gatewayv1.ListenerEntry{Name: "web", Port: 80, Protocol: gatewayv1.HTTPProtocolType}
	if hostname != "" {
		entry.Hostname = new(gatewayv1.Hostname(hostname))
	}

	return &gatewayv1.ListenerSet{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "listener-policy-", Namespace: namespace},
		Spec: gatewayv1.ListenerSetSpec{
			ParentRef: gatewayv1.ParentGatewayReference{Name: "unused"},
			Listeners: []gatewayv1.ListenerEntry{entry},
		},
	}
}
