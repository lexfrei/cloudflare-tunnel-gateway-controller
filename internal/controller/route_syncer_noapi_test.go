package controller

// Pins the no-API mode of the document sync: a class without a Cloudflare
// credential makes no document write, even when a dedicated Gateway on the
// class tunnel carries a credential override of its own.

import (
	"bytes"
	"context"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/api/v1alpha1"
)

// noAPIClassTunnelObjects is the two-Gateway fixture with the class credential
// removed, the class tunnel moved onto the dedicated Gateway's tunnel, sharing
// allowed, and an override credential on the dedicated Gateway's GatewayConfig.
func noAPIClassTunnelObjects(t *testing.T) []runtime.Object {
	t.Helper()

	objects := partitionSyncObjects(t, tenantTunnelUUID, true)

	for _, obj := range objects {
		switch typed := obj.(type) {
		case *v1alpha1.GatewayClassConfig:
			typed.Spec.CloudflareCredentialsSecretRef = nil
		case *v1alpha1.GatewayConfig:
			typed.Spec.CloudflareCredentialsSecretRef = &v1alpha1.LocalSecretReference{Name: "override-creds"}
		}
	}

	return append(objects, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "override-creds", Namespace: "default"},
		Data:       map[string][]byte{"api-token": []byte("override-token")},
	})
}

// The override is used for the claim check only: the shared partition comes
// first, so the class tunnel's group takes the class config, which has no
// token, and nothing is written. The warning says so instead of crediting a
// class credential that does not exist.
func TestSyncAllRoutes_NoAPIClassDedicatedGatewayOverrideOnClassTunnelWritesNothing(t *testing.T) {
	t.Parallel()

	api := newRecordingTunnelAPI(t)
	syncer := partitionSyncSyncerFor(t, api, noAPIClassTunnelObjects(t))

	var logs bytes.Buffer

	syncer.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))

	_, _, err := syncer.SyncAllRoutes(context.Background())
	require.NoError(t, err)

	api.mu.Lock()
	defer api.mu.Unlock()

	assert.Empty(t, api.puts, "no class credential means no document write, whatever an override says")
	assert.Empty(t, api.gets, "no class credential means no document read either")
	assert.Contains(t, logs.String(), "override ignored")
	assert.Contains(t, logs.String(), "there is no class credential",
		"the warning must not claim a class credential writes the merged document")
	assert.NotContains(t, logs.String(), "so the class credential writes")
}
