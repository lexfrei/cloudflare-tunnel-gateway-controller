package config_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/api/v1alpha1"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/cfmetrics"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/config"
)

func egressFixtures(t *testing.T, restrict bool) []runtime.Object {
	t.Helper()

	objects := classFixtures()
	for _, obj := range objects {
		if classConfig, ok := obj.(*v1alpha1.GatewayClassConfig); ok {
			classConfig.Spec.RestrictPerGatewayEgress = restrict
		}
	}

	return append(objects,
		&v1alpha1.GatewayConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "edge-config", Namespace: testGwNamespace},
			Spec: v1alpha1.GatewayConfigSpec{
				TunnelTokenSecretRef: v1alpha1.LocalSecretReference{Name: "edge-tunnel-token"},
			},
		},
		tokenSecret(t), generatedAuthSecret())
}

func egressResolver(t *testing.T, restrict bool, opts ...config.ResolverOption) *config.Resolver {
	t.Helper()

	builder := fake.NewClientBuilder().WithScheme(perGatewayScheme(t)).
		WithRuntimeObjects(egressFixtures(t, restrict)...)

	return config.NewResolver(builder.Build(), "cf-system", cfmetrics.NewNoopCollector(), opts...)
}

// TestResolveForGateway_CarriesTheEgressRestriction pins that the class's
// switch reaches the render for a Gateway with its own parametersRef, which
// otherwise never reads its class.
func TestResolveForGateway_CarriesTheEgressRestriction(t *testing.T) {
	t.Parallel()

	gateway := gatewayWithInfra("cf.k8s.lex.la", "GatewayConfig", "edge-config")

	for _, restrict := range []bool{true, false} {
		resolved, err := egressResolver(t, restrict).ResolveForGateway(context.Background(), gateway)
		require.NoError(t, err)
		require.NotNil(t, resolved)
		assert.Equal(t, restrict, resolved.RestrictEgress)
	}
}

// TestResolveForGateway_UnrenderableEgressRestrictionIsInvalidParameters pins
// the fail-closed path: a class asking for the restriction on a controller
// that cannot render it refuses the plane on every resolve path, naming why.
func TestResolveForGateway_UnrenderableEgressRestrictionIsInvalidParameters(t *testing.T) {
	t.Parallel()

	const problem = "the controller has no --cloudflare-ip-ranges"

	gateway := gatewayWithInfra("cf.k8s.lex.la", "GatewayConfig", "edge-config")
	resolver := egressResolver(t, true, config.WithPerGatewayEgressProblem(problem))

	_, err := resolver.ResolveForGateway(context.Background(), gateway)
	require.Error(t, err)
	assert.True(t, errors.Is(err, config.ErrInvalidParameters), "must surface as InvalidParameters: %v", err)
	assert.Contains(t, err.Error(), problem)
	assert.Contains(t, err.Error(), "restrictPerGatewayEgress")
	assert.Contains(t, err.Error(), "a running data plane is not restricted by it and keeps its previous NetworkPolicy")

	_, err = resolver.ResolveStatusConfigForGateway(context.Background(), gateway)
	require.Error(t, err)
	assert.True(t, errors.Is(err, config.ErrInvalidParameters), "the status path must refuse too: %v", err)

	off := egressResolver(t, false, config.WithPerGatewayEgressProblem(problem))
	resolved, err := off.ResolveForGateway(context.Background(), gateway)
	require.NoError(t, err, "a class that does not ask for the restriction is not refused")
	assert.False(t, resolved.RestrictEgress)
}

// TestResolveForGateway_MissingClassConfigIsRetried pins that reading the
// switch does not turn a GatewayClassConfig that is missing, perhaps
// mid-apply, into a refusal of a Gateway with its own parametersRef: it stays
// a retryable error, as for the tunnel policy read.
func TestResolveForGateway_MissingClassConfigIsRetried(t *testing.T) {
	t.Parallel()

	objects := slices.DeleteFunc(egressFixtures(t, true), func(obj runtime.Object) bool {
		_, isClassConfig := obj.(*v1alpha1.GatewayClassConfig)

		return isClassConfig
	})

	resolver := config.NewResolver(
		fake.NewClientBuilder().WithScheme(perGatewayScheme(t)).WithRuntimeObjects(objects...).Build(),
		"cf-system", cfmetrics.NewNoopCollector())

	_, err := resolver.ResolveForGateway(context.Background(), gatewayWithInfra("cf.k8s.lex.la", "GatewayConfig", "edge-config"))
	require.Error(t, err)
	assert.False(t, errors.Is(err, config.ErrInvalidParameters), "a missing class must be retried, not refused: %v", err)
}
