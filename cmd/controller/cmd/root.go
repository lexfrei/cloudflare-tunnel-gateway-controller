package cmd

import (
	"context"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/go-logr/logr"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/controller"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/dns"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/logging"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/tracing"
)

// tracingShutdownTimeout bounds the OTLP exporter flush on shutdown.
const tracingShutdownTimeout = 30 * time.Second

// defaultProxyConfigAPIPort matches the proxy binary's own config-API port.
const defaultProxyConfigAPIPort = 8081

//nolint:gochecknoglobals // set by SetVersion from main
var (
	version = "development"
	gitsha  = "development"
)

func SetVersion(ver, sha string) {
	version = ver
	gitsha = sha
}

//nolint:gochecknoglobals // cobra command pattern
var rootCmd = &cobra.Command{
	Use:   "cloudflare-tunnel-gateway-controller",
	Short: "Kubernetes Gateway API controller for Cloudflare Tunnel",
	Long: `A Kubernetes controller that implements the Gateway API for Cloudflare Tunnel.
It watches Gateway and HTTPRoute resources and configures Cloudflare Tunnel
ingress rules accordingly.

Configuration is read from GatewayClassConfig CRD referenced by GatewayClass.
Cloudflare credentials and tunnel settings are stored in Kubernetes Secrets
and referenced from the GatewayClassConfig resource.`,
	RunE:          runController,
	SilenceUsage:  true,
	SilenceErrors: true,
}

