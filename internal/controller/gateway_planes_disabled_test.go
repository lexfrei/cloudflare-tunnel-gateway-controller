package controller

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/api/v1alpha1"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/cfmetrics"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/config"
)

// reconcileWithPlanesDisabled reconciles pg-gateway with per-Gateway data
// planes disabled (the chart's perGatewayDataPlanes.enabled=false →
// --per-gateway-data-planes=false) and returns the updated Gateway.
func reconcileWithPlanesDisabled(t *testing.T, fakeClient client.WithWatch) gatewayv1.Gateway {
	t.Helper()

	reconciler := &GatewayReconciler{
		Client:                   fakeClient,
		Scheme:                   fakeClient.Scheme(),
		ControllerName:           "test-controller",
		ConfigResolver:           config.NewResolver(fakeClient, "default", cfmetrics.NewNoopCollector(), verifiedClaims()),
		ProxyImage:               "ghcr.io/example/proxy:v1.2.3",
		PerGatewayPlanesDisabled: true,
	}

	ctx := context.Background()

	_, err := reconciler.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "pg-gateway", Namespace: "default"},
	})
	require.NoError(t, err)

	var updated gatewayv1.Gateway
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: "pg-gateway", Namespace: "default"}, &updated))

	return updated
}

// TestGatewayReconciler_PlanesDisabled_RefusesOptedInGateway pins the refusal
// contract of this change: with --per-gateway-data-planes=false, a Gateway
// requesting a dedicated data plane is refused with a clear condition — the
// controller no longer holds the cluster-wide RBAC those planes need, so
// silently not rendering one would leave the operator with a healthy-looking
// Gateway whose routes never work.
func TestGatewayReconciler_PlanesDisabled_RefusesOptedInGateway(t *testing.T) {
	t.Parallel()

	fakeClient := setupGatewayFakeClient(perGatewayStatusFixtures(t)...)
	updated := reconcileWithPlanesDisabled(t, fakeClient)

	accepted := findCondition(updated.Status.Conditions, string(gatewayv1.GatewayConditionAccepted))
	require.NotNil(t, accepted)
	assert.Equal(t, metav1.ConditionFalse, accepted.Status)
	assert.Equal(t, reasonPerGatewayPlanesDisabled, accepted.Reason)
	assert.Contains(t, accepted.Message, "per-Gateway data planes are disabled",
		"the condition must say WHY the Gateway is refused")
	assert.Contains(t, accepted.Message, "perGatewayDataPlanes.enabled",
		"the condition must name the chart value that changes the verdict")

	programmed := findCondition(updated.Status.Conditions, string(gatewayv1.GatewayConditionProgrammed))
	require.NotNil(t, programmed)
	assert.Equal(t, metav1.ConditionFalse, programmed.Status)
	assert.Equal(t, string(gatewayv1.GatewayReasonNoResources), programmed.Reason,
		"a disabled feature is missing infrastructure, not a spec mistake")

	assert.LessOrEqual(t, len(refusedConditionPrefix+perGatewayPlanesDisabledMessage), maxConditionMessageLength,
		"the full message must survive truncateMessage, or the remedy gets cut off")
}

// TestGatewayReconciler_PlanesDisabled_RefusesClassDefaultPlane pins that the
// refusal covers a Gateway that names no GatewayConfig itself but gets a
// dedicated plane from its class (perGatewayDataPlanes.defaultGatewayConfigName
// on the GatewayClassConfig): that decision reads the GatewayClass and the
// GatewayClassConfig, not the Gateway's spec, and must reach the same verdict.
func TestGatewayReconciler_PlanesDisabled_RefusesClassDefaultPlane(t *testing.T) {
	t.Parallel()

	fixtures := perGatewayStatusFixtures(t)
	objs := make([]client.Object, 0, len(fixtures))

	for _, obj := range fixtures {
		switch typed := obj.(type) {
		case *gatewayv1.Gateway:
			typed = typed.DeepCopy()
			typed.Spec.Infrastructure = nil // no parametersRef: the class default decides
			obj = typed
		case *v1alpha1.GatewayClassConfig:
			typed = typed.DeepCopy()
			typed.Spec.PerGatewayDataPlanes = &v1alpha1.PerGatewayDataPlanes{DefaultGatewayConfigName: "pg-config"}
			obj = typed
		}

		objs = append(objs, obj)
	}

	fakeClient := setupGatewayFakeClient(objs...)
	updated := reconcileWithPlanesDisabled(t, fakeClient)

	accepted := findCondition(updated.Status.Conditions, string(gatewayv1.GatewayConditionAccepted))
	require.NotNil(t, accepted)
	assert.Equal(t, metav1.ConditionFalse, accepted.Status)
	assert.Equal(t, reasonPerGatewayPlanesDisabled, accepted.Reason,
		"a Gateway given a dedicated plane by its class default is refused too")
	assert.Contains(t, accepted.Message, "perGatewayDataPlanes.enabled")
}

