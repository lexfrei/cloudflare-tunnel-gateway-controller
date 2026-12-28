package controller

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

// raceReplica is a proxy config API stand-in. It accepts PUTs until conflict
// is set, then answers every PUT with 409 and reports a version the process
// counter is above, which the pusher classifies as a lost push race. onPut
// runs inside each PUT before the answer, so a test can change the syncer's
// state while a push is in flight.
type raceReplica struct {
	*httptest.Server

	conflict atomic.Bool
	failing  atomic.Bool

	mu    sync.Mutex
	onPut func()
}

func newRaceReplica(t *testing.T) *raceReplica {
	t.Helper()

	replica := &raceReplica{}
	replica.Server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPut {
			writer.Header().Set("Content-Type", "application/json")
			_, _ = writer.Write([]byte(`{"version": 1, "ready": true}`))

			return
		}

		replica.mu.Lock()
		hook := replica.onPut
		replica.mu.Unlock()

		if hook != nil {
			hook()
		}

		switch {
		case replica.failing.Load():
			writer.WriteHeader(http.StatusInternalServerError)
		case replica.conflict.Load():
			writer.WriteHeader(http.StatusConflict)
		default:
			writer.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(replica.Close)

	return replica
}

func (r *raceReplica) setOnPut(hook func()) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.onPut = hook
}

func (r *raceReplica) endpoint() string { return r.URL + "/config" }

const replayRaceKey = "team-a/gw"

// seedPartition runs one successful sync so the partition has a cached
// document to replay, and returns that document.
func seedPartition(t *testing.T, syncer *ProxySyncer, endpoints ...string) *proxy.Config {
	t.Helper()

	_, err := syncer.SyncPartition(context.Background(), 0, replayRaceKey, "", endpoints,
		[]*gatewayv1.HTTPRoute{pushFallbackRoute("r-a", "a.example.com")}, nil, nil, nil)
	require.NoError(t, err)

	syncer.syncMu.Lock()
	defer syncer.syncMu.Unlock()

	require.NotNil(t, syncer.targets[replayRaceKey].lastCfg)

	return syncer.targets[replayRaceKey].lastCfg
}

func newReplaySyncer() *ProxySyncer {
	testClient := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).Build()

	return NewProxySyncer("cluster.local", "", "", testClient, slog.Default())
}

func (s *ProxySyncer) syncsInFlightFor(key string) int {
	s.syncMu.Lock()
	defer s.syncMu.Unlock()

	if target, ok := s.targets[key]; ok {
		return target.syncsInFlight
	}

	return -1
}

// TestSyncPartition_CountsItselfInFlight pins the in-flight count a replay
// consults: one while the sync's push is on the wire, none once it recorded.
func TestSyncPartition_CountsItselfInFlight(t *testing.T) {
	t.Parallel()

	replica := newRaceReplica(t)
	syncer := newReplaySyncer()

	var during atomic.Int64

	replica.setOnPut(func() { during.Store(int64(syncer.syncsInFlightFor(replayRaceKey))) })

	seedPartition(t, syncer, replica.endpoint())

	assert.Equal(t, int64(1), during.Load(), "the sync counts itself while its push is on the wire")
	assert.Zero(t, syncer.syncsInFlightFor(replayRaceKey), "and not once it has recorded the outcome")

	// A steady-state skip pushes nothing, so it is never in flight.
	during.Store(-1)
	seedPartition(t, syncer, replica.endpoint())

	assert.Equal(t, int64(-1), during.Load(), "the identical rebuild is skipped")
	assert.Zero(t, syncer.syncsInFlightFor(replayRaceKey))
}

// TestSyncPartition_InFlightFollowsTheTargetItCounted covers a partition
// evicted while its push is on the wire and recreated under the same key: the
// finishing sync must not decrement the new partition's count.
func TestSyncPartition_InFlightFollowsTheTargetItCounted(t *testing.T) {
	t.Parallel()

	replica := newRaceReplica(t)
	syncer := newReplaySyncer()

	replica.setOnPut(func() {
		syncer.RetainPartitions(map[string]bool{})

		syncer.syncMu.Lock()
		syncer.targetLocked(replayRaceKey)
		syncer.syncMu.Unlock()
	})

	_, err := syncer.SyncPartition(context.Background(), 0, replayRaceKey, "", []string{replica.endpoint()},
		[]*gatewayv1.HTTPRoute{pushFallbackRoute("r-a", "a.example.com")}, nil, nil, nil)
	require.NoError(t, err)

	assert.Zero(t, syncer.syncsInFlightFor(replayRaceKey), "the recreated partition has no sync in flight")
}

