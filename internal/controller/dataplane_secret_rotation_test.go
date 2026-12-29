package controller

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayv1beta1 "sigs.k8s.io/gateway-api/apis/v1beta1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/api/v1alpha1"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/cfmetrics"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/config"
)

const (
	rotationPartitionKey = "default/infra-gw"
	rotatedTunnelUUID    = "6ba7b810-9dad-41d1-80b4-00c04fd430c8"
)

// rotationWorld drives the chain a data-plane Secret edit takes in the
// controller: the Secret watch's mapper decides whether the route sync runs,
// the route sync resolves the plane and pushes with the token it resolved, and
// the endpoint reconciler later replays to the plane's new pods with whatever
// token the last push cached.
type rotationWorld struct {
	syncer      *RouteSyncer
	proxySyncer *ProxySyncer
	mapper      *ConfigMapper
	plane       *bearerRecorder
	api         *recordingTunnelAPI
}

func newRotationWorld(t *testing.T) *rotationWorld {
	t.Helper()

	api := newRecordingTunnelAPI(t)
	syncer := newPartitionSyncSyncer(t, api, "99999999-9999-4999-8999-999999999999")

	world := &rotationWorld{
		syncer:      syncer,
		proxySyncer: NewProxySyncer("cluster.local", "shared-token", "", syncer.Client, slog.Default()),
		mapper:      &ConfigMapper{Client: syncer.Client, ControllerName: skipTestControllerName, ConfigResolver: syncer.ConfigResolver},
		plane:       newBearerRecorder(t),
		api:         api,
	}

	world.routeSync(t)

	return world
}

// routeSync runs one full route sync and pushes the dedicated partition the way
// pushPartitionConfigs does: with the auth token the sync just resolved.
func (w *rotationWorld) routeSync(t *testing.T) {
	t.Helper()

	ctx := context.Background()

	_, result, err := w.syncer.SyncAllRoutes(ctx)
	require.NoError(t, err)

	for i := range result.Partitions {
		partition := &result.Partitions[i]
		if partition.Key != rotationPartitionKey {
			continue
		}

		_, err := w.proxySyncer.syncPartition(ctx, result.ConfigVersion, partition.Key, partition.PerGateway.AuthToken,
			[]string{w.plane.server.URL + "/config"}, httpRoutePtrs(partition.HTTPRoutes), nil, nil, nil, clientCertParents{}, nil)
		require.NoError(t, err)

		return
	}

	t.Fatalf("route sync produced no partition %s", rotationPartitionKey)
}

// editSecret writes the Secret and delivers its update event: a route sync runs
// only when the mapper enqueues something.
func (w *rotationWorld) editSecret(t *testing.T, name string, data map[string][]byte) {
	t.Helper()

	ctx := context.Background()

	var secret corev1.Secret
	require.NoError(t, w.syncer.Get(ctx, client.ObjectKey{Namespace: "default", Name: name}, &secret))

	secret.Data = data
	require.NoError(t, w.syncer.Update(ctx, &secret))

	routeSyncRequested := w.mapper.MapSecretToRequests(func(context.Context) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: "route-sync"}}}
	})(ctx, &secret)

	if len(routeSyncRequested) > 0 {
		w.routeSync(t)
	}
}

// TestDataPlaneSecretRotation_AuthTokenReachesTheEndpointReplay pins that a
// rotated push auth token is what the endpoint replay presents to the plane's
// new pods. The rotation rolls those pods onto the new token, and a replay
// still carrying the old one is refused by every new pod.
func TestDataPlaneSecretRotation_AuthTokenReachesTheEndpointReplay(t *testing.T) {
	t.Parallel()

	world := newRotationWorld(t)
	require.Equal(t, "Bearer generated-bearer", world.plane.lastToken(t))

	world.editSecret(t, "cf-proxy-infra-gw-auth", map[string][]byte{"auth-token": []byte("rotated-bearer")})

	require.NoError(t, world.proxySyncer.ResyncPartition(context.Background(), rotationPartitionKey))
	assert.Equal(t, "Bearer rotated-bearer", world.plane.lastToken(t),
		"the replay to the rolled pods must authenticate with the rotated token")
}

