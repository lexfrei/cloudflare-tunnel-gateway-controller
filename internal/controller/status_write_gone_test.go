package controller

import (
	"bytes"
	"context"
	"testing"

	"github.com/cockroachdb/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/api/v1alpha1"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/cfmetrics"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/config"
)

// deletedBeforeStatusWrite answers every status write as the API server does
// for an object deleted after it was read.
func deletedBeforeStatusWrite() interceptor.Funcs {
	return interceptor.Funcs{
		SubResourceUpdate: func(_ context.Context, _ client.Client, _ string, obj client.Object, _ ...client.SubResourceUpdateOption) error {
			return apierrors.NewNotFound(schema.GroupResource{Group: gatewayv1.GroupName, Resource: "routes"}, obj.GetName())
		},
	}
}

func failingStatusWrite(err error) interceptor.Funcs {
	return interceptor.Funcs{
		SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
			return err
		},
	}
}

func assertNoErrorLines(t *testing.T, logs *bytes.Buffer) {
	t.Helper()

	assert.NotContains(t, logs.String(), `"level":"ERROR"`)
}

func gwRoutes(parentRefs []gatewayv1.ParentReference) map[string]func() (client.Object, func() routeAccessor) {
	return map[string]func() (client.Object, func() routeAccessor){
		"HTTPRoute": func() (client.Object, func() routeAccessor) {
			return &gatewayv1.HTTPRoute{
				ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: "ns", Generation: 1},
				Spec:       gatewayv1.HTTPRouteSpec{CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: parentRefs}},
			}, newHTTPRouteAccessor
		},
		"GRPCRoute": func() (client.Object, func() routeAccessor) {
			return &gatewayv1.GRPCRoute{
				ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: "ns", Generation: 1},
				Spec:       gatewayv1.GRPCRouteSpec{CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: parentRefs}},
			}, newGRPCRouteAccessor
		},
	}
}

func routeStatusClient(t *testing.T, route client.Object, funcs interceptor.Funcs) client.Client {
	t.Helper()

	gatewayClass, gateway := routeStatusTransitionFixtures()

	return fake.NewClientBuilder().
		WithScheme(newListenerSetScheme(t)).
		WithObjects(gatewayClass, gateway, route).
		WithStatusSubresource(&gatewayv1.HTTPRoute{}, &gatewayv1.GRPCRoute{}).
		WithInterceptorFuncs(funcs).
		Build()
}

// TestUpdateRouteStatus_DeletedRouteIsANonEvent pins that a route deleted
// between the read and the status write leaves nothing to report or retry.
func TestUpdateRouteStatus_DeletedRouteIsANonEvent(t *testing.T) {
	t.Parallel()

	for kind, build := range gwRoutes([]gatewayv1.ParentReference{{Name: "gw"}}) {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()

			route, newAccessor := build()
			cli := routeStatusClient(t, route, deletedBeforeStatusWrite())
			params := &routeStatusUpdateParams{k8sClient: cli, controllerName: "test", reconciledGeneration: 1}

			err := updateRouteStatusGeneric(context.Background(), params,
				types.NamespacedName{Name: "r", Namespace: "ns"}, newAccessor, routeBindingInfo{}, nil, nil)
			require.NoError(t, err)
		})
	}
}

// TestUpdateRouteStatus_OtherWriteErrorsStillFail pins the boundary: only the
// written route being gone is a non-event.
func TestUpdateRouteStatus_OtherWriteErrorsStillFail(t *testing.T) {
	t.Parallel()

	conflict := apierrors.NewConflict(schema.GroupResource{Group: gatewayv1.GroupName, Resource: "httproutes"}, "r", assert.AnError)

	for name, writeErr := range map[string]error{"conflict": conflict, "other": assert.AnError} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			route, newAccessor := gwRoutes([]gatewayv1.ParentReference{{Name: "gw"}})["HTTPRoute"]()
			cli := routeStatusClient(t, route, failingStatusWrite(writeErr))
			params := &routeStatusUpdateParams{k8sClient: cli, controllerName: "test", reconciledGeneration: 1}

			err := updateRouteStatusGeneric(context.Background(), params,
				types.NamespacedName{Name: "r", Namespace: "ns"}, newAccessor, routeBindingInfo{}, nil, nil)
			require.Error(t, err)
		})
	}
}