// recoveredPartition syncs a partition to a replica placed above the process
// counter, so the sync's push lands there only through the stale-version
// recovery, and returns the cached document and the version the recovery gave
// the replica. Callers hold recoveryMu.
func recoveredPartition(t *testing.T, syncer *ProxySyncer, replica *versionedReplica) (*proxy.Config, int64) {
	t.Helper()

	replica.put(t, &proxy.Config{}, proxy.NextConfigVersion()+1_000_000)

	cached := seedPartition(t, syncer, replica.url)
	require.Greater(t, replica.version(), cached.Version, "the push went through the recovery")

	return cached, replica.version()
}

// TestPushBuiltConfig_RecoveryIsRecognisedByTheReplay covers a cold partition
// whose built config a replica takes only through the stale-version recovery,
// as after a restart onto a clock that runs behind the replicas: the replay
// that follows lands without a route sync.
func TestPushBuiltConfig_RecoveryIsRecognisedByTheReplay(t *testing.T) {
	t.Parallel()

	recoveryMu.Lock()
	defer recoveryMu.Unlock()

	replica := newVersionedReplica(t)
	replica.put(t, &proxy.Config{}, proxy.NextConfigVersion()+1_000_000)

	syncer := newReplaySyncer()

	syncer.syncMu.Lock()
	target := syncer.targetLocked(replayRaceKey)
	target.endpointURLs = []string{replica.url}
	target.lastBuiltCfg = &proxy.Config{Version: proxy.NextConfigVersion()}
	syncer.syncMu.Unlock()

	built, err := syncer.pushBuiltConfig(context.Background(), replayRaceKey)
	require.True(t, built)
	require.NoError(t, err)

	require.NoError(t, syncer.ResyncPartition(context.Background(), replayRaceKey))
}

// TestResyncTarget_RecoveryRecordBelongsToItsDocument covers a cache that moved
// to another document after a recovery delivered the previous one: a replica
// still at the version the recovery gave it does not hold the new document, so
// a replay of that one lost the push race.
func TestResyncTarget_RecoveryRecordBelongsToItsDocument(t *testing.T) {
	t.Parallel()

	recoveryMu.Lock()
	defer recoveryMu.Unlock()

	replica := newVersionedReplica(t)
	syncer := newReplaySyncer()
	recovered, _ := recoveredPartition(t, syncer, replica)

	other := &proxy.Config{Version: recovered.Version + 1, Rules: []proxy.RouteRule{{Hostnames: []string{"b.example.com"}}}}
	syncer.recordPush(nil, replayRaceKey, "", hashProxyConfig(other), other, []string{replica.url}, nil, true)

	err := syncer.ResyncPartition(context.Background(), replayRaceKey)
	require.ErrorIs(t, err, proxy.ErrLostConfigPushRace)
}

// TestResyncTarget_OnlyTheRecordedVersionIsRecognised covers a recovered
// replica that has moved off the version the recovery gave it: whatever it
// holds now is not known to be the cached document, so the replay lost the
// push race, as it does on any replica with no record.
func TestResyncTarget_OnlyTheRecordedVersionIsRecognised(t *testing.T) {
	t.Parallel()

	recoveryMu.Lock()
	defer recoveryMu.Unlock()

	tests := []struct {
		name string
		move func(replica *versionedReplica, cached *proxy.Config, recovered int64)
	}{
		{name: "above", move: func(replica *versionedReplica, cached *proxy.Config, _ int64) {
			replica.put(t, cached, proxy.NextConfigVersion())
		}},
		{name: "below", move: func(replica *versionedReplica, cached *proxy.Config, recovered int64) {
			replica.replace()
			replica.put(t, cached, (cached.Version+recovered)/2)
		}},
	}

	for _, tt := range tests {
		replica := newVersionedReplica(t)
		syncer := newReplaySyncer()
		cached, recovered := recoveredPartition(t, syncer, replica)
		tt.move(replica, cached, recovered)

		err := syncer.ResyncPartition(context.Background(), replayRaceKey)
		require.ErrorIs(t, err, proxy.ErrLostConfigPushRace, tt.name)
	}
}

