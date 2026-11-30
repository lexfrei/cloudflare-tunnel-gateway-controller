package controller

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	"sigs.k8s.io/gateway-api/pkg/consts"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/api/v1alpha1"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/config"
)

// errTransientRead is a non-NotFound read error used to exercise the transient
// CRD-read path: the controller must requeue rather than persist a verdict.
var errTransientRead = errors.New("simulated transient apiserver failure")

// transientErrorReader is a client.Reader whose Get always fails with a
// non-NotFound error, simulating an apiserver hiccup or not-yet-propagated RBAC
// when the SupportedVersion check reads the Gateway API CRDs.
type transientErrorReader struct{}

func (transientErrorReader) Get(
	_ context.Context, _ client.ObjectKey, _ client.Object, _ ...client.GetOption,
) error {
	return errTransientRead
}

func (transientErrorReader) List(
	_ context.Context, _ client.ObjectList, _ ...client.ListOption,
) error {
	return errTransientRead
}

// and apiextensions types so the fake client can serve the Gateway API CRDs
// and apiextensions types so the fake client can serve the gatewayclasses CRD
// used by the SupportedVersion check.
func gatewayClassSchemeWithCRD(t *testing.T) *runtime.Scheme {
	t.Helper()

	scheme := runtime.NewScheme()
	require.NoError(t, gatewayv1.Install(scheme))
	require.NoError(t, apiextensionsv1.AddToScheme(scheme))

	return scheme
}

// gatewayAPICRDObject builds a Gateway API CRD carrying the given
// bundle-version annotation. An empty bundleVersion produces a CRD with no
// annotation, exercising the missing-annotation path.
func gatewayAPICRDObject(name, bundleVersion string) *apiextensionsv1.CustomResourceDefinition {
	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: name},
	}

	if bundleVersion != "" {
		crd.Annotations = map[string]string{
			consts.BundleVersionAnnotation: bundleVersion,
		}
	}

	return crd
}

// gatewayAPICRDObjects returns objs plus every Gateway API CRD the
// SupportedVersion check reads, each annotated with bundleVersion.
func gatewayAPICRDObjects(bundleVersion string, objs ...client.Object) []client.Object {
	for _, name := range gatewayAPICRDNames() {
		objs = append(objs, gatewayAPICRDObject(name, bundleVersion))
	}

	return objs
}

// bundleVersionOffset returns a bundle version relative to the vendored
// consts.BundleVersion: minorDelta minors away, at the given patch. Deriving
// the fixtures keeps the SupportedVersion tests about the major.minor rule
// rather than about whichever bundle happens to be vendored.
func bundleVersionOffset(t *testing.T, minorDelta, patch int) string {
	t.Helper()

	major, minor, ok := parseMajorMinor(consts.BundleVersion)
	require.True(t, ok, "vendored consts.BundleVersion %q is not major.minor.patch", consts.BundleVersion)
	require.GreaterOrEqual(t, minor+minorDelta, 0, "no minor %d away from %s", minorDelta, consts.BundleVersion)

	return fmt.Sprintf("v%d.%d.%d", major, minor+minorDelta, patch)
}

// findGatewayClassCondition returns the condition of the given type, or nil.
func findGatewayClassCondition(conditions []metav1.Condition, condType string) *metav1.Condition {
	for i := range conditions {
		if conditions[i].Type == condType {
			return &conditions[i]
		}
	}

	return nil
}

// gatewayClassSchemeWithConfig extends gatewayClassSchemeWithCRD with the
// GatewayClassConfig type a parametersRef resolves to.
func gatewayClassSchemeWithConfig(t *testing.T) *runtime.Scheme {
	t.Helper()

	scheme := gatewayClassSchemeWithCRD(t)
	require.NoError(t, v1alpha1.AddToScheme(scheme))

	return scheme
}

func classConfigRef(name string) *gatewayv1.ParametersReference {
	return &gatewayv1.ParametersReference{
		Group: gatewayv1.Group(config.ParametersRefGroup),
		Kind:  gatewayv1.Kind(config.ParametersRefKind),
		Name:  name,
	}
}

func classConfigObject(name string) *v1alpha1.GatewayClassConfig {
	return &v1alpha1.GatewayClassConfig{ObjectMeta: metav1.ObjectMeta{Name: name}}
}

func TestGatewayClassReconciler_Reconcile_NotFound(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, gatewayv1.Install(scheme))

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		Build()

	r := &GatewayClassReconciler{
		Client:         fakeClient,
		Scheme:         scheme,
		ControllerName: "test-controller",
	}

	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name: "non-existent-class",
		},
	}

	result, err := r.Reconcile(context.Background(), req)

	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
}

