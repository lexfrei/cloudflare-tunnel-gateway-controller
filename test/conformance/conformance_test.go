//go:build conformance

package conformance

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/test/internal/tunnelhost"
	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/gateway-api/conformance"
	confv1 "sigs.k8s.io/gateway-api/conformance/apis/v1"
	"sigs.k8s.io/gateway-api/conformance/tests"
	"sigs.k8s.io/gateway-api/conformance/utils/config"
	"sigs.k8s.io/gateway-api/conformance/utils/suite"
	"sigs.k8s.io/gateway-api/pkg/features"
)

func TestGatewayAPIConformance(t *testing.T) {
	// Fail fast when the edge hostname is unset: without it every request would
	// route at an empty host and the suite would only fail deep inside its poll
	// timeouts. There is no default — the deployed tunnel's hostname must be
	// supplied (hack/conformance-setup.sh threads it from .env).
	_, err := tunnelhost.Resolve(envTunnelHostname)
	if err != nil {
		t.Fatal(err)
	}

	err = selectKubeContext(t, os.Getenv("CONFORMANCE_KUBE_CONTEXT"))
	if err != nil {
		t.Fatal(err)
	}

	opts := conformance.DefaultOptions(t)

	opts.GatewayClassName = envOrDefault("CONFORMANCE_GATEWAY_CLASS", "cloudflare-tunnel")
	opts.Debug = true

	// --- Conformance profiles ---
	opts.ConformanceProfiles = []suite.ConformanceProfileName{
		suite.GatewayHTTPConformanceProfileName,
		suite.GatewayGRPCConformanceProfileName,
	}

	opts.SupportedFeatures = claimedFeatures()

	opts.ExemptFeatures = exemptFeatures()

	// --- Skip tests ---
	// Tests that fail due to Cloudflare Tunnel semantics, not missing features.
	opts.SkipTests = conformanceSkipTests()

	perGatewayPlanes, err := envBool(envPerGatewayPlanes)
	if err != nil {
		t.Fatal(err)
	}

	applyRunMode(&opts, perGatewayPlanes)

	// --- Timeouts ---
	// Increase timeouts for tunnel latency (Cloudflare edge round-trip).
	timeouts := config.DefaultTimeoutConfig()
	timeouts.RequestTimeout = 30 * time.Second
	timeouts.MaxTimeToConsistency = 90 * time.Second
	timeouts.HTTPRouteMustHaveCondition = 120 * time.Second
	timeouts.GatewayMustHaveAddress = 300 * time.Second
	timeouts.GatewayMustHaveCondition = 300 * time.Second
	timeouts.LatestObservedGenerationSet = 120 * time.Second
	timeouts.RouteMustHaveParents = 120 * time.Second
	opts.TimeoutConfig = timeouts

	// --- Custom RoundTripper ---
	// Routes requests through Cloudflare edge via HTTPS instead of plain HTTP.
	opts.RoundTripper = &TunnelRoundTripper{
		Debug:         true,
		TimeoutConfig: timeouts,
	}

	// --- Custom gRPC client ---
	// The default gRPC client dials the Gateway address directly; that
	// address is a tunnel CNAME (Cloudflare ULA, unroutable from a test
	// runner). TunnelGRPCClient routes every RPC through the edge instead,
	// mirroring TunnelRoundTripper.
	opts.GRPCClient = &TunnelGRPCClient{
		Debug:         true,
		TimeoutConfig: timeouts,
	}

	// --- Custom WebSocket dialer ---
	// The default dialer connects to the Gateway address directly (a tunnel
	// CNAME, unroutable from a test runner). TunnelWebSocketDialer routes the
	// handshake through the edge instead, mirroring TunnelRoundTripper and
	// TunnelGRPCClient (upstream gateway-api v1.6.0 injectable dialer,
	// kubernetes-sigs/gateway-api#4936 / #5003).
	opts.WebSocketDialer = &TunnelWebSocketDialer{}

	// --- Implementation metadata ---
	opts.Implementation = confv1.Implementation{
		Organization: "lexfrei",
		Project:      "cloudflare-tunnel-gateway-controller",
		URL:          "https://github.com/lexfrei/cloudflare-tunnel-gateway-controller",
		Version:      envOrDefault("CONTROLLER_VERSION", "dev"),
		Contact:      []string{"@lexfrei"},
	}

	// --- Report output ---
	if path := os.Getenv("CONFORMANCE_REPORT_OUTPUT"); path != "" {
		opts.ReportOutputPath = path
	}

	conformance.RunConformanceWithOptions(t, opts)
}