// TestResyncTarget_UnrecordedEndpointIsNeverRecognised covers a lost race whose
// replica reports version zero, as a pod replaced between the refused PUT and
// the version check does: no recovery is recorded for it, so the replay lost.
func TestResyncTarget_UnrecordedEndpointIsNeverRecognised(t *testing.T) {
	t.Parallel()

	var refuse atomic.Bool

	replaced := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		switch {
		case req.Method != http.MethodPut:
			writer.Header().Set("Content-Type", "application/json")
			_, _ = writer.Write([]byte(`{"version": 0, "ready": false}`))
		case refuse.Load():
			writer.WriteHeader(http.StatusConflict)
		default:
			writer.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(replaced.Close)

	syncer := newReplaySyncer()
	seedPartition(t, syncer, replaced.URL+"/config")
	refuse.Store(true)

	err := syncer.ResyncPartition(context.Background(), replayRaceKey)
	require.ErrorIs(t, err, proxy.ErrLostConfigPushRace)
}

// TestSyncPartition_RecoveryOfAnUncachedDocumentRecordsNothing covers a sync
// whose older document a replica took through the recovery while the cache
// kept a newer one: that replica holds the older document, so a replay of the
// cached one lost the push race.
func TestSyncPartition_RecoveryOfAnUncachedDocumentRecordsNothing(t *testing.T) {
	t.Parallel()

	recoveryMu.Lock()
	defer recoveryMu.Unlock()

	replica := newVersionedReplica(t)
	syncer := newReplaySyncer()
	older := proxy.NextConfigVersion()
	newer := &proxy.Config{Version: older + 10, Rules: []proxy.RouteRule{{Hostnames: []string{"b.example.com"}}}}

	syncer.syncMu.Lock()
	syncer.targetLocked(replayRaceKey)
	syncer.syncMu.Unlock()
	syncer.recordPush(nil, replayRaceKey, "", hashProxyConfig(newer), newer, []string{replica.url}, nil, true)

	replica.put(t, &proxy.Config{}, proxy.NextConfigVersion()+1_000_000)

	_, err := syncer.SyncPartition(context.Background(), older, replayRaceKey, "", []string{replica.url},
		[]*gatewayv1.HTTPRoute{pushFallbackRoute("r-a", "a.example.com")}, nil, nil, nil)
	require.NoError(t, err)

	err = syncer.ResyncPartition(context.Background(), replayRaceKey)
	require.ErrorIs(t, err, proxy.ErrLostConfigPushRace)
}

// TestResyncTarget_RecordForADocumentCachedMidReplayIsNotRecognised covers a
// replay whose document the cache replaced while it was on the wire, with a
// recovery recorded for the new one: the replica that refused the replay at
// that version holds the new document, not the replayed one.
func TestResyncTarget_RecordForADocumentCachedMidReplayIsNotRecognised(t *testing.T) {
	t.Parallel()

	holds := proxy.NextConfigVersion()

	var hook atomic.Pointer[func()]

	replica := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPut {
			writer.Header().Set("Content-Type", "application/json")
			_, _ = writer.Write([]byte(`{"version": ` + strconv.FormatInt(holds, 10) + `, "ready": true}`))

			return
		}

		if run := hook.Load(); run != nil {
			(*run)()
			writer.WriteHeader(http.StatusConflict)

			return
		}

		writer.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(replica.Close)

	endpoint := replica.URL + "/config"
	syncer := newReplaySyncer()
	replayed := seedPartition(t, syncer, endpoint)

	recordNewer := func() {
		newer := &proxy.Config{Version: replayed.Version + 1}
		syncer.recordPush(nil, replayRaceKey, "", hashProxyConfig(newer), newer, []string{endpoint}, nil, true)
		syncer.recordRecoveries(replayRaceKey, newer, []proxy.PushResult{{Endpoint: endpoint, Version: holds}})
	}
	hook.Store(&recordNewer)

	err := syncer.ResyncPartition(context.Background(), replayRaceKey)
	require.ErrorIs(t, err, errReplaySuperseded)
}

// TestResyncTarget_ReplacedPodTakesTheReplay covers a new pod on the address of
// a recovered replica: it holds no config, takes the replay at the cached
// version, and the record is never consulted.
func TestResyncTarget_ReplacedPodTakesTheReplay(t *testing.T) {
	t.Parallel()

	recoveryMu.Lock()
	defer recoveryMu.Unlock()

	replica := newVersionedReplica(t)
	syncer := newReplaySyncer()
	cached, _ := recoveredPartition(t, syncer, replica)
	replica.replace()

	require.NoError(t, syncer.ResyncPartition(context.Background(), replayRaceKey))
	assert.Equal(t, cached.Version, replica.version())
}

// TestSyncPartition_FailedRecoveryRecordsNothing covers a recovery whose
// re-push the replica refused: it delivered nothing, so a later refusal from
// that replica must not be taken for the cached document.
func TestSyncPartition_FailedRecoveryRecordsNothing(t *testing.T) {
	t.Parallel()

	recoveryMu.Lock()
	defer recoveryMu.Unlock()

	ahead := proxy.NextConfigVersion() + 1_000_000

	var puts atomic.Int32

	refusing := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPut {
			writer.Header().Set("Content-Type", "application/json")
			_, _ = writer.Write([]byte(`{"version": ` + strconv.FormatInt(ahead, 10) + `, "ready": true}`))

			return
		}

		if puts.Add(1) == 1 {
			writer.WriteHeader(http.StatusConflict)

			return
		}

		writer.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(refusing.Close)

	accepting := newRaceReplica(t)
	syncer := newReplaySyncer()

	_, err := syncer.SyncPartition(context.Background(), 0, replayRaceKey, "",
		[]string{refusing.URL + "/config", accepting.endpoint()},
		[]*gatewayv1.HTTPRoute{pushFallbackRoute("r-a", "a.example.com")}, nil, nil, nil)
	require.Error(t, err)
	require.Equal(t, int32(2), puts.Load(), "the recovery re-pushed")

	syncer.syncMu.Lock()
	defer syncer.syncMu.Unlock()

	require.NotNil(t, syncer.targets[replayRaceKey].lastCfg, "the accepting replica made the document the replay source")
	assert.Empty(t, syncer.targets[replayRaceKey].recovered)
}

// TestResyncTarget_LostRaceToACachedNewerConfigIsSuperseded covers a replay
// whose push lost to a newer document that a sync recorded while the replay
// was on the wire. The next replay carries that document, so this one asks for
// a short requeue instead of failing.
func TestResyncTarget_LostRaceToACachedNewerConfigIsSuperseded(t *testing.T) {
	t.Parallel()

	replica := newRaceReplica(t)
	syncer := newReplaySyncer()
	replayed := seedPartition(t, syncer, replica.endpoint())

	newer := &proxy.Config{Version: replayed.Version + 1}

	replica.conflict.Store(true)
	replica.setOnPut(func() {
		syncer.recordPush(nil, replayRaceKey, "", hashProxyConfig(newer), newer, []string{replica.endpoint()}, nil, true)
	})

	err := syncer.ResyncPartition(context.Background(), replayRaceKey)
	require.Error(t, err)
	assert.ErrorIs(t, err, errReplaySuperseded)
}

// TestResyncTarget_LostRaceToASyncInFlightIsSuperseded covers a sync that
// delivered its newer document but has not recorded it yet.
func TestResyncTarget_LostRaceToASyncInFlightIsSuperseded(t *testing.T) {
	t.Parallel()

	replica := newRaceReplica(t)
	syncer := newReplaySyncer()
	seedPartition(t, syncer, replica.endpoint())

	replica.conflict.Store(true)
	replica.setOnPut(func() {
		syncer.syncMu.Lock()
		syncer.targets[replayRaceKey].syncsInFlight++
		syncer.syncMu.Unlock()
	})

	err := syncer.ResyncPartition(context.Background(), replayRaceKey)
	require.Error(t, err)
	assert.ErrorIs(t, err, errReplaySuperseded)
}

// TestResyncTarget_LostRaceWithNothingNewerIsAnError covers a replay cache
// that is behind a sync that failed, nothing newer is cached or on its way,
// and every replay would lose the same race. That stays an error, so the
// reconciler backs off instead of looping on a short requeue.
func TestResyncTarget_LostRaceWithNothingNewerIsAnError(t *testing.T) {
	t.Parallel()

	replica := newRaceReplica(t)
	syncer := newReplaySyncer()
	seedPartition(t, syncer, replica.endpoint())

	replica.conflict.Store(true)

	err := syncer.ResyncPartition(context.Background(), replayRaceKey)
	require.Error(t, err)
	assert.ErrorIs(t, err, proxy.ErrLostConfigPushRace)
	assert.NotErrorIs(t, err, errReplaySuperseded)
}

// TestResyncTarget_LostRaceBesideAPlainFailureIsAnError pins that a replay
// counts as superseded only when every failed endpoint lost the race: another
// endpoint's plain failure is not something the next replay fixes.
func TestResyncTarget_LostRaceBesideAPlainFailureIsAnError(t *testing.T) {
	t.Parallel()

	racing := newRaceReplica(t)
	broken := newRaceReplica(t)
	syncer := newReplaySyncer()
	replayed := seedPartition(t, syncer, racing.endpoint(), broken.endpoint())

	newer := &proxy.Config{Version: replayed.Version + 1}

	racing.conflict.Store(true)
	broken.failing.Store(true)
	racing.setOnPut(func() {
		syncer.recordPush(nil, replayRaceKey, "", hashProxyConfig(newer), newer,
			[]string{racing.endpoint(), broken.endpoint()}, nil, true)
	})

	err := syncer.ResyncPartition(context.Background(), replayRaceKey)
	require.Error(t, err)
	assert.NotErrorIs(t, err, errReplaySuperseded)
}

// TestPushBuiltConfig_JudgesALostRacePerEndpoint pins how a cold partition's
// push classifies each endpoint that refused the built config. A lost race is
// superseded while a newer config is pending and logs at debug whatever the
// other endpoints answered; any other failure keeps its error line and keeps
// the push from counting as superseded.
func TestPushBuiltConfig_JudgesALostRacePerEndpoint(t *testing.T) {
	t.Parallel()

	const (
		race = "race"
		fail = "fail"
	)

	tests := []struct {
		name           string
		replicas       []string
		superseded     bool
		wantLevels     []string
		wantSuperseded bool
		wantLostRace   bool
	}{
		{
			name: "lost races, superseded", replicas: []string{race, race}, superseded: true,
			wantLevels: []string{"DEBUG", "DEBUG"}, wantSuperseded: true,
		},
		{
			name: "lost races, nothing newer", replicas: []string{race, race},
			wantLevels: []string{"ERROR", "ERROR"}, wantLostRace: true,
		},
		{
			name: "lost race beside a plain failure, superseded", replicas: []string{race, fail}, superseded: true,
			wantLevels: []string{"DEBUG", "ERROR"},
		},
		{
			name: "lost race beside a plain failure, nothing newer", replicas: []string{race, fail},
			wantLevels: []string{"ERROR", "ERROR"}, wantLostRace: true,
		},
		{
			name: "plain failure only, superseded", replicas: []string{fail}, superseded: true,
			wantLevels: []string{"ERROR"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			logger, logged := logging.TestLogger(t)
			syncer := NewProxySyncer("cluster.local", "", "",
				fake.NewClientBuilder().WithScheme(runtime.NewScheme()).Build(), logger)

			endpoints := make([]string, len(tt.replicas))

			for i, mode := range tt.replicas {
				replica := newRaceReplica(t)
				replica.conflict.Store(mode == race)
				replica.failing.Store(mode == fail)
				endpoints[i] = replica.endpoint()
			}

			syncer.syncMu.Lock()
			target := syncer.targetLocked(replayRaceKey)
			target.endpointURLs = endpoints
			target.lastBuiltCfg = &proxy.Config{Version: proxy.NextConfigVersion()}

			if tt.superseded {
				target.syncsInFlight++
			}
			syncer.syncMu.Unlock()

			built, err := syncer.pushBuiltConfig(context.Background(), replayRaceKey)
			require.True(t, built)
			require.Error(t, err)

			assert.Equal(t, tt.wantSuperseded, onlyMarked(err, errReplaySuperseded), "superseded: %v", err)
			assert.Equal(t, tt.wantLostRace, errors.Is(err, proxy.ErrLostConfigPushRace), "lost race: %v", err)

			levels := map[string]string{}

			for _, line := range takeLogLines(t, logged) {
				if line.Endpoint != "" {
					levels[line.Endpoint] = line.Level
				}
			}

			assert.Len(t, levels, len(endpoints))

			for i, endpoint := range endpoints {
				assert.Equal(t, tt.wantLevels[i], levels[endpoint], "endpoint %d (%s)", i, tt.replicas[i])
			}
		})
	}
}

var errPlainReplay = errors.New("replay failed")

// TestReplayResult pins how a replay error reaches the endpoint reconciler: a
// superseded replay, alone or joined from several partitions, is a short
// requeue with no error; anything else keeps the error and its backoff.
func TestReplayResult(t *testing.T) {
	t.Parallel()

	superseded := errors.Wrap(errReplaySuperseded, "partition a")

	tests := []struct {
		name      string
		err       error
		wantDelay time.Duration
		wantErr   bool
	}{
		{name: "no error"},
		{name: "superseded", err: superseded, wantDelay: lostRacePushRequeueDelay},
		{name: "wrapped superseded", err: errors.Wrap(superseded, "outer"), wantDelay: lostRacePushRequeueDelay},
		{name: "all partitions superseded", err: errors.Join(superseded, errors.Wrap(errReplaySuperseded, "b")), wantDelay: lostRacePushRequeueDelay},
		{name: "one partition failed", err: errors.Join(superseded, errPlainReplay), wantErr: true},
		{name: "plain failure", err: errPlainReplay, wantErr: true},
		{name: "missed pods", err: errors.Wrap(errReplayMissedPods, "partition a"), wantDelay: replayRetryDelay},
		{name: "missed pods beside a failure", err: errors.Join(errors.Wrap(errReplayMissedPods, "a"), errPlainReplay), wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result, err := replayResult(context.Background(), tt.err, "resync")
			assert.Equal(t, tt.wantDelay, result.RequeueAfter)
			assert.Equal(t, tt.wantErr, err != nil, "error: %v", err)
		})
	}
}