func TestGatewayClassReconciler_Reconcile_WrongControllerName(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, gatewayv1.Install(scheme))

	gatewayClass := &gatewayv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{
			Name: "other-class",
		},
		Spec: gatewayv1.GatewayClassSpec{
			ControllerName: "other-controller",
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(gatewayClass).
		WithStatusSubresource(gatewayClass).
		Build()

	r := &GatewayClassReconciler{
		Client:         fakeClient,
		Scheme:         scheme,
		ControllerName: "test-controller",
	}

	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name: "other-class",
		},
	}

	result, err := r.Reconcile(context.Background(), req)

	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
}

func TestGatewayClassReconciler_Reconcile_MatchingController(t *testing.T) {
	t.Parallel()

	scheme := gatewayClassSchemeWithConfig(t)

	gatewayClass := &gatewayv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "cloudflare-tunnel",
			Generation: 1,
		},
		Spec: gatewayv1.GatewayClassSpec{
			ControllerName: "cloudflare-tunnel-controller",
			ParametersRef:  classConfigRef("test-config"),
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(gatewayAPICRDObjects(consts.BundleVersion, gatewayClass, classConfigObject("test-config"))...).
		WithStatusSubresource(gatewayClass).
		Build()

	r := &GatewayClassReconciler{
		Client:              fakeClient,
		Scheme:              scheme,
		ControllerName:      "cloudflare-tunnel-controller",
		BundleVersionReader: fakeClient,
	}

	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name: "cloudflare-tunnel",
		},
	}

	ctx, logs := debugLogCapture(context.Background(), t)

	result, err := r.Reconcile(ctx, req)
	assertLoggedBelowInfo(t, logs, "reconciling GatewayClass")

	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)

	// Verify status conditions were set
	var updatedClass gatewayv1.GatewayClass
	err = fakeClient.Get(context.Background(), types.NamespacedName{Name: "cloudflare-tunnel"}, &updatedClass)
	require.NoError(t, err)

	require.Len(t, updatedClass.Status.Conditions, 2)

	acceptedCondition := findGatewayClassCondition(
		updatedClass.Status.Conditions, string(gatewayv1.GatewayClassConditionStatusAccepted))
	supportedVersionCondition := findGatewayClassCondition(
		updatedClass.Status.Conditions, string(gatewayv1.GatewayClassConditionStatusSupportedVersion))

	require.NotNil(t, acceptedCondition)
	assert.Equal(t, metav1.ConditionTrue, acceptedCondition.Status)
	assert.Equal(t, string(gatewayv1.GatewayClassReasonAccepted), acceptedCondition.Reason)
	assert.Equal(t, int64(1), acceptedCondition.ObservedGeneration)
	assert.Contains(t, acceptedCondition.Message, "accepted by cloudflare-tunnel controller")

	require.NotNil(t, supportedVersionCondition)
	assert.Equal(t, metav1.ConditionTrue, supportedVersionCondition.Status)
	assert.Equal(t, string(gatewayv1.GatewayClassReasonSupportedVersion), supportedVersionCondition.Reason)
	assert.Equal(t, int64(1), supportedVersionCondition.ObservedGeneration)
}

func TestGatewayClassReconciler_SetAcceptedConditions(t *testing.T) {
	t.Parallel()

	scheme := gatewayClassSchemeWithConfig(t)
	reader := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(gatewayAPICRDObjects(consts.BundleVersion, classConfigObject("test-config"))...).
		Build()

	r := &GatewayClassReconciler{
		Client:              reader,
		ControllerName:      "test-controller",
		BundleVersionReader: reader,
	}

	gatewayClass := &gatewayv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-class",
			Generation: 5,
		},
		Spec: gatewayv1.GatewayClassSpec{
			ControllerName: "test-controller",
			ParametersRef:  classConfigRef("test-config"),
		},
	}

	require.NoError(t, r.setAcceptedConditions(context.Background(), gatewayClass))

	require.Len(t, gatewayClass.Status.Conditions, 2)

	accepted := findGatewayClassCondition(
		gatewayClass.Status.Conditions, string(gatewayv1.GatewayClassConditionStatusAccepted))
	supportedVersion := findGatewayClassCondition(
		gatewayClass.Status.Conditions, string(gatewayv1.GatewayClassConditionStatusSupportedVersion))

	require.NotNil(t, accepted)
	assert.Equal(t, metav1.ConditionTrue, accepted.Status)
	assert.Equal(t, int64(5), accepted.ObservedGeneration)

	require.NotNil(t, supportedVersion)
	assert.Equal(t, metav1.ConditionTrue, supportedVersion.Status)
	assert.Equal(t, int64(5), supportedVersion.ObservedGeneration)
}

