package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/cockroachdb/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/logging"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/render"
)

// versionedReplica serves the real proxy config API, so it refuses a config
// older than the one it holds exactly as a proxy pod does.
type versionedReplica struct {
	router atomic.Pointer[proxy.Router]
	url    string
}

func newVersionedReplica(t *testing.T) *versionedReplica {
	t.Helper()

	replica := &versionedReplica{}
	replica.replace()

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		proxy.NewConfigAPI(replica.router.Load(), "").ServeHTTP(writer, req)
	}))
	t.Cleanup(server.Close)
	replica.url = server.URL + "/config"

	return replica
}

// replace swaps in a pod that holds no config, at the same address.
func (r *versionedReplica) replace() { r.router.Store(proxy.NewRouter()) }

func (r *versionedReplica) version() int64 { return r.router.Load().ConfigVersion() }

// put delivers cfg at version straight to the replica, as a pusher whose
// version the syncer never records would.
func (r *versionedReplica) put(t *testing.T, cfg *proxy.Config, version int64) {
	t.Helper()

	sent := *cfg
	sent.Version = version

	body, err := json.Marshal(&sent)
	require.NoError(t, err)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPut, r.url, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
}

type behindPlane struct {
	name     string
	sliceKey types.NamespacedName
	labels   map[string]string
	key      string
}

func behindPlanes() []behindPlane {
	return []behindPlane{
		{name: "shared", sliceKey: types.NamespacedName{Name: "es", Namespace: "system"}, key: sharedPartitionKey},
		{
			name:     "per-gateway",
			sliceKey: types.NamespacedName{Name: "es", Namespace: "team-a"},
			labels:   map[string]string{render.GatewayLabel: render.GatewayLabelValue("gw")},
			key:      replayRaceKey,
		},
	}
}

// behindReplay wires a reconciler whose route sync rebuilds the plane's
// partition the way the route syncer does: a version reserved per sync.
func behindReplay(t *testing.T, plane behindPlane, replicas ...*versionedReplica) (*ProxyEndpointReconciler, *atomic.Int32) {
	t.Helper()

	urls := make([]string, len(replicas))
	for i, replica := range replicas {
		urls[i] = replica.url
	}

	scheme := runtime.NewScheme()
	require.NoError(t, discoveryv1.AddToScheme(scheme))
	require.NoError(t, gatewayv1.Install(scheme))

	testClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "team-a"}},
		&discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{
			Name: plane.sliceKey.Name, Namespace: plane.sliceKey.Namespace, Labels: plane.labels,
		}},
	).Build()
	syncer := NewProxySyncer("cluster.local", "", "", testClient, slog.Default())

	var syncs atomic.Int32

	sync := func(ctx context.Context) (ctrl.Result, error) {
		syncs.Add(1)

		_, err := syncer.SyncPartition(ctx, proxy.NextConfigVersion(), plane.key, "", urls,
			[]*gatewayv1.HTTPRoute{pushFallbackRoute("r-a", "a.example.com")}, nil, nil, nil)

		return ctrl.Result{}, err
	}

	_, err := sync(context.Background())
	require.NoError(t, err)

	return &ProxyEndpointReconciler{
		Client: testClient, ProxySyncer: syncer, ProxyEndpoints: urls, TriggerRouteSync: sync,
	}, &syncs
}

func cachedVersion(t *testing.T, syncer *ProxySyncer, key string) (*proxy.Config, int64) {
	t.Helper()

	syncer.syncMu.Lock()
	defer syncer.syncMu.Unlock()

	cfg := syncer.targets[key].lastCfg
	require.NotNil(t, cfg)

	return cfg, cfg.Version
}

// requireConverged reconciles the slice once more and checks that the replay
// is clean and the replica holds the very document the syncer replays.
func requireConverged(t *testing.T, reconciler *ProxyEndpointReconciler, plane behindPlane, replica *versionedReplica) {
	t.Helper()

	result, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: plane.sliceKey})
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)

	_, version := cachedVersion(t, reconciler.ProxySyncer, plane.key)
	assert.Equal(t, version, replica.version(), "the replica holds the cached document")
}

