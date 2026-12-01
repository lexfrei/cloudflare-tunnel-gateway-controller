package controller

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	certificatesv1 "k8s.io/api/certificates/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

var errSimulatedDiscovery = errors.New("simulated discovery outage")

// failingRESTMapper answers every lookup with err, the way a mapper does when
// discovery itself fails.
type failingRESTMapper struct {
	meta.RESTMapper

	err error
}

func (m failingRESTMapper) RESTMapping(schema.GroupKind, ...string) (*meta.RESTMapping, error) {
	return nil, m.err
}

func newClusterTrustBundleScheme(t *testing.T) *runtime.Scheme {
	t.Helper()

	scheme := newBackendTLSPolicyScheme(t)
	require.NoError(t, certificatesv1.AddToScheme(scheme))

	return scheme
}

func clusterTrustBundle(name, trustBundle string) *certificatesv1.ClusterTrustBundle {
	return &certificatesv1.ClusterTrustBundle{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       certificatesv1.ClusterTrustBundleSpec{TrustBundle: trustBundle},
	}
}

func clusterTrustBundleRef(name string) gatewayv1.LocalObjectReference {
	return gatewayv1.LocalObjectReference{
		Group: certificatesv1.GroupName,
		Kind:  clusterTrustBundleKind,
		Name:  gatewayv1.ObjectName(name),
	}
}

// policyWithCARefs is backendTLSPolicyFor with its CA refs replaced.
func policyWithCARefs(namespace, name string, refs ...gatewayv1.LocalObjectReference) *gatewayv1.BackendTLSPolicy {
	policy := backendTLSPolicyFor(namespace, name, "svc", "unused", time.Time{})
	policy.Spec.Validation.CACertificateRefs = refs

	return policy
}

// countingClusterTrustBundleGets wraps a fake client so a test can assert
// whether a ClusterTrustBundle was ever fetched.
func countingClusterTrustBundleGets(scheme *runtime.Scheme, gets *atomic.Int32, objs ...client.Object) client.Client {
	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*certificatesv1.ClusterTrustBundle); ok {
					gets.Add(1)
				}

				return c.Get(ctx, key, obj, opts...)
			},
		}).
		Build()
}

func TestClusterTrustBundleServed(t *testing.T) {
	t.Parallel()

	gv := certificatesv1.SchemeGroupVersion
	servedMapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{gv})
	servedMapper.Add(gv.WithKind(clusterTrustBundleKind), meta.RESTScopeRoot)

	notFoundDiscovery := apiutil.ErrResourceDiscoveryFailed{
		gv: apierrors.NewNotFound(schema.GroupResource{Group: gv.Group}, gv.Version),
	}
	transientDiscovery := apiutil.ErrResourceDiscoveryFailed{gv: errSimulatedDiscovery}

	tests := []struct {
		name       string
		mapper     meta.RESTMapper
		wantServed bool
		wantErr    bool
	}{
		{name: "served", mapper: servedMapper, wantServed: true},
		{name: "kind unknown to the server", mapper: meta.NewDefaultRESTMapper(nil)},
		{name: "group version not found by discovery", mapper: failingRESTMapper{err: &notFoundDiscovery}},
		{name: "discovery request fails", mapper: failingRESTMapper{err: errSimulatedDiscovery}, wantErr: true},
		{name: "group version discovery fails", mapper: failingRESTMapper{err: &transientDiscovery}, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			served, err := clusterTrustBundleServed(tt.mapper)
			if tt.wantErr {
				require.Error(t, err, "a discovery failure must not be read as the API not being served")

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.wantServed, served)
		})
	}
}

func TestValidateCARefs_ClusterTrustBundle(t *testing.T) {
	t.Parallel()

	validPEM := generateSelfSignedCAPEM(t)

	tests := []struct {
		name      string
		served    bool
		bundles   []client.Object
		wantValid int
		wantErr   error
		wantGets  bool
	}{
		{name: "valid bundle", served: true, bundles: []client.Object{clusterTrustBundle("roots", validPEM)}, wantValid: 1, wantGets: true},
		{name: "missing bundle", served: true, wantGets: true},
		{name: "bundle without certificates", served: true, bundles: []client.Object{clusterTrustBundle("roots", "garbage")}, wantErr: errBackendTLSCABundleNoCerts, wantGets: true},
		{name: "API not served", served: false, bundles: []client.Object{clusterTrustBundle("roots", validPEM)}, wantErr: errClusterTrustBundleNotServed},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var gets atomic.Int32

			scheme := newClusterTrustBundleScheme(t)
			r := &BackendTLSPolicyReconciler{
				Client:                    countingClusterTrustBundleGets(scheme, &gets, tt.bundles...),
				Scheme:                    scheme,
				ControllerName:            "test",
				ClusterTrustBundlesServed: tt.served,
			}

			valid, invalid, err := r.validateCARefs(context.Background(), policyWithCARefs("ns", "p", clusterTrustBundleRef("roots")))
			require.NoError(t, err)
			assert.Equal(t, tt.wantValid, valid)
			assert.Equal(t, tt.wantGets, gets.Load() > 0)

			if tt.wantValid == 1 {
				assert.Empty(t, invalid)

				return
			}

			require.Len(t, invalid, 1)

			if tt.wantErr != nil {
				assert.ErrorIs(t, invalid[0], tt.wantErr)
			} else {
				assert.True(t, apierrors.IsNotFound(invalid[0]), "got %v", invalid[0])
			}
		})
	}
}

