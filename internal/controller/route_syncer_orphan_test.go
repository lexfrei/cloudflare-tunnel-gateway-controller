package controller

// Pins what happens to a tunnel's ingress document once no partition claims
// that tunnel any more: the next sync empties it rather than leaving the last
// written rules at the edge.

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/api/v1alpha1"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/cfmetrics"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/config"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/tunnelownership"
)

const orphanClassTunnel = "99999999-9999-4999-8999-999999999999"

// syncTenantTunnel runs the first sync of the two-plane fixture and checks the
// tenant tunnel received the tenant hostname, the state every test below
// starts from.
func syncTenantTunnel(t *testing.T, syncer *RouteSyncer, api *recordingTunnelAPI) {
	t.Helper()

	_, _, err := syncer.SyncAllRoutes(context.Background())
	require.NoError(t, err)
	require.Contains(t, api.hostnamesFor(tenantTunnelUUID), "tenant.example.com")
}

func optOutInfraGateway(t *testing.T, syncer *RouteSyncer) {
	t.Helper()

	var gateway gatewayv1.Gateway
	require.NoError(t, syncer.Get(context.Background(),
		client.ObjectKey{Namespace: "default", Name: "infra-gw"}, &gateway))

	gateway.Spec.Infrastructure = nil
	require.NoError(t, syncer.Update(context.Background(), &gateway))
}

func TestSyncAllRoutes_OptOutEmptiesTheAbandonedTunnel(t *testing.T) {
	t.Parallel()

	api := newRecordingTunnelAPI(t)
	syncer := newPartitionSyncSyncer(t, api, orphanClassTunnel)
	syncTenantTunnel(t, syncer, api)

	optOutInfraGateway(t, syncer)

	_, _, err := syncer.SyncAllRoutes(context.Background())
	require.NoError(t, err)

	assert.Empty(t, api.hostnamesFor(tenantTunnelUUID),
		"a tunnel no partition claims must be emptied, not left with its last rules")
	assert.Contains(t, api.hostnamesFor(orphanClassTunnel), "tenant.example.com",
		"the opted-out Gateway's route now belongs to the shared plane")
}

func TestSyncAllRoutes_RefusalEmptiesTheAbandonedTunnel(t *testing.T) {
	t.Parallel()

	api := newRecordingTunnelAPI(t)
	syncer := newPartitionSyncSyncer(t, api, orphanClassTunnel)
	syncTenantTunnel(t, syncer, api)

	var classConfig v1alpha1.GatewayClassConfig
	require.NoError(t, syncer.Get(context.Background(), client.ObjectKey{Name: "cfg"}, &classConfig))

	classConfig.Spec.MaxDataPlanesPerNamespace = new(int32(0))
	require.NoError(t, syncer.Update(context.Background(), &classConfig))

	_, _, err := syncer.SyncAllRoutes(context.Background())
	require.NoError(t, err)

	assert.Empty(t, api.hostnamesFor(tenantTunnelUUID),
		"a refused Gateway's hostnames must leave its tunnel document with its plane")
}

// A tunnel claim Cloudflare stops confirming is refused and its plane removed,
// so the document goes too.
func TestSyncAllRoutes_RefutedClaimEmptiesTheAbandonedTunnel(t *testing.T) {
	t.Parallel()

	api := newRecordingTunnelAPI(t)
	syncer := newPartitionSyncSyncer(t, api, orphanClassTunnel)

	verifier := &switchableClaimVerifier{}
	verifier.proof.Store(int32(tunnelownership.ProofVerified))
	syncer.ConfigResolver = config.NewResolver(syncer.Client, "default", cfmetrics.NewNoopCollector(),
		config.WithClaimVerifier(verifier))

	syncTenantTunnel(t, syncer, api)

	verifier.proof.Store(int32(tunnelownership.ProofRefuted))

	_, _, err := syncer.SyncAllRoutes(context.Background())
	require.NoError(t, err)

	assert.Empty(t, api.hostnamesFor(tenantTunnelUUID))
}

