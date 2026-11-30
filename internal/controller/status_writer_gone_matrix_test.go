package controller

import (
	"context"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	"sigs.k8s.io/gateway-api/pkg/consts"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/api/v1alpha1"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/config"
)

// goneAfterReads answers reads of objects of written's type with NotFound
// once reads of them have succeeded, as the API server does for an object
// deleted after the caller last saw it.
func goneAfterReads(written client.Object, reads int32) interceptor.Funcs {
	var seen atomic.Int32

	kind := reflect.TypeOf(written)

	return interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if reflect.TypeOf(obj) == kind && seen.Add(1) > reads {
				return apierrors.NewNotFound(schema.GroupResource{Resource: kind.String()}, key.Name)
			}

			return c.Get(ctx, key, obj, opts...)
		},
	}
}

// statusWriterCase is one status writer: run it against a client carrying
// funcs. readsBeforeWriter counts the reads of the written object the entry
// point makes before the writer's own fresh read.
type statusWriterCase struct {
	written           client.Object
	readsBeforeWriter int32
	run               func(t *testing.T, funcs interceptor.Funcs) error
}

func statusWriterCases() map[string]statusWriterCase {
	cases := map[string]statusWriterCase{
		"Gateway status": {
			written: &gatewayv1.Gateway{},
			run: func(_ *testing.T, funcs interceptor.Funcs) error {
				reconciler := gatewayStatusReconciler(funcs)
				gateway := gatewayStatusFixtures()[0].(*gatewayv1.Gateway)

				return reconciler.updateStatus(context.Background(), gateway,
					&config.ResolvedConfig{TunnelID: "12345678-1234-1234-1234-123456789abc"}, false)
			},
		},
		"Gateway configuration error": {
			written: &gatewayv1.Gateway{},
			run: func(_ *testing.T, funcs interceptor.Funcs) error {
				reconciler := gatewayStatusReconciler(funcs)
				gateway := gatewayStatusFixtures()[0].(*gatewayv1.Gateway)

				return reconciler.setConfigErrorStatus(context.Background(), gateway, errUnresolvedForTest)
			},
		},
		"ListenerSet":  {written: &gatewayv1.ListenerSet{}, run: runListenerSetStatus},
		"GatewayClass": {written: &gatewayv1.GatewayClass{}, run: runGatewayClassStatus},
		"GatewayClassConfig": {
			written:           &v1alpha1.GatewayClassConfig{},
			readsBeforeWriter: 1,
			run:               runGatewayClassConfigStatus,
		},
		"BackendTLSPolicy": {written: &gatewayv1.BackendTLSPolicy{}, run: runBackendTLSPolicyStatus},
	}

	for kind, build := range gwRoutes([]gatewayv1.ParentReference{{Name: "gw"}}) {
		route, newAccessor := build()

		cases[kind+" status"] = statusWriterCase{
			written: route,
			run: func(t *testing.T, funcs interceptor.Funcs) error {
				t.Helper()

				fresh, _ := build()
				params := &routeStatusUpdateParams{
					k8sClient: routeStatusClient(t, fresh, funcs), controllerName: "test", reconciledGeneration: 1,
				}

				return updateRouteStatusGeneric(context.Background(), params,
					types.NamespacedName{Name: "r", Namespace: "ns"}, newAccessor, routeBindingInfo{}, nil, nil)
			},
		}

		cases[kind+" release"] = statusWriterCase{
			written: route,
			run: func(t *testing.T, funcs interceptor.Funcs) error {
				t.Helper()

				fresh, _ := build()
				withStatus(fresh)
				fresh.SetNamespace("default")
				parentRefsOf(fresh, []gatewayv1.ParentReference{{Name: "other-gw"}})

				return releaseOwnParentStatus(context.Background(), staleStatusClient(t, funcs, fresh),
					staleStatusController, types.NamespacedName{Name: "r", Namespace: "default"}, newAccessor)
			},
		}
	}

	return cases
}

var errUnresolvedForTest = apierrors.NewServiceUnavailable("configuration unresolved")

func withStatus(route client.Object) {
	switch typed := route.(type) {
	case *gatewayv1.HTTPRoute:
		typed.Status.RouteStatus = staleParentStatus()
	case *gatewayv1.GRPCRoute:
		typed.Status.RouteStatus = staleParentStatus()
	}
}