func TestValidateCARefs_ClusterTrustBundleUnreadableIsRetried(t *testing.T) {
	t.Parallel()

	scheme := newClusterTrustBundleScheme(t)
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return errSimulatedCacheMiss
			},
		}).
		Build()
	r := &BackendTLSPolicyReconciler{Client: fakeClient, Scheme: scheme, ClusterTrustBundlesServed: true}

	_, _, err := r.validateCARefs(context.Background(), policyWithCARefs("ns", "p", clusterTrustBundleRef("roots")))
	require.ErrorIs(t, err, errBackendTLSCARefUnreadable)
}

func TestComputeConditions_ClusterTrustBundleNotServedTellsOperatorWhatToDo(t *testing.T) {
	t.Parallel()

	scheme := newClusterTrustBundleScheme(t)
	r := &BackendTLSPolicyReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).Build(),
		Scheme: scheme,
	}

	conditions := mustComputeConditions(t, r, policyWithCARefs("ns", "p", clusterTrustBundleRef("roots")))

	require.Len(t, conditions, 2)
	assert.Equal(t, string(gatewayv1.BackendTLSPolicyReasonNoValidCACertificate), conditions[0].Reason)
	assert.Equal(t, string(gatewayv1.BackendTLSPolicyReasonInvalidCACertificateRef), conditions[1].Reason)
	assert.Contains(t, conditions[1].Message, "ClusterTrustBundle roots")
	assert.Contains(t, conditions[1].Message, "Kubernetes 1.37")
	assert.Contains(t, conditions[1].Message, "restart")
}

func TestComputeConditions_ClusterTrustBundleAccepted(t *testing.T) {
	t.Parallel()

	scheme := newClusterTrustBundleScheme(t)
	r := &BackendTLSPolicyReconciler{
		Client: fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(clusterTrustBundle("roots", generateSelfSignedCAPEM(t))).
			Build(),
		Scheme:                    scheme,
		ClusterTrustBundlesServed: true,
	}

	conditions := mustComputeConditions(t, r, policyWithCARefs("ns", "p", clusterTrustBundleRef("roots")))

	require.Len(t, conditions, 2)
	assert.Equal(t, metav1.ConditionTrue, conditions[0].Status)
	assert.Equal(t, metav1.ConditionTrue, conditions[1].Status)
}

func TestResolveCABundlePEM_ClusterTrustBundle(t *testing.T) {
	t.Parallel()

	configMapPEM := generateSelfSignedCAPEM(t)
	bundlePEM := generateSelfSignedCAPEM(t)
	policy := policyWithCARefs("ns", "p",
		gatewayv1.LocalObjectReference{Kind: configMapKind, Name: "cm"},
		clusterTrustBundleRef("roots"),
	)

	tests := []struct {
		name    string
		served  bool
		bundles []client.Object
		want    string
	}{
		{name: "served: both refs in the pool", served: true, bundles: []client.Object{clusterTrustBundle("roots", bundlePEM)}, want: configMapPEM + bundlePEM},
		{name: "not served: the bundle is left out", served: false, bundles: []client.Object{clusterTrustBundle("roots", bundlePEM)}, want: configMapPEM},
		{name: "missing bundle is left out", served: true, want: configMapPEM},
		{name: "bundle without certificates is left out", served: true, bundles: []client.Object{clusterTrustBundle("roots", "garbage")}, want: configMapPEM},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var gets atomic.Int32

			objs := append([]client.Object{caConfigMap("ns", "cm", configMapPEM)}, tt.bundles...)
			fakeClient := countingClusterTrustBundleGets(newClusterTrustBundleScheme(t), &gets, objs...)

			got, ok, err := resolveCABundlePEM(context.Background(), fakeClient, tt.served, policy.DeepCopy())
			require.NoError(t, err)
			assert.True(t, ok)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.served, gets.Load() > 0)
		})
	}
}

func TestResolveCABundlePEM_ClusterTrustBundleUnreadableHoldsPush(t *testing.T) {
	t.Parallel()

	fakeClient := fake.NewClientBuilder().
		WithScheme(newClusterTrustBundleScheme(t)).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return errSimulatedCacheMiss
			},
		}).
		Build()

	_, _, err := resolveCABundlePEM(context.Background(), fakeClient, true,
		policyWithCARefs("ns", "p", clusterTrustBundleRef("roots")))
	require.ErrorIs(t, err, errBackendTLSUnresolved)
}

