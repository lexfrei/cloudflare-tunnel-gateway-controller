package controller

import (
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
)

// TestSecretCacheNamespaces pins the scoped-cache construction:
// empty keeps the cluster-wide cache (nil), a configured list is honoured
// verbatim, and the controller's own namespace is always folded in — the
// startup-critical Secrets (generated auth token, config TLS CA and leaf)
// live there, and a list that omitted it would brick the controller rather
// than scope it.
func TestSecretCacheNamespaces(t *testing.T) {
	t.Setenv("CONTROLLER_NAMESPACE", "cf-system")

	assert.Nil(t, secretCacheNamespaces(nil), "no list keeps the cluster-wide cache")
	assert.Nil(t, secretCacheNamespaces([]string{}), "no list keeps the cluster-wide cache")

	scoped := secretCacheNamespaces([]string{"tenant-a", " tenant-b ", ""})
	assert.Len(t, scoped, 3)
	assert.Contains(t, scoped, "tenant-a")
	assert.Contains(t, scoped, "tenant-b", "entries are trimmed, not dropped")
	assert.Contains(t, scoped, "cf-system", "the controller's own namespace is always included")

	// CF_SECRET_NAMESPACES=a,b reaches viper's GetStringSlice as ONE element
	// (env strings split on whitespace, not commas), so each entry must be
	// comma-split here too — otherwise the cache would try to watch the
	// literal namespace "a,b" and never synchronise under the namespaced RBAC.
	env := secretCacheNamespaces([]string{"tenant-a,tenant-b"})
	assert.Len(t, env, 3)
	assert.Contains(t, env, "tenant-a", "comma-joined env values must split into namespaces")
	assert.Contains(t, env, "tenant-b")
}

// TestScopeSecretCache pins the manager wiring: no list leaves the options
// alone (cluster-wide cache, stock client), and a list installs both the
// Secret-only scoped cache and the out-of-scope-aware client together, since
// either one without the other is the broken half-state.
func TestScopeSecretCache(t *testing.T) {
	t.Setenv("CONTROLLER_NAMESPACE", "cf-system")

	var untouched ctrl.Options
	scopeSecretCache(&untouched, nil, logr.Discard())
	assert.Nil(t, untouched.Cache.ByObject, "no list keeps the cluster-wide cache")
	assert.Nil(t, untouched.NewClient, "no list keeps the stock client")

	var scoped ctrl.Options
	scopeSecretCache(&scoped, []string{"tenant-a"}, logr.Discard())
	require.Len(t, scoped.Cache.ByObject, 1)

	for obj, byObject := range scoped.Cache.ByObject {
		assert.IsType(t, &corev1.Secret{}, obj, "only Secrets are scoped")
		assert.Contains(t, byObject.Namespaces, "tenant-a")
		assert.Contains(t, byObject.Namespaces, "cf-system")
	}

	assert.NotNil(t, scoped.NewClient, "a scoped cache needs the scope-aware client")
}