// claimedFeatures returns the features the v3 in-process L7 proxy implements
// in every run mode.
func claimedFeatures() []features.FeatureName {
	return []features.FeatureName{
		// Core
		features.SupportGateway,
		features.SupportHTTPRoute,
		features.SupportReferenceGrant,
		// GRPCRoute is served by the in-process proxy: the converter maps
		// gRPC service/method matches onto /{service}/{method} path rules and
		// forces h2c upstream. The matching conformance tests run through the
		// injected TunnelGRPCClient (opts.GRPCClient below) because the
		// default gRPC client dials the Gateway address directly, which is an
		// unroutable tunnel CNAME.
		features.SupportGRPCRoute,

		// Extended Gateway: a Hostname entry without a value is assigned the
		// tunnel CNAME. The suite's GatewayOptionalAddressValue does not
		// exercise that: its entry is an IPAddress, which this controller
		// refuses, but the suite's Applier keeps only address-pool
		// placeholders and test/fake-invalid-type entries, so the Gateway
		// arrives with no spec.addresses. (Distinct from
		// SupportGatewayStaticAddresses, exempt below: the tunnel address is
		// not user-supplied.)
		features.SupportGatewayAddressEmpty,
		// Extended Gateway: a request is answered only through routes attached
		// to the most specific listener matching its host and port.
		features.SupportGatewayHTTPListenerIsolation,
		// GatewayRouteHostnameIntersectionPrecedence is implemented but not
		// claimed; see TestHostnamePrecedenceStaysUnclaimed.
		// GatewayPort8080 and HTTPRouteParentRefPort are not claimed. Their
		// traffic tests reach plain-HTTP listeners on 8080 and 8090, which the
		// test zone redirects to HTTPS on 443 before the tunnel or does not
		// proxy at all, so they would pass only on the X-Original-Proto and
		// X-Original-Port harness headers. The e2e suite proves listener port
		// and scheme matching through the edge on HTTPS ports instead.

		// Extended HTTPRoute (Standard channel feature gates; v1 CRD fields)
		features.SupportHTTPRouteQueryParamMatching,
		features.SupportHTTPRouteMethodMatching,
		features.SupportHTTPRouteResponseHeaderModification,
		features.SupportHTTPRouteBackendRequestHeaderModification,
		features.SupportHTTPRoutePortRedirect,
		features.SupportHTTPRouteSchemeRedirect,
		features.SupportHTTPRoutePathRedirect,
		features.SupportHTTPRouteHostRewrite,
		features.SupportHTTPRoutePathRewrite,
		features.SupportHTTPRouteRequestMirror,
		features.SupportHTTPRouteRequestTimeout,
		features.SupportHTTPRouteBackendTimeout,
		features.SupportHTTPRouteBackendProtocolH2C,
		features.SupportHTTPRouteBackendProtocolWebSocket,
		features.SupportHTTPRouteRequestMultipleMirrors,
		features.SupportHTTPRouteRequestPercentageMirror,
		features.SupportHTTPRouteRetryCodes,
		features.SupportHTTPRouteRetryConnectionError,
		// BackendTLSPolicy (+ its SAN-validation and
		// GatewayBackendClientCertificate siblings) is implemented but NOT
		// claimed for conformance. Every one of its tests is gated on
		// SupportBackendTLSPolicy, whose parent "BackendTLSPolicy" test needs an
		// in-cluster HTTPS listener for the Re-encrypt case that edge-terminated
		// TLS cannot provide. Per gateway-api maintainer guidance, a feature
		// whose top-level test cannot run is not claimed even when the sibling
		// tests pass, so the whole family is left out of SupportedFeatures. The
		// feature itself works end to end; see docs/gateway-api/limitations.md.
		// Splitting the Re-encrypt case out of that parent test is open
		// upstream as kubernetes-sigs/gateway-api#5103. Claiming the family
		// would still not run BackendTLSPolicyGRPCRoute through the edge: it
		// passes a nil client to the gRPC request helpers, which then dial
		// the Gateway address directly instead of using TunnelGRPCClient.
		features.SupportHTTPRouteCORS,
		features.SupportHTTPRouteNamedRouteRule,
		// A backendRef's filters, URLRewrite included, are compiled per backend
		// and applied after weighted selection, so each backend gets its own.
		features.SupportHTTPRouteBackendURLRewrite,

		// Extended GRPCRoute (Standard channel feature gates; v1 CRD fields).
		// Runs through the injected TunnelGRPCClient, same as SupportGRPCRoute
		// above.
		features.SupportGRPCRouteNamedRouteRule,
		features.SupportGRPCRouteRequestHeaderModifier,

		// Extended HTTPRoute (Experimental channel feature gates; v1 CRD fields).
		// DestinationPortMatching is gated as Experimental in upstream but the
		// underlying ParentRef.Port field is in Standard v1 — the gate covers
		// rejecting Accepted=False/NoMatchingParent when a parentRef.port does
		// not match any Listener.Port on the referenced Gateway, which works on
		// any v1 cluster regardless of CRD channel.
		features.SupportHTTPRouteDestinationPortMatching,
		// ExternalAuth, HTTP protocol, with a forwarded body up to 64 KiB.
		// The suite's one test of the filter needs all three; see
		// TestExternalAuthFeaturesAreClaimedTogether.
		features.SupportHTTPRouteExternalAuth,
		features.SupportHTTPRouteExternalAuthHTTP,
		features.SupportHTTPRouteExternalAuthForwardBody,

		// ListenerSet is in the Gateway API Standard channel as of v1.5.0.
		// The controller watches ListenerSet resources, honours
		// spec.allowedListeners on the parent Gateway, applies the precedence
		// + conflict view (Gateway > ListenerSet by creation time > namespace/
		// name), validates TLS cert refs with a ListenerSet-scoped
		// ReferenceGrant, and accepts HTTPRoute/GRPCRoute parentRefs with
		// Kind=ListenerSet.
		features.SupportListenerSet,

		// Redirect status codes. An e2e probe through the real Cloudflare edge
		// (test/e2e: HTTPRouteRedirectSchemeProbe) confirmed the edge passes a
		// Location: http://... response through untouched for 303/307/308 — the
		// earlier "edge rewrites the redirect scheme to HTTPS" rationale was
		// never observed and does not hold. The proxy emits the correct scheme,
		// status, host, and path, so these run normally.
		features.SupportHTTPRoute303RedirectStatusCode,
		features.SupportHTTPRoute307RedirectStatusCode,
		features.SupportHTTPRoute308RedirectStatusCode,
	}
}

