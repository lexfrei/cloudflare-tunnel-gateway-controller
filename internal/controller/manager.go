package controller

import (
	"context"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/cockroachdb/errors"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log"
	ctrlMetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayv1beta1 "sigs.k8s.io/gateway-api/apis/v1beta1"
	mcsv1alpha1 "sigs.k8s.io/mcs-api/pkg/apis/v1alpha1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/api/v1alpha1"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/cfmetrics"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/config"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/configtls"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/hostnameownership"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/logging"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/render"
)

// installSchemes registers the Gateway API v1, v1beta1 (for ReferenceGrant)
// and GatewayClassConfig CRD types into the manager's runtime scheme.
// Extracted from Run so the per-reconciler setup chain in Run stays under
// the cyclomatic-complexity gate.
func installSchemes(mgr ctrl.Manager) error {
	if err := gatewayv1.Install(mgr.GetScheme()); err != nil {
		return errors.Wrap(err, "failed to add gateway-api scheme")
	}

	if err := gatewayv1beta1.Install(mgr.GetScheme()); err != nil {
		return errors.Wrap(err, "failed to add gateway-api v1beta1 scheme")
	}

	if err := v1alpha1.AddToScheme(mgr.GetScheme()); err != nil {
		return errors.Wrap(err, "failed to add GatewayClassConfig scheme")
	}

	if err := mcsv1alpha1.Install(mgr.GetScheme()); err != nil {
		return errors.Wrap(err, "failed to add mcs-api (ServiceImport) scheme")
	}

	// apiextensions types let the GatewayClass reconciler read the installed
	// Gateway API CRD bundle-version annotation for the SupportedVersion check.
	if err := apiextensionsv1.AddToScheme(mgr.GetScheme()); err != nil {
		return errors.Wrap(err, "failed to add apiextensions scheme")
	}

	return nil
}