// TestDataPlaneSecretRotation_ConnectorTokenMovesTheRoutesToTheNewTunnel pins
// that a connector token naming another tunnel moves the Gateway's routes into
// that tunnel's document.
func TestDataPlaneSecretRotation_ConnectorTokenMovesTheRoutesToTheNewTunnel(t *testing.T) {
	t.Parallel()

	world := newRotationWorld(t)
	require.Contains(t, world.api.hostnamesFor(tenantTunnelUUID), "tenant.example.com")

	world.editSecret(t, "infra-token", map[string][]byte{"tunnel-token": []byte(connectorTokenFor(t, rotatedTunnelUUID))})

	assert.Contains(t, world.api.hostnamesFor(rotatedTunnelUUID), "tenant.example.com",
		"the new tunnel's document must carry the Gateway's routes")
}

// TestDataPlaneSecretRotation_ConnectorTokenWakesEveryManagedGateway pins that
// a connector token edit re-runs every managed Gateway, not only the one whose
// token changed: tunnel arbitration is decided across all claims, so the
// Gateways on the old and the new tunnel can change verdict too.
func TestDataPlaneSecretRotation_ConnectorTokenWakesEveryManagedGateway(t *testing.T) {
	t.Parallel()

	objects := partitionSyncObjects(t, "99999999-9999-4999-8999-999999999999", false)
	objects = append(objects, &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "rival-gw", Namespace: "tenant-b"},
		Spec:       gatewayv1.GatewaySpec{GatewayClassName: "cf-test", Listeners: httpListener()},
	})

	scheme := runtime.NewScheme()
	require.NoError(t, gatewayv1.Install(scheme))
	require.NoError(t, gatewayv1beta1.Install(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	builder := fake.NewClientBuilder().WithScheme(scheme)
	for _, obj := range objects {
		builder = builder.WithRuntimeObjects(obj)
	}

	fakeClient := builder.Build()
	reconciler := &GatewayReconciler{Client: fakeClient, ControllerName: skipTestControllerName}
	mapper := &ConfigMapper{
		Client:         fakeClient,
		ControllerName: skipTestControllerName,
		ConfigResolver: config.NewResolver(fakeClient, "default", cfmetrics.NewNoopCollector(), verifiedClaims()),
	}

	token := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "infra-token", Namespace: "default"}}
	requests := mapper.MapSecretToRequests(reconciler.getAllManagedGateways)(context.Background(), token)

	assert.ElementsMatch(t, []reconcile.Request{
		{NamespacedName: client.ObjectKey{Namespace: "default", Name: "shared-gw"}},
		{NamespacedName: client.ObjectKey{Namespace: "default", Name: "infra-gw"}},
		{NamespacedName: client.ObjectKey{Namespace: "tenant-b", Name: "rival-gw"}},
	}, requests)
}

// bearerRecorder is a plane's config API that accepts every push and records
// the Authorization header each PUT carried.
type bearerRecorder struct {
	mu     sync.Mutex
	tokens []string
	server *httptest.Server
}

func newBearerRecorder(t *testing.T) *bearerRecorder {
	t.Helper()

	recorder := &bearerRecorder{}
	recorder.server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPut {
			recorder.mu.Lock()
			recorder.tokens = append(recorder.tokens, req.Header.Get("Authorization"))
			recorder.mu.Unlock()
		}

		writer.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(recorder.server.Close)

	return recorder
}

func (r *bearerRecorder) lastToken(t *testing.T) string {
	t.Helper()

	r.mu.Lock()
	defer r.mu.Unlock()
	require.NotEmpty(t, r.tokens)

	return r.tokens[len(r.tokens)-1]
}

func connectorTokenFor(t *testing.T, tunnelID string) string {
	t.Helper()

	payload, err := json.Marshal(map[string]any{
		"a": "abcdef0123456789abcdef0123456789",
		"s": base64.StdEncoding.EncodeToString([]byte("secret")),
		"t": tunnelID,
	})
	require.NoError(t, err)

	return base64.StdEncoding.EncodeToString(payload)
}