func parentRefsOf(route client.Object, refs []gatewayv1.ParentReference) {
	switch typed := route.(type) {
	case *gatewayv1.HTTPRoute:
		typed.Spec.ParentRefs = refs
	case *gatewayv1.GRPCRoute:
		typed.Spec.ParentRefs = refs
	}
}

func runListenerSetStatus(t *testing.T, funcs interceptor.Funcs) error {
	t.Helper()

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

	cli := fake.NewClientBuilder().
		WithScheme(newListenerSetScheme(t)).
		WithObjects(gc, gw.DeepCopy(), ls.DeepCopy()).
		WithStatusSubresource(&gatewayv1.ListenerSet{}, &gatewayv1.Gateway{}).
		WithInterceptorFuncs(funcs).
		Build()
	reconciler := &ListenerSetReconciler{Client: cli, Scheme: cli.Scheme(), ControllerName: testListenerSetController}

	return reconciler.reconcileStatus(context.Background(), ls, gw)
}

func runGatewayClassStatus(t *testing.T, funcs interceptor.Funcs) error {
	t.Helper()

	scheme := gatewayClassSchemeWithConfig(t)
	class := &gatewayv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{Name: "cloudflare-tunnel", Generation: 1},
		Spec: gatewayv1.GatewayClassSpec{
			ControllerName: "cloudflare-tunnel-controller",
			ParametersRef:  classConfigRef("test-config"),
		},
	}
	cli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(gatewayAPICRDObjects(consts.BundleVersion, class, classConfigObject("test-config"))...).
		WithStatusSubresource(class).
		WithInterceptorFuncs(funcs).
		Build()
	reconciler := &GatewayClassReconciler{
		Client: cli, Scheme: scheme, ControllerName: "cloudflare-tunnel-controller", BundleVersionReader: cli,
	}

	return reconciler.updateStatus(context.Background(), types.NamespacedName{Name: "cloudflare-tunnel"}, 1)
}

func runGatewayClassConfigStatus(t *testing.T, funcs interceptor.Funcs) error {
	t.Helper()

	scheme := gatewayClassSchemeWithConfig(t)
	cfg := classConfigObject("test-config")
	cli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(cfg).
		WithStatusSubresource(cfg).
		WithInterceptorFuncs(funcs).
		Build()
	reconciler := &GatewayClassConfigReconciler{Client: cli, Scheme: scheme, DefaultNamespace: "default"}

	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-config"}})

	return err
}

func runBackendTLSPolicyStatus(t *testing.T, funcs interceptor.Funcs) error {
	t.Helper()

	scheme := newBackendTLSPolicyScheme(t)
	policy := backendTLSPolicyFor("ns", "p", "svc", "cm", time.Time{})
	cli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(policy).
		WithStatusSubresource(policy).
		WithInterceptorFuncs(funcs).
		Build()
	reconciler := &BackendTLSPolicyReconciler{Client: cli, Scheme: scheme, ControllerName: "test-controller"}
	gateway := *gatewayFor("ns", "our-gw", "cf-class")

	return reconciler.updateStatus(context.Background(), client.ObjectKey{Namespace: "ns", Name: "p"},
		uniformAncestors([]gatewayv1.Gateway{gateway}, acceptedConditions(policy.Generation)), policy.Generation)
}

// TestStatusWriters_ObjectGoneIsANonEvent pins, for every status writer in
// the controller, that the object it writes being deleted is not an error,
// whether it is gone at the writer's fresh read or between that read and the
// status update.
func TestStatusWriters_ObjectGoneIsANonEvent(t *testing.T) {
	t.Parallel()

	for name, tc := range statusWriterCases() {
		t.Run(name+"/gone before the fresh read", func(t *testing.T) {
			t.Parallel()

			require.NoError(t, tc.run(t, goneAfterReads(tc.written, tc.readsBeforeWriter)))
		})

		t.Run(name+"/gone before the status update", func(t *testing.T) {
			t.Parallel()

			require.NoError(t, tc.run(t, deletedBeforeStatusWrite()))
		})
	}
}