// Config holds all configuration options for the controller manager.
// Values are typically populated from CLI flags or environment variables.
type Config struct {
	// ClusterDomain is the Kubernetes cluster domain for service DNS resolution.
	// Defaults to "cluster.local".
	ClusterDomain string

	// ControllerName identifies this controller per Gateway API spec.
	// The controller watches all GatewayClasses with matching controllerName.
	ControllerName string

	// MetricsAddr is the address for the Prometheus metrics endpoint.
	MetricsAddr string

	// HealthAddr is the address for health and readiness probe endpoints.
	HealthAddr string

	// LeaderElect enables leader election for high availability.
	// Required when running multiple replicas.
	LeaderElect bool

	// LeaderElectNS is the namespace for the leader election lease.
	LeaderElectNS string

	// LeaderElectName is the name of the leader election lease.
	LeaderElectName string

	// ProxyEndpoints is the list of L7 proxy config-API URLs.
	// When non-empty, the controller pushes routing config to these endpoints.
	// Example: ["http://proxy-0:8081", "http://proxy-1:8081"]
	ProxyEndpoints []string

	// ProxyAuthToken is the Bearer token for authenticating config push requests.
	// When set, the controller includes "Authorization: Bearer <token>" in push requests.
	// Direct-value path for callers outside the chart (e.g. a hand-built
	// Deployment injecting the value via its own env mechanism); the chart
	// itself never sets this -- it always sets ProxyAuthSecretRef instead, for
	// both the bring-your-own and generated cases. Overridden by
	// ProxyAuthSecretRef when both are set.
	ProxyAuthToken string

	// ProxyAuthSecretRef, when set, identifies the shared proxy's config-API
	// auth-token Secret in "<namespace>/<name>" form. Run resolves it as one
	// of its first startup steps, directly via the API rather than a
	// pod-level secretKeyRef on the controller's own pod -- a secretKeyRef
	// the controller itself is responsible for creating would deadlock its
	// own pod, since kubelet cannot start the container that would create
	// the missing Secret. This is the SINGLE resolution mechanism the chart
	// uses for both cases: ProxyAuthSecretGenerate distinguishes
	// bring-your-own (false, must already exist) from chart-generated (true,
	// created if missing) -- it is not two separate mechanisms with
	// different failure modes. The resolved token overrides ProxyAuthToken
	// for the rest of Run.
	ProxyAuthSecretRef string

	// ProxyAuthSecretKey is the data key to read within the Secret named by
	// ProxyAuthSecretRef. Empty defaults to "auth-token".
	ProxyAuthSecretKey string

	// ProxyAuthSecretGenerate allows ensureProxyAuthSecret to create the
	// Secret named by ProxyAuthSecretRef when it does not exist. false (the
	// default) is the bring-your-own contract: the Secret must already
	// exist, and a missing one is a configuration error, never silently
	// papered over by minting a Secret at an operator-chosen name. The chart
	// sets this true only when proxy.authTokenSecretRef.name is empty.
	ProxyAuthSecretGenerate bool

	// ProxyConfigCASecretRef, in "<namespace>/<name>" form, turns on config
	// API TLS: the controller keeps its CA in this Secret, creating it once,
	// issues every data plane's serving certificate from it, and pushes only
	// to planes that present one. Empty keeps the plaintext push and creates
	// nothing. Set together with ProxyConfigTLSSecretRef.
	ProxyConfigCASecretRef string

	// ProxyConfigTLSSecretRef, in "<namespace>/<name>" form, is the shared
	// plane's serving certificate Secret, which the controller creates and
	// renews in place and the shared proxy mounts.
	ProxyConfigTLSSecretRef string

	// TunnelProtocol is the proxy's configured edge transport (auto|http2|quic).
	// Used only to warn when GRPCRoutes are present on an explicit quic tunnel,
	// where cloudflared drops the grpc-status trailer. auto/unset is upgraded to
	// http2 by the proxy when a GRPCRoute is present, so it is not flagged.
	TunnelProtocol string
	// WSIdleTimeout is the idle bound rendered onto per-Gateway data planes
	// (--ws-idle-timeout). Empty leaves the proxy binary's own default, which
	// is what the shared plane gets when the chart value is empty too.
	WSIdleTimeout string
	// ProxyLogLevel is the log level rendered onto per-Gateway data planes
	// (--proxy-log-level). Empty leaves the proxy binary's own default, info.
	ProxyLogLevel string
	// MirrorMaxInFlight is the per-filter mirror dispatch limit rendered onto
	// per-Gateway data planes (--mirror-max-in-flight). Zero leaves the proxy
	// binary's own default.
	MirrorMaxInFlight int
	// ProxyConfigAPIPort is the config-API port per-Gateway data planes are
	// rendered with and pushed to (--proxy-config-api-port). Zero leaves the
	// proxy binary's own 8081.
	ProxyConfigAPIPort int32
	// ProxyAllowXOriginalHost renders per-Gateway data planes that trust the
	// X-Original-Host header (--proxy-allow-x-original-host), as the chart's
	// proxy.allowXOriginalHost does for the shared plane.
	ProxyAllowXOriginalHost bool

	// ProxyTokenFromFile renders per-Gateway data planes with the connector
	// token as a mounted file named by TUNNEL_TOKEN_FILE rather than a
	// TUNNEL_TOKEN env var (--proxy-token-from-file, the chart's
	// proxy.tunnelTokenFromFile). Off by default: it needs a proxy image that
	// supports TUNNEL_TOKEN_FILE.
	ProxyTokenFromFile bool

	// HostnameOwnershipEnforce enables the controller-side layer of the
	// per-namespace hostname-ownership policy (#475): routes whose hostnames
	// fall outside their namespace's allowed suffix are rejected at binding
	// time and never programmed. Independent of (and in addition to) the CEL
	// ValidatingAdmissionPolicy the chart can install — defence in depth.
	HostnameOwnershipEnforce bool

	// HostnameOwnershipLabelKey is the namespace label carrying the allowed
	// hostname suffix. Must match the admission policy's labelKey.
	HostnameOwnershipLabelKey string

	// HostnameOwnershipNamespaceSelector scopes which namespaces are policed
	// (kubectl label-selector syntax; empty = all namespaces, fail-closed
	// everywhere). Must match the admission policy binding's namespaceSelector.
	HostnameOwnershipNamespaceSelector string

	// MonitoringNamespaceSelector (kubectl label-selector syntax; empty =
	// the controller pod only) additionally admits the per-Gateway proxy's
	// config-API port — which also serves /metrics — in the rendered
	// NetworkPolicy, so Prometheus in the matching namespaces can scrape.
	MonitoringNamespaceSelector string
	// ControllerPodSelector (kubectl label-selector syntax; empty = admit the
	// whole controller namespace) identifies this controller's own pods, so the
	// rendered per-Gateway NetworkPolicy can name the config pusher instead of
	// every pod sharing its namespace.
	ControllerPodSelector string

	// RenderNetworkPolicy gates whether the controller renders the per-Gateway
	// config-API NetworkPolicy. Wired from the chart's proxy.networkPolicy.enabled
	// (default true). Set false on strict CNIs where the node-sourced kubelet
	// probes cannot match the policy's namespaceSelector ingress rule — the
	// documented escape hatch then applies to per-Gateway planes, not only the
	// shared proxy.
	RenderNetworkPolicy bool

	// CloudflareIPRanges (CIDRs) are the edge peers of the restricted egress
	// policy rendered for the dedicated planes of a class that sets
	// restrictPerGatewayEgress. The chart wires its networkPolicy.cloudflareIpRanges.
	CloudflareIPRanges []string

	// SharedProxyEgressRestricted reports that the shared proxy runs with
	// restricted egress. The chart wires proxy.networkPolicy.enabled AND
	// proxy.networkPolicy.egressRestricted.
	SharedProxyEgressRestricted bool

	// ProxyImage is the container image for per-Gateway rendered proxy
	// Deployments (GatewayConfig data planes). The chart wires it to the
	// release's proxy image; GatewayConfig.spec.image overrides per Gateway.
	ProxyImage string

	// ProxyTokenSecret identifies the Secret holding the tunnel token used by
	// the proxy. Format: "<namespace>/<name>". When set, the controller
	// watches the named Secret and patches the proxy Deployment's pod
	// template with a revision annotation on every change, causing
	// Kubernetes to roll the pods so cloudflared picks up the rotated
	// credential. Issue #114.
	//
	// Empty value disables the watcher entirely -- safe default for setups
	// that don't rotate the token, and for `helm template` rendering
	// without a real Secret.
	ProxyTokenSecret string

	// ProxyDeploymentLabel selects the proxy Deployment(s) to roll on
	// tunnel-token Secret change. Format: "key=value". When unset, the
	// SecretReconciler falls back to the chart's standard proxy label set
	// (`app.kubernetes.io/component=proxy`) within ProxyTokenSecret's
	// namespace.
	ProxyDeploymentLabel string

	// ProxyDeploymentName, when set, restricts the token-rotation roll to
	// the one Deployment of that name within the label matches. The chart
	// passes its own proxy's name when perGatewayDataPlanes.enabled=false:
	// the label alone matches every release's proxy sharing the namespace,
	// and under that mode's namespace-scoped RBAC patching another release's
	// is Forbidden. Empty keeps label-only selection, the chart default and
	// hand-built installs.
	ProxyDeploymentName string

	// Tracing enables OpenTelemetry instrumentation of the controller's
	// outbound HTTP clients (Cloudflare API + proxy config push). The global
	// TracerProvider is installed by the binary entrypoint; this flag only
	// gates whether those clients wrap their transports with otelhttp.
	Tracing bool

	// DisablePerGatewayDataPlanes turns off per-Gateway dedicated data planes
	// for the whole installation (--per-gateway-data-planes=false, wired from
	// the chart's perGatewayDataPlanes.enabled=false). The infra reconciler is
	// not registered — its informers would need list/watch the slimmed-down
	// RBAC no longer grants — and a Gateway requesting a dedicated plane is
	// refused with Accepted=False/PerGatewayDataPlanesDisabled; its routes are
	// served from no partition. The zero value keeps today's behaviour.
	DisablePerGatewayDataPlanes bool

	// SecretNamespaces, when non-empty, restricts the manager cache's Secret
	// informers to exactly these namespaces (the controller's own namespace is
	// always included). Wired from --secret-namespaces by the chart when
	// per-Gateway planes are off, matching the namespaced Roles it then
	// installs in place of the cluster-wide Secret grant: the release
	// namespace plus the explicitly listed ones (Cloudflare credentials,
	// listener certificateRefs and the Gateway backend client certificate,
	// spec.tls.backend.clientCertificateRef). A Secret read
	// outside the list fails closed. Empty keeps the cluster-wide cache.
	SecretNamespaces []string
}

