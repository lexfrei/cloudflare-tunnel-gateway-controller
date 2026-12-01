package controller

import (
	"context"
	"fmt"

	"github.com/cockroachdb/errors"
	certificatesv1 "k8s.io/api/certificates/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// clusterTrustBundleKind is the Kind of a BackendTLSPolicy CA reference to a
// cluster-scoped certificates.k8s.io ClusterTrustBundle (Extended support).
const clusterTrustBundleKind = "ClusterTrustBundle"

var errClusterTrustBundleNotServed = errors.New("the ClusterTrustBundle API certificates.k8s.io/v1 is not served " +
	"by this cluster; it is served by default from Kubernetes 1.37, and the controller needs a restart " +
	"after the API becomes available")

// clusterTrustBundleServed reports whether the API server serves
// certificates.k8s.io/v1 ClusterTrustBundle. A failed discovery is returned as
// an error rather than as "not served": the answer is fixed for the life of
// the process, and the watches it gates cannot be added later.
func clusterTrustBundleServed(mapper meta.RESTMapper) (bool, error) {
	_, err := mapper.RESTMapping(
		schema.GroupKind{Group: certificatesv1.GroupName, Kind: clusterTrustBundleKind},
		certificatesv1.SchemeGroupVersion.Version,
	)

	switch {
	case err == nil:
		return true, nil
	case meta.IsNoMatchError(err):
		return false, nil
	default:
		return false, errors.Wrap(err, "discovering the ClusterTrustBundle API")
	}
}

func isClusterTrustBundleRef(ref gatewayv1.LocalObjectReference) bool {
	return string(ref.Group) == certificatesv1.GroupName && string(ref.Kind) == clusterTrustBundleKind
}

// getClusterTrustBundlePEM returns the bundle's trust anchors, or
// errClusterTrustBundleNotServed without a request when the API is not served.
// Read errors are returned unchanged so callers can switch on NotFound.
func getClusterTrustBundlePEM(ctx context.Context, c client.Reader, served bool, name string) (string, error) {
	if !served {
		return "", fmt.Errorf("ClusterTrustBundle %s: %w", name, errClusterTrustBundleNotServed)
	}

	var bundle certificatesv1.ClusterTrustBundle
	if err := c.Get(ctx, client.ObjectKey{Name: name}, &bundle); err != nil {
		return "", fmt.Errorf("get ClusterTrustBundle %s: %w", name, err)
	}

	return bundle.Spec.TrustBundle, nil
}

func policyReferencesClusterTrustBundle(policy *gatewayv1.BackendTLSPolicy, name string) bool {
	for _, ref := range policy.Spec.Validation.CACertificateRefs {
		if isClusterTrustBundleRef(ref) && string(ref.Name) == name {
			return true
		}
	}

	return false
}

// policiesReferencingClusterTrustBundle lists the BackendTLSPolicies, in every
// namespace, that name the bundle as a CA source. A list error yields none.
func policiesReferencingClusterTrustBundle(ctx context.Context, c client.Reader, name string) []reconcile.Request {
	var policies gatewayv1.BackendTLSPolicyList
	if err := c.List(ctx, &policies); err != nil {
		return nil
	}

	var requests []reconcile.Request

	for policyIdx := range policies.Items {
		policy := &policies.Items[policyIdx]
		if policyReferencesClusterTrustBundle(policy, name) {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(policy)})
		}
	}

	return requests
}

// policiesForClusterTrustBundleChange enqueues every BackendTLSPolicy that
// references the changed bundle, so a bundle created, edited or deleted after
// the policy flips its status.
func (r *BackendTLSPolicyReconciler) policiesForClusterTrustBundleChange(ctx context.Context, obj client.Object) []reconcile.Request {
	return policiesReferencingClusterTrustBundle(ctx, r.Client, obj.GetName())
}
