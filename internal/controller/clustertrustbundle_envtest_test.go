//go:build envtest

package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// TestClusterTrustBundle_AgainstRealAPIServer pins the two things a fake
// client cannot: that a real manager's RESTMapper reports certificates.k8s.io/v1
// as served, and that a bundle the API server admitted resolves a policy that
// was invalid while the bundle was missing.
func TestClusterTrustBundle_AgainstRealAPIServer(t *testing.T) {
	ctx := context.Background()

	served, err := clusterTrustBundleServed(newUnstartedTestManager(t).GetRESTMapper())
	require.NoError(t, err)
	require.True(t, served, "the envtest API server serves certificates.k8s.io/v1 ClusterTrustBundle by default")

	r := &BackendTLSPolicyReconciler{Client: envK8sClient, Scheme: envScheme, ClusterTrustBundlesServed: true}
	policy := policyWithCARefs("default", "ctb", clusterTrustBundleRef("envtest-roots"))

	valid, invalid, err := r.validateCARefs(ctx, policy)
	require.NoError(t, err)
	assert.Zero(t, valid)
	require.Len(t, invalid, 1)
	assert.True(t, apierrors.IsNotFound(invalid[0]), "got %v", invalid[0])

	bundle := clusterTrustBundle("envtest-roots", string(testAuthority(t).CertificatePEM()))
	require.NoError(t, envK8sClient.Create(ctx, bundle))
	t.Cleanup(func() { _ = envK8sClient.Delete(context.Background(), bundle) })

	valid, invalid, err = r.validateCARefs(ctx, policy)
	require.NoError(t, err)
	assert.Equal(t, 1, valid)
	assert.Empty(t, invalid)
}