func init() {
	cobra.OnInitialize(initConfig)

	rootCmd.PersistentFlags().String("log-level", "info", "Log level (debug, info, warn, error)")
	rootCmd.PersistentFlags().String("log-format", "json", "Log format (json, text)")

	rootCmd.Flags().String("cluster-domain", "", "Kubernetes cluster domain (auto-detected if not set)")
	rootCmd.Flags().String("controller-name", "cf.k8s.lex.la/tunnel-controller", "Controller name for GatewayClass")
	rootCmd.Flags().String("metrics-addr", ":8080", "Address for metrics endpoint")
	rootCmd.Flags().String("health-addr", ":8081", "Address for health probe endpoint")

	// Leader election flags
	rootCmd.Flags().Bool("leader-elect", false, "Enable leader election for high availability")
	rootCmd.Flags().String("leader-election-namespace", "", "Namespace for leader election lease (defaults to controller namespace)")
	rootCmd.Flags().String("leader-election-name", "cloudflare-tunnel-gateway-controller-leader", "Name of the leader election lease")

	// L7 proxy data plane configuration (--proxy-endpoints is required in v3)
	rootCmd.Flags().StringSlice("proxy-endpoints", nil, "Proxy config API endpoints (e.g., http://proxy-0:8081,http://proxy-1:8081). Required; the chart wires this to the proxy's headless Service.")
	rootCmd.Flags().String("proxy-auth-token", "", "Bearer token for authenticating proxy config push requests, as a direct value. For callers outside the chart only (e.g. a hand-built Deployment injecting the value via its own env mechanism) -- the chart always sets --proxy-auth-secret-ref instead, for both the bring-your-own and generated cases. Overridden by --proxy-auth-secret-ref when both are set.")
	rootCmd.Flags().String("proxy-auth-secret-ref", "", "Shared-proxy config-API auth-token Secret to resolve, in `<namespace>/<name>` form, and use for the controller's own push auth. Resolved directly via the API, not a pod-level secretKeyRef -- a secretKeyRef the controller is itself responsible for creating would deadlock its own pod, since kubelet cannot start the container that would create the missing Secret. The single mechanism the chart uses for both the bring-your-own and generated cases; combine with --proxy-auth-secret-generate to allow creating it when missing.")
	rootCmd.Flags().String("proxy-auth-secret-key", "auth-token", "Data key to read within the --proxy-auth-secret-ref Secret.")
	rootCmd.Flags().Bool("proxy-auth-secret-generate", false, "Allow creating the --proxy-auth-secret-ref Secret (with a random token) when it does not exist. false (the default) is the bring-your-own contract: the Secret must already exist, and a missing one is a configuration error rather than something silently papered over. The chart sets this true only when proxy.authTokenSecretRef.name is empty.")
	rootCmd.Flags().String("proxy-config-ca-secret", "", "Config API CA Secret in `<namespace>/<name>` form. Setting it turns on config API TLS: the controller creates the CA once, issues every data plane's serving certificate from it, and pushes only to planes presenting one (https:// endpoints only). Empty keeps the plaintext push and creates nothing. Set together with --proxy-config-tls-secret.")
	rootCmd.Flags().String("proxy-config-tls-secret", "", "Shared data plane's config API serving certificate Secret in `<namespace>/<name>` form, created and renewed in place by the controller and mounted by the shared proxy. Set together with --proxy-config-ca-secret.")
	rootCmd.Flags().String("proxy-token-secret", "", "Tunnel-token Secret to watch in `<namespace>/<name>` form; when set, the controller rolls the proxy Deployment whenever the Secret data changes (issue #114). Empty disables the watcher.")
	rootCmd.Flags().String("proxy-deployment-label", "", "Label selector identifying the proxy Deployment(s) to roll on tunnel-token change, in `key=value` form. Defaults to `app.kubernetes.io/component=proxy` (matches the chart).")
	rootCmd.Flags().String("proxy-deployment-name", "", "Exact Deployment name to roll on tunnel-token change, within the --proxy-deployment-label matches. The chart passes its own proxy's name when perGatewayDataPlanes.enabled=false, where its namespaced Role may patch only that Deployment, so a second release's proxy sharing the namespace (which matches the generic label too) is not touched. Empty keeps label-only selection.")
	rootCmd.Flags().String("ws-idle-timeout", "",
		"Idle bound on an established WebSocket session for per-Gateway data planes (Go duration). "+
			"Empty leaves the proxy's own 1h default; the shared plane reads the same chart value directly.")
	rootCmd.Flags().String("proxy-log-level", "",
		"Log level (debug, info, warn, error) for per-Gateway data planes. "+
			"Empty leaves the proxy's own default, info; the shared plane reads the same chart value directly.")
	rootCmd.Flags().Int("mirror-max-in-flight", 0,
		"Mirror dispatches each RequestMirror filter may keep in flight on per-Gateway data planes. "+
			"0 or less leaves the proxy's own default of 64; the shared plane reads the same chart value directly.")
	rootCmd.Flags().Bool("proxy-allow-x-original-host", false,
		"Render per-Gateway data planes that trust the client-supplied X-Original-Host header. Test deployments only; "+
			"the shared plane reads the same chart value directly.")
	rootCmd.Flags().Int32("proxy-config-api-port", defaultProxyConfigAPIPort,
		"Config-API port per-Gateway data planes are rendered with and pushed to; the shared plane reads the same chart value directly.")
	rootCmd.Flags().String("tunnel-protocol", "auto", "The proxy's configured edge transport (auto|http2|quic); used to warn when GRPCRoutes are present on an explicit quic tunnel, which cannot carry gRPC trailers (auto/unset is upgraded to http2 by the proxy).")

	rootCmd.Flags().String("proxy-image", "", "Container image for per-Gateway rendered proxy Deployments (GatewayConfig data planes). Empty disables rendering defaults; the chart always sets it to the release's proxy image.")

	registerDataPlaneScopeFlags()

	// Hostname-ownership enforcement (issue #475, controller-side layer).
	rootCmd.Flags().Bool("hostname-ownership-enforce", false, "Enforce per-namespace hostname ownership in the controller: routes whose hostnames fall outside their namespace's allowed-suffix label are rejected and never programmed. Complements (and is independent of) the chart's ValidatingAdmissionPolicy.")
	rootCmd.Flags().String("hostname-ownership-label-key", "cf.k8s.lex.la/hostname-suffix", "Namespace label carrying the tenant's allowed hostname suffix.")
	rootCmd.Flags().String("hostname-ownership-namespace-selector", "", "Label selector scoping which namespaces are policed (kubectl syntax). Empty polices every namespace (fail-closed).")
	rootCmd.Flags().String("monitoring-namespace-selector", "", "Label selector (kubectl syntax) for namespaces additionally allowed to reach a per-Gateway proxy's config-API/metrics port in the rendered NetworkPolicy. Empty allows the controller pod only.")
	rootCmd.Flags().String("controller-pod-selector", "", "Label selector (kubectl syntax) identifying this controller's own pods, AND'd with the controller namespace in the rendered per-Gateway NetworkPolicy. Empty admits the whole controller namespace, which is every pod scheduled there.")
	rootCmd.Flags().StringSlice("cloudflare-ip-ranges", nil, "Cloudflare edge CIDRs (comma-separated) admitted by the restricted egress policy of per-Gateway data planes whose GatewayClassConfig sets restrictPerGatewayEgress (wired from the chart's networkPolicy.cloudflareIpRanges). Host bits are cleared; with none, or an entry that is not a CIDR, such Gateways are refused with InvalidParameters and the start goes on.")
	rootCmd.Flags().Bool("shared-proxy-egress-restricted", false, "The shared proxy runs with restricted egress (wired from the chart's proxy.networkPolicy.enabled and proxy.networkPolicy.egressRestricted). A GatewayClass whose dedicated data planes are not restricted by restrictPerGatewayEgress then gets one advisory Warning Event and log line per controller start.")
	rootCmd.Flags().Bool("render-network-policy", true, "Render the per-Gateway config-API NetworkPolicy (wired from the chart's proxy.networkPolicy.enabled). Set false on strict CNIs where node-sourced kubelet probes are blocked by the policy's namespaceSelector ingress rule; a previously-rendered policy is then deleted.")

	// Distributed tracing (OpenTelemetry). Off by default. When enabled, the
	// controller instruments its outbound Cloudflare API and proxy config-push
	// clients and exports spans over OTLP/gRPC.
	rootCmd.Flags().Bool("tracing-enabled", false, "Enable OpenTelemetry distributed tracing for the controller.")
	rootCmd.Flags().String("tracing-endpoint", "", "OTLP/gRPC collector endpoint: host:port, http://host:port, https://host:port (TLS), unix:///path, unix-abstract:///name, dns:///host:port or passthrough:///host:port. https:// selects TLS. Empty defers to the standard OTEL_EXPORTER_OTLP_ENDPOINT variables.")
	rootCmd.Flags().Float64("tracing-sample-rate", 1.0, "Head-sampling probability in [0,1], applied at the trace root via ParentBased(TraceIDRatioBased).")

	_ = viper.BindPFlags(rootCmd.Flags())
	_ = viper.BindPFlags(rootCmd.PersistentFlags())
}