// exemptFeatures returns the features that don't apply to tunnel
// architecture.
func exemptFeatures() []features.FeatureName {
	return []features.FeatureName{
		// Gateway: tunnel has no static IPs. GatewayInfrastructure depends on
		// the run mode, see applyRunMode.
		features.SupportGatewayStaticAddresses,
		// The tunnel CNAME resolves to the Cloudflare edge: it can answer
		// neither the IPAddress requests GatewayAddressRoutability is defined
		// on nor Cluster's ServiceCIDR requirement (GEP-5093).
		features.SupportGatewayAddressRoutability,
		features.SupportGatewayAddressRoutabilityCluster,
		features.SupportGatewayFrontendClientCertificateValidation,
		features.SupportGatewayFrontendClientCertificateValidationInsecureFallback,
		features.SupportGatewayHTTPSListenerDetectMisdirectedRequests,
		// Implemented for BackendTLSPolicy CA refs, but BackendTLSPolicy
		// itself is not claimed (see claimedFeatures), so neither is this.
		features.SupportClusterTrustBundle,

		// Protocols not supported
		features.SupportTLSRoute,
		features.SupportTLSRouteModeTerminate,
		features.SupportTLSRouteModeMixed,
		features.SupportUDPRoute,
		features.SupportMesh,
	}
}