// Run initializes and starts the controller manager with the provided configuration.
// It sets up the config resolver, creates Gateway and HTTPRoute controllers,
// and blocks until the context is cancelled or an error occurs.
//
// The function performs the following steps:
//  1. Fails fast when ProxyEndpoints is empty (v3 requires a configured L7 proxy data plane)
//  2. Initializes controller-runtime manager with metrics and health endpoints
//  3. Registers GatewayClassConfig CRD scheme
//  4. Resolves the shared-proxy config-API auth token (resolveProxyAuthToken),
//     before any reconciler wiring, so the window where proxy pods wait on a
//     Secret only this step creates stays as short as possible
//  5. Creates ConfigResolver for reading GatewayClassConfig
//  6. Sets up Gateway/HTTPRoute/GRPCRoute/GatewayClassConfig reconcilers with watches
//  7. Wires the ProxySyncer that pushes HTTPRoute config to the proxy data plane
//  8. Starts the manager and blocks until shutdown
//
//nolint:funlen,gocyclo,cyclop,maintidx // controller setup requires multiple sequential reconciler wires
func Run(ctx context.Context, cfg *Config) error {
	logger := log.FromContext(ctx).WithName("manager")
	logger.Info("initializing controller manager")

	// In v3 the L7 proxy is the only data plane; without endpoints to push to,
	// the controller would silently no-op all HTTPRoutes. Fail loudly instead.
	// Use a local instead of mutating the caller's Config -- a future
	// retry-wrapper around Run shouldn't accumulate state across calls.
	proxyEndpoints := sanitiseProxyEndpoints(cfg.ProxyEndpoints)
	if len(proxyEndpoints) == 0 {
		return errors.New("--proxy-endpoints is required: v3 controller cannot run without a configured L7 proxy data plane")
	}

	proxyEndpoints = qualifyProxyEndpoints(proxyEndpoints, cfg.ClusterDomain)

	_, levelErr := logging.ParseLevel(cfg.ProxyLogLevel)
	if levelErr != nil {
		return errors.Wrap(levelErr, "--proxy-log-level")
	}

	mgrOptions := ctrl.Options{
		Metrics: server.Options{
			BindAddress: cfg.MetricsAddr,
		},
		HealthProbeBindAddress: cfg.HealthAddr,
		// Enable field validation warnings for early detection of unknown fields
		Client: client.Options{
			FieldValidation: "Warn",
		},
	}

	scopeSecretCache(&mgrOptions, cfg.SecretNamespaces, logger)

	applyLeaderElection(&mgrOptions, cfg, logger)

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), mgrOptions)
	if err != nil {
		return errors.Wrap(err, "failed to create manager")
	}

	if err := installSchemes(mgr); err != nil {
		return err
	}

	// Resolve the shared-proxy config-API auth token as the very first
	// Kubernetes-touching step, before any reconciler wiring: the chart
	// applies the controller and proxy Deployments in the same helm
	// operation, so the sooner this runs, the smaller the window where the
	// proxy pods sit in CreateContainerConfigError waiting on a Secret only
	// this call creates. A local override, not a mutation of the caller's
	// *cfg -- see the proxyEndpoints comment below for why Run must not
	// accumulate state onto the caller's Config.
	resolvedCfg, err := resolveProxyAuthToken(ctx, mgr, cfg)
	if err != nil {
		return err
	}

	cfg = resolvedCfg

	configTLS, err := resolveConfigTLS(ctx, mgr, cfg, proxyEndpoints)
	if err != nil {
		return err
	}

	logInstalledSchemaGaps(ctx, mgr.GetAPIReader(), logger)

	clusterTrustBundlesServed, err := detectClusterTrustBundles(mgr, logger)
	if err != nil {
		return err
	}

	// Create metrics collector and register with controller-runtime
	metricsCollector := cfmetrics.NewCollector(ctrlMetrics.Registry)

	// Determine default namespace for secret lookups
	defaultNamespace := getControllerNamespace()

	deps := newInfraDeps(cfg, logger, mgr.GetClient(), defaultNamespace, metricsCollector)
	configResolver := deps.resolver

	// Create base logger for component injection
	// Uses slog.Default() which can be configured with TraceHandler at startup
	baseLogger := slog.Default()

	// Shared per-Gateway merge-view cache (issue #332). One instance threaded
	// through every reconciler/syncer that needs the ListenerSet merge view so
	// a burst of reconciles from one event reuses a single computation.
	viewStore := newMergeViewStore()

	var ownershipPolicy *hostnameownership.Policy
	if cfg.HostnameOwnershipEnforce {
		if ownershipPolicy, err = newHostnameOwnershipPolicy(cfg, logger); err != nil {
			return err
		}
	}

	viewStore.policy = ownershipPolicy

	gatewayReconciler := &GatewayReconciler{
		Client:                   mgr.GetClient(),
		Scheme:                   mgr.GetScheme(),
		ControllerName:           cfg.ControllerName,
		ConfigResolver:           configResolver,
		ProxyImage:               cfg.ProxyImage,
		ViewStore:                viewStore,
		HostnameOwnership:        ownershipPolicy,
		Recorder:                 mgr.GetEventRecorder("gateway-controller"),
		PerGatewayPlanesDisabled: cfg.DisablePerGatewayDataPlanes,
	}

	if err := gatewayReconciler.SetupWithManager(mgr); err != nil {
		return errors.Wrap(err, "failed to setup gateway controller")
	}

	deps.scheme = mgr.GetScheme()
	deps.recorder = mgr.GetEventRecorder("gateway-infra-controller")

	if configTLS != nil {
		deps.configAuthority = configTLS.authority
	}

	gatewayInfraReconciler, err := setupGatewayInfraReconciler(mgr, cfg, &deps)
	if err != nil {
		return err
	}

	if gatewayInfraReconciler == nil {
		logger.Info("per-Gateway data planes disabled; Gateways requesting one are refused")

		// A plane rendered BEFORE the feature was disabled cannot be torn
		// down any more and keeps serving its last-pushed routes — the
		// operator must hear about each one (see addLeftoverPlaneWarning).
		if err := addLeftoverPlaneWarning(mgr, cfg.ControllerName); err != nil {
			return err
		}
	}

	// Create shared route syncer for unified HTTP and GRPC route synchronization
	routeSyncer := NewRouteSyncer(
		mgr.GetClient(),
		mgr.GetScheme(),
		cfg.ClusterDomain,
		cfg.ControllerName,
		configResolver,
		metricsCollector,
		baseLogger,
	)
	routeSyncer.ViewStore = viewStore
	routeSyncer.Recorder = mgr.GetEventRecorder("route-syncer")
	routeSyncer.ProxyConfigAPIPort = cfg.ProxyConfigAPIPort
	routeSyncer.PerGatewayPlanesDisabled = cfg.DisablePerGatewayDataPlanes

	routeSyncer.HostnameOwnership = ownershipPolicy

	// Create proxy syncer for L7 proxy config push (mandatory in v3)
	proxySyncer := initProxySyncer(cfg, proxyEndpoints, configTLS, clusterTrustBundlesServed, mgr.GetClient(), baseLogger, logger)
	proxySyncer.ViewStore = viewStore
	proxySyncer.HostnameOwnership = ownershipPolicy

	if err := addSharedLeafIssuer(mgr, configTLS, baseLogger); err != nil {
		return err
	}

	httpRouteReconciler := &HTTPRouteReconciler{
		Client:         mgr.GetClient(),
		Scheme:         mgr.GetScheme(),
		ControllerName: cfg.ControllerName,
		RouteSyncer:    routeSyncer,
		ProxySyncer:    proxySyncer,
		ProxyEndpoints: proxyEndpoints,
		Recorder:       mgr.GetEventRecorder("httproute-controller"),
		ViewStore:      viewStore,

		ClusterTrustBundlesServed: clusterTrustBundlesServed,
	}

	// A newly-rendered per-Gateway data plane needs an initial config push to
	// pass /readyz (config version > 0), just as the shared plane gets one
	// from the startup sync. Route reconciles are route-event-driven, so a
	// data plane with no routes would never be synced — wire the infra
	// reconciler to run a full route sync (cache + push to every partition)
	// when it creates or changes a data plane. The retrier, shared with the
	// endpoint reconciler's cold start, runs such a sync again while it fails
	// or asks for a requeue.
	routeSyncRetrier := newRouteSyncRetrier(httpRouteReconciler.syncAndUpdateStatus, apiErrorRequeueDelay)
	if err := mgr.Add(routeSyncRetrier); err != nil {
		return errors.Wrap(err, "failed to add route sync retrier")
	}

	routeSync := routeSyncRetrier.Sync
	if gatewayInfraReconciler != nil {
		gatewayInfraReconciler.TriggerRouteSync = routeSync
	}

	if err := httpRouteReconciler.SetupWithManager(mgr); err != nil {
		return errors.Wrap(err, "failed to setup httproute controller")
	}

	grpcRouteReconciler := &GRPCRouteReconciler{
		Client:         mgr.GetClient(),
		Scheme:         mgr.GetScheme(),
		ControllerName: cfg.ControllerName,
		RouteSyncer:    routeSyncer,
		ProxySyncer:    proxySyncer,
		ProxyEndpoints: proxyEndpoints,
		TunnelProtocol: cfg.TunnelProtocol,
		Recorder:       mgr.GetEventRecorder("grpcroute-controller"),
		ViewStore:      viewStore,

		ClusterTrustBundlesServed: clusterTrustBundlesServed,
	}

	if err := grpcRouteReconciler.SetupWithManager(mgr); err != nil {
		return errors.Wrap(err, "failed to setup grpcroute controller")
	}

	if err := setupListenerSetReconciler(mgr, cfg.ControllerName, viewStore, ownershipPolicy); err != nil {
		return err
	}

	// Setup GatewayClassConfig controller for status updates
	configReconciler := &GatewayClassConfigReconciler{
		Client:           mgr.GetClient(),
		Scheme:           mgr.GetScheme(),
		DefaultNamespace: defaultNamespace,
	}

	if err := configReconciler.SetupWithManager(mgr); err != nil {
		return errors.Wrap(err, "failed to setup gatewayclassconfig controller")
	}

	if err := setupProxyEndpointReconciler(mgr, proxySyncer, proxyEndpoints, routeSync); err != nil {
		return err
	}

	if err := setupProxySecretReconciler(mgr, cfg.ProxyTokenSecret, cfg.ProxyDeploymentLabel, cfg.ProxyDeploymentName); err != nil {
		return err
	}

	if err := setupStatusReconcilers(mgr, cfg.ControllerName, clusterTrustBundlesServed); err != nil {
		return err
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return errors.Wrap(err, "failed to set up health check")
	}

	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return errors.Wrap(err, "failed to set up ready check")
	}

	logger.Info("starting manager")

	if err := mgr.Start(ctx); err != nil {
		return errors.Wrap(err, "failed to start manager")
	}

	return nil
}