// The credential that wrote the document is gone together with the Gateway,
// its GatewayConfig and its token Secret; the one remembered from the last
// write still empties the document.
func TestSyncAllRoutes_DeletedGatewayEmptiesItsTunnel(t *testing.T) {
	t.Parallel()

	api := newRecordingTunnelAPI(t)
	syncer := newPartitionSyncSyncer(t, api, orphanClassTunnel)
	syncTenantTunnel(t, syncer, api)

	ctx := context.Background()
	for _, obj := range []client.Object{
		&gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "infra-gw", Namespace: "default"}},
		&v1alpha1.GatewayConfig{ObjectMeta: metav1.ObjectMeta{Name: "infra-config", Namespace: "default"}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "infra-token", Namespace: "default"}},
	} {
		require.NoError(t, syncer.Delete(ctx, obj))
	}

	_, _, err := syncer.SyncAllRoutes(ctx)
	require.NoError(t, err)

	assert.Empty(t, api.hostnamesFor(tenantTunnelUUID))
}

// The class tunnel belongs to the operator, who decides when the shared proxy
// moves off it, so changing the class tunnelID must not empty the old one.
func TestSyncAllRoutes_OldClassTunnelIsNeverEmptied(t *testing.T) {
	t.Parallel()

	api := newRecordingTunnelAPI(t)
	syncer := newPartitionSyncSyncer(t, api, orphanClassTunnel)
	syncTenantTunnel(t, syncer, api)
	require.Contains(t, api.hostnamesFor(orphanClassTunnel), "shared.example.com")

	var classConfig v1alpha1.GatewayClassConfig
	require.NoError(t, syncer.Get(context.Background(), client.ObjectKey{Name: "cfg"}, &classConfig))

	classConfig.Spec.TunnelID = "88888888-8888-4888-8888-888888888888"
	require.NoError(t, syncer.Update(context.Background(), &classConfig))

	_, _, err := syncer.SyncAllRoutes(context.Background())
	require.NoError(t, err)

	require.Contains(t, api.hostnamesFor("88888888-8888-4888-8888-888888888888"), "shared.example.com")
	assert.Contains(t, api.hostnamesFor(orphanClassTunnel), "shared.example.com",
		"the old class tunnel keeps its document until the operator moves the shared proxy")
}

// Moving the class tunnelID onto a tunnel only a dedicated plane held refuses
// that plane; the shared document the same sync writes there must stay.
func TestSyncAllRoutes_ClassMovedOntoTenantTunnelKeepsItsDocument(t *testing.T) {
	t.Parallel()

	api := newRecordingTunnelAPI(t)
	syncer := newPartitionSyncSyncer(t, api, orphanClassTunnel)
	syncTenantTunnel(t, syncer, api)

	var classConfig v1alpha1.GatewayClassConfig
	require.NoError(t, syncer.Get(context.Background(), client.ObjectKey{Name: "cfg"}, &classConfig))

	classConfig.Spec.TunnelID = tenantTunnelUUID
	require.NoError(t, syncer.Update(context.Background(), &classConfig))

	_, _, err := syncer.SyncAllRoutes(context.Background())
	require.NoError(t, err)

	assert.Contains(t, api.hostnamesFor(tenantTunnelUUID), "shared.example.com",
		"a tunnel this sync wrote is claimed, whichever partition claims it")
}

// A Gateway whose config stops resolving keeps its last-good plane running, so
// its tunnel keeps the document that plane serves.
func TestSyncAllRoutes_BrokenGatewayKeepsItsTunnelDocument(t *testing.T) {
	t.Parallel()

	api := newRecordingTunnelAPI(t)
	syncer := newPartitionSyncSyncer(t, api, orphanClassTunnel)
	syncTenantTunnel(t, syncer, api)

	require.NoError(t, syncer.Delete(context.Background(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "infra-token", Namespace: "default"},
	}))

	_, _, err := syncer.SyncAllRoutes(context.Background())
	require.NoError(t, err)

	assert.Contains(t, api.hostnamesFor(tenantTunnelUUID), "tenant.example.com",
		"an unresolvable Gateway is not proof its tunnel is abandoned")
}

