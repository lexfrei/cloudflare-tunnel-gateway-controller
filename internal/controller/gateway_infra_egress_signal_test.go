package controller

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/api/v1alpha1"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/logging"
)

func egressSignals(recorder *events.FakeRecorder) []string {
	var out []string

	for _, event := range drainEvents(recorder) {
		if strings.Contains(event, eventReasonPerGatewayEgressUnrestricted) {
			out = append(out, event)
		}
	}

	return out
}

func setClassRestrict(t *testing.T, reconciler *GatewayInfraReconciler, restrict bool) {
	t.Helper()

	ctx := context.Background()

	var classConfig v1alpha1.GatewayClassConfig
	require.NoError(t, reconciler.Get(ctx, types.NamespacedName{Name: "class-config"}, &classConfig))
	classConfig.Spec.RestrictPerGatewayEgress = restrict
	require.NoError(t, reconciler.Update(ctx, &classConfig))
}

func reconcileGateway(ctx context.Context, t *testing.T, reconciler *GatewayInfraReconciler, name string) {
	t.Helper()

	_, err := reconciler.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: name, Namespace: infraNamespace},
	})
	require.NoError(t, err)
}

func signalReconciler(t *testing.T, sharedRestricted bool, objects ...runtime.Object) (*GatewayInfraReconciler, *events.FakeRecorder) {
	t.Helper()

	reconciler := newInfraReconciler(t, objects...)
	recorder := events.NewFakeRecorder(100)
	reconciler.Recorder = recorder
	if sharedRestricted {
		reconciler.EgressAdvisory = &EgressAdvisory{}
	}

	return reconciler, recorder
}

// TestGatewayInfraReconciler_EgressMismatchSignal pins when the advisory
// fires: a dedicated plane of a class without restrictPerGatewayEgress while
// the shared proxy is restricted, and no other case.
func TestGatewayInfraReconciler_EgressMismatchSignal(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		sharedRestricted bool
		classRestricts   bool
		shared           bool
		wantSignals      int
	}{
		{name: "shared restricted, class open", sharedRestricted: true, wantSignals: 1},
		{name: "shared open", sharedRestricted: false, wantSignals: 0},
		{name: "class restricts too", sharedRestricted: true, classRestricts: true, wantSignals: 0},
		{name: "gateway on the shared plane", sharedRestricted: true, shared: true, wantSignals: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			objects := infraFixtures(t)
			for _, obj := range objects {
				switch typed := obj.(type) {
				case *v1alpha1.GatewayClassConfig:
					typed.Spec.RestrictPerGatewayEgress = tt.classRestricts
				case *gatewayv1.Gateway:
					if tt.shared {
						typed.Spec.Infrastructure = nil
					}
				}
			}

			reconciler, recorder := signalReconciler(t, tt.sharedRestricted, objects...)
			reconcileEdge(t, reconciler)

			signals := egressSignals(recorder)
			require.Len(t, signals, tt.wantSignals)

			for _, signal := range signals {
				assert.Contains(t, signal, "Warning")
				assert.Contains(t, signal, `GatewayClass "cloudflare-tunnel"`)
				assert.Contains(t, signal, "proxy.networkPolicy.egressRestricted")
				assert.Contains(t, signal, "restrictPerGatewayEgress")
				assert.Contains(t, signal, "restart")
			}
		})
	}
}

// TestGatewayInfraReconciler_EgressMismatchSignalOncePerClass pins that the
// advisory is emitted and logged at warn once per class, however many of its
// Gateways reconcile and however often.
func TestGatewayInfraReconciler_EgressMismatchSignalOncePerClass(t *testing.T) {
	t.Parallel()

	objects := infraFixtures(t)

	var second *gatewayv1.Gateway

	for _, obj := range objects {
		if gateway, ok := obj.(*gatewayv1.Gateway); ok {
			second = gateway.DeepCopy()
		}
	}

	second.Name = "edge-two"
	second.UID = "gw-uid-2"
	objects = append(objects, second)

	reconciler, recorder := signalReconciler(t, true, objects...)
	logger, logs := logging.TestLogger(t)
	ctx := logging.WithLogger(context.Background(), logger)

	reconcileGateway(ctx, t, reconciler, "edge")
	reconcileGateway(ctx, t, reconciler, "edge-two")
	reconcileGateway(ctx, t, reconciler, "edge")

	assert.Len(t, egressSignals(recorder), 1)
	assert.Equal(t, 1, strings.Count(logs.String(), `"level":"WARN"`), logs.String())
	assert.Contains(t, logs.String(), "restrictPerGatewayEgress")
}

// TestGatewayInfraReconciler_EgressMismatchSignalRearms pins that turning
// the field on clears the class, so turning it off again signals anew.
func TestGatewayInfraReconciler_EgressMismatchSignalRearms(t *testing.T) {
	t.Parallel()

	reconciler, recorder := signalReconciler(t, true, infraFixtures(t)...)

	reconcileEdge(t, reconciler)
	require.Len(t, egressSignals(recorder), 1)

	setClassRestrict(t, reconciler, true)
	reconcileEdge(t, reconciler)
	require.Empty(t, egressSignals(recorder))

	setClassRestrict(t, reconciler, false)
	reconcileEdge(t, reconciler)
	assert.Len(t, egressSignals(recorder), 1)
}