// applyLeaderElection turns leader election on when the config asks for it.
// LeaderElectionReleaseOnCancel stays off: client-go runs that release
// before it reports a lost lease, so a leader cut off from the API server
// would learn of the loss only after its lease had expired for everyone
// else, and keep reconciling meanwhile.
func applyLeaderElection(options *ctrl.Options, cfg *Config, logger logr.Logger) {
	if !cfg.LeaderElect {
		return
	}

	options.LeaderElection = true
	options.LeaderElectionID = cfg.LeaderElectName
	options.LeaderElectionNamespace = cfg.LeaderElectNS

	logger.Info("leader election enabled",
		"id", cfg.LeaderElectName,
		"namespace", cfg.LeaderElectNS,
	)
}

// newHostnameOwnershipPolicy compiles the hostname-ownership policy. A
// malformed policy fails the start instead of running with enforcement off.
func newHostnameOwnershipPolicy(cfg *Config, logger logr.Logger) (*hostnameownership.Policy, error) {
	policy, err := hostnameownership.New(cfg.HostnameOwnershipLabelKey, cfg.HostnameOwnershipNamespaceSelector)
	if err != nil {
		return nil, errors.Wrap(err, "failed to compile hostname-ownership policy")
	}

	logger.Info("hostname-ownership enforcement enabled",
		"labelKey", cfg.HostnameOwnershipLabelKey,
		"namespaceSelector", cfg.HostnameOwnershipNamespaceSelector)

	return policy, nil
}