// GatewayClassConfig is cluster-scoped, and Gateway API requires the
// parametersRef namespace to be unset for a cluster-scoped referent.
func TestGatewayClassReconciler_SetAcceptedConditions_ParametersRefNamespaceRejected(t *testing.T) {
	t.Parallel()

	scheme := gatewayClassSchemeWithCRD(t)
	reader := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(gatewayAPICRDObjects(consts.BundleVersion)...).
		Build()

	r := &GatewayClassReconciler{
		ControllerName:      "test-controller",
		BundleVersionReader: reader,
	}

	gatewayClass := &gatewayv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-class",
			Generation: 5,
		},
		Spec: gatewayv1.GatewayClassSpec{
			ControllerName: "test-controller",
			ParametersRef: &gatewayv1.ParametersReference{
				Group:     gatewayv1.Group(config.ParametersRefGroup),
				Kind:      gatewayv1.Kind(config.ParametersRefKind),
				Name:      "test-config",
				Namespace: new(gatewayv1.Namespace("default")),
			},
		},
	}

	require.NoError(t, r.setAcceptedConditions(context.Background(), gatewayClass))

	accepted := findGatewayClassCondition(
		gatewayClass.Status.Conditions, string(gatewayv1.GatewayClassConditionStatusAccepted))
	require.NotNil(t, accepted)
	assert.Equal(t, metav1.ConditionFalse, accepted.Status)
	assert.Equal(t, string(gatewayv1.GatewayClassReasonInvalidParameters), accepted.Reason)
	assert.Equal(t, int64(5), accepted.ObservedGeneration)
	assert.Contains(t, accepted.Message, "namespace")

	supportedVersion := findGatewayClassCondition(
		gatewayClass.Status.Conditions, string(gatewayv1.GatewayClassConditionStatusSupportedVersion))
	require.NotNil(t, supportedVersion)
	assert.Equal(t, metav1.ConditionTrue, supportedVersion.Status)
}

// The Gateway API asks for Accepted=False with reason InvalidParameters when a
// GatewayClass parametersRef names a referent that cannot be found, an
// unsupported group or kind, or is otherwise unusable. This controller cannot
// serve a class without one, so a missing ref is refused the same way.
func TestGatewayClassReconciler_SetAcceptedConditions_InvalidParametersRef(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		ref         *gatewayv1.ParametersReference
		contains    string
		notContains string
	}{
		{name: "no parametersRef", ref: nil, contains: "parametersRef is required"},
		{
			name: "unsupported group",
			ref: &gatewayv1.ParametersReference{
				Group: "example.com", Kind: gatewayv1.Kind(config.ParametersRefKind), Name: "test-config",
			},
			contains: "example.com",
		},
		{
			name: "unsupported kind",
			ref: &gatewayv1.ParametersReference{
				Group: gatewayv1.Group(config.ParametersRefGroup), Kind: "ConfigMap", Name: "test-config",
			},
			contains: "ConfigMap",
		},
		{
			// A namespaced ref to another kind is wrong because of its kind; the
			// cluster-scope rule is about GatewayClassConfig and must not be
			// the reason given.
			name: "namespaced ref of an unsupported kind reports the kind",
			ref: &gatewayv1.ParametersReference{
				Group: "", Kind: "ConfigMap", Name: "test-config", Namespace: new(gatewayv1.Namespace("default")),
			},
			contains:    "ConfigMap",
			notContains: "cluster-scoped",
		},
		{name: "referenced config does not exist", ref: classConfigRef("missing-config"), contains: "missing-config"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			scheme := gatewayClassSchemeWithConfig(t)
			reader := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(gatewayAPICRDObjects(consts.BundleVersion, classConfigObject("test-config"))...).
				Build()

			r := &GatewayClassReconciler{
				Client:              reader,
				ControllerName:      "test-controller",
				BundleVersionReader: reader,
			}

			gatewayClass := &gatewayv1.GatewayClass{
				ObjectMeta: metav1.ObjectMeta{Name: "test-class", Generation: 2},
				Spec:       gatewayv1.GatewayClassSpec{ControllerName: "test-controller", ParametersRef: tt.ref},
			}

			require.NoError(t, r.setAcceptedConditions(context.Background(), gatewayClass))

			accepted := findGatewayClassCondition(
				gatewayClass.Status.Conditions, string(gatewayv1.GatewayClassConditionStatusAccepted))
			require.NotNil(t, accepted)
			assert.Equal(t, metav1.ConditionFalse, accepted.Status)
			assert.Equal(t, string(gatewayv1.GatewayClassReasonInvalidParameters), accepted.Reason)
			assert.Equal(t, int64(2), accepted.ObservedGeneration)
			assert.Contains(t, accepted.Message, tt.contains)
			// The message names the GatewayClass field, not the Gateway's
			// infrastructure.parametersRef.
			assert.NotContains(t, accepted.Message, "infrastructure")

			if tt.notContains != "" {
				assert.NotContains(t, accepted.Message, tt.notContains)
			}
		})
	}
}

