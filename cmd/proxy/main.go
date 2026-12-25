package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/configtls"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/logging"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/tracing"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/tunnel"
)

// Version and Gitsha are injected at build time via -ldflags (see
// Containerfile.proxy). They feed the OpenTelemetry service.version resource
// attribute and startup logs.
//
//nolint:gochecknoglobals // set by ldflags at build time
var (
	Version = "development"
	Gitsha  = "development"
)

const (
	defaultConfigAddr = ":8081"
	// Standalone mode binds loopback unless PROXY_CONFIG_ADDR / PROXY_ADDR
	// ask for more: its config API is unauthenticated, and the proxy forwards
	// to whatever backend a pushed config names.
	standaloneConfigAddr = "127.0.0.1:8081"
	standaloneProxyAddr  = "127.0.0.1:8080"
	readHeaderTimeout    = 10 * time.Second
	readTimeout          = 5 * time.Minute
	configReadTimeout    = 60 * time.Second
	configWriteTimeout   = 60 * time.Second
	shutdownTimeout      = 30 * time.Second
	// firstConfigTimeout bounds how long a tunnel-mode proxy waits for the
	// controller's first config push before it gives up and exits non-zero,
	// never having dialed the edge. The controller pushes to a new pod as soon
	// as it appears in the proxy EndpointSlice, so the wait normally ends
	// within seconds; the cap is only reached when no controller is pushing.
	firstConfigTimeout = 2 * time.Minute
)

// logLevelEnv sets the proxy's log level: debug, info, warn or error, info
// when unset. cloudflared's own lines follow it through the tunnel bridge.
const logLevelEnv = "PROXY_LOG_LEVEL"

func main() {
	logger, err := newProxyLogger(os.Stdout)

	slog.SetDefault(logger)
	tunnel.RouteGlobalLogs(logger)

	if err != nil {
		logger.Error("refusing to start with a broken log level configuration", "env", logLevelEnv, "error", err)
		os.Exit(1)
	}

	os.Exit(run(logger))
}

// newProxyLogger builds the proxy's JSON logger at the level logLevelEnv
// names. On an unknown level it returns the error with a logger at info, to
// report the refusal through.
func newProxyLogger(out io.Writer) (*slog.Logger, error) {
	level, err := logging.ParseLevel(os.Getenv(logLevelEnv))

	// The trace handler adds trace_id / span_id whenever a request context
	// holds an active span (no-op otherwise).
	logger := slog.New(logging.NewTraceHandler(slog.NewJSONHandler(out, logging.HandlerOptions(level))))

	if err != nil {
		return logger, fmt.Errorf("%s: %w", logLevelEnv, err)
	}

	return logger, nil
}

// run is main without the exit: every path, a startup refusal or a run mode
// ending, returns its exit code here so the deferred tracing shutdown runs
// before the process ends.
func run(logger *slog.Logger) int {
	tunnelToken, err := resolveTunnelToken()
	if err != nil {
		logger.Error("refusing to start with a broken tunnel configuration", "error", err)

		return 1
	}

	// Install the global TracerProvider + propagator before building the
	// handler so its tracer binds to the configured provider. No-op when
	// PROXY_TRACING_ENABLED is unset.
	shutdownTracing := setupTracing(logger)
	defer shutdownTracing()

	plane, err := buildDataPlane(logger, configAPIAuthFor(tunnelToken))
	if err != nil {
		logger.Error("refusing to start with a broken config-API auth configuration", "error", err)

		return 1
	}

	plane.configTLS, err = configAPITLSFromEnv(logger)
	if err != nil {
		logger.Error("refusing to start with a broken config-API TLS configuration", "error", err)

		return 1
	}

	if tunnelToken != "" {
		return runTunnelMode(logger, tunnelToken, plane)
	}

	return runStandaloneMode(logger, plane)
}

// configAPIAuthFor decides whether the config API must be authenticated.
// Tunnel mode requires it; standalone mode keeps the historical
// unauthenticated default, because of what the routing table is worth: in
// tunnel mode it decides where internet traffic goes, while standalone mode
// has no edge in front of it. Standalone binds loopback by default instead;
// an operator who widens the bind with PROXY_CONFIG_ADDR owns the network
// boundary in front of it.
func configAPIAuthFor(tunnelToken string) configAPIAuth {
	if tunnelToken != "" {
		return authRequired
	}

	return authOptional
}

// errTunnelTokenEmpty is the sentinel resolveTunnelToken returns when
// TUNNEL_TOKEN is set but empty. A TUNNEL_TOKEN_FILE file that holds nothing
// returns a *tunnelTokenFileEmptyError instead, which matches this sentinel
// through errors.Is.
var errTunnelTokenEmpty = errors.New("TUNNEL_TOKEN is set but empty")

// errTunnelTokenFileEmpty is the sentinel for TUNNEL_TOKEN_FILE set to an
// empty path.
var errTunnelTokenFileEmpty = errors.New("TUNNEL_TOKEN_FILE is set but empty")

