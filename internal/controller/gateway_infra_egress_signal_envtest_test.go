//go:build envtest

package controller

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	eventsv1 "k8s.io/api/events/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

func egressAdvisoryEvents(ctx context.Context, t *testing.T, class string) []eventsv1.Event {
	t.Helper()

	clientset, err := kubernetes.NewForConfig(envCfg)
	require.NoError(t, err)

	list, err := clientset.EventsV1().Events(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	require.NoError(t, err)

	var out []eventsv1.Event

	for _, event := range list.Items {
		if event.Regarding.Name == class && event.Reason == eventReasonPerGatewayEgressUnrestricted {
			out = append(out, event)
		}
	}

	return out
}

// TestGatewayInfraReconciler_EgressAdvisoryEventAgainstAPIServer pins that
// the advisory lands as a Warning Event regarding the cluster-scoped
// GatewayClass, through the recorder the manager hands out.
func TestGatewayInfraReconciler_EgressAdvisoryEventAgainstAPIServer(t *testing.T) {
	ctx := t.Context()
	env := newEgressEnv(ctx, t, false)

	mgr, err := ctrl.NewManager(envCfg, ctrl.Options{Scheme: envScheme, Metrics: server.Options{BindAddress: "0"}})
	require.NoError(t, err)

	reconciler := egressInfraReconciler("", egressTestRanges)
	reconciler.Recorder = mgr.GetEventRecorder("gateway-infra-controller")
	reconciler.EgressAdvisory = &EgressAdvisory{}
	env.reconcileInfra(ctx, t, reconciler)

	var found []eventsv1.Event

	require.Eventually(t, func() bool {
		found = egressAdvisoryEvents(ctx, t, env.class)

		return len(found) > 0
	}, 30*time.Second, 100*time.Millisecond)

	require.Len(t, found, 1)
	event := found[0]
	assert.Equal(t, "Warning", event.Type)
	assert.Equal(t, "GatewayClass", event.Regarding.Kind)
	assert.Equal(t, metav1.NamespaceDefault, event.Namespace, "an event about a cluster-scoped object lives in default")
	assert.Contains(t, event.Note, "restrictPerGatewayEgress")
}

type refuseEvents struct{ next http.RoundTripper }

func (r refuseEvents) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.Contains(req.URL.Path, "/events") {
		return &http.Response{
			StatusCode: http.StatusForbidden,
			Body:       http.NoBody,
			Header:     http.Header{},
			Request:    req,
		}, nil
	}

	resp, err := r.next.RoundTrip(req)
	if err != nil {
		return nil, errors.Wrap(err, "round trip")
	}

	return resp, nil
}

// TestGatewayInfraReconciler_EgressAdvisoryRefusedEventAgainstAPIServer pins
// that an apiserver refusing the Event leaves the reconcile and the rendered
// plane untouched.
func TestGatewayInfraReconciler_EgressAdvisoryRefusedEventAgainstAPIServer(t *testing.T) {
	ctx := t.Context()
	env := newEgressEnv(ctx, t, false)

	refusing := rest.CopyConfig(envCfg)
	refusing.Wrap(func(next http.RoundTripper) http.RoundTripper { return refuseEvents{next: next} })

	mgr, err := ctrl.NewManager(refusing, ctrl.Options{Scheme: envScheme, Metrics: server.Options{BindAddress: "0"}})
	require.NoError(t, err)

	reconciler := egressInfraReconciler("", egressTestRanges)
	reconciler.Recorder = mgr.GetEventRecorder("gateway-infra-controller")
	reconciler.EgressAdvisory = &EgressAdvisory{}
	env.reconcileInfra(ctx, t, reconciler)

	var deployment appsv1.Deployment
	require.NoError(t, envK8sClient.Get(ctx,
		types.NamespacedName{Name: "cf-proxy-edge", Namespace: env.namespace}, &deployment))

	time.Sleep(2 * time.Second)
	assert.Empty(t, egressAdvisoryEvents(ctx, t, env.class))
}