// A failed read of the referenced config says nothing about the spec: the
// class must not be marked InvalidParameters for it, and the error must
// requeue the reconcile.
func TestGatewayClassReconciler_SetAcceptedConditions_ConfigReadErrorRequeues(t *testing.T) {
	t.Parallel()

	scheme := gatewayClassSchemeWithConfig(t)
	reader := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(gatewayAPICRDObjects(consts.BundleVersion, classConfigObject("test-config"))...).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*v1alpha1.GatewayClassConfig); ok {
					return errTransientRead
				}

				return c.Get(ctx, key, obj, opts...)
			},
		}).
		Build()

	r := &GatewayClassReconciler{
		Client:              reader,
		ControllerName:      "test-controller",
		BundleVersionReader: reader,
	}

	gatewayClass := &gatewayv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{Name: "test-class", Generation: 2},
		Spec:       gatewayv1.GatewayClassSpec{ControllerName: "test-controller", ParametersRef: classConfigRef("test-config")},
	}

	err := r.setAcceptedConditions(context.Background(), gatewayClass)

	require.ErrorIs(t, err, errTransientRead)

	accepted := findGatewayClassCondition(
		gatewayClass.Status.Conditions, string(gatewayv1.GatewayClassConditionStatusAccepted))
	if accepted != nil {
		assert.NotEqual(t, string(gatewayv1.GatewayClassReasonInvalidParameters), accepted.Reason)
	}
}

// Through Reconcile, a failed config read requeues and leaves the stored
// Accepted condition as it was.
func TestGatewayClassReconciler_Reconcile_ConfigReadErrorKeepsAccepted(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := gatewayClassSchemeWithConfig(t)

	class := &gatewayv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{Name: "served", Generation: 1},
		Spec:       gatewayv1.GatewayClassSpec{ControllerName: "test-controller", ParametersRef: classConfigRef("test-config")},
	}

	var failConfigReads atomic.Bool

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(gatewayAPICRDObjects(consts.BundleVersion, class, classConfigObject("test-config"))...).
		WithStatusSubresource(class).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*v1alpha1.GatewayClassConfig); ok && failConfigReads.Load() {
					return errTransientRead
				}

				return c.Get(ctx, key, obj, opts...)
			},
		}).
		Build()

	r := &GatewayClassReconciler{
		Client:              fakeClient,
		Scheme:              scheme,
		ControllerName:      "test-controller",
		BundleVersionReader: fakeClient,
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "served"}}

	_, err := r.Reconcile(ctx, req)
	require.NoError(t, err)

	failConfigReads.Store(true)

	_, err = r.Reconcile(ctx, req)
	require.ErrorIs(t, err, errTransientRead)

	var got gatewayv1.GatewayClass
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: "served"}, &got))

	accepted := findGatewayClassCondition(got.Status.Conditions, string(gatewayv1.GatewayClassConditionStatusAccepted))
	require.NotNil(t, accepted)
	assert.Equal(t, metav1.ConditionTrue, accepted.Status)
	assert.Equal(t, string(gatewayv1.GatewayClassReasonAccepted), accepted.Reason)
}

// A class whose GatewayClassConfig does not exist yet is refused, and creating
// the config must re-evaluate it: the config watch enqueues the class, and the
// next reconcile accepts it.
func TestGatewayClassReconciler_ConfigCreatedLater_AcceptsClass(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := gatewayClassSchemeWithConfig(t)

	waiting := &gatewayv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{Name: "waiting", Generation: 1},
		Spec:       gatewayv1.GatewayClassSpec{ControllerName: "test-controller", ParametersRef: classConfigRef("late-config")},
	}
	otherConfig := &gatewayv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{Name: "other-config", Generation: 1},
		Spec:       gatewayv1.GatewayClassSpec{ControllerName: "test-controller", ParametersRef: classConfigRef("unrelated")},
	}
	foreign := &gatewayv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{Name: "foreign", Generation: 1},
		Spec:       gatewayv1.GatewayClassSpec{ControllerName: "someone-else", ParametersRef: classConfigRef("late-config")},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(gatewayAPICRDObjects(consts.BundleVersion, waiting, otherConfig, foreign)...).
		WithStatusSubresource(waiting).
		Build()

	r := &GatewayClassReconciler{
		Client:              fakeClient,
		Scheme:              scheme,
		ControllerName:      "test-controller",
		BundleVersionReader: fakeClient,
	}

	acceptedCondition := func() *metav1.Condition {
		var class gatewayv1.GatewayClass
		require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: "waiting"}, &class))

		return findGatewayClassCondition(class.Status.Conditions, string(gatewayv1.GatewayClassConditionStatusAccepted))
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "waiting"}}

	_, err := r.Reconcile(ctx, req)
	require.NoError(t, err)

	accepted := acceptedCondition()
	require.NotNil(t, accepted)
	assert.Equal(t, metav1.ConditionFalse, accepted.Status)
	assert.Equal(t, string(gatewayv1.GatewayClassReasonInvalidParameters), accepted.Reason)

	lateConfig := classConfigObject("late-config")
	require.NoError(t, fakeClient.Create(ctx, lateConfig))

	assert.Equal(t, []reconcile.Request{req}, r.gatewayClassesForConfig(ctx, lateConfig),
		"creating the config must enqueue exactly the managed classes that reference it")

	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)

	accepted = acceptedCondition()
	require.NotNil(t, accepted)
	assert.Equal(t, metav1.ConditionTrue, accepted.Status)
	assert.Equal(t, string(gatewayv1.GatewayClassReasonAccepted), accepted.Reason)
}