func TestSyncAllRoutes_TransientlyBrokenGatewayKeepsItsTunnelDocument(t *testing.T) {
	t.Parallel()

	api := newRecordingTunnelAPI(t)

	var failTokenRead bool

	syncer := newPartitionSyncSyncer(t, api, orphanClassTunnel, interceptor.Funcs{
		Get: func(ctx context.Context, cli client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if failTokenRead && key.Name == "infra-token" {
				return apierrors.NewInternalError(assert.AnError)
			}

			return cli.Get(ctx, key, obj, opts...)
		},
	})
	syncTenantTunnel(t, syncer, api)

	failTokenRead = true

	_, _, err := syncer.SyncAllRoutes(context.Background())
	require.NoError(t, err)

	assert.Contains(t, api.hostnamesFor(tenantTunnelUUID), "tenant.example.com")
}

// syncStatusRecorder keeps the status of every recorded sync duration.
type syncStatusRecorder struct {
	cfmetrics.NoopCollector

	mu       sync.Mutex
	statuses []string
}

func (r *syncStatusRecorder) RecordSyncDuration(_ context.Context, status string, _ time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.statuses = append(r.statuses, status)
}

// A sync whose only write empties an abandoned tunnel reports a write, not a
// steady-state skip.
func TestSyncAllRoutes_EmptyingCountsAsWrite(t *testing.T) {
	t.Parallel()

	api := newRecordingTunnelAPI(t)
	syncer := newPartitionSyncSyncer(t, api, orphanClassTunnel)
	syncTenantTunnel(t, syncer, api)

	require.NoError(t, syncer.Delete(context.Background(),
		&gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "infra-gw", Namespace: "default"}}))

	recorder := &syncStatusRecorder{}
	syncer.Metrics = recorder

	_, _, err := syncer.SyncAllRoutes(context.Background())
	require.NoError(t, err)
	require.Empty(t, api.hostnamesFor(tenantTunnelUUID))

	recorder.mu.Lock()
	defer recorder.mu.Unlock()

	assert.Equal(t, []string{"success"}, recorder.statuses)
}

// A write Cloudflare refuses outright, such as one to a tunnel deleted in the
// dashboard, is not retried: no later sync would get a different answer.
func TestSyncAllRoutes_RefusedEmptyingIsNotRetried(t *testing.T) {
	t.Parallel()

	api := newRecordingTunnelAPI(t)
	syncer := newPartitionSyncSyncer(t, api, orphanClassTunnel)
	syncTenantTunnel(t, syncer, api)

	optOutInfraGateway(t, syncer)
	api.failTunnel(tenantTunnelUUID)
	api.mu.Lock()
	api.failStatus = http.StatusNotFound
	api.mu.Unlock()

	_, _, err := syncer.SyncAllRoutes(context.Background())
	require.NoError(t, err)

	api.failTunnel("")

	_, _, err = syncer.SyncAllRoutes(context.Background())
	require.NoError(t, err)

	assert.Contains(t, api.hostnamesFor(tenantTunnelUUID), "tenant.example.com",
		"a tunnel Cloudflare refused to empty is dropped, not written again")
}