// envPerGatewayPlanes is set by hack/conformance-setup.sh --per-gateway-planes,
// which deploys the class with a default GatewayConfig so every suite Gateway
// gets a dedicated data plane.
const envPerGatewayPlanes = "CONFORMANCE_PER_GATEWAY_PLANES"

// perGatewayPlanesMode is the suite mode of that deployment. The report
// records it, so a GatewayInfrastructure claim names the configuration that
// earned it.
const perGatewayPlanesMode = "per-gateway-data-planes"

// applyRunMode claims GatewayInfrastructure only when every suite Gateway has
// a dedicated data plane. The shared plane renders nothing per Gateway, so
// spec.infrastructure labels and annotations have nothing to land on.
func applyRunMode(opts *suite.ConformanceOptions, perGatewayPlanes bool) {
	if !perGatewayPlanes {
		opts.ExemptFeatures = append(opts.ExemptFeatures, features.SupportGatewayInfrastructure)

		return
	}

	opts.Mode = perGatewayPlanesMode
	opts.SupportedFeatures = append(opts.SupportedFeatures, features.SupportGatewayInfrastructure)
}

func envBool(key string) (bool, error) {
	value := os.Getenv(key)
	if value == "" {
		return false, nil
	}

	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("%s=%q: %w", key, value, err)
	}

	return parsed, nil
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}

	return fallback
}

// conformanceSkipTests returns the conformance ShortNames skipped for Cloudflare
// Tunnel semantics (not missing features). Extracted so the gRPC drift guard
// below can assert coverage without provisioning a cluster.
func conformanceSkipTests() []string {
	return []string{
		// HTTPRouteMultipleGateways (v1.6.0) attaches one HTTPRoute to two
		// Gateways and asserts each Gateway's dedicated route is reachable ONLY
		// through that Gateway's own address. Both test Gateways resolve to the
		// SAME shared Cloudflare Tunnel (one GatewayClassConfig → one tunnel
		// CNAME), so their dedicated routes — same hostname, same path `/`,
		// different parent Gateway — collapse into the shared proxy's single
		// routing table where one wins by precedence: a request to Gateway A's
		// address reaches Gateway B's dedicated backend. This is a per-Gateway
		// ADDRESS isolation gap, not a hostname-matching one: both Gateways share
		// one tunnel CNAME so requests carry no per-Gateway signal on the wire.
		// Hard per-Gateway isolation requires a separate tunnel per Gateway,
		// which neither run mode provides: the per-Gateway planes run
		// registers every plane on the one test tunnel.
		"HTTPRouteMultipleGateways",
		// GRPCRouteMultipleGateways is the GRPCRoute twin of the test above
		// and fails for the same reason.
		"GRPCRouteMultipleGateways",

		// Cloudflare terminates TLS at edge — we don't control certs.
		"HTTPRouteHTTPSListener",
	}
}