// Deleting the GatewayClassConfig must re-evaluate the classes that reference
// it: the config watch enqueues them, and the next reconcile refuses them.
func TestGatewayClassReconciler_ConfigDeleted_RefusesClass(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := gatewayClassSchemeWithConfig(t)

	class := &gatewayv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{Name: "served", Generation: 1},
		Spec:       gatewayv1.GatewayClassSpec{ControllerName: "test-controller", ParametersRef: classConfigRef("test-config")},
	}
	cfg := classConfigObject("test-config")

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(gatewayAPICRDObjects(consts.BundleVersion, class, cfg)...).
		WithStatusSubresource(class).
		Build()

	r := &GatewayClassReconciler{
		Client:              fakeClient,
		Scheme:              scheme,
		ControllerName:      "test-controller",
		BundleVersionReader: fakeClient,
	}

	acceptedCondition := func() *metav1.Condition {
		var got gatewayv1.GatewayClass
		require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: "served"}, &got))

		return findGatewayClassCondition(got.Status.Conditions, string(gatewayv1.GatewayClassConditionStatusAccepted))
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "served"}}

	_, err := r.Reconcile(ctx, req)
	require.NoError(t, err)

	accepted := acceptedCondition()
	require.NotNil(t, accepted)
	assert.Equal(t, metav1.ConditionTrue, accepted.Status)

	require.NoError(t, fakeClient.Delete(ctx, cfg))

	assert.Equal(t, []reconcile.Request{req}, r.gatewayClassesForConfig(ctx, cfg),
		"deleting the config must enqueue the managed classes that reference it")

	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)

	accepted = acceptedCondition()
	require.NotNil(t, accepted)
	assert.Equal(t, metav1.ConditionFalse, accepted.Status)
	assert.Equal(t, string(gatewayv1.GatewayClassReasonInvalidParameters), accepted.Reason)
}

// runSupportedVersionCheck builds a reconciler whose BundleVersionReader serves
// the given CRD objects and returns the resulting SupportedVersion condition.
func runSupportedVersionCheck(
	t *testing.T,
	reader client.Reader,
) metav1.Condition {
	t.Helper()

	r := &GatewayClassReconciler{
		ControllerName:      "test-controller",
		BundleVersionReader: reader,
	}

	gatewayClass := &gatewayv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{Name: "test-class", Generation: 3},
	}

	// Every caller of this helper exercises a deterministic verdict, so
	// setAcceptedConditions must not error (errors are reserved for transient
	// read failures, covered separately).
	require.NoError(t, r.setAcceptedConditions(context.Background(), gatewayClass))

	condition := findGatewayClassCondition(
		gatewayClass.Status.Conditions, string(gatewayv1.GatewayClassConditionStatusSupportedVersion))
	require.NotNil(t, condition)

	return *condition
}

func TestGatewayClassReconciler_SupportedVersion_SupportedBundle(t *testing.T) {
	t.Parallel()

	scheme := gatewayClassSchemeWithCRD(t)
	reader := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(gatewayAPICRDObjects(consts.BundleVersion)...).
		Build()

	condition := runSupportedVersionCheck(t, reader)

	assert.Equal(t, metav1.ConditionTrue, condition.Status)
	assert.Equal(t, string(gatewayv1.GatewayClassReasonSupportedVersion), condition.Reason)
}

func TestGatewayClassReconciler_SupportedVersion_PatchVersionAccepted(t *testing.T) {
	t.Parallel()

	// A different patch release of the same major.minor is compatible: the
	// SupportedVersion check must match on major.minor, not the full version.
	otherPatch := bundleVersionOffset(t, 0, 99)
	require.NotEqual(t, consts.BundleVersion, otherPatch)

	scheme := gatewayClassSchemeWithCRD(t)
	reader := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(gatewayAPICRDObjects(otherPatch)...).
		Build()

	condition := runSupportedVersionCheck(t, reader)

	assert.Equal(t, metav1.ConditionTrue, condition.Status)
	assert.Equal(t, string(gatewayv1.GatewayClassReasonSupportedVersion), condition.Reason)
}

func TestGatewayClassReconciler_SupportedVersion_UnsupportedBundle(t *testing.T) {
	t.Parallel()

	// An older minor than the vendored bundle is not supported and must
	// surface UnsupportedVersion — the SupportedVersion check matches on
	// major.minor, not "is older".
	olderMinor := bundleVersionOffset(t, -1, 1)

	scheme := gatewayClassSchemeWithCRD(t)
	reader := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(gatewayAPICRDObjects(olderMinor)...).
		Build()

	condition := runSupportedVersionCheck(t, reader)

	assert.Equal(t, metav1.ConditionFalse, condition.Status)
	assert.Equal(t, string(gatewayv1.GatewayClassReasonUnsupportedVersion), condition.Reason)
	assert.Contains(t, condition.Message, olderMinor)
}