// TestGatewayReconciler_PlanesDisabled_RefusesBeforeResolvingSecrets pins the
// ordering that makes the refusal work under the scoped Secret cache: the
// per-Gateway token Secret lives in the Gateway's namespace, which the
// restricted cache cannot read, so the refusal must be decided WITHOUT
// resolving it. The fixtures here deliberately omit the token Secret — if the
// reconcile tried to read it first, it would error or report a resolve
// failure instead of the refusal.
func TestGatewayReconciler_PlanesDisabled_RefusesBeforeResolvingSecrets(t *testing.T) {
	t.Parallel()

	fixtures := perGatewayStatusFixtures(t)
	objs := make([]client.Object, 0, len(fixtures))

	for _, obj := range fixtures {
		if obj.GetName() == "pg-token" {
			continue
		}

		objs = append(objs, obj)
	}

	fakeClient := setupGatewayFakeClient(objs...)
	updated := reconcileWithPlanesDisabled(t, fakeClient)

	accepted := findCondition(updated.Status.Conditions, string(gatewayv1.GatewayConditionAccepted))
	require.NotNil(t, accepted)
	assert.Equal(t, metav1.ConditionFalse, accepted.Status)
	assert.Equal(t, reasonPerGatewayPlanesDisabled, accepted.Reason,
		"the refusal must not depend on reading the Gateway's token Secret")
}

// TestGatewayReconciler_PlanesDisabled_SharedGatewayUnaffected pins the other
// half of the toggle: a Gateway on the shared data plane reconciles exactly as
// before — the toggle removes only the per-Gateway machinery.
func TestGatewayReconciler_PlanesDisabled_SharedGatewayUnaffected(t *testing.T) {
	t.Parallel()

	fixtures := perGatewayStatusFixtures(t)
	objs := make([]client.Object, 0, len(fixtures))

	for _, obj := range fixtures {
		if gateway, ok := obj.(*gatewayv1.Gateway); ok {
			gateway = gateway.DeepCopy()
			gateway.Spec.Infrastructure = nil // shared plane
			obj = gateway
		}

		objs = append(objs, obj)
	}

	fakeClient := setupGatewayFakeClient(objs...)
	updated := reconcileWithPlanesDisabled(t, fakeClient)

	accepted := findCondition(updated.Status.Conditions, string(gatewayv1.GatewayConditionAccepted))
	require.NotNil(t, accepted)
	assert.Equal(t, metav1.ConditionTrue, accepted.Status,
		"a shared-plane Gateway must keep working with per-Gateway planes disabled")
}

// errAPIServerUnavailable is the injected read failure of the controller tests
// that exercise a transient API error.
var errAPIServerUnavailable = errors.New("apiserver unavailable")

// classChainPlanesDisabledFixtures is the per-Gateway fixture set with the
// Gateway's own parametersRef removed, so deciding its data plane has to read
// the class chain (GatewayClass -> GatewayClassConfig).
func classChainPlanesDisabledFixtures(t *testing.T, drop func(client.Object) bool) []client.Object {
	t.Helper()

	fixtures := perGatewayStatusFixtures(t)
	objs := make([]client.Object, 0, len(fixtures))

	for _, obj := range fixtures {
		if drop(obj) {
			continue
		}

		if gateway, ok := obj.(*gatewayv1.Gateway); ok {
			gateway = gateway.DeepCopy()
			gateway.Spec.Infrastructure = nil
			obj = gateway
		}

		objs = append(objs, obj)
	}

	return objs
}