// errTunnelTokenAmbiguous is the sentinel for TUNNEL_TOKEN and
// TUNNEL_TOKEN_FILE both being set.
var errTunnelTokenAmbiguous = errors.New("TUNNEL_TOKEN and TUNNEL_TOKEN_FILE are both set; configure exactly one")

// tunnelTokenFileEmptyError reports a TUNNEL_TOKEN_FILE that names a file
// holding no token. It is errTunnelTokenEmpty for errors.Is, but says what
// is actually wrong: TUNNEL_TOKEN is not set in this case, so the sentinel's
// own text would misdirect whoever reads the pod log.
type tunnelTokenFileEmptyError struct {
	path string
}

func (e *tunnelTokenFileEmptyError) Error() string {
	return fmt.Sprintf("TUNNEL_TOKEN_FILE %s holds no token", e.path)
}

func (e *tunnelTokenFileEmptyError) Is(target error) bool {
	return target == errTunnelTokenEmpty
}

// resolveTunnelToken reads the connector token and reports whether tunnel
// mode was asked for. Neither variable set selects standalone mode, which is
// how it is requested.
//
// Two delivery paths, exactly one of which may be configured:
//   - TUNNEL_TOKEN carries the value directly: what the chart and the
//     per-Gateway renderer set by default, and what local runs use;
//   - TUNNEL_TOKEN_FILE names a file holding the token, like upstream
//     cloudflared's --token-file. The chart and the renderer opt into it
//     with proxy.tunnelTokenFromFile / --proxy-token-from-file, and it also
//     suits hand-built deployments: a mounted Secret keeps the token out of
//     the process environment (readable via /proc/<pid>/environ).
//
// Set but empty — either variable, or an empty file — is refused. The run
// mode is chosen on the token being non-empty, so an empty one does not
// merely fail — it selects standalone, the mode that still starts without a
// config-API token. A tunnel deployment whose token resolved to nothing would
// come up as an unauthenticated local proxy. Both set is refused too:
// silently preferring one source would keep a stale token serving after the
// operator switched to the other.
func resolveTunnelToken() (string, error) {
	token, isSet := os.LookupEnv("TUNNEL_TOKEN")

	path, pathIsSet := os.LookupEnv("TUNNEL_TOKEN_FILE")
	if pathIsSet {
		if isSet {
			return "", errTunnelTokenAmbiguous
		}

		return readTunnelTokenFile(path)
	}

	if isSet && token == "" {
		return "", errTunnelTokenEmpty
	}

	return token, nil
}

// readTunnelTokenFile reads the connector token from the file
// TUNNEL_TOKEN_FILE names. Surrounding whitespace is trimmed: Secret files
// written with `kubectl create secret --from-file` or heredocs routinely
// carry a trailing newline that is not part of the token.
func readTunnelTokenFile(path string) (string, error) {
	if path == "" {
		return "", errTunnelTokenFileEmpty
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("reading TUNNEL_TOKEN_FILE: %w", err)
	}

	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", &tunnelTokenFileEmptyError{path: path}
	}

	return token, nil
}

// setupTracing reads the PROXY_TRACING_* env and installs a global OpenTelemetry
// TracerProvider + propagator via internal/tracing. It returns a shutdown
// function to flush the exporter; when tracing is disabled the function is a
// no-op. A setup failure is logged and the proxy continues without tracing
// rather than refusing to start.
func setupTracing(logger *slog.Logger) func() {
	cfg := tracingConfigFromEnv(logger)

	shutdown, err := tracing.Setup(context.Background(), cfg)
	if err != nil {
		logger.Error("tracing setup failed -- continuing without tracing", "error", err)

		return func() {}
	}

	if cfg.Enabled {
		logger.Info("distributed tracing enabled",
			"endpoint", cfg.Endpoint, "sampleRate", cfg.SampleRate, "version", Version, "gitsha", Gitsha)
	}

	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()

		cerr := shutdown(ctx)
		if cerr != nil {
			logger.Error("tracing shutdown error", "error", cerr)
		}
	}
}

// tracingConfigFromEnv builds the tracing.Config from the PROXY_TRACING_* env.
// An empty endpoint defers to the standard OTEL_EXPORTER_OTLP_* variables.
func tracingConfigFromEnv(logger *slog.Logger) tracing.Config {
	return tracing.Config{
		Enabled:     tracingEnabled(),
		Endpoint:    strings.TrimSpace(os.Getenv("PROXY_TRACING_ENDPOINT")),
		SampleRate:  parseTracingSampleRate(logger),
		ServiceName: "proxy",
		Version:     Version,
		Logger:      logger,
	}
}

// tracingEnabled reports whether PROXY_TRACING_ENABLED requests tracing, using
// the same truthy convention as the other proxy toggles.
func tracingEnabled() bool {
	return isTruthyEnv("PROXY_TRACING_ENABLED")
}

// parseTracingSampleRate reads PROXY_TRACING_SAMPLE_RATE, defaulting to 1.0 on
// unset / unparseable input with a WARN.
func parseTracingSampleRate(logger *slog.Logger) float64 {
	return parseSampleRateEnv(logger, "PROXY_TRACING_SAMPLE_RATE")
}

