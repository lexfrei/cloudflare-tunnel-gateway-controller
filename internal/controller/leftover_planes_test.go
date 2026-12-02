package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/render"
)

// planeDeployment builds a Gateway-controlled rendered-plane Deployment.
func planeDeployment(name, namespace, gateway string) *appsv1.Deployment {
	controllerTrue := true

	return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name:      name,
		Namespace: namespace,
		Labels:    map[string]string{render.GatewayLabel: gateway},
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "gateway.networking.k8s.io/v1",
			Kind:       "Gateway",
			Name:       gateway,
			UID:        types.UID("uid-" + gateway),
			Controller: &controllerTrue,
		}},
	}}
}

// TestLeftoverDedicatedPlanes pins the startup detection the controller runs when
// per-Gateway data planes are disabled: a previously-rendered dedicated proxy
// Deployment (Gateway-controlled, carrying the render label, and whose
// Gateway's class THIS controller manages) cannot be torn down — the infra
// reconciler is off and the write RBAC is withdrawn — so it keeps serving its
// last-pushed routes while its Gateway reports Accepted=False. The operator
// must hear about each one; this is what finds them.
//
// The scope matters as much as the find: only Gateway-controlled Deployments
// count (the render label alone can be put on anything by anyone able to
// label a Deployment), and only Gateways whose GatewayClass carries THIS
// controller's controllerName — a second installation's healthy, actively
// managed planes must never be reported as leftovers of this one, or the
// warning would tell the operator to delete the neighbour's Gateways.
func TestLeftoverDedicatedPlanes(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(gatewayv1.Install(scheme))

	objs := []struct{ class, controller string }{
		{"ours", "test-controller"},
		{"theirs", "other-controller"},
	}

	builder := fake.NewClientBuilder().WithScheme(scheme)
	for _, o := range objs {
		builder = builder.WithObjects(&gatewayv1.GatewayClass{
			ObjectMeta: metav1.ObjectMeta{Name: o.class},
			Spec:       gatewayv1.GatewayClassSpec{ControllerName: gatewayv1.GatewayController(o.controller)},
		})
	}

	gatewayOf := func(name, namespace, class string) *gatewayv1.Gateway {
		return &gatewayv1.Gateway{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, UID: types.UID("uid-" + name)},
			Spec:       gatewayv1.GatewaySpec{GatewayClassName: gatewayv1.ObjectName(class)},
		}
	}

	cli := builder.WithObjects(
		// Ours: reported.
		gatewayOf("edge", "tenant-a", "ours"),
		planeDeployment("cf-proxy-edge", "tenant-a", "edge"),
		// Another installation's healthy plane: same shape, foreign
		// controllerName — never reported.
		gatewayOf("edge", "tenant-b", "theirs"),
		planeDeployment("cf-proxy-edge", "tenant-b", "edge"),
		// Gateway already deleted: ownerRef GC collects the Deployment, so
		// there is nothing for the operator to act on — not reported.
		planeDeployment("cf-proxy-gone", "tenant-c", "gone"),
		// Gateway deleted and recreated under the same name: the Deployment's
		// controller ref names the old UID, so it belongs to the deleted
		// Gateway (ownerRef GC collects it) — not reported against the new one.
		&gatewayv1.Gateway{
			ObjectMeta: metav1.ObjectMeta{Name: "recreated", Namespace: "tenant-e", UID: "uid-replacement"},
			Spec:       gatewayv1.GatewaySpec{GatewayClassName: "ours"},
		},
		planeDeployment("cf-proxy-recreated", "tenant-e", "recreated"),
		// Label without the Gateway owner: not a rendered plane.
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
			Name:      "labelled-by-hand",
			Namespace: "tenant-d",
			Labels:    map[string]string{render.GatewayLabel: "whatever"},
		}},
	).Build()

	found, err := leftoverDedicatedPlanes(context.Background(), cli, "test-controller")
	require.NoError(t, err)
	assert.Equal(t, []string{"tenant-a/cf-proxy-edge (Gateway edge)"}, found)
}

