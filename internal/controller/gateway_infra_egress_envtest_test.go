//go:build envtest

package controller

import (
	"context"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/api/v1alpha1"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/cfmetrics"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/config"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/render"
)

const egressControllerName = "cf.k8s.lex.la/egress-test-controller"

var egressTestRanges = []netip.Prefix{
	netip.MustParsePrefix("173.245.48.0/20"),
	netip.MustParsePrefix("2400:cb00::/32"),
}

// egressEnv is one isolated per-Gateway setup in the envtest apiserver: its
// own namespace, GatewayClass and GatewayClassConfig, so no other test's
// Gateways share its arbitration or quota listings.
type egressEnv struct {
	namespace string
	class     string
	gateway   types.NamespacedName
	netpol    types.NamespacedName
}

func newEgressEnv(ctx context.Context, t *testing.T, restrict bool) egressEnv {
	t.Helper()

	namespace := driftNamespace(ctx, t)
	class := "egress-" + namespace

	require.NoError(t, envK8sClient.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "class-credentials", Namespace: namespace},
		Data:       map[string][]byte{"api-token": []byte("class-api-token")},
	}))
	require.NoError(t, envK8sClient.Create(ctx, &v1alpha1.GatewayClassConfig{
		ObjectMeta: metav1.ObjectMeta{Name: class},
		Spec: v1alpha1.GatewayClassConfigSpec{
			TunnelID: "99999999-9999-4999-8999-999999999999",
			CloudflareCredentialsSecretRef: &v1alpha1.SecretReference{
				Name: "class-credentials", Namespace: namespace,
			},
			RestrictPerGatewayEgress: restrict,
		},
	}))
	require.NoError(t, envK8sClient.Create(ctx, &gatewayv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{Name: class},
		Spec: gatewayv1.GatewayClassSpec{
			ControllerName: egressControllerName,
			ParametersRef: &gatewayv1.ParametersReference{
				Group: "cf.k8s.lex.la", Kind: "GatewayClassConfig", Name: class,
			},
		},
	}))
	require.NoError(t, envK8sClient.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "edge-token", Namespace: namespace},
		Data:       map[string][]byte{"tunnel-token": []byte(infraTunnelToken(t))},
	}))
	require.NoError(t, envK8sClient.Create(ctx, &v1alpha1.GatewayConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "edge-config", Namespace: namespace},
		Spec: v1alpha1.GatewayConfigSpec{
			TunnelTokenSecretRef: v1alpha1.LocalSecretReference{Name: "edge-token"},
		},
	}))
	require.NoError(t, envK8sClient.Create(ctx, &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "edge", Namespace: namespace},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: gatewayv1.ObjectName(class),
			Listeners:        []gatewayv1.Listener{{Name: "http", Port: 80, Protocol: gatewayv1.HTTPProtocolType}},
			Infrastructure: &gatewayv1.GatewayInfrastructure{
				ParametersRef: &gatewayv1.LocalParametersReference{
					Group: "cf.k8s.lex.la", Kind: "GatewayConfig", Name: "edge-config",
				},
			},
		},
	}))

	t.Cleanup(func() {
		background := context.WithoutCancel(ctx)
		_ = envK8sClient.Delete(background, &gatewayv1.GatewayClass{ObjectMeta: metav1.ObjectMeta{Name: class}})
		_ = envK8sClient.Delete(background, &v1alpha1.GatewayClassConfig{ObjectMeta: metav1.ObjectMeta{Name: class}})
	})

	return egressEnv{
		namespace: namespace,
		class:     class,
		gateway:   types.NamespacedName{Name: "edge", Namespace: namespace},
		netpol:    types.NamespacedName{Name: "cf-proxy-edge-netpol", Namespace: namespace},
	}
}

// egressInfraReconciler is the infra reconciler as the controller wires it,
// with problem standing for what perGatewayEgressProblem reported at start.
func egressInfraReconciler(problem string, ranges []netip.Prefix) *GatewayInfraReconciler {
	return &GatewayInfraReconciler{
		Client:         envK8sClient,
		Scheme:         envScheme,
		ControllerName: egressControllerName,
		ConfigResolver: config.NewResolver(envK8sClient, "default", cfmetrics.NewNoopCollector(),
			verifiedClaims(), config.WithPerGatewayEgressProblem(problem)),
		RenderDefaults:      render.Defaults{ProxyImage: "example.com/proxy:v1"},
		ControllerNamespace: "cf-system",
		RenderNetworkPolicy: true,
		CloudflareIPRanges:  ranges,
	}
}