func TestPoliciesForClusterTrustBundleChange(t *testing.T) {
	t.Parallel()

	scheme := newClusterTrustBundleScheme(t)
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(
			policyWithCARefs("team-a", "uses-roots", clusterTrustBundleRef("roots")),
			policyWithCARefs("team-b", "also-roots", clusterTrustBundleRef("other"), clusterTrustBundleRef("roots")),
			policyWithCARefs("team-a", "uses-other", clusterTrustBundleRef("other")),
			policyWithCARefs("team-a", "configmap-named-roots", gatewayv1.LocalObjectReference{Kind: configMapKind, Name: "roots"}),
		).
		Build()
	r := &BackendTLSPolicyReconciler{Client: fakeClient, Scheme: scheme, ClusterTrustBundlesServed: true}

	requests := r.policiesForClusterTrustBundleChange(context.Background(), clusterTrustBundle("roots", ""))

	assert.ElementsMatch(t, []reconcile.Request{
		{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "uses-roots"}},
		{NamespacedName: types.NamespacedName{Namespace: "team-b", Name: "also-roots"}},
	}, requests)
}

func TestRouteWatches_ClusterTrustBundleGatedOnServed(t *testing.T) {
	t.Parallel()

	for _, served := range []bool{false, true} {
		params := watchTestParams()
		params.watchClusterTrustBundles = served

		registered := false

		for _, watch := range routeWatches(params) {
			if _, ok := watch.object.(*certificatesv1.ClusterTrustBundle); ok {
				registered = true
			}
		}

		assert.Equal(t, served, registered, "served=%v", served)
	}
}

func TestRouteWatches_ClusterTrustBundleChangeResyncsOnlyWhenReferenced(t *testing.T) {
	t.Parallel()

	params := watchTestParams()
	params.watchClusterTrustBundles = true
	params.k8sClient = setupMapperFakeClient(policyWithCARefs("default", "tls", clusterTrustBundleRef("roots")))

	enqueued := func(bundle *certificatesv1.ClusterTrustBundle) []reconcile.Request {
		updateEvent := event.UpdateEvent{ObjectOld: bundle, ObjectNew: bundle}

		var queued []reconcile.Request

		for _, watch := range routeWatches(params) {
			if _, ok := watch.object.(*certificatesv1.ClusterTrustBundle); !ok || !passesUpdate(watch, updateEvent) {
				continue
			}

			queued = append(queued, drainUpdate(t, watch, updateEvent)...)
		}

		return queued
	}

	assert.Equal(t, []reconcile.Request{watchTestRoute}, enqueued(clusterTrustBundle("roots", "")))
	assert.Empty(t, enqueued(clusterTrustBundle("unrelated", "")))
}

// drainUpdate runs one UPDATE event through watch's handler and returns what
// it queued.
func drainUpdate(t *testing.T, watch routeWatch, updateEvent event.UpdateEvent) []reconcile.Request {
	t.Helper()

	queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
	defer queue.ShutDown()

	watch.handler.Update(context.Background(), updateEvent, queue)

	var queued []reconcile.Request

	for queue.Len() > 0 {
		item, _ := queue.Get()
		queued = append(queued, item)
		queue.Done(item)
	}

	return queued
}

func TestCARefs_CrossedGroupAndKindAreInvalidKind(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		ref  gatewayv1.LocalObjectReference
	}{
		{name: "ConfigMap in certificates.k8s.io", ref: gatewayv1.LocalObjectReference{Group: certificatesv1.GroupName, Kind: configMapKind, Name: "roots"}},
		{name: "ClusterTrustBundle in the core group", ref: gatewayv1.LocalObjectReference{Kind: clusterTrustBundleKind, Name: "roots"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			scheme := newClusterTrustBundleScheme(t)
			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(caConfigMap("ns", "roots", generateSelfSignedCAPEM(t)), clusterTrustBundle("roots", generateSelfSignedCAPEM(t))).
				Build()
			r := &BackendTLSPolicyReconciler{Client: fakeClient, Scheme: scheme, ClusterTrustBundlesServed: true}
			policy := policyWithCARefs("ns", "p", tt.ref)

			conditions := mustComputeConditions(t, r, policy.DeepCopy())
			require.Len(t, conditions, 2)
			assert.Equal(t, string(gatewayv1.BackendTLSPolicyReasonInvalidKind), conditions[1].Reason)
			assert.Contains(t, conditions[1].Message, "only core ConfigMap or certificates.k8s.io ClusterTrustBundle")

			_, ok, err := resolveCABundlePEM(context.Background(), fakeClient, true, policy.DeepCopy())
			require.NoError(t, err)
			assert.False(t, ok, "a crossed ref must stay out of the trust pool")
		})
	}
}