// tracingHandlerOption emits proxy.WithTracing iff PROXY_TRACING_ENABLED is
// truthy, so the server-span + backend-transport instrumentation is active only
// when the exporter is wired.
func tracingHandlerOption() proxy.HandlerOption {
	if !tracingEnabled() {
		return nil
	}

	return proxy.WithTracing("proxy")
}

// runTunnelMode starts the proxy with cloudflared tunnel integration.
// Traffic flows in-process: cloudflared → GatewayOriginProxy → proxy.Handler.
// No localhost HTTP server is needed for proxying.
func runTunnelMode(logger *slog.Logger, token string, plane *dataPlane) int {
	configAddr := envOrDefault("PROXY_CONFIG_ADDR", defaultConfigAddr)

	router := plane.router
	configServer := newServer(configAddr, plane.configAPI)
	configServer.TLSConfig = plane.configTLS

	// Create in-process origin proxy — traffic flows directly from cloudflared
	// to our handler without HTTP serialization or localhost TCP hop.
	originProxy := tunnel.NewGatewayOriginProxy(plane.handler, logger)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	graceC := setupDrainSignals(ctx, logger, cancel)

	configFailed := serveConfigAPI(logger, configServer, cancel)

	// StartTunnelWithRetry retries a bootstrap-window failure (cluster DNS not
	// yet reachable, the edge briefly unreachable) with capped backoff instead
	// of exiting outright -- readiness stays NotReady throughout via
	// router.SetTunnelConnected, which only fires on an actual connection. A
	// non-retryable failure (malformed token, unsupported protocol) still
	// returns immediately below.
	err := dialTunnel(ctx, logger, router, graceC, firstConfigTimeout, &tunnel.Config{
		Token:       token,
		Logger:      logger,
		OriginProxy: originProxy,
		// Flip readiness only once the tunnel registers with the edge, so the
		// pod reports Ready when it can actually receive traffic (before that
		// the edge returns 530). Combined with config presence in /readyz.
		OnConnected: router.SetTunnelConnected,
		// Two-stage shutdown: SIGTERM closes graceC (drain), the context stays
		// alive so the connector can unregister and in-flight requests finish.
		GraceShutdownC: graceC,
		GracePeriod:    parseEnvDuration(logger, "PROXY_GRACE_PERIOD"),
	}, tunnel.StartTunnelWithRetry)

	// The daemon has exited (drained, failed, or force-cancelled) — release the
	// signal goroutine before shutting the config server down.
	cancel()
	gracefulShutdown(logger, configServer)

	return tunnelExitCode(logger, err, configFailed.Load())
}

// tunnelStarter dials the edge and serves until the tunnel ends. Production
// passes tunnel.StartTunnelWithRetry.
type tunnelStarter func(ctx context.Context, cfg *tunnel.Config, drainC <-chan struct{}) error

// dialTunnel waits for the first config, resolves the edge transport from it,
// and starts the tunnel with cfg. Nothing registers with the edge before that
// config arrives: the edge sends traffic to every registered connector, and one
// with no routing table answers each request with a 404. The config API is
// already serving while this waits, which is how the config gets here.
func dialTunnel(
	ctx context.Context,
	logger *slog.Logger,
	router *proxy.Router,
	graceC <-chan struct{},
	wait time.Duration,
	cfg *tunnel.Config,
	start tunnelStarter,
) error {
	// graceC rides along so a SIGTERM during the wait does not burn it out of
	// the pod's termination grace budget.
	logger.Info("waiting for the first config before dialing the edge", "timeout", wait.String())

	first, err := proxy.AwaitFirstConfig(ctx, router.FirstConfigLoaded(), wait, graceC)
	if errors.Is(err, proxy.ErrDrainBeforeFirstConfig) {
		logger.Info("drain signalled before the first config; exiting without dialing the edge")

		return nil
	}

	if err != nil {
		return fmt.Errorf("not registering with the edge: %w", err)
	}

	// PROXY_TUNNEL_PROTOCOL selects the transport (auto|http2|quic, default
	// auto). auto becomes http2 when the first config carries a GRPCRoute:
	// cloudflared drops HTTP trailers over QUIC, so gRPC needs http2.
	effectiveProtocol := proxy.StartupProtocol(os.Getenv("PROXY_TUNNEL_PROTOCOL"), first, logger)

	// Record the dialed transport so the router can warn (once) if a GRPCRoute
	// arrives later on a non-http2 transport, where a live re-dial is unsafe and
	// the operator must restart the proxy.
	router.SetDialedProtocol(effectiveProtocol)

	// A drain signalled before the dial means the pod is already terminating:
	// dialing the edge only to immediately unregister would burn termination
	// grace for nothing — skip straight to shutdown.
	if drainSignalled(graceC) {
		logger.Info("drain signalled before tunnel start; exiting without dialing the edge")

		return nil
	}

	logger.Info("starting cloudflared tunnel with in-process proxy", "protocol", effectiveProtocol)

	cfg.Protocol = effectiveProtocol

	return start(ctx, cfg, graceC)
}