// setupListenerSetReconciler wires the ListenerSet controller. Extracted
// from Run so the per-reconciler setup chain in Run stays under the
// cyclomatic-complexity gate.
func setupListenerSetReconciler(
	mgr ctrl.Manager,
	controllerName string,
	viewStore *mergeViewStore,
	ownershipPolicy *hostnameownership.Policy,
) error {
	reconciler := &ListenerSetReconciler{
		Client:            mgr.GetClient(),
		Scheme:            mgr.GetScheme(),
		ControllerName:    controllerName,
		ViewStore:         viewStore,
		HostnameOwnership: ownershipPolicy,
	}

	if err := reconciler.SetupWithManager(mgr); err != nil {
		return errors.Wrap(err, "failed to setup listenerset controller")
	}

	return nil
}

// setupProxySecretReconciler wires the tunnel-token Secret watcher that
// patches the proxy Deployment's pod template on Secret change so
// Kubernetes natively rolls the pods (issue #114). When
// proxyTokenSecret is empty the watcher is skipped entirely -- the
// controller starts and runs without it, matching the behaviour of
// clusters that don't rotate the token at runtime.
//
// Extracted from Run to keep the per-reconciler setup chain in Run
// under the cyclomatic-complexity gate.
func setupProxySecretReconciler(mgr ctrl.Manager, proxyTokenSecret, proxyDeploymentLabel, proxyDeploymentName string) error {
	if strings.TrimSpace(proxyTokenSecret) == "" {
		return nil
	}

	reconciler, err := NewProxySecretReconciler(mgr.GetClient(), proxyTokenSecret, proxyDeploymentLabel)
	if err != nil {
		return errors.Wrap(err, "failed to construct proxy secret reconciler")
	}

	reconciler.DeploymentName = strings.TrimSpace(proxyDeploymentName)

	if err := reconciler.SetupWithManager(mgr); err != nil {
		return errors.Wrap(err, "failed to setup proxy secret reconciler")
	}

	return nil
}