// TestProxyEndpointReconcile_ReplayBehindAnUncachedVersionConverges covers a
// replica that holds a version this process issued but never cached: another
// controller process's stale-version recovery or a push whose answer was lost
// leaves one. The pusher calls every replay of the cache a lost race, and with
// nothing newer cached and no sync in flight, no replay can ever win it. The
// reconciler has to run a route sync, whose fresh version wins.
func TestProxyEndpointReconcile_ReplayBehindAnUncachedVersionConverges(t *testing.T) {
	t.Parallel()

	for _, plane := range behindPlanes() {
		t.Run(plane.name, func(t *testing.T) {
			t.Parallel()

			replica := newVersionedReplica(t)
			reconciler, syncs := behindReplay(t, plane, replica)

			cached, _ := cachedVersion(t, reconciler.ProxySyncer, plane.key)
			replica.put(t, cached, proxy.NextConfigVersion())

			_, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: plane.sliceKey})
			require.NoError(t, err, "the replay recovers instead of failing")
			assert.Equal(t, int32(2), syncs.Load(), "a route sync ran for the replica ahead of the cache")

			requireConverged(t, reconciler, plane, replica)
			assert.Equal(t, int32(2), syncs.Load(), "a converged plane runs no further sync")
		})
	}
}

// recoveryMu serializes the tests that drive the stale-version recovery: each
// one bumps the process counter past a replica it placed ahead of it, which
// would leave another such test's replica at or below the counter, so that its
// recovery turns into a lost race.
var recoveryMu sync.Mutex

// TestProxyEndpointReconcile_SyncRecoveryNeedsNoRouteSync covers a sync whose
// push one replica takes only through the stale-version recovery, while the
// other takes the version the sync sent. The next replay sends the cached
// version, which the recovered replica refuses as older than the one the
// recovery gave it; that refusal is recognised as the replica already holding
// the document, so no route sync runs. The planes run one after the other, as
// a recovery bumps the process counter.
func TestProxyEndpointReconcile_SyncRecoveryNeedsNoRouteSync(t *testing.T) {
	t.Parallel()

	recoveryMu.Lock()
	defer recoveryMu.Unlock()

	for _, plane := range behindPlanes() {
		ahead, behind := newVersionedReplica(t), newVersionedReplica(t)
		ahead.put(t, &proxy.Config{}, proxy.NextConfigVersion()+1_000_000)

		reconciler, syncs := behindReplay(t, plane, ahead, behind)
		require.NotEqual(t, ahead.version(), behind.version(), "%s: the replicas took different versions", plane.name)

		requireConvergedWithoutSync(t, reconciler, plane, syncs, ahead, behind)
	}
}

// TestProxyEndpointReconcile_ReplayRecoveryNeedsNoRouteSync covers the same
// recovery on a replay: the replay that recovers lands, and so must the next
// one, without a route sync.
func TestProxyEndpointReconcile_ReplayRecoveryNeedsNoRouteSync(t *testing.T) {
	t.Parallel()

	recoveryMu.Lock()
	defer recoveryMu.Unlock()

	for _, plane := range behindPlanes() {
		ahead, behind := newVersionedReplica(t), newVersionedReplica(t)
		reconciler, syncs := behindReplay(t, plane, ahead, behind)

		cached, _ := cachedVersion(t, reconciler.ProxySyncer, plane.key)
		ahead.put(t, cached, proxy.NextConfigVersion()+1_000_000)

		_, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: plane.sliceKey})
		require.NoError(t, err, plane.name)
		require.NotEqual(t, ahead.version(), behind.version(), "%s: the replicas took different versions", plane.name)

		requireConvergedWithoutSync(t, reconciler, plane, syncs, ahead, behind)
	}
}