// serveConfigAPI runs the config API in the background. When it fails it
// cancels the tunnel, and the returned flag records why, so the exit code does
// not mistake that cancel for a requested shutdown.
func serveConfigAPI(logger *slog.Logger, server *http.Server, cancel context.CancelFunc) *atomic.Bool {
	failed := &atomic.Bool{}

	go func() {
		logger.Info("starting config API server", "addr", server.Addr, "tls", server.TLSConfig != nil)

		err := listenAndServe(server)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("config API server error", "error", err)
			failed.Store(true)
			cancel()
		}
	}()

	return failed
}

// tunnelExitCode maps how the tunnel daemon ended to the process exit code.
// A cancelled context is a requested shutdown, unless the config API failing
// is what cancelled it.
func tunnelExitCode(logger *slog.Logger, err error, configFailed bool) int {
	if configFailed {
		return 1
	}

	if err != nil && !errors.Is(err, context.Canceled) {
		logger.Error("tunnel error", "error", err)

		return 1
	}

	return 0
}

// runStandaloneMode starts the proxy as a standalone HTTP server.
// Used for local development and testing without a tunnel.
func runStandaloneMode(logger *slog.Logger, plane *dataPlane) int {
	configAddr, proxyAddr := standaloneAddrs()

	// Standalone mode has no tunnel to wait for, so readiness gates on config
	// alone — latch the tunnel-connected state up front. (Tunnel mode flips it
	// from the cloudflared connected-signal instead.)
	plane.router.SetTunnelConnected()

	configServer := newServer(configAddr, plane.configAPI)
	configServer.TLSConfig = plane.configTLS
	proxyServer := newProxyServer(proxyAddr, plane.handler)

	errChan := make(chan error, 2)

	go func() {
		logger.Info("starting config API server", "addr", configAddr, "tls", configServer.TLSConfig != nil)

		errChan <- listenAndServe(configServer)
	}()

	go func() {
		logger.Info("starting proxy server", "addr", proxyAddr)

		errChan <- proxyServer.ListenAndServe()
	}()

	startupFailure := waitForShutdown(logger, errChan)
	gracefulShutdown(logger, configServer, proxyServer)
	drainErrors(logger, errChan)

	if startupFailure {
		return 1
	}

	return 0
}

// standaloneAddrs returns the config-API and proxy listen addresses for
// standalone mode.
func standaloneAddrs() (string, string) {
	return envOrDefault("PROXY_CONFIG_ADDR", standaloneConfigAddr), envOrDefault("PROXY_ADDR", standaloneProxyAddr)
}

// listenAndServe serves TLS when the server carries a TLS config, which
// supplies the certificate itself, and plaintext otherwise.
func listenAndServe(server *http.Server) error {
	if server.TLSConfig != nil {
		return server.ListenAndServeTLS("", "") //nolint:wrapcheck // returned as-is so callers can match http.ErrServerClosed
	}

	return server.ListenAndServe() //nolint:wrapcheck // returned as-is so callers can match http.ErrServerClosed
}

// Config-API TLS keypair files. The chart and the per-Gateway renderer mount
// the controller-issued Secret and point these at it.
const (
	configTLSCertFileEnv = "PROXY_CONFIG_TLS_CERT_FILE"
	configTLSKeyFileEnv  = "PROXY_CONFIG_TLS_KEY_FILE"
)

// errConfigTLSHalfPair is returned when only one of the two files is set: a
// broken mount, which must not quietly fall back to plaintext.
var errConfigTLSHalfPair = errors.New(
	configTLSCertFileEnv + " and " + configTLSKeyFileEnv + " must be set together")

// configAPITLSFromEnv returns the config API's TLS config, or nil when neither
// file is set (standalone runs and the operator opt-out). The keypair is
// re-read on each handshake, so a renewed Secret takes effect without a
// restart.
func configAPITLSFromEnv(logger *slog.Logger) (*tls.Config, error) {
	certFile := strings.TrimSpace(os.Getenv(configTLSCertFileEnv))
	keyFile := strings.TrimSpace(os.Getenv(configTLSKeyFileEnv))

	switch {
	case certFile == "" && keyFile == "":
		return nil, nil //nolint:nilnil // nil config is the plaintext listener
	case certFile == "" || keyFile == "":
		return nil, errConfigTLSHalfPair
	}

	loader, err := configtls.NewCertificateLoader(certFile, keyFile, logger)
	if err != nil {
		return nil, fmt.Errorf("loading config API keypair: %w", err)
	}

	return loader.ServerConfig(), nil
}

func newServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       configReadTimeout,
		WriteTimeout:      configWriteTimeout,
	}
}

// newProxyServer creates an HTTP server without WriteTimeout.
// Per-route timeouts are enforced via context deadlines, so a global
// WriteTimeout would prematurely kill long-running proxied responses.
// ReadTimeout is set to a generous 5 minutes to protect against slow-loris
// attacks while still allowing large request bodies.
func newProxyServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
	}
}

// drainSignalled reports whether the drain channel is already closed,
// without blocking.
func drainSignalled(graceC <-chan struct{}) bool {
	select {
	case <-graceC:
		return true
	default:
		return false
	}
}