// A failed emptying write requeues the sync and is retried instead of
// forgotten, so a quiet cluster does not keep the stale document.
func TestSyncAllRoutes_FailedEmptyingIsRetried(t *testing.T) {
	t.Parallel()

	api := newRecordingTunnelAPI(t)
	syncer := newPartitionSyncSyncer(t, api, orphanClassTunnel)
	syncTenantTunnel(t, syncer, api)

	optOutInfraGateway(t, syncer)
	api.failTunnel(tenantTunnelUUID)

	result, _, err := syncer.SyncAllRoutes(context.Background())
	require.NoError(t, err, "emptying an abandoned tunnel is housekeeping, never a route sync error")
	require.Contains(t, api.hostnamesFor(tenantTunnelUUID), "tenant.example.com")
	assert.Positive(t, result.RequeueAfter, "a pending emptying must bring the sync back")

	api.failTunnel("")

	result, _, err = syncer.SyncAllRoutes(context.Background())
	require.NoError(t, err)

	assert.Empty(t, api.hostnamesFor(tenantTunnelUUID))
	assert.Zero(t, result.RequeueAfter, "nothing is left pending once the tunnel is emptied")
}

// TestSyncAllRoutes_FailedEmptyingIsCounted pins that a failed emptying write
// is counted as a sync error, like every other failed document write.
func TestSyncAllRoutes_FailedEmptyingIsCounted(t *testing.T) {
	t.Parallel()

	api := newRecordingTunnelAPI(t)
	syncer := newPartitionSyncSyncer(t, api, orphanClassTunnel)
	syncTenantTunnel(t, syncer, api)

	reg := prometheus.NewRegistry()
	syncer.Metrics = cfmetrics.NewCollector(reg)

	optOutInfraGateway(t, syncer)
	api.failTunnel(tenantTunnelUUID)

	_, _, err := syncer.SyncAllRoutes(context.Background())
	require.NoError(t, err)

	assert.InDelta(t, 1, gatheredCounterTotal(t, reg, "cftunnel_sync_errors_total"), 0)
}

// totalGets is every document GET the API answered so far; a write is always
// preceded by one.
func (a *recordingTunnelAPI) totalGets() int {
	a.mu.Lock()
	defer a.mu.Unlock()

	total := 0
	for _, n := range a.gets {
		total += n
	}

	return total
}

// A tunnel remembered with the class token must not outlive that credential:
// once the operator removes the class ref (and its Secret), no Cloudflare call
// is made at all — not when the dedicated Gateway that inherited the class
// credential is refused and its tunnel abandoned, nor when that Gateway later
// goes away.
func TestSyncAllRoutes_RemovedClassCredentialIsNotUsedToEmptyATunnel(t *testing.T) {
	t.Parallel()

	api := newRecordingTunnelAPI(t)
	syncer := newPartitionSyncSyncer(t, api, orphanClassTunnel)
	syncTenantTunnel(t, syncer, api)

	ctx := context.Background()

	var classConfig v1alpha1.GatewayClassConfig
	require.NoError(t, syncer.Get(ctx, client.ObjectKey{Name: "cfg"}, &classConfig))

	classConfig.Spec.CloudflareCredentialsSecretRef = nil
	require.NoError(t, syncer.Update(ctx, &classConfig))
	require.NoError(t, syncer.Delete(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "creds", Namespace: "default"},
	}))

	callsAfterRemoval := api.totalGets()

	_, _, err := syncer.SyncAllRoutes(ctx)
	require.NoError(t, err)

	require.NoError(t, syncer.Delete(ctx,
		&gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "infra-gw", Namespace: "default"}}))

	_, _, err = syncer.SyncAllRoutes(ctx)
	require.NoError(t, err)

	assert.Equal(t, callsAfterRemoval, api.totalGets(),
		"from the moment the class credential is removed the controller must not call Cloudflare, whatever it remembered")
	assert.NotEmpty(t, api.hostnamesFor(tenantTunnelUUID),
		"nothing could empty the document, so the last one stays")
}

// giveInfraGatewayItsOwnCredential points the dedicated Gateway's GatewayConfig
// at a credential of its own, so its tunnel is written with a token that is
// not the class one. Call it before the first sync.
func giveInfraGatewayItsOwnCredential(t *testing.T, syncer *RouteSyncer) {
	t.Helper()

	giveInfraGatewayItsOwnCredentialHolding(t, syncer, "override-token")
}