// requireConvergedWithoutSync replays once more and checks that the replay is
// clean without a route sync beyond the initial one, and that it moved no
// replica: the recovered one keeps the version the recovery gave it, the
// other holds the cached version.
func requireConvergedWithoutSync(
	t *testing.T, reconciler *ProxyEndpointReconciler, plane behindPlane, syncs *atomic.Int32,
	ahead, behind *versionedReplica,
) {
	t.Helper()

	recovered := ahead.version()

	result, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: plane.sliceKey})
	require.NoError(t, err, plane.name)
	assert.Zero(t, result.RequeueAfter, plane.name)
	assert.Equal(t, int32(1), syncs.Load(), "%s: no route sync beyond the initial one", plane.name)

	_, version := cachedVersion(t, reconciler.ProxySyncer, plane.key)
	assert.Equal(t, recovered, ahead.version(), "%s: the recovered replica keeps its document", plane.name)
	assert.Equal(t, version, behind.version(), "%s: the other replica holds the cached document", plane.name)
}

var errBehindSync = errors.New("route sync failed")

// TestProxyEndpointReconcile_OwedBehindSyncRunsOnce covers a route sync that
// delivers nothing new and leaves the route sync retrier a retry, by failing
// or by asking for a requeue as one whose partition stays undecided does: the
// replay's retries must not each run another global sync. Once a replay of the
// cache lands again, a later replica ahead of it earns a sync of its own.
func TestProxyEndpointReconcile_OwedBehindSyncRunsOnce(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		result ctrl.Result
		err    error
	}{
		{name: "requeue", result: ctrl.Result{RequeueAfter: apiErrorRequeueDelay}},
		{name: "error", err: errBehindSync},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			plane := behindPlanes()[0]
			replica := newVersionedReplica(t)
			reconciler, _ := behindReplay(t, plane, replica)

			var owed atomic.Int32

			reconciler.TriggerRouteSync = func(context.Context) (ctrl.Result, error) {
				owed.Add(1)

				return tt.result, tt.err
			}

			cached, _ := cachedVersion(t, reconciler.ProxySyncer, plane.key)
			replica.put(t, cached, proxy.NextConfigVersion())

			for range 3 {
				_, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: plane.sliceKey})
				require.ErrorIs(t, err, proxy.ErrLostConfigPushRace)
			}

			assert.Equal(t, int32(1), owed.Load(), "one sync for the cached config, not one per retry")

			replica.replace()

			_, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: plane.sliceKey})
			require.NoError(t, err, "the replacement pod takes the cached config")

			replica.put(t, cached, proxy.NextConfigVersion())

			_, err = reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: plane.sliceKey})
			require.ErrorIs(t, err, proxy.ErrLostConfigPushRace)
			assert.Equal(t, int32(2), owed.Load(), "a replica ahead of the cache again earns a sync")
		})
	}
}

// TestProxyEndpointReconcile_CleanUndeliveredBehindSyncRunsAgain covers a
// route sync that comes back clean without any replica taking its push, as
// when every pod of the plane timed out: no retry of it is owed anywhere, so
// the next replay runs it again and converges once a pod answers.
func TestProxyEndpointReconcile_CleanUndeliveredBehindSyncRunsAgain(t *testing.T) {
	t.Parallel()

	plane := behindPlanes()[0]
	replica := newVersionedReplica(t)
	reconciler, _ := behindReplay(t, plane, replica)
	deliver := reconciler.TriggerRouteSync

	var syncs atomic.Int32

	reconciler.TriggerRouteSync = func(ctx context.Context) (ctrl.Result, error) {
		if syncs.Add(1) == 1 {
			return ctrl.Result{}, nil
		}

		return deliver(ctx)
	}

	cached, _ := cachedVersion(t, reconciler.ProxySyncer, plane.key)
	replica.put(t, cached, proxy.NextConfigVersion())

	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: plane.sliceKey})
	require.ErrorIs(t, err, proxy.ErrLostConfigPushRace)

	_, err = reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: plane.sliceKey})
	require.NoError(t, err)
	assert.Equal(t, int32(2), syncs.Load())

	requireConverged(t, reconciler, plane, replica)
}