// setupProxyEndpointReconciler wires the EndpointSlice watcher that
// re-pushes the cached proxy config whenever a new proxy pod joins (or
// an old one leaves) the headless Service's endpoints. Without this, a
// pod that becomes Ready BETWEEN HTTPRoute reconciles stays at
// /readyz == 503 until the next HTTPRoute change. Issue #293.
//
// Extracted from Run so the per-reconciler setup chain in Run stays
// under the cyclomatic-complexity gate.
func setupProxyEndpointReconciler(
	mgr ctrl.Manager, proxySyncer *ProxySyncer, proxyEndpoints []string, routeSync func(context.Context) (ctrl.Result, error),
) error {
	reconciler := &ProxyEndpointReconciler{
		Client:           mgr.GetClient(),
		ProxySyncer:      proxySyncer,
		ProxyEndpoints:   proxyEndpoints,
		TriggerRouteSync: routeSync,
	}

	if err := reconciler.SetupWithManager(mgr); err != nil {
		return errors.Wrap(err, "failed to setup proxy endpoint reconciler")
	}

	return nil
}

// detectClusterTrustBundles decides once, at startup, whether BackendTLSPolicy
// CA references to a ClusterTrustBundle can resolve. A discovery failure stops
// the start, so the pod restarts and asks again instead of running without the
// feature until its next restart.
func detectClusterTrustBundles(mgr ctrl.Manager, logger logr.Logger) (bool, error) {
	served, err := clusterTrustBundleServed(mgr.GetRESTMapper())
	if err != nil {
		return false, err
	}

	if served {
		logger.Info("ClusterTrustBundle API certificates.k8s.io/v1 is served: BackendTLSPolicy may reference ClusterTrustBundles")
	} else {
		logger.Info("ClusterTrustBundle API certificates.k8s.io/v1 is not served: BackendTLSPolicy references " +
			"to ClusterTrustBundles stay unresolved until the controller restarts on a cluster that serves it")
	}

	return served, nil
}

// initProxySyncer creates a ProxySyncer. Starting v3 the L7 proxy is the
// mandatory data plane, so the sanitised proxyEndpoints list MUST be
// non-empty; callers validate that up-front and fail the controller
// bootstrap otherwise. proxyEndpoints is the sanitised slice (not the
// raw cfg.ProxyEndpoints) so the startup log reflects what the syncer
// will actually push to, not what the operator typed in.
func initProxySyncer(
	cfg *Config,
	proxyEndpoints []string,
	configTLS *configTLSSetup,
	clusterTrustBundlesServed bool,
	k8sClient client.Client,
	baseLogger *slog.Logger,
	logger logr.Logger,
) *ProxySyncer {
	logger.Info("proxy syncer enabled", "endpoints", proxyEndpoints)

	var syncerOpts []ProxySyncerOption
	if cfg.Tracing {
		syncerOpts = append(syncerOpts, WithSyncerTracing())
	}

	if configTLS != nil {
		syncerOpts = append(syncerOpts, WithConfigAPIAuthority(configTLS.authority))
	}

	if clusterTrustBundlesServed {
		syncerOpts = append(syncerOpts, WithClusterTrustBundles())
	}

	return NewProxySyncer(
		cfg.ClusterDomain,
		cfg.ProxyAuthToken,
		cfg.ControllerName,
		k8sClient,
		baseLogger,
		syncerOpts...,
	)
}

// sanitiseProxyEndpoints splits every entry on commas, trims whitespace and
// drops empty pieces. The comma split is what makes CF_PROXY_ENDPOINTS=a,b
// work: an environment variable has no list syntax, and viper's
// GetStringSlice hands it over as one element. Callers pass the result
// through a `len(...) == 0` check to reject malformed `--proxy-endpoints=` /
// `--proxy-endpoints=,` shapes that would otherwise survive a raw len() guard.
func sanitiseProxyEndpoints(endpoints []string) []string {
	out := make([]string, 0, len(endpoints))

	for _, entry := range endpoints {
		for ep := range strings.SplitSeq(entry, ",") {
			if trimmed := strings.TrimSpace(ep); trimmed != "" {
				out = append(out, trimmed)
			}
		}
	}

	return out
}

// qualifyProxyEndpoints appends the resolved cluster domain to any endpoint
// whose host ends in ".svc", which is how the chart passes the shared plane's
// headless Service. The per-Gateway endpoints are built from the same domain
// (render.ConfigEndpointURL), so both come from one resolution. Hosts that
// are already qualified, short names and IPs are returned unchanged.
func qualifyProxyEndpoints(endpoints []string, clusterDomain string) []string {
	out := make([]string, 0, len(endpoints))

	for _, endpoint := range endpoints {
		parsed, err := url.Parse(endpoint)
		if clusterDomain == "" || err != nil || !strings.HasSuffix(parsed.Hostname(), ".svc") {
			out = append(out, endpoint)

			continue
		}

		host := parsed.Hostname() + "." + clusterDomain
		if port := parsed.Port(); port != "" {
			host = net.JoinHostPort(host, port)
		}

		parsed.Host = host
		out = append(out, parsed.String())
	}

	return out
}

