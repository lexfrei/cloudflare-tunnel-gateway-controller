package tunnel

import (
	"context"
	"log/slog"
	"math/rand/v2"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/cloudflare/cloudflared/connection"
	"github.com/cloudflare/cloudflared/tunnelrpc/pogs"
)

const (
	// defaultBootstrapRetryBaseDelay is the first backoff wait after a
	// retryable bootstrap-dial failure.
	defaultBootstrapRetryBaseDelay = 2 * time.Second
	// defaultBootstrapRetryMaxDelay caps the exponential backoff so a
	// persistent outage still retries every 30s rather than growing
	// unboundedly.
	defaultBootstrapRetryMaxDelay = 30 * time.Second
)

// errNonRetryableStart marks StartTunnel errors that stem from invalid
// input -- a tunnel token that does not parse, an unsupported protocol or
// TLS setting -- rather than a network condition. Retrying with the same
// Config reproduces the identical failure, so StartTunnelWithRetry
// classifies via errors.Is against this sentinel instead of matching
// cloudflared's error text (which is not a stable contract across vendor
// bumps) and returns immediately rather than backing off.
//
// Nothing supervisor.StartTunnelDaemon returns is marked. Its
// constructor reports a configuration it rejects and an edge it cannot
// resolve with no type to tell them apart, and only the edge depends on
// anything outside this package: the supervisor configuration is fixed by
// buildTunnelConfig, so TestBuildTunnelConfig_SupervisorAcceptsConfig guards
// it in CI instead.
//
// Deliberately NOT covered: a well-formed tunnel token that the Cloudflare
// edge rejects (revoked, deleted tunnel, wrong secret) rather than a token
// that fails to parse. cloudflared marks that rejection Permanent
// (connection.ServerRegisterTunnelError), but it reads an
// "Unauthorized" registration response as possibly transient -- edge
// propagation lag on a newly created tunnel -- and retries it on purpose.
// Treating Permanent as fatal would turn that case into a crash loop, so it
// stays on the retryable path: it retries indefinitely with capped backoff
// and stays NotReady. Only the log line differs, see isPermanentRegistration.
// Issue #819 records the decision; docs/operations/troubleshooting.md carries
// the operator-facing diagnosis.
var errNonRetryableStart = errors.New("non-retryable tunnel start error")

// markNonRetryable tags err with errNonRetryableStart without altering its
// Error() text (Wrap with an empty message adds only a stack frame, no
// prefix -- see cockroachdb/errors' WrapWithDepth). StartTunnel calls this
// at its deterministic, config-derived failure points so
// StartTunnelWithRetry can classify them via errors.Is.
func markNonRetryable(err error) error {
	return errors.Wrap(errors.Mark(err, errNonRetryableStart), "")
}

// ensureRetrySafeRegisterer swaps prometheus.DefaultRegisterer for a
// retrySafeRegisterer, unless it is already wrapped. StartTunnelWithRetry
// calls this once, before the first attempt.
//
// It exists because a bootstrap retry calls StartTunnel -- and therefore
// buildOrchestrator and, further in, the vendored supervisor.NewSupervisor
// -- more than once in the same process. Both unconditionally MustRegister
// freshly constructed cloudflared collectors on prometheus.DefaultRegisterer
// (origins.NewMetrics inside buildTunnelConfig; v3.NewMetrics inside
// NewSupervisor), written assuming "construct once per process." The plain
// registry would panic on the second attempt's AlreadyRegisteredError, or,
// with that error swallowed, keep exposing the failed attempt's collectors
// while the running attempt writes to collectors nobody scrapes.
// v3.NewMetrics is inside the vendored fork with no injection point, so the
// registerer is the only place to fix both without a fork patch.
//
// The wrapper makes a scrape read the collectors of the latest attempt to
// register them. Their counters start from zero on that attempt, as they
// would after a process restart.
func ensureRetrySafeRegisterer() {
	if _, ok := prometheus.DefaultRegisterer.(retrySafeRegisterer); ok {
		return
	}

	prometheus.DefaultRegisterer = retrySafeRegisterer{prometheus.DefaultRegisterer}
}

// retrySafeRegisterer wraps a prometheus.Registerer so MustRegister of a
// collector describing an already-registered metric replaces what the
// registry exposes instead of panicking. Every collector MustRegister adds is
// registered behind a replaceableCollector, so the replacement is one atomic
// store and no scrape ever misses the family. A duplicate of a collector the
// wrapper did not register (one registered on the underlying registry
// directly, as an init() does) is ignored, and that collector stays exposed.
// Errors other than AlreadyRegisteredError still panic.
type retrySafeRegisterer struct {
	prometheus.Registerer
}