// giveInfraGatewayItsOwnCredentialHolding is giveInfraGatewayItsOwnCredential
// with the override Secret holding token, which may equal the class token: the
// override is still the Gateway's own credential.
func giveInfraGatewayItsOwnCredentialHolding(t *testing.T, syncer *RouteSyncer, token string) {
	t.Helper()

	ctx := context.Background()

	require.NoError(t, syncer.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "override-creds", Namespace: "default"},
		Data:       map[string][]byte{"api-token": []byte(token)},
	}))

	var gwConfig v1alpha1.GatewayConfig
	require.NoError(t, syncer.Get(ctx, client.ObjectKey{Namespace: "default", Name: "infra-config"}, &gwConfig))

	gwConfig.Spec.CloudflareCredentialsSecretRef = &v1alpha1.LocalSecretReference{Name: "override-creds"}
	require.NoError(t, syncer.Update(ctx, &gwConfig))
}

func deleteInfraGateway(t *testing.T, syncer *RouteSyncer) {
	t.Helper()

	require.NoError(t, syncer.Delete(context.Background(),
		&gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "infra-gw", Namespace: "default"}}))
}

// A dedicated Gateway whose tunnel is written with its own credential, not the
// class one, must still get its tunnel emptied when the Gateway goes, even
// after the class credential has been removed (no-API class): the remembered
// override is what empties it, never the class token.
func TestSyncAllRoutes_OverrideCredentialEmptiesTunnelWithoutClassCredential(t *testing.T) {
	t.Parallel()

	api := newRecordingTunnelAPI(t)
	syncer := newPartitionSyncSyncer(t, api, orphanClassTunnel)
	giveInfraGatewayItsOwnCredential(t, syncer)
	syncTenantTunnel(t, syncer, api)
	require.Equal(t, "override-token", api.lastPutToken(tenantTunnelUUID),
		"the override must be what writes the tenant tunnel")

	ctx := context.Background()

	var classConfig v1alpha1.GatewayClassConfig
	require.NoError(t, syncer.Get(ctx, client.ObjectKey{Name: "cfg"}, &classConfig))

	classConfig.Spec.CloudflareCredentialsSecretRef = nil
	require.NoError(t, syncer.Update(ctx, &classConfig))
	require.NoError(t, syncer.Delete(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "creds", Namespace: "default"},
	}))

	deleteInfraGateway(t, syncer)

	_, _, err := syncer.SyncAllRoutes(ctx)
	require.NoError(t, err)

	assert.Empty(t, api.hostnamesFor(tenantTunnelUUID),
		"the tenant tunnel was written with its own credential, which still empties it")
	assert.Equal(t, "override-token", api.lastPutToken(tenantTunnelUUID))
}

// With the class credential still present, the emptying write of a tunnel the
// override wrote must use the override, not be swapped for the class token.
func TestSyncAllRoutes_OverrideCredentialIsTheOneThatEmptiesTheTunnel(t *testing.T) {
	t.Parallel()

	api := newRecordingTunnelAPI(t)
	syncer := newPartitionSyncSyncer(t, api, orphanClassTunnel)
	giveInfraGatewayItsOwnCredential(t, syncer)
	syncTenantTunnel(t, syncer, api)
	require.Equal(t, "override-token", api.lastPutToken(tenantTunnelUUID),
		"the override must be what writes the tenant tunnel")

	deleteInfraGateway(t, syncer)

	_, _, err := syncer.SyncAllRoutes(context.Background())
	require.NoError(t, err)

	assert.Empty(t, api.hostnamesFor(tenantTunnelUUID))
	assert.Equal(t, "override-token", api.lastPutToken(tenantTunnelUUID),
		"a tunnel written with an override must be emptied with it, not with the class credential")
}