// setupDrainSignals registers the two-stage SIGTERM/SIGINT handling for
// tunnel mode (registered before the tunnel starts so no signal is lost
// during startup) and returns the channel whose close starts cloudflared's
// connector drain: the connector unregisters from the edge (stopping NEW
// requests — the edge routes to tunnel connections, not the Kubernetes
// Service) and in-flight requests get the grace period to finish. The run
// context MUST stay alive during the drain; cancelling it aborts the
// unregister RPC.
func setupDrainSignals(ctx context.Context, logger *slog.Logger, cancel context.CancelFunc) <-chan struct{} {
	// Buffered for two signals: the first starts the drain, the second forces
	// immediate shutdown.
	sigChan := make(chan os.Signal, 2)
	signal.Notify(sigChan, syscall.SIGTERM, syscall.SIGINT)

	graceC := make(chan struct{})

	go handleDrainSignals(ctx, logger, sync.OnceFunc(func() { close(graceC) }), cancel, sigChan)

	return graceC
}

// handleDrainSignals implements the two-stage shutdown for tunnel mode. The
// first SIGTERM/SIGINT starts the graceful connector drain (drain is invoked;
// the context deliberately stays alive so cloudflared can unregister from the
// edge and in-flight requests can finish within the grace period). A second
// signal escalates to an immediate shutdown by cancelling the context. The
// goroutine exits when the context is cancelled by any path (tunnel exit,
// forced shutdown).
func handleDrainSignals(
	ctx context.Context,
	logger *slog.Logger,
	drain func(),
	cancel context.CancelFunc,
	sigChan <-chan os.Signal,
) {
	select {
	case sig := <-sigChan:
		logger.Info("received signal, draining tunnel connections", "signal", sig)

		drain()
	case <-ctx.Done():
		// Context was cancelled by another path (e.g., tunnel exit).
		return
	}

	select {
	case sig := <-sigChan:
		logger.Info("received second signal, forcing shutdown", "signal", sig)

		cancel()
	case <-ctx.Done():
	}
}

// waitForShutdown blocks until a termination signal is received or a server
// error is read from errChan. It returns true when the trigger was a server
// error (i.e. a startup failure), so the caller can exit with a non-zero code.
// All remaining errors in errChan are drained and logged before returning.
func waitForShutdown(logger *slog.Logger, errChan <-chan error) bool {
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGTERM, syscall.SIGINT)

	var startupFailure bool

	select {
	case sig := <-sigChan:
		logger.Info("received signal, shutting down", "signal", sig)
	case err := <-errChan:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("server error", "error", err)

			startupFailure = true
		}
	}

	signal.Stop(sigChan)

	return startupFailure
}

func gracefulShutdown(logger *slog.Logger, servers ...*http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()

	for _, server := range servers {
		err := server.Shutdown(ctx)
		if err != nil {
			logger.Error("server shutdown error", "addr", server.Addr, "error", err)
		}
	}

	logger.Info("shutdown complete")
}

// drainErrors reads remaining errors from errChan after servers have been shut down.
// Must be called AFTER gracefulShutdown to avoid blocking on still-running servers.
func drainErrors(logger *slog.Logger, errChan <-chan error) {
	for {
		select {
		case err := <-errChan:
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Error("server error", "error", err)
			}
		default:
			return
		}
	}
}

// The tunnel adapter finds the panic counter by asserting this interface on
// the handler it wraps, so a rename on either side must fail the build rather
// than silently stop the count. It does not cover wrapping: the adapter looks
// for the method only on the handler it is given, so middleware placed between
// it and the *proxy.Handler would hide the method and leave the request-site
// count at zero.
var _ tunnel.PanicRecorder = (*proxy.Handler)(nil)

type dataPlane struct {
	router    *proxy.Router
	handler   *proxy.Handler
	configAPI *proxy.ConfigAPI
	// configTLS is nil when the config API serves plaintext.
	configTLS *tls.Config
}

// buildDataPlane assembles the shared data-plane pieces for both run modes:
// the router, the request handler (env-driven options plus metrics when
// enabled), and the config API (with the /metrics exposition handler when
// enabled). A broken config-API auth configuration is returned, not acted on.
func buildDataPlane(logger *slog.Logger, requireAuth configAPIAuth) (*dataPlane, error) {
	router := proxy.NewRouter()

	opts := handlerOptions(logger)

	metricsOpt, metricsHandler := buildProxyMetrics()
	if metricsOpt != nil {
		opts = append(opts, metricsOpt)
	}

	proxyHandler := proxy.NewHandler(router, opts...)
	router.SetHandler(proxyHandler)

	authToken, err := resolveAuthToken(requireAuth)
	if err != nil {
		return nil, err
	}

	warnIfNoAuth(logger, authToken)

	var apiOpts []proxy.ConfigAPIOption
	if metricsHandler != nil {
		apiOpts = append(apiOpts, proxy.WithMetricsHandler(metricsHandler))
	}

	return &dataPlane{
		router:    router,
		handler:   proxyHandler,
		configAPI: proxy.NewConfigAPI(router, authToken, apiOpts...),
	}, nil
}