func (e egressEnv) reconcileInfra(ctx context.Context, t *testing.T, reconciler *GatewayInfraReconciler) {
	t.Helper()

	_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: e.gateway})
	require.NoError(t, err)
}

func (e egressEnv) policy(ctx context.Context, t *testing.T) networkingv1.NetworkPolicy {
	t.Helper()

	var netpol networkingv1.NetworkPolicy
	require.NoError(t, envK8sClient.Get(ctx, e.netpol, &netpol))

	return netpol
}

func (e egressEnv) setRestriction(ctx context.Context, t *testing.T, restrict bool) {
	t.Helper()

	var classConfig v1alpha1.GatewayClassConfig
	require.NoError(t, envK8sClient.Get(ctx, types.NamespacedName{Name: e.class}, &classConfig))
	classConfig.Spec.RestrictPerGatewayEgress = restrict
	require.NoError(t, envK8sClient.Update(ctx, &classConfig))
}

func assertRestricted(t *testing.T, netpol networkingv1.NetworkPolicy) {
	t.Helper()

	assert.Equal(t,
		[]networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
		netpol.Spec.PolicyTypes)
	require.Len(t, netpol.Spec.Egress, 3)
	assert.Equal(t,
		[]networkingv1.NetworkPolicyPeer{
			{IPBlock: &networkingv1.IPBlock{CIDR: "173.245.48.0/20"}},
			{IPBlock: &networkingv1.IPBlock{CIDR: "2400:cb00::/32"}},
		},
		netpol.Spec.Egress[1].To)
}

func assertIngressOnly(t *testing.T, netpol networkingv1.NetworkPolicy) {
	t.Helper()

	assert.Equal(t, []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}, netpol.Spec.PolicyTypes)
	assert.Empty(t, netpol.Spec.Egress)
}

// TestGatewayInfraReconciler_EgressRestrictionAgainstAPIServer pins the class
// switch end to end at the object level: on renders the restricted rules, a
// manual edit of them is healed, off returns the policy to ingress-only, and
// an unchanged class renders what it rendered before the switch existed.
func TestGatewayInfraReconciler_EgressRestrictionAgainstAPIServer(t *testing.T) {
	ctx := context.Background()

	t.Run("off by default", func(t *testing.T) {
		env := newEgressEnv(ctx, t, false)
		env.reconcileInfra(ctx, t, egressInfraReconciler("", egressTestRanges))

		assertIngressOnly(t, env.policy(ctx, t))
	})

	t.Run("on, drift healed, then off", func(t *testing.T) {
		env := newEgressEnv(ctx, t, true)
		reconciler := egressInfraReconciler("", egressTestRanges)

		env.reconcileInfra(ctx, t, reconciler)
		assertRestricted(t, env.policy(ctx, t))

		edited := env.policy(ctx, t)
		edited.Spec.Egress = append(edited.Spec.Egress, networkingv1.NetworkPolicyEgressRule{
			To: []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0"}}},
		})
		require.NoError(t, envK8sClient.Update(ctx, &edited))

		env.reconcileInfra(ctx, t, reconciler)
		assertRestricted(t, env.policy(ctx, t))

		edited = env.policy(ctx, t)
		edited.Spec.PolicyTypes = []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}
		edited.Spec.Egress = nil
		require.NoError(t, envK8sClient.Update(ctx, &edited))

		env.reconcileInfra(ctx, t, reconciler)
		assertRestricted(t, env.policy(ctx, t))

		env.setRestriction(ctx, t, false)
		env.reconcileInfra(ctx, t, reconciler)
		assertIngressOnly(t, env.policy(ctx, t))
	})
}