// TestProxyEndpointReconcile_SupersededReplayRequeues drives the reconciler
// through both shared-plane paths, a readable EndpointSlice and a missing one,
// and checks each turns a superseded replay into a short requeue.
func TestProxyEndpointReconcile_SupersededReplayRequeues(t *testing.T) {
	t.Parallel()

	for _, sliceExists := range []bool{true, false} {
		replica := newRaceReplica(t)

		scheme := runtime.NewScheme()
		require.NoError(t, discoveryv1.AddToScheme(scheme))

		builder := fake.NewClientBuilder().WithScheme(scheme)
		if sliceExists {
			builder = builder.WithObjects(&discoveryv1.EndpointSlice{
				ObjectMeta: metav1.ObjectMeta{Name: "es", Namespace: "system"},
			})
		}

		testClient := builder.Build()
		syncer := NewProxySyncer("cluster.local", "", "", testClient, slog.Default())

		_, err := syncer.SyncRoutes(context.Background(), 0, []string{replica.endpoint()},
			[]*gatewayv1.HTTPRoute{pushFallbackRoute("r-a", "a.example.com")}, nil, nil, nil)
		require.NoError(t, err)

		syncer.syncMu.Lock()
		replayed := syncer.targets[sharedPartitionKey].lastCfg
		syncer.syncMu.Unlock()

		newer := &proxy.Config{Version: replayed.Version + 1}

		replica.conflict.Store(true)
		replica.setOnPut(func() {
			syncer.recordPush(nil, sharedPartitionKey, "", hashProxyConfig(newer), newer, []string{replica.endpoint()}, nil, true)
		})

		reconciler := &ProxyEndpointReconciler{Client: testClient, ProxySyncer: syncer, ProxyEndpoints: []string{replica.endpoint()}}

		result, err := reconciler.Reconcile(context.Background(), ctrl.Request{
			NamespacedName: types.NamespacedName{Name: "es", Namespace: "system"},
		})
		require.NoError(t, err, "slice exists: %v", sliceExists)
		assert.Equal(t, lostRacePushRequeueDelay, result.RequeueAfter, "slice exists: %v", sliceExists)
	}
}