// TestSyncAllRoutes_AbandonedTunnelEmptyingCredential pins, in one place, which
// credential empties a tunnel no Gateway claims any more. A tunnel written with
// the class credential is emptied with the class credential as it is NOW —
// the rotated token after a rotation, nothing at all after a removal. A tunnel
// written with a GatewayConfig override is emptied with that override, whatever
// happened to the class credential, even when the override holds the same
// token as the class: where the token came from decides, not its value.
func TestSyncAllRoutes_AbandonedTunnelEmptyingCredential(t *testing.T) {
	t.Parallel()

	const (
		unchanged = "unchanged"
		rotated   = "rotated"
		removed   = "removed"
	)

	tests := []struct {
		name     string
		override bool
		// overrideToken is the token the override Secret holds; "" means
		// "override-token". Only read when override is set.
		overrideToken string
		classChange   string
		wantToken     string // "" = the document is left as it is
	}{
		{name: "class credential, unchanged", classChange: unchanged, wantToken: "test-token"},
		{name: "class credential, rotated", classChange: rotated, wantToken: "rotated-token"},
		{name: "class credential, removed", classChange: removed},
		{name: "override, class unchanged", override: true, classChange: unchanged, wantToken: "override-token"},
		{name: "override, class rotated", override: true, classChange: rotated, wantToken: "override-token"},
		{name: "override, class removed", override: true, classChange: removed, wantToken: "override-token"},
		{
			name: "override holding the class token, class rotated", override: true, overrideToken: "test-token",
			classChange: rotated, wantToken: "test-token",
		},
		{
			name: "override holding the class token, class removed", override: true, overrideToken: "test-token",
			classChange: removed, wantToken: "test-token",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctx := context.Background()
			api := newRecordingTunnelAPI(t)
			syncer := newPartitionSyncSyncer(t, api, orphanClassTunnel)

			writer := "test-token"
			if tt.override {
				writer = "override-token"
				if tt.overrideToken != "" {
					writer = tt.overrideToken
				}

				giveInfraGatewayItsOwnCredentialHolding(t, syncer, writer)
			}

			syncTenantTunnel(t, syncer, api)
			require.Equal(t, writer, api.lastPutToken(tenantTunnelUUID), "precondition: who wrote the tenant tunnel")

			changeClassCredential(t, syncer, tt.classChange)
			deleteInfraGateway(t, syncer)

			_, _, err := syncer.SyncAllRoutes(ctx)
			require.NoError(t, err)

			if tt.wantToken == "" {
				assert.NotEmpty(t, api.hostnamesFor(tenantTunnelUUID),
					"with the class credential gone nothing may empty a tunnel it wrote")

				return
			}

			assert.Empty(t, api.hostnamesFor(tenantTunnelUUID), "the abandoned tunnel must be emptied")
			assert.Equal(t, tt.wantToken, api.lastPutToken(tenantTunnelUUID), "the credential the emptying write used")
		})
	}
}

// changeClassCredential leaves the class credential alone, rotates the token in
// its Secret, or removes the reference and the Secret.
func changeClassCredential(t *testing.T, syncer *RouteSyncer, change string) {
	t.Helper()

	ctx := context.Background()
	key := client.ObjectKey{Namespace: "default", Name: "creds"}

	switch change {
	case "rotated":
		var secret corev1.Secret
		require.NoError(t, syncer.Get(ctx, key, &secret))

		secret.Data["api-token"] = []byte("rotated-token")
		require.NoError(t, syncer.Update(ctx, &secret))
	case "removed":
		var classConfig v1alpha1.GatewayClassConfig
		require.NoError(t, syncer.Get(ctx, client.ObjectKey{Name: "cfg"}, &classConfig))

		classConfig.Spec.CloudflareCredentialsSecretRef = nil
		require.NoError(t, syncer.Update(ctx, &classConfig))
		require.NoError(t, syncer.Delete(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
		}))
	}
}