// TestRouteReconcile_ReleasingADeletedRouteIsANonEvent pins the release path
// for both route kinds: no reconcile error, no requeue, no error line.
func TestRouteReconcile_ReleasingADeletedRouteIsANonEvent(t *testing.T) {
	t.Parallel()

	parentRefs := []gatewayv1.ParentReference{{Name: "other-gw"}}
	request := ctrl.Request{NamespacedName: types.NamespacedName{Name: "r", Namespace: "default"}}

	t.Run("HTTPRoute", func(t *testing.T) {
		t.Parallel()

		route := &gatewayv1.HTTPRoute{
			ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: "default"},
			Spec:       gatewayv1.HTTPRouteSpec{CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: parentRefs}},
			Status:     gatewayv1.HTTPRouteStatus{RouteStatus: staleParentStatus()},
		}

		reconciler := &HTTPRouteReconciler{
			Client: staleStatusClient(t, deletedBeforeStatusWrite(), route), ControllerName: staleStatusController,
		}
		reconciler.startupComplete.Store(true)

		ctx, logs := debugLogCapture(context.Background(), t)

		result, err := reconciler.Reconcile(ctx, request)
		require.NoError(t, err)
		assert.Equal(t, ctrl.Result{}, result)
		assertNoErrorLines(t, logs)
	})

	t.Run("GRPCRoute", func(t *testing.T) {
		t.Parallel()

		route := &gatewayv1.GRPCRoute{
			ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: "default"},
			Spec:       gatewayv1.GRPCRouteSpec{CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: parentRefs}},
			Status:     gatewayv1.GRPCRouteStatus{RouteStatus: staleParentStatus()},
		}

		reconciler := &GRPCRouteReconciler{
			Client: staleStatusClient(t, deletedBeforeStatusWrite(), route), ControllerName: staleStatusController,
		}
		reconciler.startupComplete.Store(true)

		ctx, logs := debugLogCapture(context.Background(), t)

		result, err := reconciler.Reconcile(ctx, request)
		require.NoError(t, err)
		assert.Equal(t, ctrl.Result{}, result)
		assertNoErrorLines(t, logs)
	})
}

// TestReleaseOwnParentStatus_OtherWriteErrorsStillFail pins the release
// path's boundary.
func TestReleaseOwnParentStatus_OtherWriteErrorsStillFail(t *testing.T) {
	t.Parallel()

	route := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: "default"},
		Spec: gatewayv1.HTTPRouteSpec{CommonRouteSpec: gatewayv1.CommonRouteSpec{
			ParentRefs: []gatewayv1.ParentReference{{Name: "other-gw"}},
		}},
		Status: gatewayv1.HTTPRouteStatus{RouteStatus: staleParentStatus()},
	}
	cli := staleStatusClient(t, failingStatusWrite(assert.AnError), route)

	err := releaseOwnParentStatus(context.Background(), cli, staleStatusController,
		types.NamespacedName{Name: "r", Namespace: "default"}, newHTTPRouteAccessor)
	require.ErrorIs(t, err, assert.AnError)
}

// TestUpdateRouteStatus_RouteGoneAtTheFreshReadIsANonEvent covers the other
// half of the window: the route is already gone when the writer re-reads it.
func TestUpdateRouteStatus_RouteGoneAtTheFreshReadIsANonEvent(t *testing.T) {
	t.Parallel()

	route, newAccessor := gwRoutes([]gatewayv1.ParentReference{{Name: "gw"}})["GRPCRoute"]()
	cli := routeStatusClient(t, route, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*gatewayv1.GRPCRoute); ok {
				return apierrors.NewNotFound(schema.GroupResource{Group: gatewayv1.GroupName, Resource: "grpcroutes"}, key.Name)
			}

			return c.Get(ctx, key, obj, opts...)
		},
	})
	params := &routeStatusUpdateParams{k8sClient: cli, controllerName: "test", reconciledGeneration: 1}

	err := updateRouteStatusGeneric(context.Background(), params,
		types.NamespacedName{Name: "r", Namespace: "ns"}, newAccessor, routeBindingInfo{}, nil, nil)
	require.NoError(t, err)
}

func gatewayStatusFixtures() []client.Object {
	return []client.Object{
		&gatewayv1.Gateway{
			ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "default", Generation: 1},
			Spec: gatewayv1.GatewaySpec{
				GatewayClassName: "cloudflare-tunnel",
				Listeners:        []gatewayv1.Listener{{Name: "http", Port: 80, Protocol: "HTTP"}},
			},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "cf-credentials", Namespace: "default"},
			Data:       map[string][]byte{"api-token": []byte("test-token")},
		},
		&v1alpha1.GatewayClassConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "test-config"},
			Spec: v1alpha1.GatewayClassConfigSpec{
				CloudflareCredentialsSecretRef: &v1alpha1.SecretReference{Name: "cf-credentials", Namespace: "default"},
				TunnelID:                       "12345678-1234-1234-1234-123456789abc",
			},
		},
		&gatewayv1.GatewayClass{
			ObjectMeta: metav1.ObjectMeta{Name: "cloudflare-tunnel"},
			Spec: gatewayv1.GatewayClassSpec{
				ControllerName: "test-controller",
				ParametersRef: &gatewayv1.ParametersReference{
					Group: config.ParametersRefGroup, Kind: config.ParametersRefKind, Name: "test-config",
				},
			},
		},
	}
}