// TestGatewayInfraReconciler_UnrenderableEgressRestrictionAgainstAPIServer
// pins what an unservable restriction does. A new plane is never rendered and
// the Gateway reads Accepted=False/InvalidParameters naming the cause. A plane
// already running when its Gateway turns InvalidParameters is left as it was,
// its NetworkPolicy included: the infra reconciler keeps the last good render
// on any InvalidParameters rather than tear down a serving proxy.
func TestGatewayInfraReconciler_UnrenderableEgressRestrictionAgainstAPIServer(t *testing.T) {
	ctx := context.Background()

	const noRanges = "the controller has no --cloudflare-ip-ranges"

	t.Run("a new plane is not rendered", func(t *testing.T) {
		env := newEgressEnv(ctx, t, true)
		env.reconcileInfra(ctx, t, egressInfraReconciler(noRanges, nil))

		err := envK8sClient.Get(ctx, types.NamespacedName{Name: "cf-proxy-edge", Namespace: env.namespace},
			&appsv1.Deployment{})
		assert.Error(t, err, "no Deployment may run without the policy the class asks for")
		assert.Error(t, envK8sClient.Get(ctx, env.netpol, &networkingv1.NetworkPolicy{}))

		accepted := env.reconcileStatus(ctx, t, noRanges)
		assert.Contains(t, accepted.Message, noRanges)
		assert.Contains(t, accepted.Message, "restrictPerGatewayEgress")
	})

	t.Run("no NetworkPolicy rendering", func(t *testing.T) {
		const noPolicy = "the controller runs with --render-network-policy=false"

		env := newEgressEnv(ctx, t, true)
		reconciler := egressInfraReconciler(noPolicy, egressTestRanges)
		reconciler.RenderNetworkPolicy = false
		env.reconcileInfra(ctx, t, reconciler)

		assert.Error(t, envK8sClient.Get(ctx, types.NamespacedName{Name: "cf-proxy-edge", Namespace: env.namespace},
			&appsv1.Deployment{}))

		accepted := env.reconcileStatus(ctx, t, noPolicy)
		assert.Contains(t, accepted.Message, noPolicy)
		assert.Contains(t, accepted.Message, "keeps its previous NetworkPolicy",
			"the longer of the two causes must still fit the condition message")
	})

	t.Run("an unparsable range list", func(t *testing.T) {
		const unparsable = "the controller has an unparsable --cloudflare-ip-ranges"

		env := newEgressEnv(ctx, t, true)
		env.reconcileInfra(ctx, t, egressInfraReconciler(unparsable, nil))

		assert.Error(t, envK8sClient.Get(ctx, types.NamespacedName{Name: "cf-proxy-edge", Namespace: env.namespace},
			&appsv1.Deployment{}))

		accepted := env.reconcileStatus(ctx, t, unparsable)
		assert.Contains(t, accepted.Message, unparsable)
		assert.Contains(t, accepted.Message, "keeps its previous NetworkPolicy",
			"the cause must still fit the condition message")
	})

	t.Run("a running plane is left as it was", func(t *testing.T) {
		env := newEgressEnv(ctx, t, false)
		env.reconcileInfra(ctx, t, egressInfraReconciler(noRanges, nil))
		assertIngressOnly(t, env.policy(ctx, t))

		env.setRestriction(ctx, t, true)
		env.reconcileInfra(ctx, t, egressInfraReconciler(noRanges, nil))

		require.NoError(t, envK8sClient.Get(ctx,
			types.NamespacedName{Name: "cf-proxy-edge", Namespace: env.namespace}, &appsv1.Deployment{}),
			"InvalidParameters keeps the last good render")
		assertIngressOnly(t, env.policy(ctx, t))

		accepted := env.reconcileStatus(ctx, t, noRanges)
		assert.Contains(t, accepted.Message, "is not restricted by it and keeps its previous NetworkPolicy",
			"the condition must say the running plane is not restricted")
	})

	t.Run("a plane rendered restricted keeps its restriction", func(t *testing.T) {
		env := newEgressEnv(ctx, t, true)
		env.reconcileInfra(ctx, t, egressInfraReconciler("", egressTestRanges))
		assertRestricted(t, env.policy(ctx, t))

		env.reconcileInfra(ctx, t, egressInfraReconciler(noRanges, nil))
		assertRestricted(t, env.policy(ctx, t))

		accepted := env.reconcileStatus(ctx, t, noRanges)
		assert.NotContains(t, accepted.Message, "unrestricted",
			"the plane still carries its restricted policy, so the condition must not claim otherwise")
	})
}

func (e egressEnv) reconcileStatus(ctx context.Context, t *testing.T, problem string) metav1.Condition {
	t.Helper()

	reconciler := &GatewayReconciler{
		Client:         envK8sClient,
		Scheme:         envScheme,
		ControllerName: egressControllerName,
		ConfigResolver: config.NewResolver(envK8sClient, "default", cfmetrics.NewNoopCollector(),
			verifiedClaims(), config.WithPerGatewayEgressProblem(problem)),
		ProxyImage: "example.com/proxy:v1",
	}

	_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: e.gateway})
	require.NoError(t, err)

	var gateway gatewayv1.Gateway
	require.NoError(t, envK8sClient.Get(ctx, e.gateway, &gateway))

	accepted := findCondition(gateway.Status.Conditions, string(gatewayv1.GatewayConditionAccepted))
	require.NotNil(t, accepted)
	assert.Equal(t, metav1.ConditionFalse, accepted.Status)
	assert.Equal(t, string(gatewayv1.GatewayReasonInvalidParameters), accepted.Reason)

	return *accepted
}