// TestGRPCConformanceTestsRunThroughTunnelClient guards GRPCRoute coverage.
// The north-south GRPCRoute tests fall into two buckets that this guard pins so
// the split can't drift silently:
//
//   - runViaTunnel: run through TunnelGRPCClient (opts.GRPCClient), which dials
//     the Cloudflare edge instead of the unroutable Gateway address, and MUST
//     NOT be skipped.
//   - skippedWithReason: cannot run through the injected client and stay in
//     conformanceSkipTests with a documented reason.
//
// Every SupportGRPCRoute test that some run mode runs must appear in exactly
// one bucket; a test gated on a feature no mode claims never runs. A
// gateway-api bump that adds a runnable gRPC test trips this guard and forces a
// conscious decision instead of silently running — or hanging — in the
// mandatory pre-merge run.
func TestGRPCConformanceTestsRunThroughTunnelClient(t *testing.T) {
	t.Parallel()

	skipped := sets.New(conformanceSkipTests()...)

	runViaTunnel := sets.New(
		"GRPCExactMethodMatching",
		"GRPCRouteHeaderMatching",
		"GRPCRouteNamedRule",
		"GRPCRouteListenerHostnameMatching",
		// GRPCRouteWeight: as of gateway-api v1.6.0 (upstream #4937/#5004) the
		// distribution sampler routes through the injectable suite.GRPCClient
		// instead of constructing its own grpc.DefaultClient, so TunnelGRPCClient
		// now covers it like the other north-south GRPCRoute tests.
		"GRPCRouteWeight",
		// The suite compares only status, method, namespace and backend, so
		// the x-original-host metadata TunnelGRPCClient adds cannot fail it.
		"GRPCRouteRequestHeaderModifier",
	)
	skippedWithReason := sets.New(
		// Same per-Gateway address isolation gap as HTTPRouteMultipleGateways,
		// see conformanceSkipTests.
		"GRPCRouteMultipleGateways",
	)

	grpcChecked := 0

	for _, ct := range tests.ConformanceTests {
		if !slices.Contains(ct.Features, features.SupportGRPCRoute) {
			continue
		}

		// A test carrying a feature no run mode claims never runs (Mesh,
		// BackendTLSPolicy, ...), so it needs no bucket.
		if !runsInSomeMode(ct) {
			continue
		}

		grpcChecked++

		assert.Truef(t, runViaTunnel.Has(ct.ShortName) || skippedWithReason.Has(ct.ShortName),
			"GRPCRoute conformance test %q exercises SupportGRPCRoute but is in neither bucket; either confirm "+
				"TunnelGRPCClient routes it (add to runViaTunnel) or skip it with a documented reason "+
				"(add to skippedWithReason and conformanceSkipTests).",
			ct.ShortName)

		if runViaTunnel.Has(ct.ShortName) {
			assert.Falsef(t, skipped.Has(ct.ShortName),
				"GRPCRoute conformance test %q must run through TunnelGRPCClient (opts.GRPCClient), not be skipped.",
				ct.ShortName)
		}

		if skippedWithReason.Has(ct.ShortName) {
			assert.Truef(t, skipped.Has(ct.ShortName),
				"GRPCRoute conformance test %q is recorded as un-runnable but is not in conformanceSkipTests().",
				ct.ShortName)
		}
	}

	// Guard against a vacuous pass: if the vendored suite ever stops tagging
	// gRPC tests with SupportGRPCRoute, the loop above would assert nothing.
	assert.Positive(t, grpcChecked, "expected at least one SupportGRPCRoute conformance test in the vendored suite")
}

// TestRoutabilityFeaturesStayExempt pins the two address-routability
// features as exempt: a tunnel's only address is a hostname on the Cloudflare
// edge, so it can neither answer an IPAddress request nor be a ClusterIP.
func TestRoutabilityFeaturesStayExempt(t *testing.T) {
	t.Parallel()

	claimed := sets.New(claimedFeatures()...)
	exempt := sets.New(exemptFeatures()...)

	for _, feature := range []features.FeatureName{
		features.SupportGatewayAddressRoutability, features.SupportGatewayAddressRoutabilityCluster,
	} {
		assert.Falsef(t, claimed.Has(feature), "%s must not be claimed", feature)
		assert.Truef(t, exempt.Has(feature), "%s must be exempt; see docs/gateway-api/limitations.md", feature)
	}
}

// TestPortFeaturesStayUnclaimed pins two features whose tests pass only on
// harness headers: plain HTTP on 8080 and 8090 never reaches the tunnel on
// the test zone, which has Always Use HTTPS on, and 8090 is not an edge port.
func TestPortFeaturesStayUnclaimed(t *testing.T) {
	t.Parallel()

	claimed := sets.New(claimedFeatures()...)

	for _, feature := range []features.FeatureName{features.SupportGatewayPort8080, features.SupportHTTPRouteParentRefPort} {
		assert.Falsef(t, claimed.Has(feature),
			"%s passes only on X-Original-Proto / X-Original-Port, not through the edge; "+
				"see docs/gateway-api/limitations.md \"Listener ports and schemes\" before claiming it", feature)
	}
}