// registerDataPlaneScopeFlags registers the installation-level per-Gateway
// data-plane switch, the Secret cache scope and the token-delivery form. The chart wires
// them together with the matching RBAC shape: toggle off = namespaced Secret
// Roles + scoped cache; on = today's cluster-wide rules.
func registerDataPlaneScopeFlags() {
	rootCmd.Flags().Bool("per-gateway-data-planes", true,
		"Serve per-Gateway dedicated data planes (GatewayConfig). false refuses Gateways requesting one with "+
			"Accepted=False/PerGatewayDataPlanesDisabled and skips the infra reconciler entirely -- for installations "+
			"whose RBAC does not grant the cluster-wide writes dedicated planes need (the chart's perGatewayDataPlanes.enabled=false).")
	rootCmd.Flags().Bool("proxy-token-from-file", false,
		"Render per-Gateway data planes with the connector token as a mounted file named by TUNNEL_TOKEN_FILE instead of a "+
			"TUNNEL_TOKEN env var. Needs a proxy image that supports TUNNEL_TOKEN_FILE; the chart sets it from the same "+
			"proxy.tunnelTokenFromFile value that shapes the shared plane.")
	rootCmd.Flags().StringSlice("secret-namespaces", nil,
		"Comma-separated namespaces the controller's Secret cache (informers and cached reads) is restricted to; "+
			"the controller's own namespace is always included. Set together with namespace-scoped Secret RBAC when "+
			"per-Gateway data planes are off; a Secret read outside the list fails closed. Empty keeps the cluster-wide cache.")
}