// buildProxyMetrics constructs the data-plane Prometheus instrumentation when
// PROXY_METRICS_ENABLED allows it (default on). The instruments register on a
// DEDICATED registry — the embedded cloudflared MustRegisters its collectors
// on the global default and panics on duplicates. The /metrics handler
// gathers the dedicated registry MERGED with prometheus.DefaultGatherer so
// the cloudflared connector metrics (cloudflared_tunnel_*) and the
// client_golang go/process collectors ship from the same endpoint.
// ContinueOnError keeps a transient gather inconsistency in one registry
// from failing the scrape of the other's series.
func buildProxyMetrics() (proxy.HandlerOption, http.Handler) {
	if !metricsEnabled() {
		return nil, nil
	}

	reg := prometheus.NewRegistry()
	metrics := proxy.NewMetrics(reg)

	exposition := promhttp.HandlerFor(
		prometheus.Gatherers{reg, prometheus.DefaultGatherer},
		promhttp.HandlerOpts{ErrorHandling: promhttp.ContinueOnError},
	)

	return proxy.WithMetrics(metrics), exposition
}

// metricsEnabled reports whether the /metrics endpoint and per-request
// instrumentation are on. Default TRUE — the inverse of the isTruthyEnv
// convention, deliberately: metrics are cheap and secret-free, operators
// should get them without setting anything. Only an explicit "0" / "false"
// (case-insensitive, trimmed) disables.
func metricsEnabled() bool {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv("PROXY_METRICS_ENABLED")))

	return raw != "0" && raw != "false"
}

// warnIfNoAuth logs the missing-auth warning shared by both run modes.
func warnIfNoAuth(logger *slog.Logger, authToken string) {
	if authToken == "" {
		logger.Warn("config API running WITHOUT authentication -- set PROXY_AUTH_TOKEN for production use")
	}
}

// configAPIAuth says whether the config API must be authenticated. Named
// because its two call sites are the security switch and nothing downstream of
// them can tell a swap from a correct call.
type configAPIAuth bool

const (
	authRequired configAPIAuth = true
	authOptional configAPIAuth = false
)

// errProxyAuthTokenEmpty is the sentinel resolveAuthToken returns when
// PROXY_AUTH_TOKEN is set but empty.
var errProxyAuthTokenEmpty = errors.New("PROXY_AUTH_TOKEN is set but empty")

// errProxyAuthTokenMissing is the sentinel resolveAuthToken returns when tunnel
// mode would run its config API with no Bearer check at all.
// It names the way out and the accepted spellings because an operator meets
// this as a crash loop, not as a doc page.
var errProxyAuthTokenMissing = errors.New(
	"PROXY_AUTH_TOKEN is not set: the config API would accept an unauthenticated routing table. " +
		"Set a token, or set " + allowUnauthenticatedConfigAPIEnv + "=1 (or =true) to run without one")

// allowUnauthenticatedConfigAPIEnv opts a tunnel-mode deployment back into an
// unauthenticated config API. Deliberately a second variable rather than an
// empty PROXY_AUTH_TOKEN: an empty token is what a broken Secret produces, and
// a misconfiguration must not be able to spell the same thing as consent.
const allowUnauthenticatedConfigAPIEnv = "PROXY_ALLOW_UNAUTHENTICATED_CONFIG_API"

// resolveAuthToken reads PROXY_AUTH_TOKEN, distinguishing the variable being
// unset from being set to an empty string -- os.Getenv alone cannot tell
// these apart, and the two mean different things.
//
// An empty value is a broken configuration rather than a choice to run open:
// the chart wires this variable unconditionally (see
// internal/controller/proxy_auth_secret.go), so its presence signals that
// authentication was INTENDED, and an auth Secret whose key resolved to an
// empty string must fail the same way the controller already fails closed on
// that identical Secret (readAuthSecretKey).
//
// requireAuth carries the run mode. Tunnel mode refuses an unset token as well,
// because there the config API listens on every interface and a successful PUT
// replaces the whole routing table. Standalone keeps the historical
// unauthenticated default.
func resolveAuthToken(requireAuth configAPIAuth) (string, error) {
	token, isSet := os.LookupEnv("PROXY_AUTH_TOKEN")

	switch {
	case isSet && token == "":
		return "", errProxyAuthTokenEmpty
	case !isSet && bool(requireAuth) && !isTruthyEnv(allowUnauthenticatedConfigAPIEnv):
		return "", errProxyAuthTokenMissing
	}

	return token, nil
}

func envOrDefault(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}

	return defaultValue
}

// parseWSEnvDurations reads PROXY_WS_DIAL_TIMEOUT and
// PROXY_WS_HANDSHAKE_TIMEOUT from the environment and parses them as
// time.Duration. Returns zero for unset / empty / unparseable values
// so a downstream proxy.With* helper (which gates on > 0) treats them
// as "no override". Logs a WARN on parse failure so a typo'd env var
// doesn't silently fall back to the default with no diagnostic.
//
// Split from wsHandlerOptions so the env-var-to-duration translation
// can be unit-tested directly without the HandlerOption indirection;
// callers that need the proxy plumbing use wsHandlerOptions, which
// composes this helper with the proxy.With* constructors.
func parseWSEnvDurations(logger *slog.Logger) (time.Duration, time.Duration) {
	dialTimeout := parseEnvDuration(logger, "PROXY_WS_DIAL_TIMEOUT")
	handshakeTimeout := parseEnvDuration(logger, "PROXY_WS_HANDSHAKE_TIMEOUT")

	return dialTimeout, handshakeTimeout
}

