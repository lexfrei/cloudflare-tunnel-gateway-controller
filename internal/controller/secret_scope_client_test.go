package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// errInnerConsulted is what the inner client returns when a test requires
// that it is never reached.
var errInnerConsulted = errors.New("the inner client must not be consulted")

// errAPIServerDown is an unrelated failure for the pass-through case.
var errAPIServerDown = errors.New("the apiserver is on fire")

// scopedNamespaces is the namespace set the wrapper tests scope to.
func scopedNamespaces(names ...string) map[string]cache.Config {
	namespaces := make(map[string]cache.Config, len(names))
	for _, name := range names {
		namespaces[name] = cache.Config{}
	}

	return namespaces
}

// failingInner returns an inner client whose every read fails with err.
func failingInner(err error) client.WithWatch {
	return fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
			return err
		},
		List: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
			return err
		},
	}).Build()
}

// TestSecretScopeClient_UnlistedNamespaceIsNotFound pins the error contract
// the scoped Secret cache needs: a Secret read outside the cache's namespace
// set must be a deterministic NotFound, decided by the wrapper from the
// namespace set itself. Every Secret consumer classifies NotFound as a verdict
// on the reference and anything else as transient, so a plain error would
// stall a whole partition's config push and requeue forever. The inner client
// is never consulted: no error text from the cache is matched.
func TestSecretScopeClient_UnlistedNamespaceIsNotFound(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		read func(c client.Client) error
	}{
		{
			name: "get a Secret",
			read: func(c client.Client) error {
				return c.Get(context.Background(),
					types.NamespacedName{Namespace: "unlisted", Name: "edge-cert"}, &corev1.Secret{})
			},
		},
		{
			name: "list Secrets in the namespace",
			read: func(c client.Client) error {
				return c.List(context.Background(), &corev1.SecretList{}, client.InNamespace("unlisted"))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			wrapped := &secretScopeClient{Client: failingInner(errInnerConsulted), namespaces: scopedNamespaces("listed")}

			err := tt.read(wrapped)
			require.Error(t, err)
			require.NotErrorIs(t, err, errInnerConsulted, "the wrapper must decide without calling the cache")
			assert.True(t, apierrors.IsNotFound(err),
				"an out-of-scope read must be a deterministic NotFound, not a transient error")
			assert.Contains(t, err.Error(), "unlisted", "the message must name the out-of-scope namespace")
			assert.Contains(t, err.Error(), "extraSecretNamespaces", "the message must carry the remedy")
		})
	}
}

// TestSecretScopeClient_PassesEverythingElseThrough pins the wrapper's
// transparency: reads inside the namespace set, all-namespace lists and every
// kind other than Secret reach the inner client untouched, and an unrelated
// failure keeps its transient classification.
func TestSecretScopeClient_PassesEverythingElseThrough(t *testing.T) {
	t.Parallel()

	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "tok", Namespace: "listed"}}
	configMap := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cm", Namespace: "unlisted"}}
	healthy := &secretScopeClient{
		Client:     fake.NewClientBuilder().WithObjects(secret, configMap).Build(),
		namespaces: scopedNamespaces("listed"),
	}
	ctx := context.Background()

	require.NoError(t, healthy.Get(ctx, types.NamespacedName{Namespace: "listed", Name: "tok"}, &corev1.Secret{}))

	err := healthy.Get(ctx, types.NamespacedName{Namespace: "listed", Name: "absent"}, &corev1.Secret{})
	assert.True(t, apierrors.IsNotFound(err))
	assert.NotContains(t, err.Error(), "extraSecretNamespaces", "an in-scope miss is an ordinary NotFound")

	require.NoError(t, healthy.Get(ctx, types.NamespacedName{Namespace: "unlisted", Name: "cm"}, &corev1.ConfigMap{}),
		"only Secrets are scoped")

	var all corev1.SecretList
	require.NoError(t, healthy.List(ctx, &all), "an all-namespaces list is the cache's to scope")
	assert.Len(t, all.Items, 1)

	boom := &secretScopeClient{Client: failingInner(errAPIServerDown), namespaces: scopedNamespaces("listed")}

	err = boom.Get(ctx, types.NamespacedName{Namespace: "listed", Name: "tok"}, &corev1.Secret{})
	require.Error(t, err)
	assert.False(t, apierrors.IsNotFound(err), "a genuine failure must stay transient")
}
