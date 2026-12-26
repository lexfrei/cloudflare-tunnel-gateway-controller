//go:build envtest

package controller

import (
	"context"
	"io"
	"net"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	coordinationclient "k8s.io/client-go/kubernetes/typed/coordination/v1"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// blackHole forwards to the API server until cut, then keeps every
// connection open and answers nothing, the way a lost route does.
type blackHole struct {
	mu        sync.Mutex
	upstreams []net.Conn
	cut       bool
}

func startBlackHole(t *testing.T, target string) (string, *blackHole) {
	t.Helper()

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	hole := &blackHole{}
	t.Cleanup(hole.close)

	go hole.serve(listener, target)

	return listener.Addr().String(), hole
}

func (h *blackHole) serve(listener net.Listener, target string) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}

		go h.handle(conn, target)
	}
}

func (h *blackHole) handle(conn net.Conn, target string) {
	h.mu.Lock()
	if h.cut {
		h.mu.Unlock()
		_, _ = io.Copy(io.Discard, conn)

		return
	}

	upstream, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", target)
	if err != nil {
		h.mu.Unlock()
		_ = conn.Close()

		return
	}

	h.upstreams = append(h.upstreams, upstream)
	h.mu.Unlock()

	go func() { _, _ = io.Copy(upstream, conn) }()

	_, _ = io.Copy(conn, upstream)

	h.mu.Lock()
	cut := h.cut
	h.mu.Unlock()

	if cut {
		_, _ = io.Copy(io.Discard, conn)

		return
	}

	_ = conn.Close()
}

func (h *blackHole) close() {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.cut = true

	for _, upstream := range h.upstreams {
		_ = upstream.Close()
	}
}

// startLeader builds the manager with the leader election options Run
// ships.
func startLeader(t *testing.T, restCfg *rest.Config, name string) (ctrl.Manager, <-chan struct{}) {
	t.Helper()

	options := ctrl.Options{Metrics: server.Options{BindAddress: "0"}}
	applyLeaderElection(&options, &Config{LeaderElect: true, LeaderElectName: name, LeaderElectNS: "default"}, logr.Discard())

	mgr, err := ctrl.NewManager(restCfg, options)
	require.NoError(t, err)

	leading := make(chan struct{})
	require.NoError(t, mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		close(leading)
		<-ctx.Done()

		return nil
	})))

	return mgr, leading
}

func readLease(t *testing.T, name string) *coordinationv1.Lease {
	t.Helper()

	leases, err := coordinationclient.NewForConfig(envCfg)
	require.NoError(t, err)

	lease, err := leases.Leases("default").Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)

	return lease
}

// A leader cut off from the API server must stop before its lease can
// expire for anyone else: past that point another replica may lead while
// this one still pushes proxy config and writes to Cloudflare.
func TestLeaderElection_CutOffLeaderStopsBeforeItsLeaseExpires(t *testing.T) {
	t.Parallel()

	apiURL, err := url.Parse(envCfg.Host)
	require.NoError(t, err)

	proxied := rest.CopyConfig(envCfg)
	addr, hole := startBlackHole(t, apiURL.Host)
	proxied.Host = "https://" + addr

	cutOff, leading := startLeader(t, proxied, "cut-off-leader")

	stopErr := make(chan error, 1)
	stopped := make(chan time.Time, 1)

	go func() {
		stopErr <- cutOff.Start(context.Background())
		stopped <- time.Now()
	}()

	select {
	case <-leading:
	case <-time.After(30 * time.Second):
		t.Fatal("the manager never took the lease")
	}

	time.Sleep(3 * time.Second)
	hole.close()

	var stoppedAt time.Time
	select {
	case stoppedAt = <-stopped:
	case <-time.After(60 * time.Second):
		t.Fatal("the cut-off leader never stopped")
	}

	require.ErrorContains(t, <-stopErr, "leader election lost")

	lease := readLease(t, "cut-off-leader")
	require.NotNil(t, lease.Spec.RenewTime)
	require.NotNil(t, lease.Spec.LeaseDurationSeconds)

	expiry := lease.Spec.RenewTime.Add(time.Duration(*lease.Spec.LeaseDurationSeconds) * time.Second)
	assert.True(t, stoppedAt.Before(expiry),
		"the leader stopped at %s, after its lease expired at %s", stoppedAt, expiry)
}