func gatewayStatusReconciler(funcs interceptor.Funcs) *GatewayReconciler {
	base := setupGatewayFakeClient()
	cli := fake.NewClientBuilder().
		WithScheme(base.Scheme()).
		WithObjects(gatewayStatusFixtures()...).
		WithStatusSubresource(&gatewayv1.Gateway{}).
		WithInterceptorFuncs(funcs).
		Build()

	return &GatewayReconciler{
		Client:         cli,
		Scheme:         cli.Scheme(),
		ControllerName: "test-controller",
		ConfigResolver: config.NewResolver(cli, "default", cfmetrics.NewNoopCollector(), verifiedClaims()),
	}
}

// TestGatewayStatus_DeletedGatewayIsANonEvent pins both Gateway status
// writers: the regular one, reached through a reconcile, and the
// configuration-error one.
func TestGatewayStatus_DeletedGatewayIsANonEvent(t *testing.T) {
	t.Parallel()

	key := types.NamespacedName{Name: "gw", Namespace: "default"}

	t.Run("status", func(t *testing.T) {
		t.Parallel()

		ctx, logs := debugLogCapture(context.Background(), t)

		result, err := gatewayStatusReconciler(deletedBeforeStatusWrite()).Reconcile(ctx, ctrl.Request{NamespacedName: key})
		require.NoError(t, err)
		assert.Equal(t, ctrl.Result{}, result)
		assertNoErrorLines(t, logs)
	})

	t.Run("configuration error", func(t *testing.T) {
		t.Parallel()

		reconciler := gatewayStatusReconciler(deletedBeforeStatusWrite())

		var gateway gatewayv1.Gateway
		require.NoError(t, reconciler.Get(context.Background(), key, &gateway))
		require.NoError(t, reconciler.setConfigErrorStatus(context.Background(), &gateway, assert.AnError))
	})

	t.Run("other write errors still fail", func(t *testing.T) {
		t.Parallel()

		reconciler := gatewayStatusReconciler(failingStatusWrite(assert.AnError))

		var gateway gatewayv1.Gateway
		require.NoError(t, reconciler.Get(context.Background(), key, &gateway))
		require.ErrorIs(t, reconciler.setConfigErrorStatus(context.Background(), &gateway, errors.New("unresolved")), assert.AnError)
	})
}

func TestListenerSetStatus_DeletedListenerSetIsANonEvent(t *testing.T) {
	t.Parallel()

	from := gatewayv1.NamespacesFromSame
	gc := managedGatewayClass()
	gw := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "infra"},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: gatewayv1.ObjectName(gc.Name),
			AllowedListeners: &gatewayv1.AllowedListeners{Namespaces: &gatewayv1.ListenerNamespaces{From: &from}},
			Listeners:        []gatewayv1.Listener{{Name: "gw-l1", Port: 80, Protocol: gatewayv1.HTTPProtocolType}},
		},
	}
	ls := &gatewayv1.ListenerSet{
		ObjectMeta: metav1.ObjectMeta{Name: "ls", Namespace: "infra"},
		Spec: gatewayv1.ListenerSetSpec{
			ParentRef: gatewayv1.ParentGatewayReference{Name: gatewayv1.ObjectName(gw.Name)},
			Listeners: []gatewayv1.ListenerEntry{{Name: "ls-l1", Port: 81, Protocol: gatewayv1.HTTPProtocolType}},
		},
	}

	for name, funcs := range map[string]interceptor.Funcs{
		"deleted":     deletedBeforeStatusWrite(),
		"other error": failingStatusWrite(assert.AnError),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cli := fake.NewClientBuilder().
				WithScheme(newListenerSetScheme(t)).
				WithObjects(gc.DeepCopy(), gw.DeepCopy(), ls.DeepCopy()).
				WithStatusSubresource(&gatewayv1.ListenerSet{}, &gatewayv1.Gateway{}).
				WithInterceptorFuncs(funcs).
				Build()
			reconciler := &ListenerSetReconciler{Client: cli, Scheme: cli.Scheme(), ControllerName: testListenerSetController}

			ctx, logs := debugLogCapture(context.Background(), t)

			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "ls", Namespace: "infra"}})
			if name == "deleted" {
				require.NoError(t, err)
				assertNoErrorLines(t, logs)
			} else {
				require.ErrorIs(t, err, assert.AnError)
			}
		})
	}
}