func (r retrySafeRegisterer) MustRegister(collectors ...prometheus.Collector) {
	for _, c := range collectors {
		replaceable := &replaceableCollector{}
		replaceable.current.Store(&c)

		err := r.Register(replaceable)
		if err == nil {
			continue
		}

		var alreadyRegistered prometheus.AlreadyRegisteredError
		if !errors.As(err, &alreadyRegistered) {
			panic(err)
		}

		if existing, ok := alreadyRegistered.ExistingCollector.(*replaceableCollector); ok {
			existing.current.Store(&c)
		}
	}
}

// replaceableCollector exposes whichever collector was stored last. The
// registry keys collectors by their descriptors, which every replacement
// shares, so swapping the inner collector never re-registers anything.
type replaceableCollector struct {
	current atomic.Pointer[prometheus.Collector]
}

func (r *replaceableCollector) Describe(ch chan<- *prometheus.Desc) {
	(*r.current.Load()).Describe(ch)
}

func (r *replaceableCollector) Collect(ch chan<- prometheus.Metric) {
	(*r.current.Load()).Collect(ch)
}

// StartTunnelWithRetry wraps StartTunnel in a capped exponential-backoff
// retry loop for the BOOTSTRAP dial: the window before the tunnel has ever
// registered a connection with the Cloudflare edge. A transient failure in
// that window -- cluster DNS not yet reachable after a node reboot, the edge
// briefly unreachable -- retries instead of returning, so the caller does
// not exit and crash-loop while the condition clears on its own.
//
// The retry is deliberately scoped to the bootstrap window only. Once a
// connection has been established (that is what Config.OnConnected
// observes), cloudflared reconnects each HA connection on its own, except one
// whose re-registration the edge refuses with RateLimitExceeded: that
// connection is stopped for good. If StartTunnel still returns an error after
// OnConnected has already fired once, either every HA connection has ended
// that way or, with the support_tunnel_bootstrap feature on, cloudflared
// restarted the connections after an account region change and the first
// one of the new group failed. Either is a different failure than "never got
// up in the first place" and is returned unchanged here. Retrying it
// silently would be actively worse than the previous exit(1):
// proxy.Router's tunnel-connected readiness gate is a one-way latch (see its
// doc comment) that never flips back to NotReady, so a pod stuck in this
// state would keep reporting Ready while unable to serve any traffic.
//
// A non-retryable failure (see errNonRetryableStart) also returns
// immediately -- retrying a deterministic misconfiguration never succeeds.
//
// A close of drainC breaks the loop promptly, even mid-backoff-wait,
// mirroring how proxy.AwaitFirstConfig already handles a drain during
// its own startup wait -- so a SIGTERM during a long backoff sleep does not
// burn the pod's termination grace period.
func StartTunnelWithRetry(ctx context.Context, cfg *Config, drainC <-chan struct{}) error {
	return startTunnelWithRetry(ctx, cfg, drainC, StartTunnel,
		defaultBootstrapRetryBaseDelay, defaultBootstrapRetryMaxDelay, fullJitter)
}

// runBootstrapAttempt runs a single dial attempt with a fresh, wrapped
// OnConnected so the caller can observe whether the tunnel connected during
// THIS attempt specifically, without disturbing the caller-supplied
// OnConnected (still invoked, so readiness still flips on a real connect).
func runBootstrapAttempt(
	ctx context.Context,
	cfg *Config,
	dial func(context.Context, *Config) error,
) (bool, error) {
	var connectedFlag atomic.Bool

	attemptCfg := *cfg
	userOnConnected := cfg.OnConnected
	attemptCfg.OnConnected = func() {
		connectedFlag.Store(true)

		if userOnConnected != nil {
			userOnConnected()
		}
	}

	// Sequenced as two statements, not "return connectedFlag.Load(),
	// dial(...)": Go evaluates return-expression operands left to right, so
	// that form would read connectedFlag BEFORE dial ever runs -- always
	// false, since dial is what invokes attemptCfg.OnConnected and sets it.
	err := dial(ctx, &attemptCfg)

	return connectedFlag.Load(), err
}