// TestProxyEndpointReconcile_DeletedSliceReplayBehindAnUncachedVersionSyncs
// covers the replay of every partition a deleted slice runs.
func TestProxyEndpointReconcile_DeletedSliceReplayBehindAnUncachedVersionSyncs(t *testing.T) {
	t.Parallel()

	plane := behindPlanes()[0]
	replica := newVersionedReplica(t)
	reconciler, syncs := behindReplay(t, plane, replica)

	cached, _ := cachedVersion(t, reconciler.ProxySyncer, plane.key)
	replica.put(t, cached, proxy.NextConfigVersion())

	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "gone", Namespace: "system"},
	})
	require.NoError(t, err)
	assert.Equal(t, int32(2), syncs.Load())

	requireConverged(t, reconciler, plane, replica)
}

// TestProxyEndpointReconcile_ReplayFailuresThatRunNoRouteSync pins the
// failures a route sync cannot fix: a replay superseded by a newer cached
// config, which the next replay carries, and a replica that refuses for any
// other reason, which a newer version does not change.
func TestProxyEndpointReconcile_ReplayFailuresThatRunNoRouteSync(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		setup func(*raceReplica, *ProxySyncer, *proxy.Config)
	}{
		{name: "superseded", setup: func(replica *raceReplica, syncer *ProxySyncer, replayed *proxy.Config) {
			newer := &proxy.Config{Version: replayed.Version + 1}

			replica.conflict.Store(true)
			replica.setOnPut(func() {
				syncer.recordPush(nil, sharedPartitionKey, "", hashProxyConfig(newer), newer,
					[]string{replica.endpoint()}, nil, true)
			})
		}},
		{name: "plain failure", setup: func(replica *raceReplica, _ *ProxySyncer, _ *proxy.Config) {
			replica.failing.Store(true)
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			replica := newRaceReplica(t)
			scheme := runtime.NewScheme()
			require.NoError(t, discoveryv1.AddToScheme(scheme))

			testClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&discoveryv1.EndpointSlice{
				ObjectMeta: metav1.ObjectMeta{Name: "es", Namespace: "system"},
			}).Build()
			syncer := NewProxySyncer("cluster.local", "", "", testClient, slog.Default())

			_, err := syncer.SyncRoutes(context.Background(), 0, []string{replica.endpoint()},
				[]*gatewayv1.HTTPRoute{pushFallbackRoute("r-a", "a.example.com")}, nil, nil, nil)
			require.NoError(t, err)

			replayed, _ := cachedVersion(t, syncer, sharedPartitionKey)
			tt.setup(replica, syncer, replayed)

			var syncs atomic.Int32

			reconciler := &ProxyEndpointReconciler{
				Client: testClient, ProxySyncer: syncer, ProxyEndpoints: []string{replica.endpoint()},
				TriggerRouteSync: func(context.Context) (ctrl.Result, error) {
					syncs.Add(1)

					return ctrl.Result{}, nil
				},
			}

			_, _ = reconciler.Reconcile(context.Background(), ctrl.Request{
				NamespacedName: types.NamespacedName{Name: "es", Namespace: "system"},
			})
			assert.Zero(t, syncs.Load())
		})
	}
}

// TestProxyEndpointReconcile_ReplayBehindWithoutARouteSyncKeepsTheError pins
// that a reconciler wired without a route sync still reports the lost race.
func TestProxyEndpointReconcile_ReplayBehindWithoutARouteSyncKeepsTheError(t *testing.T) {
	t.Parallel()

	plane := behindPlanes()[0]
	replica := newVersionedReplica(t)
	reconciler, _ := behindReplay(t, plane, replica)
	reconciler.TriggerRouteSync = nil

	cached, _ := cachedVersion(t, reconciler.ProxySyncer, plane.key)
	replica.put(t, cached, proxy.NextConfigVersion())

	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: plane.sliceKey})
	require.ErrorIs(t, err, proxy.ErrLostConfigPushRace)
}

