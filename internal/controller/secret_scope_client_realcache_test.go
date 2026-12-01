package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// newScopedSecretCacheAndClient builds a REAL controller-runtime cache via
// cache.New, with the exact ByObject Secret scoping manager.go configures, and
// the production client on top of it: newSecretScopeClientFunc — the manager's
// NewClient — reading through the cache. No API server is involved: a static
// RESTMapper stands in for discovery (Secret is namespaced), and the
// multi-namespace cache refuses an out-of-scope read before touching any
// informer.
func newScopedSecretCacheAndClient(t *testing.T, namespaces ...string) (cache.Cache, client.Client) {
	t.Helper()

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))

	// The cache asks the mapper for the scope of the kind it is handed, so a
	// List read resolves "SecretList", not "Secret" — both must be mapped.
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(corev1.SchemeGroupVersion.WithKind("Secret"), meta.RESTScopeNamespace)
	mapper.Add(corev1.SchemeGroupVersion.WithKind("SecretList"), meta.RESTScopeNamespace)

	scoped := make(map[string]cache.Config, len(namespaces))
	for _, namespace := range namespaces {
		scoped[namespace] = cache.Config{}
	}

	// Never contacted: the out-of-scope refusal happens before any informer
	// (or the HTTP client behind it) is used.
	config := &rest.Config{Host: "https://cache-scope.invalid"}

	scopedCache, err := cache.New(config, cache.Options{
		Scheme: scheme,
		Mapper: mapper,
		ByObject: map[client.Object]cache.ByObject{
			&corev1.Secret{}: {Namespaces: scoped},
		},
	})
	require.NoError(t, err)

	wrapped, err := newSecretScopeClientFunc(scoped)(config, client.Options{
		Scheme: scheme,
		Mapper: mapper,
		Cache:  &client.CacheOptions{Reader: scopedCache},
	})
	require.NoError(t, err)

	return scopedCache, wrapped
}

// TestSecretScopeClient_RealCacheFailsClosed pins both layers of the scoping
// against the vendored cache. The wrapper answers an unlisted namespace with a
// NotFound on its own; and the cache underneath still refuses the same read, so
// a wrapper that ever stopped intercepting would fail closed (a plain error)
// instead of reading a Secret the RBAC does not cover.
func TestSecretScopeClient_RealCacheFailsClosed(t *testing.T) {
	t.Parallel()

	scopedCache, wrapped := newScopedSecretCacheAndClient(t, "listed")
	key := types.NamespacedName{Namespace: "unlisted", Name: "edge-cert"}

	err := wrapped.Get(context.Background(), key, &corev1.Secret{})
	require.Error(t, err)
	assert.True(t, apierrors.IsNotFound(err))

	// The cache is never started, so every read it serves fails with
	// ErrCacheNotStarted. A listed namespace shows that; an unlisted one must
	// fail for a different reason, the scoping, or the scoping is not applied.
	var notStarted *cache.ErrCacheNotStarted

	inScopeErr := scopedCache.Get(context.Background(),
		types.NamespacedName{Namespace: "listed", Name: "edge-cert"}, &corev1.Secret{})
	require.ErrorAs(t, inScopeErr, &notStarted, "control: an in-scope read reaches the unstarted cache")

	cacheErr := scopedCache.Get(context.Background(), key, &corev1.Secret{})
	require.Error(t, cacheErr, "the cache itself must refuse an out-of-scope Secret read")
	assert.False(t, apierrors.IsNotFound(cacheErr), "that refusal is the cache's own, not a NotFound")
	assert.NotErrorAs(t, cacheErr, &notStarted, "the out-of-scope read must be refused by the namespace scoping")

	listErr := scopedCache.List(context.Background(), &corev1.SecretList{}, client.InNamespace("unlisted"))
	require.Error(t, listErr, "the cache itself must refuse an out-of-scope Secret list")
	assert.NotErrorAs(t, listErr, &notStarted, "the out-of-scope list must be refused by the namespace scoping")
}