func TestGatewayClassReconciler_SupportedVersion_NewerMinorRejected(t *testing.T) {
	t.Parallel()

	// A newer minor than the controller was built against is also unsupported:
	// the controller can only attest to the major.minor it ships with, so it
	// must not claim support for fields it has never seen.
	newerMinor := bundleVersionOffset(t, 1, 0)

	scheme := gatewayClassSchemeWithCRD(t)
	reader := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(gatewayAPICRDObjects(newerMinor)...).
		Build()

	condition := runSupportedVersionCheck(t, reader)

	assert.Equal(t, metav1.ConditionFalse, condition.Status)
	assert.Equal(t, string(gatewayv1.GatewayClassReasonUnsupportedVersion), condition.Reason)
	assert.Contains(t, condition.Message, newerMinor)
}

func TestGatewayClassReconciler_SupportedVersion_MissingAnnotation(t *testing.T) {
	t.Parallel()

	scheme := gatewayClassSchemeWithCRD(t)
	reader := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(gatewayAPICRDObjects("")...).
		Build()

	condition := runSupportedVersionCheck(t, reader)

	assert.Equal(t, metav1.ConditionFalse, condition.Status)
	assert.Equal(t, string(gatewayv1.GatewayClassReasonUnsupportedVersion), condition.Reason)
	assert.Contains(t, condition.Message, consts.BundleVersionAnnotation)
}

func TestGatewayClassReconciler_SupportedVersion_MalformedAnnotation(t *testing.T) {
	t.Parallel()

	// The annotation is present but its value is not a parseable version, so the
	// check fails closed with UnsupportedVersion and names the offending value.
	scheme := gatewayClassSchemeWithCRD(t)
	reader := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(gatewayAPICRDObjects("garbage")...).
		Build()

	condition := runSupportedVersionCheck(t, reader)

	assert.Equal(t, metav1.ConditionFalse, condition.Status)
	assert.Equal(t, string(gatewayv1.GatewayClassReasonUnsupportedVersion), condition.Reason)
	assert.Contains(t, condition.Message, "garbage")
}

// TestGatewayClassReconciler_SupportedVersion_EveryServedCRD pins that the
// check covers every Gateway API CRD the controller serves, not only
// gatewayclasses: one CRD from another bundle, or one missing, makes the
// whole installation unsupported, and the message names it.
func TestGatewayClassReconciler_SupportedVersion_EveryServedCRD(t *testing.T) {
	t.Parallel()

	olderMinor := bundleVersionOffset(t, -1, 0)

	for _, name := range []string{
		"gatewayclasses.gateway.networking.k8s.io",
		"gateways.gateway.networking.k8s.io",
		"httproutes.gateway.networking.k8s.io",
		"grpcroutes.gateway.networking.k8s.io",
		"referencegrants.gateway.networking.k8s.io",
		"listenersets.gateway.networking.k8s.io",
		"backendtlspolicies.gateway.networking.k8s.io",
	} {
		t.Run(name+" from another bundle", func(t *testing.T) {
			t.Parallel()

			all := gatewayAPICRDObjects(consts.BundleVersion)
			objs := make([]client.Object, 0, len(all))

			for _, obj := range all {
				if obj.GetName() == name {
					obj = gatewayAPICRDObject(name, olderMinor)
				}

				objs = append(objs, obj)
			}

			reader := fake.NewClientBuilder().WithScheme(gatewayClassSchemeWithCRD(t)).WithObjects(objs...).Build()
			condition := runSupportedVersionCheck(t, reader)

			assert.Equal(t, metav1.ConditionFalse, condition.Status)
			assert.Equal(t, string(gatewayv1.GatewayClassReasonUnsupportedVersion), condition.Reason)
			assert.Contains(t, condition.Message, olderMinor)
		})

		t.Run(name+" missing", func(t *testing.T) {
			t.Parallel()

			all := gatewayAPICRDObjects(consts.BundleVersion)
			objs := make([]client.Object, 0, len(all))

			for _, obj := range all {
				if obj.GetName() != name {
					objs = append(objs, obj)
				}
			}

			reader := fake.NewClientBuilder().WithScheme(gatewayClassSchemeWithCRD(t)).WithObjects(objs...).Build()
			condition := runSupportedVersionCheck(t, reader)

			assert.Equal(t, metav1.ConditionFalse, condition.Status)
			assert.Equal(t, string(gatewayv1.GatewayClassReasonUnsupportedVersion), condition.Reason)
			assert.Contains(t, condition.Message, name)
		})
	}
}