type infraDeps struct {
	client           client.Client
	scheme           *runtime.Scheme
	recorder         events.EventRecorder
	resolver         *config.Resolver
	namespace        string
	cloudflareRanges []netip.Prefix
	configAuthority  *configtls.Authority
}

// newInfraDeps builds the config resolver and the part of the infra
// reconciler's dependencies that comes from the controller's flags. It is
// kept out of Run so a test can check that the per-Gateway egress flags reach
// both.
func newInfraDeps(
	cfg *Config,
	logger logr.Logger,
	kube client.Client,
	namespace string,
	metricsCollector cfmetrics.Collector,
) infraDeps {
	cloudflareRanges, egressProblem := perGatewayEgressSetup(logger, cfg.RenderNetworkPolicy, cfg.CloudflareIPRanges)

	resolverOpts := []config.ResolverOption{config.WithPerGatewayEgressProblem(egressProblem)}
	if cfg.Tracing {
		resolverOpts = append(resolverOpts, config.WithCloudflareTracing())
	}

	return infraDeps{
		client:           kube,
		resolver:         config.NewResolver(kube, namespace, metricsCollector, resolverOpts...),
		namespace:        namespace,
		cloudflareRanges: cloudflareRanges,
	}
}

// newGatewayInfraReconciler is kept out of Run so a test can check the
// reconciler's wiring without a manager.
func newGatewayInfraReconciler(cfg *Config, deps *infraDeps) (*GatewayInfraReconciler, error) {
	controllerPodSelector, err := parseLabelSelector(cfg.ControllerPodSelector)
	if err != nil {
		return nil, errors.Wrap(err, "invalid --controller-pod-selector")
	}

	monitoringSelector, err := parseLabelSelector(cfg.MonitoringNamespaceSelector)
	if err != nil {
		return nil, errors.Wrap(err, "invalid --monitoring-namespace-selector")
	}

	reconciler := &GatewayInfraReconciler{
		Client:         deps.client,
		Scheme:         deps.scheme,
		ControllerName: cfg.ControllerName,
		ConfigResolver: deps.resolver,
		Recorder:       deps.recorder,
		RenderDefaults: render.Defaults{
			ProxyImage:         cfg.ProxyImage,
			TunnelProtocol:     cfg.TunnelProtocol,
			WSIdleTimeout:      cfg.WSIdleTimeout,
			LogLevel:           cfg.ProxyLogLevel,
			MirrorMaxInFlight:  cfg.MirrorMaxInFlight,
			ConfigAPIPort:      cfg.ProxyConfigAPIPort,
			AllowXOriginalHost: cfg.ProxyAllowXOriginalHost,
			TokenFromFile:      cfg.ProxyTokenFromFile,
		},
		ControllerNamespace:         deps.namespace,
		MonitoringNamespaceSelector: monitoringSelector,
		ControllerPodSelector:       controllerPodSelector,
		RenderNetworkPolicy:         cfg.RenderNetworkPolicy,
		CloudflareIPRanges:          deps.cloudflareRanges,
		ClusterDomain:               cfg.ClusterDomain,
		ConfigAuthority:             deps.configAuthority,
	}

	if cfg.SharedProxyEgressRestricted {
		reconciler.EgressAdvisory = &EgressAdvisory{}
	}

	return reconciler, nil
}

// perGatewayEgressSetup turns --cloudflare-ip-ranges into the ranges the
// restricted egress policy is rendered with and the reason, if any, this
// controller cannot render it. It never fails the start: the ranges matter
// only to a class that sets restrictPerGatewayEgress, so an unusable list is
// logged once and refuses those classes alone.
func perGatewayEgressSetup(logger logr.Logger, renderNetworkPolicy bool, entries []string) ([]netip.Prefix, string) {
	ranges, err := parseCloudflareIPRanges(entries)
	if err != nil {
		logger.Error(err, "--cloudflare-ip-ranges is unusable; GatewayClasses that set restrictPerGatewayEgress "+
			"have their dedicated data planes refused until it is fixed")
	}

	return ranges, perGatewayEgressProblem(renderNetworkPolicy, ranges, err != nil)
}

// parseCloudflareIPRanges parses the --cloudflare-ip-ranges CIDRs, clearing
// host bits. An entry that is not a CIDR makes the whole list unusable:
// dropping it would cut the planes off from part of the edge.
func parseCloudflareIPRanges(ranges []string) ([]netip.Prefix, error) {
	var prefixes []netip.Prefix

	for _, entry := range ranges {
		prefix, err := netip.ParsePrefix(strings.TrimSpace(entry))
		if err != nil {
			return nil, errors.Wrapf(err, "parsing Cloudflare IP range %q", entry)
		}

		prefixes = append(prefixes, prefix.Masked())
	}

	return prefixes, nil
}