func initConfig() {
	viper.SetEnvPrefix("CF")
	// Map hyphenated flag keys to underscore env names: the key `tracing-enabled`
	// becomes CF_TRACING_ENABLED. Without this, viper looks up the impossible
	// `CF_TRACING-ENABLED` and every hyphenated CF_* env var is silently ignored.
	viper.SetEnvKeyReplacer(strings.NewReplacer("-", "_"))
	viper.AutomaticEnv()

	viper.SetDefault("controller-name", "cf.k8s.lex.la/tunnel-controller")
	viper.SetDefault("metrics-addr", ":8080")
	viper.SetDefault("health-addr", ":8081")
	viper.SetDefault("log-level", "info")
	viper.SetDefault("log-format", "json")
	viper.SetDefault("tunnel-protocol", "auto")
	viper.SetDefault("per-gateway-data-planes", true)
	viper.SetDefault("leader-elect", false)
	viper.SetDefault("leader-election-name", "cloudflare-tunnel-gateway-controller-leader")
	viper.SetDefault("tracing-enabled", false)
	viper.SetDefault("tracing-sample-rate", 1.0)
}

func Execute() error {
	return errors.Wrap(rootCmd.Execute(), "command execution failed")
}

// setupLogger builds the controller's logger at the --log-level it names. On
// an unknown level it returns the error with a logger at info, to report the
// refusal through.
func setupLogger(out io.Writer) (*slog.Logger, error) {
	level, levelErr := logging.ParseLevel(viper.GetString("log-level"))
	opts := logging.HandlerOptions(level)

	var handler slog.Handler
	if viper.GetString("log-format") == "text" {
		handler = slog.NewTextHandler(out, opts)
	} else {
		handler = slog.NewJSONHandler(out, opts)
	}

	// Wrap with TraceHandler for automatic OpenTelemetry trace ID injection
	handler = logging.NewTraceHandler(handler)

	return slog.New(handler), errors.Wrap(levelErr, "--log-level")
}

func runController(_ *cobra.Command, _ []string) error {
	logger, err := setupLogger(os.Stdout)
	if err != nil {
		logger.Error("refusing to start with a broken log level configuration", "error", err)

		return err
	}

	slog.SetDefault(logger)
	ctrl.SetLogger(logr.FromSlogHandler(logger.Handler()))

	logger.Info("starting cloudflare-tunnel-gateway-controller",
		"version", version, "gitsha", gitsha)

	tracingEnabled := viper.GetBool("tracing-enabled")

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	shutdownTracing := setupTracing(ctx, logger, tracingEnabled)

	cfg := controllerConfig(logger, tracingEnabled)

	err = runThenFlush(func() error { return controller.Run(ctx, &cfg) }, shutdownTracing)

	return errors.Wrap(err, "failed to run controller")
}

// runThenFlush flushes only after a clean run. The manager returns an error
// when it lost its lease or its runnables outlived the grace period: a
// reconcile may still be writing, so the process has to exit at once
// instead of waiting on the exporter while another replica leads. A setup
// error before the manager started loses only the startup spans.
func runThenFlush(run func() error, flush func()) error {
	err := run()
	if err != nil {
		return err
	}

	flush()

	return nil
}