func TestGatewayClassReconciler_SupportedVersion_CRDNotFound(t *testing.T) {
	t.Parallel()

	scheme := gatewayClassSchemeWithCRD(t)
	reader := fake.NewClientBuilder().
		WithScheme(scheme).
		Build()

	condition := runSupportedVersionCheck(t, reader)

	assert.Equal(t, metav1.ConditionFalse, condition.Status)
	assert.Equal(t, string(gatewayv1.GatewayClassReasonUnsupportedVersion), condition.Reason)
}

func TestGatewayClassReconciler_SupportedVersion_NoReader(t *testing.T) {
	t.Parallel()

	condition := runSupportedVersionCheck(t, nil)

	assert.Equal(t, metav1.ConditionFalse, condition.Status)
	assert.Equal(t, string(gatewayv1.GatewayClassReasonUnsupportedVersion), condition.Reason)
}

// A transient (non-NotFound) CRD read error must not stick a misleading
// UnsupportedVersion on the GatewayClass. Instead the reconcile surfaces the
// error (so controller-runtime requeues and the check self-heals), while the
// required Accepted condition is still persisted.
func TestGatewayClassReconciler_SupportedVersion_TransientReadError_Requeues(t *testing.T) {
	t.Parallel()

	scheme := gatewayClassSchemeWithConfig(t)

	gatewayClass := &gatewayv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{Name: "cloudflare-tunnel", Generation: 1},
		Spec:       gatewayv1.GatewayClassSpec{ControllerName: "test-controller", ParametersRef: classConfigRef("test-config")},
	}

	mainClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(gatewayClass, classConfigObject("test-config")).
		WithStatusSubresource(gatewayClass).
		Build()

	r := &GatewayClassReconciler{
		Client:              mainClient,
		Scheme:              scheme,
		ControllerName:      "test-controller",
		BundleVersionReader: transientErrorReader{},
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "cloudflare-tunnel"}}

	_, err := r.Reconcile(context.Background(), req)
	require.Error(t, err, "a transient CRD read error must surface so the reconcile requeues")
	assert.ErrorIs(t, err, errTransientRead)

	var updated gatewayv1.GatewayClass
	require.NoError(t, mainClient.Get(context.Background(),
		types.NamespacedName{Name: "cloudflare-tunnel"}, &updated))

	// Accepted (required, Standard channel) is persisted even though the
	// best-effort bundle check failed.
	accepted := findGatewayClassCondition(
		updated.Status.Conditions, string(gatewayv1.GatewayClassConditionStatusAccepted))
	require.NotNil(t, accepted)
	assert.Equal(t, metav1.ConditionTrue, accepted.Status)

	// SupportedVersion is NOT written: a momentary read failure must not be
	// recorded as UnsupportedVersion.
	supportedVersion := findGatewayClassCondition(
		updated.Status.Conditions, string(gatewayv1.GatewayClassConditionStatusSupportedVersion))
	assert.Nil(t, supportedVersion, "transient read error must not persist a SupportedVersion condition")
}

// TestBundleVersionConstantIsParseable is a canary on the vendored Gateway API
// bundle-version constant. bundleVersionSupported fails closed if
// consts.BundleVersion cannot be parsed, a branch that is unreachable while the
// constant stays well-formed. Pin that invariant: if a re-vendor changes the
// version format, this fails instead of silently disabling the SupportedVersion
// check at runtime.
func TestBundleVersionConstantIsParseable(t *testing.T) {
	t.Parallel()

	major, minor, ok := parseMajorMinor(consts.BundleVersion)
	require.True(t, ok, "vendored consts.BundleVersion %q must be parseable", consts.BundleVersion)
	assert.Positive(t, major)
	assert.GreaterOrEqual(t, minor, 0)
}

func TestParseMajorMinor(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		version   string
		wantMajor int
		wantMinor int
		wantOK    bool
	}{
		{name: "v-prefixed", version: "v1.5.1", wantMajor: 1, wantMinor: 5, wantOK: true},
		{name: "no prefix", version: "1.5.1", wantMajor: 1, wantMinor: 5, wantOK: true},
		{name: "major.minor only", version: "v1.5", wantMajor: 1, wantMinor: 5, wantOK: true},
		{name: "whitespace", version: "  v2.3.0  ", wantMajor: 2, wantMinor: 3, wantOK: true},
		{name: "major only", version: "v1", wantOK: false},
		{name: "empty", version: "", wantOK: false},
		{name: "non-numeric major", version: "vX.5.1", wantOK: false},
		{name: "non-numeric minor", version: "v1.Y.1", wantOK: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			major, minor, ok := parseMajorMinor(tt.version)
			assert.Equal(t, tt.wantOK, ok)

			if tt.wantOK {
				assert.Equal(t, tt.wantMajor, major)
				assert.Equal(t, tt.wantMinor, minor)
			}
		})
	}
}