// parseEnvDuration is the per-env-var primitive: zero on unset / empty
// / parse failure, parsed duration otherwise. Note that negative
// durations parse successfully (time.ParseDuration accepts "-5s") and
// pass through as-is; the downstream > 0 gate in wsHandlerOptions
// drops them so the proxy defaults still apply. WARN on parse failure
// names both the env var and the offending value.
//
// "WARN + zero" rather than fail-loud is deliberate for these tunables:
// the proxy MUST start with the package defaults if the operator's
// override is malformed (a misconfigured timeout shouldn't kill the
// whole tunnel). The WARN ensures the typo doesn't hide; the
// downstream zero-fallback in wsHandlerOptions ensures the
// previously-working behaviour stays the same. For non-tunable env
// vars (credentials, tunnel ID), a parse failure should fail-loud --
// don't copy this swallow pattern there.
func parseEnvDuration(logger *slog.Logger, name string) time.Duration {
	raw := os.Getenv(name)
	if raw == "" {
		return 0
	}

	parsed, err := time.ParseDuration(raw)
	if err != nil {
		logger.Warn(name+" failed to parse -- keeping default",
			"value", raw, "error", err)

		return 0
	}

	return parsed
}

// wsHandlerOptions turns the three PROXY_WS_* durations into
// proxy.With* options. Zero durations (unset / unparseable env vars)
// emit no option at all, so the proxy's own defaults stay in place.
func wsHandlerOptions(logger *slog.Logger) []proxy.HandlerOption {
	dialTimeout, handshakeTimeout := parseWSEnvDurations(logger)

	var opts []proxy.HandlerOption

	if dialTimeout > 0 {
		opts = append(opts, proxy.WithWSDialTimeout(dialTimeout))
	}

	if handshakeTimeout > 0 {
		opts = append(opts, proxy.WithWSHandshakeReadTimeout(handshakeTimeout))
	}

	if idleTimeout := parseEnvDuration(logger, "PROXY_WS_IDLE_TIMEOUT"); idleTimeout > 0 {
		opts = append(opts, proxy.WithWSIdleTimeout(idleTimeout))
	}

	return opts
}

// accessLogHandlerOption translates PROXY_ACCESS_LOG_ENABLED and
// PROXY_ACCESS_LOG_SAMPLING_RATE into a proxy.HandlerOption.
//
// PROXY_ACCESS_LOG_ENABLED gates the whole feature. Unset / "" / "0" /
// "false" → disabled (no option emitted, zero-cost on hot path).
// "1" / "true" → enabled.
//
// PROXY_ACCESS_LOG_SAMPLING_RATE is parsed as a float64 in [0,1].
// Unset → default 1.0 (log everything). Unparseable → WARN and fall
// back to 1.0. Out-of-range values pass through and shouldSampleAccessLog
// clamps them: a `> 1` typo logs everything, a `< 0` typo logs only 5xx.
// Either way 5xx is always logged, so a sampling typo never hides
// server-side failures.
//
// Same "WARN + safe-default" pattern as parseEnvDuration -- proxy
// MUST start even with a malformed tunable; the WARN ensures the
// typo doesn't hide.
func accessLogHandlerOption(logger *slog.Logger) proxy.HandlerOption {
	if !accessLogEnabled() {
		return nil
	}

	return proxy.WithAccessLog(accessLogger(logger), parseAccessLogSamplingRate(logger))
}

// accessLogger returns logger with its threshold lowered to info for the
// access log, which logs at info: the operator turns that stream on by itself,
// so a proxy log level of warn or error must not hide it.
func accessLogger(logger *slog.Logger) *slog.Logger {
	return slog.New(infoFloorHandler{logger.Handler()})
}

// infoFloorHandler enables every record from info up, whatever the threshold
// of the handler it writes through.
type infoFloorHandler struct{ slog.Handler }

func (infoFloorHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= slog.LevelInfo
}

func (h infoFloorHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return infoFloorHandler{h.Handler.WithAttrs(attrs)}
}

func (h infoFloorHandler) WithGroup(name string) slog.Handler {
	return infoFloorHandler{h.Handler.WithGroup(name)}
}

// accessLogStripQueryOption translates PROXY_ACCESS_LOG_STRIP_QUERY
// into proxy.WithAccessLogStripQuery. Truthy forms: 1/true (case-
// insensitive, trimmed). Returns nil when access logging itself is
// disabled (strip is meaningless without emission) or when the
// strip toggle is off (default-false; emitting WithAccessLogStripQuery(false)
// would still be a correct no-op but adds an unused option entry).
func accessLogStripQueryOption() proxy.HandlerOption {
	if !accessLogEnabled() {
		return nil
	}

	if !isTruthyEnv("PROXY_ACCESS_LOG_STRIP_QUERY") {
		return nil
	}

	return proxy.WithAccessLogStripQuery(true)
}