var errLeftoverListUnavailable = errors.New("list unavailable")

// leftoverFixtureScheme registers what the leftover scan reads.
func leftoverFixtureScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(gatewayv1.Install(scheme))

	return scheme
}

// leftoverGateway is a Gateway of the class "ours" owning a rendered plane.
func leftoverGateway(name, namespace string) *gatewayv1.Gateway {
	return &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, UID: types.UID("uid-" + name)},
		Spec:       gatewayv1.GatewaySpec{GatewayClassName: "ours"},
	}
}

func ourClass() *gatewayv1.GatewayClass {
	return &gatewayv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{Name: "ours"},
		Spec:       gatewayv1.GatewayClassSpec{ControllerName: "test-controller"},
	}
}

// TestLeftoverDedicatedPlanes_ListFailureIsReturnedWrapped pins that a failed
// Deployment list is an error to the caller, naming what failed, with nothing
// reported as found.
func TestLeftoverDedicatedPlanes_ListFailureIsReturnedWrapped(t *testing.T) {
	t.Parallel()

	boom := errLeftoverListUnavailable
	cli := interceptor.NewClient(
		fake.NewClientBuilder().WithScheme(leftoverFixtureScheme()).Build(),
		interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return boom
			},
		})

	found, err := leftoverDedicatedPlanes(context.Background(), cli, "test-controller")
	require.ErrorIs(t, err, boom)
	assert.Contains(t, err.Error(), "listing rendered proxy Deployments")
	assert.Empty(t, found)
}

// TestLeftoverDedicatedPlanes_BadEntryDoesNotHideOthers pins that one
// Deployment whose owner cannot be read (a failure other than NotFound), or
// whose class cannot be read, does not abort the scan: the leftovers found
// elsewhere are still returned, alongside an error naming the bad entry.
func TestLeftoverDedicatedPlanes_BadEntryDoesNotHideOthers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// badClass is the GatewayClass the failing entry's Gateway names.
		badClass string
		failOn   func(obj client.Object, key client.ObjectKey) bool
		wantErr  string
	}{
		{
			name:     "owning Gateway read fails",
			badClass: "ours",
			failOn: func(obj client.Object, key client.ObjectKey) bool {
				_, isGateway := obj.(*gatewayv1.Gateway)

				return isGateway && key.Name == "bad"
			},
			wantErr: "reading the owning Gateway tenant-a/bad",
		},
		{
			name:     "class read fails for one Gateway",
			badClass: "broken",
			failOn: func(obj client.Object, key client.ObjectKey) bool {
				_, isClass := obj.(*gatewayv1.GatewayClass)

				return isClass && key.Name == "broken"
			},
			wantErr: "classifying the owning Gateway tenant-a/bad",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			bad := leftoverGateway("bad", "tenant-a")
			bad.Spec.GatewayClassName = gatewayv1.ObjectName(tt.badClass)

			base := fake.NewClientBuilder().WithScheme(leftoverFixtureScheme()).WithObjects(
				ourClass(),
				&gatewayv1.GatewayClass{
					ObjectMeta: metav1.ObjectMeta{Name: "broken"},
					Spec:       gatewayv1.GatewayClassSpec{ControllerName: "test-controller"},
				},
				bad, planeDeployment("cf-proxy-bad", "tenant-a", "bad"),
				leftoverGateway("good", "tenant-a"), planeDeployment("cf-proxy-good", "tenant-a", "good"),
			).Build()

			boom := errAPIServerUnavailable
			cli := interceptor.NewClient(base, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if tt.failOn(obj, key) {
						return boom
					}

					return c.Get(ctx, key, obj, opts...)
				},
			})

			found, err := leftoverDedicatedPlanes(context.Background(), cli, "test-controller")
			require.ErrorIs(t, err, boom, "the skipped entry is still reported to the caller")
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Equal(t, []string{"tenant-a/cf-proxy-good (Gateway good)"}, found,
				"a bad entry must not hide the leftovers found elsewhere")
		})
	}
}