func TestGatewayClassReconciler_UpdateStatus_ControllerMismatch(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, gatewayv1.Install(scheme))

	// GatewayClass with a different controller name
	gatewayClass := &gatewayv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{
			Name: "other-class",
		},
		Spec: gatewayv1.GatewayClassSpec{
			ControllerName: "other-controller",
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(gatewayClass).
		WithStatusSubresource(gatewayClass).
		Build()

	r := &GatewayClassReconciler{
		Client:         fakeClient,
		Scheme:         scheme,
		ControllerName: "test-controller",
	}

	// updateStatus should silently return nil for non-matching controllers
	err := r.updateStatus(context.Background(), types.NamespacedName{Name: "other-class"}, 0)
	assert.NoError(t, err)

	// Verify no conditions were set
	var updatedClass gatewayv1.GatewayClass
	err = fakeClient.Get(context.Background(), types.NamespacedName{Name: "other-class"}, &updatedClass)
	require.NoError(t, err)
	assert.Empty(t, updatedClass.Status.Conditions)
}

// TestGatewayClassReconciler_UpdateStatus_NotFound pins that a class deleted
// before its status is written leaves nothing to write and nothing to retry.
func TestGatewayClassReconciler_UpdateStatus_NotFound(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, gatewayv1.Install(scheme))

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		Build()

	r := &GatewayClassReconciler{
		Client:         fakeClient,
		Scheme:         scheme,
		ControllerName: "test-controller",
	}

	err := r.updateStatus(context.Background(), types.NamespacedName{Name: "non-existent"}, 0)
	assert.NoError(t, err)
}

func TestGatewayClassReconciler_Reconcile_IdempotentStatusUpdate(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, gatewayv1.Install(scheme))

	gatewayClass := &gatewayv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "cloudflare-tunnel",
			Generation: 2,
		},
		Spec: gatewayv1.GatewayClassSpec{
			ControllerName: "test-controller",
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(gatewayClass).
		WithStatusSubresource(gatewayClass).
		Build()

	r := &GatewayClassReconciler{
		Client:         fakeClient,
		Scheme:         scheme,
		ControllerName: "test-controller",
	}

	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name: "cloudflare-tunnel",
		},
	}

	// First reconcile
	result, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)

	// Second reconcile (should be idempotent)
	result, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)

	// Verify conditions still correct
	var updatedClass gatewayv1.GatewayClass
	err = fakeClient.Get(context.Background(), types.NamespacedName{Name: "cloudflare-tunnel"}, &updatedClass)
	require.NoError(t, err)
	assert.Len(t, updatedClass.Status.Conditions, 2)
}

// TestGatewayClassReconciler_UpdateStatus_SkipsObservedGenerationRegression pins
// the Gateway API rule that a reconcile MUST NOT overwrite a status condition
// already stamped with an observedGeneration newer than the generation this
// reconcile observed.
func TestGatewayClassReconciler_UpdateStatus_SkipsObservedGenerationRegression(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, gatewayv1.Install(scheme))

	const newerGen = 5

	gatewayClass := &gatewayv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{Name: "cloudflare-tunnel", Generation: 3},
		Spec:       gatewayv1.GatewayClassSpec{ControllerName: "test-controller"},
		Status: gatewayv1.GatewayClassStatus{
			Conditions: []metav1.Condition{
				{
					Type:               string(gatewayv1.GatewayClassConditionStatusAccepted),
					Status:             metav1.ConditionTrue,
					ObservedGeneration: newerGen,
					LastTransitionTime: metav1.Now(),
					Reason:             string(gatewayv1.GatewayClassReasonAccepted),
					Message:            "written by a newer reconcile",
				},
			},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(gatewayClass).
		WithStatusSubresource(gatewayClass).
		Build()
	require.NoError(t, fakeClient.Status().Update(context.Background(), gatewayClass))

	r := &GatewayClassReconciler{Client: fakeClient, Scheme: scheme, ControllerName: "test-controller"}

	// reconciledGen 3 < stored 5 → the write is skipped.
	require.NoError(t, r.updateStatus(context.Background(), types.NamespacedName{Name: "cloudflare-tunnel"}, 3))

	var updated gatewayv1.GatewayClass
	require.NoError(t, fakeClient.Get(context.Background(), types.NamespacedName{Name: "cloudflare-tunnel"}, &updated))

	var accepted *metav1.Condition

	for i := range updated.Status.Conditions {
		if updated.Status.Conditions[i].Type == string(gatewayv1.GatewayClassConditionStatusAccepted) {
			accepted = &updated.Status.Conditions[i]
		}
	}

	require.NotNil(t, accepted)
	assert.Equal(t, int64(newerGen), accepted.ObservedGeneration,
		"stale reconcile must not overwrite a newer GatewayClass status")
	assert.Equal(t, "written by a newer reconcile", accepted.Message)
}

func TestGatewayClassReconciler_Reconcile_WrongType(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, gatewayv1.Install(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		Build()

	r := &GatewayClassReconciler{
		Client:         fakeClient,
		Scheme:         scheme,
		ControllerName: "test-controller",
	}

	// Request for a non-existent GatewayClass
	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name: "missing",
		},
	}

	result, err := r.Reconcile(context.Background(), req)
	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
}
