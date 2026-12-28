package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/cfmetrics"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/logging"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
)

// syncErrorRecorder counts recorded sync errors by type.
type syncErrorRecorder struct {
	cfmetrics.NoopCollector

	mu     sync.Mutex
	errors map[string]int
}

func (r *syncErrorRecorder) RecordSyncError(_ context.Context, errorType string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.errors == nil {
		r.errors = map[string]int{}
	}

	r.errors[errorType]++
}

func (r *syncErrorRecorder) count(errorType string) int {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.errors[errorType]
}

func (s *ProxySyncer) lostRaceStreak(key string) int {
	s.syncMu.Lock()
	defer s.syncMu.Unlock()

	target, ok := s.targets[key]
	if !ok {
		return 0
	}

	return target.consecutiveLostRace
}

// switchableReplica answers PUT /config with a lost stale-version race (409,
// then a version below this process's counter on GET) while lose is set, and
// accepts the push otherwise.
func switchableReplica(t *testing.T, lose *atomic.Bool) string {
	t.Helper()

	replica := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPut {
			if lose.Load() {
				writer.WriteHeader(http.StatusConflict)

				return
			}

			writer.WriteHeader(http.StatusOK)

			return
		}

		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"version": 1, "ready": true}`))
	}))
	t.Cleanup(replica.Close)

	return replica.URL + "/config"
}

type logLine struct {
	Level    string `json:"level"`
	Msg      string `json:"msg"`
	Count    int    `json:"consecutive"`
	Endpoint string `json:"endpoint"`
}

func takeLogLines(t *testing.T, buf *bytes.Buffer) []logLine {
	t.Helper()

	var lines []logLine

	for raw := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
		if raw == "" {
			continue
		}

		var line logLine
		require.NoError(t, json.Unmarshal([]byte(raw), &line))

		lines = append(lines, line)
	}

	buf.Reset()

	return lines
}

func levelsAtOrAbove(lines []logLine, levels ...string) []logLine {
	var out []logLine

	for _, line := range lines {
		for _, level := range levels {
			if line.Level == level {
				out = append(out, line)
			}
		}
	}

	return out
}

// TestPushPartitionConfigs_LostRaceEscalatesOnTheThirdInARow pins how a push
// that loses the stale-version race is reported: the first two in a row are an
// info line that counts as no failure, the third in a row is an error that
// names the likely cause and counts as today, a delivered push resets the run,
// and every lost race still requests the re-delivery requeue.
func TestPushPartitionConfigs_LostRaceEscalatesOnTheThirdInARow(t *testing.T) {
	t.Parallel()

	var lose atomic.Bool

	lose.Store(true)

	endpoint := switchableReplica(t, &lose)
	metrics := &syncErrorRecorder{}
	testClient := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).Build()
	logger, buf := logging.TestLogger(t)

	var pushErrs []error

	params := syncUpdateParams{
		routeSyncer:    &RouteSyncer{ClusterDomain: "cluster.local", Metrics: metrics},
		proxySyncer:    NewProxySyncer("cluster.local", "", "", testClient, logger),
		proxyEndpoints: []string{endpoint},
		pushProxy:      true,
		onPushError:    func(err error) { pushErrs = append(pushErrs, err) },
	}

	// Each push carries a new hostname, so the steady-state skip never
	// short-circuits one.
	var pushes atomic.Int32

	push := func() pushOutcome {
		host := fmt.Sprintf("web%d.example.com", pushes.Add(1))
		result := &SyncResult{Partitions: []routePartition{{
			Key: sharedPartitionKey, HTTPRoutes: []gatewayv1.HTTPRoute{*pushFallbackRoute("web", host)},
		}}}

		_, outcome := pushPartitionConfigs(logging.WithLogger(context.Background(), logger), logger, &params, result)

		return outcome
	}

	assertQuiet := func(round string) {
		t.Helper()

		outcome := push()
		assert.True(t, outcome.lostRace, "%s: a lost race still requests the re-delivery requeue", round)

		lines := takeLogLines(t, buf)
		assert.Empty(t, levelsAtOrAbove(lines, "WARN", "ERROR"), "%s: a lost race below the threshold is not a failure", round)
		assert.NotEmpty(t, levelsAtOrAbove(lines, "INFO"), "%s: a lost race is still reported", round)
	}

	assertQuiet("first lost race")
	assertQuiet("second lost race")

	assert.Zero(t, metrics.count("proxy_push"), "lost races below the threshold are not sync errors")
	assert.Empty(t, pushErrs, "lost races below the threshold do not fail the startup sync")
	assert.Zero(t, params.proxySyncer.pushFailureStreak(sharedPartitionKey),
		"lost races below the threshold do not feed the push-failure streak")

	outcome := push()
	assert.True(t, outcome.lostRace, "an escalated lost race keeps the re-delivery requeue")

	errorLines := levelsAtOrAbove(takeLogLines(t, buf), "ERROR")
	require.Len(t, errorLines, 1, "the third lost race in a row is one error line for the partition")
	assert.Contains(t, errorLines[0].Msg, "another controller process")
	assert.Equal(t, 3, errorLines[0].Count)
	assert.Equal(t, 1, metrics.count("proxy_push"), "the third lost race in a row counts as a sync error")
	assert.Len(t, pushErrs, 1)
	assert.Equal(t, 1, params.proxySyncer.pushFailureStreak(sharedPartitionKey))

	lose.Store(false)

	outcome = push()
	assert.False(t, outcome.lostRace)

	lose.Store(true)

	assertQuiet("first lost race after a delivered push")
}

func TestRecordPush_SupersededPushIsNotAFailure(t *testing.T) {
	t.Parallel()

	testClient := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).Build()
	proxySyncer := NewProxySyncer("cluster.local", "", "", testClient, slog.Default())

	_, err := proxySyncer.SyncPartition(context.Background(), 0, sharedPartitionKey, "",
		[]string{switchableReplica(t, &atomic.Bool{})}, []*gatewayv1.HTTPRoute{pushFallbackRoute("web", "web.example.com")},
		nil, nil, nil)
	require.NoError(t, err)

	superseded := fmt.Errorf("%w: %w", errPushSuperseded, errors.Wrap(proxy.ErrLostConfigPushRace, "endpoint"))
	cfg := &proxy.Config{Version: 1}

	for round := 1; round <= lostRaceEscalationThreshold; round++ {
		proxySyncer.recordPush(nil, sharedPartitionKey, "", "hash", cfg, nil, superseded, false)

		assert.Equal(t, round, proxySyncer.lostRaceStreak(sharedPartitionKey))
	}

	assert.Equal(t, 1, proxySyncer.pushFailureStreak(sharedPartitionKey),
		"only the escalated lost race feeds the push-failure streak")

	proxySyncer.recordPush(nil, sharedPartitionKey, "", "hash", cfg, nil, errors.New("refused"), false)
	assert.Zero(t, proxySyncer.lostRaceStreak(sharedPartitionKey), "a different failure ends the run of lost races")
}

func TestStartupAttempt_SupersededOnlyRequeueIsNotAFailure(t *testing.T) {
	t.Parallel()

	superseded := func(_ context.Context, params *syncUpdateParams) (ctrl.Result, error) {
		params.onSupersededRequeue()

		return ctrl.Result{RequeueAfter: lostRacePushRequeueDelay}, nil
	}

	err := startupAttempt(&syncUpdateParams{}, superseded)(context.Background())
	require.ErrorIs(t, err, errStartupSyncSuperseded)
	assert.NotErrorIs(t, err, errRequeueRequested)

	escalated := func(_ context.Context, params *syncUpdateParams) (ctrl.Result, error) {
		params.onSupersededRequeue()
		params.onPushError(errors.New("third lost race in a row"))

		return ctrl.Result{RequeueAfter: lostRacePushRequeueDelay}, nil
	}

	err = startupAttempt(&syncUpdateParams{}, escalated)(context.Background())
	assert.NotErrorIs(t, err, errStartupSyncSuperseded, "an escalated lost race keeps the failure wording")
}

func TestRunStartupSync_SupersededAttemptLogsInfo(t *testing.T) {
	t.Parallel()

	logger, buf := logging.TestLogger(t)

	var attempts atomic.Int32

	runStartupSync(context.Background(), logger, time.Millisecond, func() {},
		func(_ context.Context) error {
			if attempts.Add(1) <= 2 {
				return errors.Wrap(errStartupSyncSuperseded, "requeue")
			}

			return nil
		},
	)

	lines := takeLogLines(t, buf)
	assert.Empty(t, levelsAtOrAbove(lines, "WARN", "ERROR"), "a superseded startup sync is not a failure: %+v", lines)
	require.NotEmpty(t, lines)
	assert.Contains(t, lines[0].Msg, "superseded")
}

func TestRequeueOnlyForLostRace(t *testing.T) {
	t.Parallel()

	lost := pushOutcome{lostRace: true}

	assert.True(t, requeueOnlyForLostRace(ctrl.Result{}, lost, nil, nil, nil))
	assert.False(t, requeueOnlyForLostRace(ctrl.Result{}, pushOutcome{}, nil, nil, nil), "no lost race")
	assert.False(t, requeueOnlyForLostRace(ctrl.Result{RequeueAfter: time.Minute}, lost, nil, nil, nil),
		"the sync requested its own requeue")
	assert.False(t, requeueOnlyForLostRace(ctrl.Result{}, pushOutcome{lostRace: true, undecided: true}, nil, nil, nil),
		"an undecided partition requested its own requeue")
}

func TestPushPartitionConfigs_LostRaceBesideARealFailureIsAFailure(t *testing.T) {
	t.Parallel()

	lose := &atomic.Bool{}
	lose.Store(true)

	failing := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(failing.Close)

	metrics := &syncErrorRecorder{}
	testClient := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).Build()
	params := syncUpdateParams{
		routeSyncer:    &RouteSyncer{ClusterDomain: "cluster.local", Metrics: metrics},
		proxySyncer:    NewProxySyncer("cluster.local", "", "", testClient, slog.New(slog.DiscardHandler)),
		proxyEndpoints: []string{switchableReplica(t, lose), failing.URL + "/config"},
		pushProxy:      true,
	}

	result := &SyncResult{Partitions: []routePartition{{
		Key: sharedPartitionKey, HTTPRoutes: []gatewayv1.HTTPRoute{*pushFallbackRoute("web", "web.example.com")},
	}}}

	_, outcome := pushPartitionConfigs(context.Background(), slog.New(slog.DiscardHandler), &params, result)

	assert.True(t, outcome.lostRace, "the lost race still requests the re-delivery requeue")
	assert.Equal(t, 1, metrics.count("proxy_push"), "a real failure next to a lost race counts")
	assert.Zero(t, params.proxySyncer.lostRaceStreak(sharedPartitionKey), "the push was not superseded")
	assert.Equal(t, 1, params.proxySyncer.pushFailureStreak(sharedPartitionKey))
}

// TestSyncPartition_SteadyStateSkipEndsTheLostRaceRun pins that a skip, which
// means every endpoint already holds the config, ends a run of superseded
// pushes as it ends a run of failures.
func TestSyncPartition_SteadyStateSkipEndsTheLostRaceRun(t *testing.T) {
	t.Parallel()

	testClient := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).Build()
	proxySyncer := NewProxySyncer("cluster.local", "", "", testClient, slog.New(slog.DiscardHandler))
	endpoints := []string{switchableReplica(t, &atomic.Bool{})}
	routes := []*gatewayv1.HTTPRoute{pushFallbackRoute("web", "web.example.com")}

	_, err := proxySyncer.SyncPartition(context.Background(), 0, sharedPartitionKey, "", endpoints, routes, nil, nil, nil)
	require.NoError(t, err)

	proxySyncer.syncMu.Lock()
	target := proxySyncer.targets[sharedPartitionKey]
	cached := target.lastCfg

	resolved := make([]string, 0, len(target.lastPushedEndpoints))
	for endpoint := range target.lastPushedEndpoints {
		resolved = append(resolved, endpoint)
	}
	proxySyncer.syncMu.Unlock()

	superseded := fmt.Errorf("%w: %w", errPushSuperseded, errors.Wrap(proxy.ErrLostConfigPushRace, "endpoint"))
	for range lostRaceEscalationThreshold - 1 {
		proxySyncer.recordPush(nil, sharedPartitionKey, "", "hash", &proxy.Config{Version: 1}, nil, superseded, false)
	}

	proxySyncer.syncMu.Lock()
	seq := proxySyncer.targets[sharedPartitionKey].lastRecordSeq
	proxySyncer.syncMu.Unlock()

	// A successful replay restores the skip key the superseded pushes cleared.
	proxySyncer.recordResync(sharedPartitionKey, cached, seq, "", resolved, false)

	_, err = proxySyncer.SyncPartition(context.Background(), 0, sharedPartitionKey, "", endpoints, routes, nil, nil, nil)
	require.NoError(t, err)

	assert.Zero(t, proxySyncer.lostRaceStreak(sharedPartitionKey))
}

// TestPartitionPushFailure_UsesTheRunItsPushRecorded pins that the escalation
// decision uses the run length the push itself recorded: a concurrent sync of
// the same partition may record another lost race before this one is logged,
// and both must not escalate on the later value.
func TestPartitionPushFailure_UsesTheRunItsPushRecorded(t *testing.T) {
	t.Parallel()

	metrics := &syncErrorRecorder{}
	testClient := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).Build()
	params := syncUpdateParams{
		routeSyncer: &RouteSyncer{ClusterDomain: "cluster.local", Metrics: metrics},
		proxySyncer: NewProxySyncer("cluster.local", "", "", testClient, slog.New(slog.DiscardHandler)),
	}

	params.proxySyncer.syncMu.Lock()
	params.proxySyncer.targetLocked(sharedPartitionKey).consecutiveLostRace = lostRaceEscalationThreshold
	params.proxySyncer.syncMu.Unlock()

	recorded := &supersededRunError{
		err:    fmt.Errorf("%w: %w", errPushSuperseded, errors.Wrap(proxy.ErrLostConfigPushRace, "endpoint")),
		streak: lostRaceEscalationThreshold - 1,
	}

	var outcome pushOutcome

	_, counted := partitionPushFailure(context.Background(), slog.New(slog.DiscardHandler), &params,
		&routePartition{Key: sharedPartitionKey}, sharedPartitionKey, recorded, &outcome)

	assert.False(t, counted, "the push recorded the second lost race in a row")
	assert.Zero(t, metrics.count("proxy_push"))
	assert.True(t, outcome.lostRace)
}

// TestPartitionPushFailure_SupersededPushKeepsASurfacedCondition pins that a
// superseded push, which changes no failure streak, neither raises nor clears
// the ProxyConfigPushed condition earlier real failures raised.
func TestPartitionPushFailure_SupersededPushKeepsASurfacedCondition(t *testing.T) {
	t.Parallel()

	testClient := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).Build()
	params := syncUpdateParams{
		routeSyncer: &RouteSyncer{ClusterDomain: "cluster.local", Metrics: &syncErrorRecorder{}},
		proxySyncer: NewProxySyncer("cluster.local", "", "", testClient, slog.New(slog.DiscardHandler)),
	}

	params.proxySyncer.syncMu.Lock()
	params.proxySyncer.targetLocked(sharedPartitionKey).consecutivePushFail = pushFailureSurfaceThreshold
	params.proxySyncer.syncMu.Unlock()

	original := &routePartition{
		Key: sharedPartitionKey, HTTPRoutes: []gatewayv1.HTTPRoute{*pushFallbackRoute("web", "web.example.com")},
	}
	superseded := &supersededRunError{
		err:    fmt.Errorf("%w: %w", errPushSuperseded, errors.Wrap(proxy.ErrLostConfigPushRace, "endpoint")),
		streak: 1,
	}

	var outcome pushOutcome

	diags, counted := partitionPushFailure(context.Background(), slog.New(slog.DiscardHandler), &params,
		original, sharedPartitionKey, superseded, &outcome)

	assert.False(t, counted)
	assert.True(t, hasProxyPushDiagnostic(diags), "the condition raised by earlier failures stays up")
}
