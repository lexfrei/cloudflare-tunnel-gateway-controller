package controller

import (
	"context"
	"net/netip"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/api/v1alpha1"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/cfmetrics"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/config"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/render"
)

// TestGatewayInfraReconciler_RestrictedPolicyBeforeDeployment pins that a
// plane whose class restricts egress never runs without its policy: when the
// NetworkPolicy cannot be written, the Deployment is not created either.
func TestGatewayInfraReconciler_RestrictedPolicyBeforeDeployment(t *testing.T) {
	t.Parallel()

	for _, restrict := range []bool{true, false} {
		objects := infraFixtures(t)
		for _, obj := range objects {
			if classConfig, ok := obj.(*v1alpha1.GatewayClassConfig); ok {
				classConfig.Spec.RestrictPerGatewayEgress = restrict
			}
		}

		scheme := runtime.NewScheme()
		require.NoError(t, gatewayv1.Install(scheme))
		require.NoError(t, v1alpha1.AddToScheme(scheme))
		require.NoError(t, corev1.AddToScheme(scheme))
		require.NoError(t, appsv1.AddToScheme(scheme))
		require.NoError(t, autoscalingv2.AddToScheme(scheme))
		require.NoError(t, networkingv1.AddToScheme(scheme))

		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objects...).
			WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, cli client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*networkingv1.NetworkPolicy); ok {
						return apierrors.NewForbidden(networkingv1.Resource("networkpolicies"), obj.GetName(), assert.AnError)
					}

					return cli.Create(ctx, obj, opts...)
				},
			}).Build()

		reconciler := &GatewayInfraReconciler{
			Client:              fakeClient,
			Scheme:              scheme,
			ControllerName:      "cf.k8s.lex.la/tunnel-controller",
			ConfigResolver:      config.NewResolver(fakeClient, "cf-system", cfmetrics.NewNoopCollector(), verifiedClaims()),
			RenderDefaults:      render.Defaults{ProxyImage: "ghcr.io/example/proxy:v1.2.3"},
			ControllerNamespace: "cf-system",
			RenderNetworkPolicy: true,
			CloudflareIPRanges:  []netip.Prefix{netip.MustParsePrefix("173.245.48.0/20")},
		}

		_, err := reconciler.Reconcile(context.Background(), ctrl.Request{
			NamespacedName: types.NamespacedName{Name: "edge", Namespace: infraNamespace},
		})
		require.Error(t, err)

		deployErr := fakeClient.Get(context.Background(),
			types.NamespacedName{Name: "cf-proxy-edge", Namespace: infraNamespace}, &appsv1.Deployment{})
		if restrict {
			assert.True(t, apierrors.IsNotFound(deployErr), "no restricted plane may run before its policy: %v", deployErr)
		} else {
			assert.NoError(t, deployErr, "an unrestricted plane keeps the existing order: Deployment first")
		}
	}
}

// TestGatewayInfraReconciler_UnusableRangesSpareUnrestrictedClasses pins that
// a --cloudflare-ip-ranges the controller could not use touches only the
// classes asking for the restriction: a class without it renders its plane
// and the ingress-only policy as before.
func TestGatewayInfraReconciler_UnusableRangesSpareUnrestrictedClasses(t *testing.T) {
	t.Parallel()

	reconciler := newInfraReconciler(t, infraFixtures(t)...)
	reconciler.ConfigResolver = config.NewResolver(reconciler.Client, "cf-system", cfmetrics.NewNoopCollector(),
		verifiedClaims(), config.WithPerGatewayEgressProblem("the controller has an unparsable --cloudflare-ip-ranges"))
	reconcileEdge(t, reconciler)

	ctx := context.Background()
	require.NoError(t, reconciler.Get(ctx,
		types.NamespacedName{Name: "cf-proxy-edge", Namespace: infraNamespace}, &appsv1.Deployment{}))

	var netpol networkingv1.NetworkPolicy
	require.NoError(t, reconciler.Get(ctx,
		types.NamespacedName{Name: "cf-proxy-edge-netpol", Namespace: infraNamespace}, &netpol))
	assert.Equal(t, []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}, netpol.Spec.PolicyTypes)
	assert.Empty(t, netpol.Spec.Egress)
}

// TestGatewayInfraReconciler_HostBitsRenderTheCanonicalNetwork pins that a
// range written with host bits reaches the policy as its network.
func TestGatewayInfraReconciler_HostBitsRenderTheCanonicalNetwork(t *testing.T) {
	t.Parallel()

	ranges, problem := perGatewayEgressSetup(logr.Discard(), true, []string{"173.245.48.1/20", "2400:cb00::1/32"})
	require.Empty(t, problem)

	objects := infraFixtures(t)
	for _, obj := range objects {
		if classConfig, ok := obj.(*v1alpha1.GatewayClassConfig); ok {
			classConfig.Spec.RestrictPerGatewayEgress = true
		}
	}

	reconciler := newInfraReconciler(t, objects...)
	reconciler.CloudflareIPRanges = ranges
	reconcileEdge(t, reconciler)

	var netpol networkingv1.NetworkPolicy
	require.NoError(t, reconciler.Get(context.Background(),
		types.NamespacedName{Name: "cf-proxy-edge-netpol", Namespace: infraNamespace}, &netpol))
	require.Len(t, netpol.Spec.Egress, 3)
	assert.Equal(t, []networkingv1.NetworkPolicyPeer{
		{IPBlock: &networkingv1.IPBlock{CIDR: "173.245.48.0/20"}},
		{IPBlock: &networkingv1.IPBlock{CIDR: "2400:cb00::/32"}},
	}, netpol.Spec.Egress[1].To)
}