// mirrorMaxInFlightEnv overrides the per-filter mirror dispatch limit.
const mirrorMaxInFlightEnv = "PROXY_MIRROR_MAX_IN_FLIGHT"

// mirrorMaxInFlight reads PROXY_MIRROR_MAX_IN_FLIGHT. Zero means "keep the
// built-in limit", which is also what a malformed or non-positive value gets,
// with a warning: a typo must never uncap mirroring or turn it off.
func mirrorMaxInFlight(logger *slog.Logger) int {
	raw := strings.TrimSpace(os.Getenv(mirrorMaxInFlightEnv))
	if raw == "" {
		return 0
	}

	limit, err := strconv.Atoi(raw)
	if err != nil || limit <= 0 {
		logger.Warn("ignoring invalid mirror dispatch limit; keeping the built-in one",
			"env", mirrorMaxInFlightEnv, "value", raw)

		return 0
	}

	return limit
}

// allowXOriginalHostOption translates PROXY_ALLOW_X_ORIGINAL_HOST into
// proxy.WithAllowXOriginalHost. Returns nil unless the value is explicitly
// truthy, so every other input — unset, empty, "false", a typo — leaves the
// proxy stripping the header.
//
// Only the conformance and e2e deployments set this: their test domains are
// not registered on the Cloudflare account, so the intended Host has to travel
// out-of-band. In production the header is client-controlled and would let a
// request steer itself to a different hostname's backend.
func allowXOriginalHostOption() proxy.HandlerOption {
	if !isTruthyEnv("PROXY_ALLOW_X_ORIGINAL_HOST") {
		return nil
	}

	return proxy.WithAllowXOriginalHost(true)
}

// truthyEnvOne and truthyEnvTrue are the two accepted shell-flag /
// YAML-bool forms for env vars that toggle proxy features. Hoisted
// to constants so goconst doesn't trip across the per-feature
// accessLogEnabled / accessLogStripQueryOption / etc. callers, and
// so a future "accept TRUE only" rename happens in one place.
const (
	truthyEnvOne  = "1"
	truthyEnvTrue = "true"
)

// isTruthyEnv reports whether an env-var raw value reads as boolean
// true for the proxy's toggle convention. Trimmed + case-insensitive
// match against the truthyEnv* constants.
func isTruthyEnv(name string) bool {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv(name)))

	return raw == truthyEnvOne || raw == truthyEnvTrue
}

// accessLogEnabled reports whether PROXY_ACCESS_LOG_ENABLED requests
// the feature. The "1" / "true" forms are accepted (case-insensitive)
// so both shell-flag (`PROXY_ACCESS_LOG_ENABLED=1`) and YAML-bool
// (`enabled: true`) styles work without surprise.
func accessLogEnabled() bool {
	return isTruthyEnv("PROXY_ACCESS_LOG_ENABLED")
}

// parseAccessLogSamplingRate reads PROXY_ACCESS_LOG_SAMPLING_RATE,
// defaulting to 1.0 on unset / unparseable input. WARN logs surface
// the typo so the operator notices.
func parseAccessLogSamplingRate(logger *slog.Logger) float64 {
	return parseSampleRateEnv(logger, "PROXY_ACCESS_LOG_SAMPLING_RATE")
}

// parseSampleRateEnv reads a sampling-rate env var, defaulting to 1.0 on
// unset / unparseable input with a WARN naming the offending value. The parsed
// value is returned verbatim, including out-of-range values — each consumer
// applies its own range handling (the access log clamps via shouldSampleAccessLog;
// tracing clamps via clampSampleRate). Shared by the access-log and tracing
// sample-rate knobs.
func parseSampleRateEnv(logger *slog.Logger, name string) float64 {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 1.0
	}

	parsed, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		logger.Warn(name+" failed to parse -- defaulting to 1.0",
			"value", raw, "error", err)

		return 1.0
	}

	return parsed
}

// handlerOptions composes every env-driven proxy.HandlerOption -- WS
// tunables + access log -- into the slice passed to proxy.NewHandler.
// Nil entries (e.g. accessLogHandlerOption when disabled) are
// filtered so proxy.NewHandler doesn't see a nil HandlerOption (it
// would panic invoking it).
func handlerOptions(logger *slog.Logger) []proxy.HandlerOption {
	opts := wsHandlerOptions(logger)

	if accessOpt := accessLogHandlerOption(logger); accessOpt != nil {
		opts = append(opts, accessOpt)
	}

	if stripOpt := accessLogStripQueryOption(); stripOpt != nil {
		opts = append(opts, stripOpt)
	}

	if tracingOpt := tracingHandlerOption(); tracingOpt != nil {
		opts = append(opts, tracingOpt)
	}

	if limit := mirrorMaxInFlight(logger); limit > 0 {
		opts = append(opts, proxy.WithMirrorMaxInFlight(limit))
	}

	if allowOpt := allowXOriginalHostOption(); allowOpt != nil {
		logger.Warn("X-Original-Host is trusted from clients -- test deployments only, never production")

		opts = append(opts, allowOpt)
	}

	return opts
}