// startTunnelWithRetry is the testable core of StartTunnelWithRetry. dial,
// baseDelay, maxDelay, and jitter are injected so tests can drive the loop's
// control flow -- classification, backoff growth, drain/context interruption
// -- deterministically, without dialing cloudflared, waiting out the real
// backoff durations, or fighting real randomness.
func startTunnelWithRetry(
	ctx context.Context,
	cfg *Config,
	drainC <-chan struct{},
	dial func(context.Context, *Config) error,
	baseDelay, maxDelay time.Duration,
	jitter func(time.Duration) time.Duration,
) error {
	// Before the first attempt, not once per attempt: the check inside is
	// already idempotent, and installing it before dial's first call covers
	// the same-process double-dial hazard regardless of which attempt first
	// hits it.
	ensureRetrySafeRegisterer()

	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	delay := baseDelay

	for attempt := 1; ; attempt++ {
		connected, err := runBootstrapAttempt(ctx, cfg, dial)
		if err == nil {
			return nil
		}

		if connected {
			// Connected at least once during this attempt -- out of scope
			// for the bootstrap retry, see the doc comment above.
			return err
		}

		if errors.Is(err, errNonRetryableStart) {
			return err
		}

		if ctx.Err() != nil {
			// Not "return err": the raw dial error is not guaranteed to
			// already be context.Canceled-flavored -- cloudflared's own
			// shutdown handling can wrap a cancellation differently
			// depending on exactly where it landed -- but it must still
			// read as a clean shutdown to main.go's
			// "!errors.Is(err, context.Canceled)" exit(1) gate. Otherwise a
			// SIGTERM landing in this exact window would spuriously exit
			// non-zero and log an ERROR for what is a clean shutdown.
			return errors.Wrap(ctx.Err(), "tunnel bootstrap retry")
		}

		wait := jitter(delay)

		msg := "tunnel bootstrap dial failed, retrying"

		switch {
		case errors.Is(err, connection.ErrRateLimitExceeded):
			msg = connectionLimitMsg
		case isPermanentRegistration(err):
			msg = registrationRejectedMsg
		}

		// err.Error() (not err) -- cockroachdb/errors formats a raw error
		// value under slog's default "%+v" attribute encoding with an
		// attached stack trace, which would otherwise repeat on every
		// attempt and drown the log in noise across a long outage.
		logger.Error(msg, "attempt", attempt, "error", err.Error(), "backoff", wait)

		select {
		case <-drainC:
			return context.Canceled
		case <-ctx.Done():
			return errors.Wrap(ctx.Err(), "tunnel bootstrap retry")
		case <-time.After(wait):
		}

		delay = nextBootstrapRetryDelay(delay, maxDelay)
	}
}

// registrationRejectedMsg replaces the generic retry line when the edge refused
// the connector's registration (see isPermanentRegistration). The generic line reads
// like a network problem; this one sends the operator to the token instead.
const registrationRejectedMsg = "tunnel bootstrap: the edge rejected this connector's registration, retrying; " +
	"check the tunnel token and that the tunnel still exists"

// connectionLimitMsg replaces the generic retry line when the edge refused the
// registration because the tunnel already holds as many connections as it
// allows. The token is valid; a slot frees only when another connector of the
// same tunnel disconnects.
const connectionLimitMsg = "tunnel bootstrap: the tunnel is at its connection limit, retrying; " +
	"stop another connector of this tunnel or lower the replica count"

// isPermanentRegistration reports whether err carries a registration the edge
// answered with a refusal it did not ask to retry. The supervisor passes the
// typed error through serveTunnel and Supervisor.initialize, so errors.As
// reaches it here.
//
// Permanent alone is not enough: cloudflared sets it on every registration
// error that is not a pogs.RetryableError, and that includes a
// *pogs.RPCError, which RegisterConnection returns when the call itself
// failed -- the RPC timed out or the control stream dropped -- rather than
// when the edge answered. Blaming the token for those would send the operator
// the wrong way during a network incident.
func isPermanentRegistration(err error) bool {
	var regErr connection.ServerRegisterTunnelError
	if !errors.As(err, &regErr) || !regErr.Permanent {
		return false
	}

	var rpcErr *pogs.RPCError

	return !errors.As(regErr.Cause, &rpcErr)
}

// nextBootstrapRetryDelay doubles the backoff delay, capped at maxDelay.
func nextBootstrapRetryDelay(current, maxDelay time.Duration) time.Duration {
	next := current * 2
	if next > maxDelay || next <= 0 {
		return maxDelay
	}

	return next
}

// fullJitter implements the "full jitter" backoff strategy: a uniformly
// random duration in [0, ceiling]. Every proxy replica that hit the same
// bootstrap failure at nearly the same time -- e.g. all of them dialing
// right after the same node reboot -- would otherwise retry in lockstep
// against the same recovering dependency; spreading their actual wait times
// out avoids that. A non-positive ceiling returns zero rather than panicking
// (math/rand/v2's N-family requires a positive bound).
func fullJitter(ceiling time.Duration) time.Duration {
	if ceiling <= 0 {
		return 0
	}

	return time.Duration(rand.Int64N(int64(ceiling) + 1)) //nolint:gosec // jitter timing, not a security context -- crypto/rand is unnecessary overhead here
}