// TestProxyEndpointReconcile_SupersededPerGatewayReplayRequeues covers the two
// per-Gateway paths: an EndpointSlice labelled for a live Gateway replays that
// partition, and one labelled for a Gateway that no longer exists replays
// every partition. Both turn a superseded replay into a short requeue.
func TestProxyEndpointReconcile_SupersededPerGatewayReplayRequeues(t *testing.T) {
	t.Parallel()

	for _, label := range []string{render.GatewayLabelValue("gw"), "ghost"} {
		replica := newRaceReplica(t)

		scheme := runtime.NewScheme()
		require.NoError(t, discoveryv1.AddToScheme(scheme))
		require.NoError(t, gatewayv1.Install(scheme))

		testClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
			&gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "team-a"}},
			&discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{
				Name: "es", Namespace: "team-a", Labels: map[string]string{render.GatewayLabel: label},
			}},
		).Build()
		syncer := NewProxySyncer("cluster.local", "", "", testClient, slog.Default())
		replayed := seedPartition(t, syncer, replica.endpoint())

		newer := &proxy.Config{Version: replayed.Version + 1}

		replica.conflict.Store(true)
		replica.setOnPut(func() {
			syncer.recordPush(nil, replayRaceKey, "", hashProxyConfig(newer), newer, []string{replica.endpoint()}, nil, true)
		})

		reconciler := &ProxyEndpointReconciler{Client: testClient, ProxySyncer: syncer}

		result, err := reconciler.Reconcile(context.Background(), ctrl.Request{
			NamespacedName: types.NamespacedName{Name: "es", Namespace: "team-a"},
		})
		require.NoError(t, err, "label %q", label)
		assert.Equal(t, lostRacePushRequeueDelay, result.RequeueAfter, "label %q", label)
	}
}