// perGatewayEgressProblem says why a class asking for restricted per-Gateway
// egress cannot be served by this controller, or returns "" when it can.
func perGatewayEgressProblem(renderNetworkPolicy bool, ranges []netip.Prefix, rangesUnparsable bool) string {
	switch {
	case !renderNetworkPolicy:
		return "the controller runs with --render-network-policy=false"
	case rangesUnparsable:
		return "the controller has an unparsable --cloudflare-ip-ranges"
	case len(ranges) == 0:
		return "the controller has no --cloudflare-ip-ranges"
	}

	return ""
}

// parseLabelSelector parses a kubectl label-selector string into a
// structured *metav1.LabelSelector. An empty string yields nil — "no selector"
// is a meaningful value (e.g. the monitoring allowance defaults to none).
func parseLabelSelector(selectorStr string) (*metav1.LabelSelector, error) {
	if strings.TrimSpace(selectorStr) == "" {
		//nolint:nilnil // nil selector is the meaningful "none configured" result
		return nil, nil
	}

	selector, err := metav1.ParseToLabelSelector(selectorStr)
	if err != nil {
		return nil, errors.Wrap(err, "parsing label selector")
	}

	return selector, nil
}

// setupGatewayInfraReconciler registers the per-Gateway data-plane reconciler
// (#479): a dedicated proxy Deployment + config Service (+ optional HPA) per
// Gateway carrying infrastructure.parametersRef. Status stays with
// GatewayReconciler. Returns nil (and registers nothing) when the
// installation disables the feature: the chart then grants none of
// the write RBAC the renders need, and the reconciler's HPA informer would
// need a list/watch the slimmed-down ClusterRole no longer carries —
// GatewayReconciler refuses opted-in Gateways with a clear condition instead.
func setupGatewayInfraReconciler(mgr ctrl.Manager, cfg *Config, deps *infraDeps) (*GatewayInfraReconciler, error) {
	// Built before the disabled check so that its flags are validated either
	// way: a selector that does not parse would otherwise pass unnoticed until
	// the day dedicated data planes are switched back on.
	gatewayInfraReconciler, err := newGatewayInfraReconciler(cfg, deps)
	if err != nil {
		return nil, err
	}

	if cfg.DisablePerGatewayDataPlanes {
		return nil, nil //nolint:nilnil // nil reconciler IS the disabled outcome, not an error
	}

	if err := gatewayInfraReconciler.SetupWithManager(mgr); err != nil {
		return nil, errors.Wrap(err, "failed to setup gateway infra controller")
	}

	return gatewayInfraReconciler, nil
}

// scopeSecretCache scopes the manager's Secret cache to the configured
// namespaces; an empty list leaves options untouched. With per-Gateway planes
// off, the chart grants Secret reads through namespaced Roles instead of a
// cluster-wide rule, and the informers must match — a cluster-wide Secret
// watch would be Forbidden at runtime. A cached read outside the list fails
// closed.
func scopeSecretCache(options *ctrl.Options, configured []string, logger logr.Logger) {
	namespaces := secretCacheNamespaces(configured)
	if namespaces == nil {
		return
	}

	options.Cache = cache.Options{
		ByObject: map[client.Object]cache.ByObject{
			&corev1.Secret{}: {Namespaces: namespaces},
		},
	}
	// An out-of-scope cached read must be a deterministic NotFound-style
	// refusal of the reference, isolated to the Gateway/route that made
	// it — not the cache's plain error, which every consumer would treat
	// as transient and retry forever (see newSecretScopeClientFunc).
	options.NewClient = newSecretScopeClientFunc(namespaces)

	logger.Info("secret cache scoped to explicit namespaces",
		"namespaces", slices.Sorted(maps.Keys(namespaces)))
}

// secretCacheNamespaces builds the cache.ByObject namespace set for a scoped
// Secret cache, or nil for the cluster-wide default when no list is
// configured. The controller's own namespace is always folded in: the
// startup-critical Secrets (the generated config-API auth token, the config
// TLS CA and leaf) live there, and a list that accidentally omitted it would
// brick the controller rather than scope it.
func secretCacheNamespaces(configured []string) map[string]cache.Config {
	if len(configured) == 0 {
		return nil
	}

	namespaces := make(map[string]cache.Config, len(configured)+1)
	namespaces[getControllerNamespace()] = cache.Config{}

	// Each entry is comma-split as well: CF_SECRET_NAMESPACES=a,b reaches
	// viper's GetStringSlice as the ONE element "a,b" (env strings split on
	// whitespace, not commas), and a cache told to watch the literal
	// namespace "a,b" would never synchronise under the namespaced RBAC.
	for _, entry := range configured {
		for namespace := range strings.SplitSeq(entry, ",") {
			if trimmed := strings.TrimSpace(namespace); trimmed != "" {
				namespaces[trimmed] = cache.Config{}
			}
		}
	}

	return namespaces
}

// getControllerNamespace returns the namespace where the controller is running.
// It first checks CONTROLLER_NAMESPACE environment variable, then reads from
// the standard Kubernetes downward API file, falling back to "default".
func getControllerNamespace() string {
	// Allow override via environment variable (useful for testing)
	if ns := os.Getenv("CONTROLLER_NAMESPACE"); ns != "" {
		return ns
	}

	// Try reading from downward API
	data, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace")
	if err == nil {
		return string(data)
	}

	// Fallback to default
	return "default"
}