// controllerConfig reads the manager's configuration from the flags.
func controllerConfig(logger *slog.Logger, tracingEnabled bool) controller.Config {
	return controller.Config{
		ClusterDomain:  resolveClusterDomain(logger),
		ControllerName: viper.GetString("controller-name"),
		MetricsAddr:    viper.GetString("metrics-addr"),
		HealthAddr:     viper.GetString("health-addr"),

		LeaderElect:     viper.GetBool("leader-elect"),
		LeaderElectNS:   viper.GetString("leader-election-namespace"),
		LeaderElectName: viper.GetString("leader-election-name"),

		ProxyEndpoints:          viper.GetStringSlice("proxy-endpoints"),
		ProxyAuthToken:          viper.GetString("proxy-auth-token"),
		ProxyAuthSecretRef:      viper.GetString("proxy-auth-secret-ref"),
		ProxyAuthSecretKey:      viper.GetString("proxy-auth-secret-key"),
		ProxyAuthSecretGenerate: viper.GetBool("proxy-auth-secret-generate"),
		ProxyConfigCASecretRef:  viper.GetString("proxy-config-ca-secret"),
		ProxyConfigTLSSecretRef: viper.GetString("proxy-config-tls-secret"),
		ProxyTokenSecret:        viper.GetString("proxy-token-secret"),
		ProxyDeploymentLabel:    viper.GetString("proxy-deployment-label"),
		ProxyDeploymentName:     viper.GetString("proxy-deployment-name"),
		TunnelProtocol:          viper.GetString("tunnel-protocol"),
		MirrorMaxInFlight:       viper.GetInt("mirror-max-in-flight"),
		WSIdleTimeout:           viper.GetString("ws-idle-timeout"),
		ProxyLogLevel:           viper.GetString("proxy-log-level"),
		ProxyConfigAPIPort:      viper.GetInt32("proxy-config-api-port"),
		ProxyAllowXOriginalHost: viper.GetBool("proxy-allow-x-original-host"),
		ProxyTokenFromFile:      viper.GetBool("proxy-token-from-file"),
		Tracing:                 tracingEnabled,

		ProxyImage: viper.GetString("proxy-image"),

		DisablePerGatewayDataPlanes: !viper.GetBool("per-gateway-data-planes"),
		SecretNamespaces:            viper.GetStringSlice("secret-namespaces"),

		HostnameOwnershipEnforce:           viper.GetBool("hostname-ownership-enforce"),
		HostnameOwnershipLabelKey:          viper.GetString("hostname-ownership-label-key"),
		HostnameOwnershipNamespaceSelector: viper.GetString("hostname-ownership-namespace-selector"),
		MonitoringNamespaceSelector:        viper.GetString("monitoring-namespace-selector"),
		ControllerPodSelector:              viper.GetString("controller-pod-selector"),
		RenderNetworkPolicy:                viper.GetBool("render-network-policy"),
		CloudflareIPRanges:                 viper.GetStringSlice("cloudflare-ip-ranges"),
		SharedProxyEgressRestricted:        viper.GetBool("shared-proxy-egress-restricted"),
	}
}

// setupTracing installs a global OpenTelemetry TracerProvider + propagator via
// internal/tracing and returns a shutdown function. When disabled the function
// is a no-op. A setup failure is logged and the controller continues without
// tracing rather than refusing to start.
func setupTracing(ctx context.Context, logger *slog.Logger, enabled bool) func() {
	cfg := tracing.Config{
		Enabled:     enabled,
		Endpoint:    viper.GetString("tracing-endpoint"),
		SampleRate:  viper.GetFloat64("tracing-sample-rate"),
		ServiceName: "controller",
		Version:     version,
		Logger:      logger,
	}

	shutdown, err := tracing.Setup(ctx, cfg)
	if err != nil {
		logger.Error("tracing setup failed -- continuing without tracing", "error", err)

		return func() {}
	}

	if enabled {
		logger.Info("distributed tracing enabled",
			"endpoint", cfg.Endpoint, "sampleRate", cfg.SampleRate)
	}

	// Deliberately a fresh context, not derived from the run ctx: this runs
	// after the manager returns, once SIGTERM has already cancelled the run
	// context, and the OTLP exporter must still get a window to flush.
	//nolint:contextcheck // shutdown must outlive the cancelled run context to flush spans
	return func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), tracingShutdownTimeout)
		defer cancel()

		serr := shutdown(shutdownCtx)
		if serr != nil {
			logger.Error("tracing shutdown error", "error", serr)
		}
	}
}

// resolveClusterDomain determines the cluster domain to use.
// User-configured value takes precedence, then auto-detection,
// finally falls back to default.
func resolveClusterDomain(logger *slog.Logger) string {
	// User explicit value takes precedence (CLI flag or CF_CLUSTER_DOMAIN env var)
	if configured := viper.GetString("cluster-domain"); configured != "" {
		logger.Info("using configured cluster domain",
			"clusterDomain", configured,
		)

		return configured
	}

	// Try auto-detection from /etc/resolv.conf
	if detected, ok := dns.DetectClusterDomain(); ok {
		logger.Info("auto-detected cluster domain from /etc/resolv.conf",
			"clusterDomain", detected,
		)

		return detected
	}

	// Final fallback to default
	logger.Info("using default cluster domain (auto-detection failed)",
		"clusterDomain", dns.DefaultClusterDomain,
	)

	return dns.DefaultClusterDomain
}