// panicOnErrorHandler is a slog handler that panics on an Error record, so a
// test can make a sync panic between its push and its record without touching
// the push fan-out, whose goroutines take the process down instead.
type panicOnErrorHandler struct{ slog.Handler }

func (h panicOnErrorHandler) Handle(ctx context.Context, record slog.Record) error {
	if record.Level >= slog.LevelError {
		panic("logged an error")
	}

	return h.Handler.Handle(ctx, record) //nolint:wrapcheck // passes the wrapped handler's result through
}

// TestSyncPartition_PanicAfterThePushReleasesItsInFlightCount pins that a
// sync that panics after its push does not leave the partition counted in
// flight forever, which would mark every later lost-race replay superseded.
// controller-runtime recovers a reconciler panic, so the process lives on.
func TestSyncPartition_PanicAfterThePushReleasesItsInFlightCount(t *testing.T) {
	t.Parallel()

	replica := newRaceReplica(t)
	replica.failing.Store(true)

	syncer := newReplaySyncer()
	ctx := logging.WithLogger(context.Background(), slog.New(panicOnErrorHandler{slog.Default().Handler()}))

	assert.Panics(t, func() {
		_, _ = syncer.SyncPartition(ctx, 0, replayRaceKey, "", []string{replica.endpoint()},
			[]*gatewayv1.HTTPRoute{pushFallbackRoute("r-a", "a.example.com")}, nil, nil, nil)
	})

	assert.Zero(t, syncer.syncsInFlightFor(replayRaceKey))
}