// TestProxyEndpointReconcile_LostRaceIsJudgedPerEndpoint pins how a replay's
// lost race combines with the other endpoints' answers. A lost race to a
// newer cached document is superseded whatever the other endpoints said, so
// it runs no route sync, while a plain failure beside it keeps its error and
// backoff. A lost race with nothing newer cached still runs the sync.
func TestProxyEndpointReconcile_LostRaceIsJudgedPerEndpoint(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		racing       bool
		broken       bool
		newerCached  bool
		syncInFlight bool
		wantSyncs    int32
		wantErr      bool
		wantLostRace bool
	}{
		{name: "lost race superseded", racing: true, newerCached: true},
		{name: "lost race not superseded", racing: true, wantSyncs: 1, wantErr: true, wantLostRace: true},
		{name: "lost race and failure superseded", racing: true, broken: true, newerCached: true, wantErr: true},
		{name: "lost race and failure beside a sync in flight", racing: true, broken: true, syncInFlight: true, wantErr: true},
		{
			name: "lost race and failure not superseded", racing: true, broken: true,
			wantSyncs: 1, wantErr: true, wantLostRace: true,
		},
		{name: "failure only", broken: true, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			racing, broken := newRaceReplica(t), newRaceReplica(t)
			endpoints := []string{racing.endpoint(), broken.endpoint()}

			scheme := runtime.NewScheme()
			require.NoError(t, discoveryv1.AddToScheme(scheme))

			testClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&discoveryv1.EndpointSlice{
				ObjectMeta: metav1.ObjectMeta{Name: "es", Namespace: "system"},
			}).Build()
			syncer := NewProxySyncer("cluster.local", "", "", testClient, slog.Default())

			_, err := syncer.SyncRoutes(context.Background(), 0, endpoints,
				[]*gatewayv1.HTTPRoute{pushFallbackRoute("r-a", "a.example.com")}, nil, nil, nil)
			require.NoError(t, err)

			replayed, _ := cachedVersion(t, syncer, sharedPartitionKey)
			racing.conflict.Store(tt.racing)
			broken.failing.Store(tt.broken)

			racing.setOnPut(func() {
				if tt.newerCached {
					newer := &proxy.Config{Version: replayed.Version + 1}
					syncer.recordPush(nil, sharedPartitionKey, "", hashProxyConfig(newer), newer, endpoints, nil, true)
				}

				if tt.syncInFlight {
					syncer.syncMu.Lock()
					syncer.targets[sharedPartitionKey].syncsInFlight++
					syncer.syncMu.Unlock()
				}
			})

			var syncs atomic.Int32

			reconciler := &ProxyEndpointReconciler{
				Client: testClient, ProxySyncer: syncer, ProxyEndpoints: endpoints,
				TriggerRouteSync: func(context.Context) (ctrl.Result, error) {
					syncs.Add(1)

					return ctrl.Result{}, nil
				},
			}

			logger, logs := logging.TestLogger(t)
			result, err := reconciler.Reconcile(logging.WithLogger(context.Background(), logger), ctrl.Request{
				NamespacedName: types.NamespacedName{Name: "es", Namespace: "system"},
			})

			assert.Equal(t, tt.wantSyncs, syncs.Load(), "route syncs")
			assert.Equal(t, tt.wantSyncs > 0, strings.Contains(logs.String(), "holds a config newer than the one cached"))
			assert.Equal(t, tt.wantLostRace, errors.Is(err, proxy.ErrLostConfigPushRace), "lost race in %v", err)
			assert.Equal(t, tt.racing && !tt.newerCached && !tt.syncInFlight,
				errorLogged(logs.String(), racing.endpoint()), "a lost race is logged as an error only when not superseded")

			if !tt.wantErr {
				require.NoError(t, err)
				assert.Equal(t, lostRacePushRequeueDelay, result.RequeueAfter)

				return
			}

			require.Error(t, err)

			if tt.broken {
				assert.Contains(t, err.Error(), "500: unexpected status code", "the failed endpoint keeps its error")
				assert.Contains(t, logs.String(), broken.endpoint(), "the failed endpoint is logged")
			}
		})
	}
}

func errorLogged(logs, endpoint string) bool {
	for line := range strings.Lines(logs) {
		if strings.Contains(line, `"level":"ERROR"`) && strings.Contains(line, endpoint) {
			return true
		}
	}

	return false
}