// failFirstClassConfigRead wraps cli so the FIRST GatewayClassConfig Get
// returns err and every later one succeeds. refuseDisabledDedicatedPlane is
// the first reader of the class chain in a reconcile, and resolveGatewayConfig
// reads it again afterwards: a reconcile that falls through the refusal's
// error branch would therefore see a healthy class and go on to write
// Accepted=True, which is what lets a test tell the two paths apart (their
// error messages are identical, both wrap "GatewayClass configuration").
func failFirstClassConfigRead(cli client.WithWatch, err error) client.WithWatch {
	var failed atomic.Bool

	return interceptor.NewClient(cli, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*v1alpha1.GatewayClassConfig); ok && failed.CompareAndSwap(false, true) {
				return err
			}

			return c.Get(ctx, key, obj, opts...)
		},
	})
}

func reconcilePlanesDisabledWith(t *testing.T, cli client.WithWatch) (ctrl.Result, error) {
	t.Helper()

	reconciler := &GatewayReconciler{
		Client:                   cli,
		Scheme:                   cli.Scheme(),
		ControllerName:           "test-controller",
		ConfigResolver:           config.NewResolver(cli, "default", cfmetrics.NewNoopCollector(), verifiedClaims()),
		PerGatewayPlanesDisabled: true,
	}

	return reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "pg-gateway", Namespace: "default"},
	})
}

// TestGatewayReconciler_PlanesDisabled_ClassConfigInvalidIsConfigError pins
// the error branch of refuseDisabledDedicatedPlane for a classified
// configuration problem: the class's GatewayClassConfig reads as missing on
// the refusal's own read only. The branch must report it through
// handleResolveError (config-error status, delayed requeue, no returned
// error); a reconcile that skipped the branch would read a healthy class next
// and write Accepted=True.
func TestGatewayReconciler_PlanesDisabled_ClassConfigInvalidIsConfigError(t *testing.T) {
	t.Parallel()

	base := setupGatewayFakeClient(classChainPlanesDisabledFixtures(t, func(client.Object) bool { return false })...)
	notFound := apierrors.NewNotFound(schema.GroupResource{Group: v1alpha1.GroupVersion.Group, Resource: "gatewayclassconfigs"}, "test-config")

	result, err := reconcilePlanesDisabledWith(t, failFirstClassConfigRead(base, notFound))
	require.NoError(t, err, "a classified configuration problem is reported on the status, not returned")
	assert.Equal(t, configErrorRequeueDelay, result.RequeueAfter)

	var updated gatewayv1.Gateway
	require.NoError(t, base.Get(context.Background(),
		types.NamespacedName{Name: "pg-gateway", Namespace: "default"}, &updated))

	accepted := findCondition(updated.Status.Conditions, string(gatewayv1.GatewayConditionAccepted))
	require.NotNil(t, accepted, "the refusal path writes a verdict; falling through would have written Accepted=True")
	assert.Equal(t, metav1.ConditionFalse, accepted.Status)
	assert.NotEqual(t, reasonPerGatewayPlanesDisabled, accepted.Reason,
		"the Gateway was not refused for a dedicated plane: the decision itself failed")
}

// TestGatewayReconciler_PlanesDisabled_ClassReadFailurePropagates pins the
// other half of handleResolveError's contract: a read failure that says
// nothing about the spec (the API server erroring on the GatewayClassConfig
// read) is returned for backoff and leaves the last written status standing,
// rather than stamping a misleading condition on a healthy Gateway. Only the
// first read fails, so a fall-through would succeed and return no error.
func TestGatewayReconciler_PlanesDisabled_ClassReadFailurePropagates(t *testing.T) {
	t.Parallel()

	base := setupGatewayFakeClient(classChainPlanesDisabledFixtures(t, func(client.Object) bool { return false })...)

	_, err := reconcilePlanesDisabledWith(t, failFirstClassConfigRead(base, errAPIServerUnavailable))
	require.ErrorIs(t, err, errAPIServerUnavailable)

	var updated gatewayv1.Gateway
	require.NoError(t, base.Get(context.Background(),
		types.NamespacedName{Name: "pg-gateway", Namespace: "default"}, &updated))
	assert.Empty(t, updated.Status.Conditions, "a transient read failure must not write a verdict")
}