// TestHostnamePrecedenceStaysUnclaimed pins a feature whose tests cannot
// pass on a tunnel shared by several Gateways. They create Gateways whose
// listeners are not distinct from each other and send the same Host to each
// Gateway's address. Every Gateway of a run reports the same tunnel address
// and a request carries nothing that names a Gateway, so the routes of all
// of them compete for it. The feature is replayed one Gateway per case in
// internal/controller/proxy_syncer_same_hostname_intersection_test.go.
func TestHostnamePrecedenceStaysUnclaimed(t *testing.T) {
	t.Parallel()

	for _, perGatewayPlanes := range []bool{false, true} {
		opts := suite.ConformanceOptions{SupportedFeatures: claimedFeatures()}
		applyRunMode(&opts, perGatewayPlanes)

		assert.NotContainsf(t, opts.SupportedFeatures, features.SupportGatewayRouteHostnameIntersectionPrecedence,
			"its tests need a separate address per Gateway, which no run mode gives; "+
				"see docs/gateway-api/limitations.md \"Gateways share the tunnel address\" before claiming it")
	}
}

// TestStaleSkipsStayLifted pins the conformance tests that were de-skipped
// once the v3 data plane was shown to satisfy them: exact path matching, the
// optional Gateway address value, the credentials-aware CORS subtest, and the
// 3xx redirect family (the inherited "Cloudflare edge rewrites the Location
// scheme" rationale was disproven by an empirical edge probe). Each of these
// is also documented as supported in README.md / docs/gateway-api, so this
// guard is the machine-checkable counterpart: if a future change silently
// re-adds one of these skips, this test fails and points at the doc drift.
func TestStaleSkipsStayLifted(t *testing.T) {
	t.Parallel()

	skipped := sets.New(conformanceSkipTests()...)

	lifted := []string{
		"HTTPRouteExactPathMatching",
		"GatewayOptionalAddressValue",
		"HTTPRouteCORSAllowCredentialsBehavior",
		"HTTPRoute303Redirect",
		"HTTPRoute307Redirect",
		"HTTPRoute308Redirect",
		"HTTPRouteRedirectHostAndStatus",
		"HTTPRouteRedirectPath",
		"HTTPRouteRedirectPort",
		// GRPCRoute tests now routed through TunnelGRPCClient (opts.GRPCClient).
		"GRPCExactMethodMatching",
		"GRPCRouteHeaderMatching",
		"GRPCRouteNamedRule",
		// Lifted once the proxy wildcard matcher accepted multi-label hosts (#371).
		"GRPCRouteListenerHostnameMatching",
		"HTTPRouteListenerHostnameMatching",
		// Lifted once the converter narrowed each rule's hostnames to the
		// route↔listener intersection (#587), so a Host matching no listener
		// hostname now 404s instead of being served by an attached route.
		"HTTPRouteHostnameIntersection",
		// Lifted once gateway-api v1.6.0 routed the distribution sampler
		// through the injectable suite.GRPCClient (upstream #4937/#5004).
		"GRPCRouteWeight",
		// Lifted once gateway-api v1.6.0 added an injectable suite.WebSocketDialer
		// (upstream #4936/#5003); TunnelWebSocketDialer routes the handshake
		// through the edge like TunnelRoundTripper and TunnelGRPCClient.
		"HTTPRouteBackendProtocolWebSocket",
	}

	for _, name := range lifted {
		assert.Falsef(t, skipped.Has(name),
			"%q was de-skipped because the v3 proxy satisfies it (see README.md / docs/gateway-api); "+
				"if it must be skipped again, update the docs in the same change.", name)
	}
}

// TestExternalAuthFeaturesAreClaimedTogether pins the ExternalAuth claim: the
// suite's one ExternalAuth test, HTTPRouteExternalAuthForwardBodyLimit, needs
// all three features, so they are claimed together, in every run mode, and
// that test is not skipped.
func TestExternalAuthFeaturesAreClaimedTogether(t *testing.T) {
	t.Parallel()

	for _, perGatewayPlanes := range []bool{false, true} {
		opts := suite.ConformanceOptions{SupportedFeatures: claimedFeatures()}
		applyRunMode(&opts, perGatewayPlanes)

		for _, feature := range []features.FeatureName{
			features.SupportHTTPRouteExternalAuth,
			features.SupportHTTPRouteExternalAuthHTTP,
			features.SupportHTTPRouteExternalAuthForwardBody,
		} {
			assert.Contains(t, opts.SupportedFeatures, feature)
		}
	}

	assert.NotContains(t, conformanceSkipTests(), tests.HTTPRouteExternalAuthForwardBodyLimit.ShortName)
}
