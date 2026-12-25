package controller

import (
	"context"
	"net/netip"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/api/v1alpha1"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/cfmetrics"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/config"
)

// TestRun_RequiresProxyEndpoints pins the v3 bootstrap invariant: the
// controller must fail loudly when --proxy-endpoints is empty, because the
// L7 proxy is the only data plane and a controller with no push targets
// would silently no-op every HTTPRoute reconcile. The early-return path
// in Run() exists specifically to prevent the silent-installation-with-
// broken-proxy failure mode -- if someone refactors initProxySyncer to
// re-introduce a nil-syncer fallback, this test fires before any cluster
// connection is attempted (we never reach ctrl.GetConfigOrDie).
func TestRun_RequiresProxyEndpoints(t *testing.T) {
	t.Parallel()

	err := Run(context.Background(), &Config{
		ControllerName: "test-controller",
		ProxyEndpoints: nil,
	})

	require.Error(t, err)
	assert.True(t,
		strings.Contains(err.Error(), "--proxy-endpoints is required"),
		"error should mention --proxy-endpoints requirement, got: %v", err)
}

// TestRun_RequiresProxyEndpoints_EmptySlice covers the slice-but-empty
// variant: viper.GetStringSlice can return a non-nil empty slice when the
// flag is provided without any value, and the guard uses len() rather than
// a nil check so both shapes must reject identically.
func TestRun_RequiresProxyEndpoints_EmptySlice(t *testing.T) {
	t.Parallel()

	err := Run(context.Background(), &Config{
		ControllerName: "test-controller",
		ProxyEndpoints: []string{},
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "--proxy-endpoints is required")
}

// TestRun_RequiresProxyEndpoints_BlanksOnly covers --proxy-endpoints=""
// and --proxy-endpoints=, shapes that produce slices like []string{""}
// or []string{"", ""} that would otherwise survive a raw len() guard
// but contain no real targets. The sanitise step must drop them.
func TestRun_RequiresProxyEndpoints_BlanksOnly(t *testing.T) {
	t.Parallel()

	for _, input := range [][]string{
		{""},
		{"", ""},
		{"   "},
		{"", " ", "\t"},
	} {
		err := Run(context.Background(), &Config{
			ControllerName: "test-controller",
			ProxyEndpoints: input,
		})

		require.Error(t, err, "input %v should be rejected", input)
		assert.Contains(t, err.Error(), "--proxy-endpoints is required",
			"input %v: %v", input, err)
	}
}

func TestSanitiseProxyEndpoints(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   []string
		want []string
	}{
		{"nil", nil, []string{}},
		{"empty", []string{}, []string{}},
		{"single blank", []string{""}, []string{}},
		{"multiple blanks", []string{"", "  ", "\t"}, []string{}},
		{"single valid", []string{"http://proxy:8081/config"}, []string{"http://proxy:8081/config"}},
		{"trimmed", []string{"  http://proxy:8081/config  "}, []string{"http://proxy:8081/config"}},
		{"mixed", []string{"http://p1:8081", "", "http://p2:8081", "   "}, []string{"http://p1:8081", "http://p2:8081"}},
		// viper hands CF_PROXY_ENDPOINTS=a,b over as ONE element: an env var
		// has no list syntax, and GetStringSlice splits on whitespace only.
		{"env comma joined", []string{"http://p1:8081/config,http://p2:8081/config"}, []string{"http://p1:8081/config", "http://p2:8081/config"}},
		{"env comma joined with spaces and empties", []string{" http://p1:8081 , ,http://p2:8081,"}, []string{"http://p1:8081", "http://p2:8081"}},
		{"only commas", []string{",", " , "}, []string{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, sanitiseProxyEndpoints(tt.in))
		})
	}
}

// TestQualifyProxyEndpoints pins how the chart's domain-less endpoint gets the
// cluster domain the binary resolved, so the shared plane's push URL and the
// per-Gateway ones come from one resolution instead of a chart default.
func TestQualifyProxyEndpoints(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		in     []string
		domain string
		want   []string
	}{
		{
			name:   "domain-less service name gets the resolved domain",
			in:     []string{"http://proxy-headless.cf-system.svc:8081/config"},
			domain: "cozy.local",
			want:   []string{"http://proxy-headless.cf-system.svc.cozy.local:8081/config"},
		},
		{
			name:   "no port",
			in:     []string{"http://proxy-headless.cf-system.svc/config"},
			domain: "cozy.local",
			want:   []string{"http://proxy-headless.cf-system.svc.cozy.local/config"},
		},
		{
			name:   "already qualified is left alone",
			in:     []string{"http://proxy-headless.cf-system.svc.cluster.local:8081/config"},
			domain: "cozy.local",
			want:   []string{"http://proxy-headless.cf-system.svc.cluster.local:8081/config"},
		},
		{
			name:   "short names and IPs are left alone",
			in:     []string{"http://proxy:8081/config", "http://10.0.0.1:8081/config"},
			domain: "cozy.local",
			want:   []string{"http://proxy:8081/config", "http://10.0.0.1:8081/config"},
		},
		{
			name:   "empty domain leaves the endpoint as written",
			in:     []string{"http://proxy-headless.cf-system.svc:8081/config"},
			domain: "",
			want:   []string{"http://proxy-headless.cf-system.svc:8081/config"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, qualifyProxyEndpoints(tt.in, tt.domain))
		})
	}
}

func TestGetControllerNamespace(t *testing.T) {
	// Cannot use t.Parallel() because t.Setenv() requires sequential execution.
	tests := []struct {
		name     string
		envValue string
		expected string
	}{
		{
			name:     "from environment variable",
			envValue: "test-namespace",
			expected: "test-namespace",
		},
		{
			name:     "fallback to default when env not set",
			envValue: "",
			expected: "default",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.envValue != "" {
				t.Setenv("CONTROLLER_NAMESPACE", tt.envValue)
			}

			result := getControllerNamespace()
			assert.Equal(t, tt.expected, result)
		})
	}
}

// TestParseLabelSelector pins the three outcomes of the selector strings the
// controller takes as flags.
//
// The empty case is the load-bearing one. It is how a chart older than
// --controller-pod-selector leaves the flag, and it produces a nil selector,
// which widens the rendered per-Gateway config-API peer from the controller pod
// back to its whole namespace. That widening is the thing this flag exists to
// close, so it must stay a deliberate fallback rather than become an accident.
func TestParseLabelSelector(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		in        string
		wantNil   bool
		wantErr   bool
		wantLabel string
	}{
		{name: "empty falls back to no selector", in: "", wantNil: true},
		{name: "whitespace is empty", in: "   ", wantNil: true},
		{name: "garbage refuses to start", in: "!!bogus", wantErr: true},
		{name: "valid", in: "app.kubernetes.io/name=ctrl", wantLabel: "ctrl"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := parseLabelSelector(tt.in)

			if tt.wantErr {
				require.Error(t, err)

				return
			}

			require.NoError(t, err)

			if tt.wantNil {
				assert.Nil(t, got, "a nil selector is what leaves the peer namespace-scoped")

				return
			}

			require.NotNil(t, got)
			assert.Equal(t, tt.wantLabel, got.MatchLabels["app.kubernetes.io/name"])
		})
	}
}

// TestRun_RejectsAnUnknownProxyLogLevel pins that a level the proxy would
// refuse is caught at controller start, before any per-Gateway plane is
// rendered with it and crash-loops.
func TestRun_RejectsAnUnknownProxyLogLevel(t *testing.T) {
	t.Parallel()

	err := Run(context.Background(), &Config{
		ControllerName: "test-controller",
		ProxyEndpoints: []string{"proxy:8081"},
		ProxyLogLevel:  "verbose",
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "--proxy-log-level")
	assert.Contains(t, err.Error(), "debug, info, warn, error")
}

func TestParseCloudflareIPRanges(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		in      []string
		want    []netip.Prefix
		wantErr string
	}{
		{name: "none configured", in: nil, want: nil},
		{
			name: "IPv4 and IPv6",
			in:   []string{"173.245.48.0/20", "2400:cb00::/32"},
			want: []netip.Prefix{netip.MustParsePrefix("173.245.48.0/20"), netip.MustParsePrefix("2400:cb00::/32")},
		},
		{name: "surrounding whitespace is trimmed", in: []string{" 173.245.48.0/20 "}, want: []netip.Prefix{netip.MustParsePrefix("173.245.48.0/20")}},
		{
			name: "host bits are cleared",
			in:   []string{"173.245.48.1/20", "2400:cb00::1/32"},
			want: []netip.Prefix{netip.MustParsePrefix("173.245.48.0/20"), netip.MustParsePrefix("2400:cb00::/32")},
		},
		{name: "garbage is named", in: []string{"173.245.48.0/20", "not-a-cidr"}, wantErr: "not-a-cidr"},
		{name: "a bare address is named", in: []string{"173.245.48.1"}, wantErr: "173.245.48.1"},
		{name: "an empty entry is refused", in: []string{"173.245.48.0/20", ""}, wantErr: `""`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := parseCloudflareIPRanges(tt.in)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Nil(t, got, "an unusable list must not be half used")

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestPerGatewayEgressSetup pins that no value of --cloudflare-ip-ranges
// stops the controller: an unusable list becomes the reason the classes that
// ask for the restriction are refused, logged once at start.
func TestPerGatewayEgressSetup(t *testing.T) {
	t.Parallel()

	var logged []string

	logger := funcr.New(func(_, args string) { logged = append(logged, args) }, funcr.Options{})

	ranges, problem := perGatewayEgressSetup(logger, true, []string{"173.245.48.0/20", "not-a-cidr"})
	assert.Nil(t, ranges)
	assert.Equal(t, "the controller has an unparsable --cloudflare-ip-ranges", problem)
	require.Len(t, logged, 1, "one ERROR line at start")
	assert.Contains(t, logged[0], "not-a-cidr")

	logged = nil
	ranges, problem = perGatewayEgressSetup(logger, true, []string{"173.245.48.1/20"})
	assert.Equal(t, []netip.Prefix{netip.MustParsePrefix("173.245.48.0/20")}, ranges)
	assert.Empty(t, problem)
	assert.Empty(t, logged)

	_, problem = perGatewayEgressSetup(logger, false, []string{"not-a-cidr"})
	assert.Equal(t, "the controller runs with --render-network-policy=false", problem,
		"with no policy rendered at all, the list is not the cause to fix first")
}

func TestPerGatewayEgressProblem(t *testing.T) {
	t.Parallel()

	ranges := []netip.Prefix{netip.MustParsePrefix("173.245.48.0/20")}

	assert.Empty(t, perGatewayEgressProblem(true, ranges, false))
	assert.Contains(t, perGatewayEgressProblem(false, ranges, false), "--render-network-policy=false")
	assert.Contains(t, perGatewayEgressProblem(true, nil, false), "has no --cloudflare-ip-ranges")
	assert.Contains(t, perGatewayEgressProblem(true, nil, true), "unparsable --cloudflare-ip-ranges")
	assert.Contains(t, perGatewayEgressProblem(false, nil, true), "--render-network-policy=false",
		"with no policy rendered at all, the ranges are not the cause to fix first")
}

// TestNewGatewayInfraReconciler pins the start-up wiring of the per-Gateway
// infra reconciler: the egress advisory exists exactly when the shared proxy
// is restricted, and the parsed Cloudflare ranges reach the renderer.
func TestNewGatewayInfraReconciler(t *testing.T) {
	t.Parallel()

	ranges := []netip.Prefix{netip.MustParsePrefix("173.245.48.0/20")}
	authority := testAuthority(t)

	for _, restricted := range []bool{true, false} {
		reconciler, err := newGatewayInfraReconciler(
			&Config{SharedProxyEgressRestricted: restricted, ProxyImage: "example.com/proxy:v1"},
			&infraDeps{cloudflareRanges: ranges, configAuthority: authority})
		require.NoError(t, err)

		assert.Equal(t, restricted, reconciler.EgressAdvisory != nil)
		assert.Equal(t, ranges, reconciler.CloudflareIPRanges)
		assert.Same(t, authority, reconciler.ConfigAuthority)
		assert.Equal(t, "example.com/proxy:v1", reconciler.RenderDefaults.ProxyImage)
	}

	_, err := newGatewayInfraReconciler(&Config{ControllerPodSelector: "a in (b"}, &infraDeps{})
	require.ErrorContains(t, err, "--controller-pod-selector")

	_, err = newGatewayInfraReconciler(&Config{MonitoringNamespaceSelector: "a in (b"}, &infraDeps{})
	require.ErrorContains(t, err, "--monitoring-namespace-selector")
}

// TestNewInfraDeps_EgressFlagsReachResolverAndRenderer pins the step between
// the controller's flags and the two places that act on the per-Gateway
// egress restriction: the resolver, which refuses a class asking for it when
// it cannot be applied, and the ranges the restricted policy is rendered with.
func TestNewInfraDeps_EgressFlagsReachResolverAndRenderer(t *testing.T) {
	t.Parallel()

	objects := infraFixtures(t)
	for _, obj := range objects {
		if classConfig, ok := obj.(*v1alpha1.GatewayClassConfig); ok {
			classConfig.Spec.RestrictPerGatewayEgress = true
		}
	}

	// The reconciler generates this Secret before it resolves; here the
	// resolver is called directly.
	objects = append(objects, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "cf-proxy-edge-auth", Namespace: infraNamespace},
		Data:       map[string][]byte{"auth-token": []byte("token")},
	})

	kube := newInfraReconciler(t, objects...).Client
	ctx := context.Background()

	var gateway gatewayv1.Gateway
	require.NoError(t, kube.Get(ctx, types.NamespacedName{Name: "edge", Namespace: infraNamespace}, &gateway))

	unrendered := newInfraDeps(
		&Config{RenderNetworkPolicy: false, CloudflareIPRanges: []string{"173.245.48.1/20"}},
		logr.Discard(), kube, "cf-system", cfmetrics.NewNoopCollector())

	_, err := unrendered.resolver.ResolveForGateway(ctx, &gateway)
	require.ErrorIs(t, err, config.ErrInvalidParameters)
	assert.ErrorContains(t, err, "--render-network-policy=false")

	cfg := &Config{RenderNetworkPolicy: true, CloudflareIPRanges: []string{"173.245.48.1/20"}}
	deps := newInfraDeps(cfg, logr.Discard(), kube, "cf-system", cfmetrics.NewNoopCollector())

	resolved, err := deps.resolver.ResolveForGateway(ctx, &gateway)
	require.NoError(t, err)
	require.NotNil(t, resolved, "the fixture Gateway has a dedicated data plane")
	assert.True(t, resolved.RestrictEgress)

	ranges := []netip.Prefix{netip.MustParsePrefix("173.245.48.0/20")}
	assert.Equal(t, ranges, deps.cloudflareRanges)
	assert.Equal(t, "cf-system", deps.namespace)
	assert.Same(t, kube, deps.client)

	reconciler, err := newGatewayInfraReconciler(cfg, &deps)
	require.NoError(t, err)
	assert.Equal(t, ranges, reconciler.CloudflareIPRanges)
	assert.Same(t, deps.resolver, reconciler.ConfigResolver)
}

// TestSetupGatewayInfraReconciler_DisabledStillValidatesItsFlags pins that
// the flags the infra reconciler takes are checked even when it does not run:
// a value that is wrong today would otherwise surface only on the day
// per-Gateway data planes are switched back on.
func TestSetupGatewayInfraReconciler_DisabledStillValidatesItsFlags(t *testing.T) {
	t.Parallel()

	reconciler, err := setupGatewayInfraReconciler(nil,
		&Config{DisablePerGatewayDataPlanes: true}, &infraDeps{})
	require.NoError(t, err)
	assert.Nil(t, reconciler, "disabled: nothing is registered")

	_, err = setupGatewayInfraReconciler(nil,
		&Config{DisablePerGatewayDataPlanes: true, ControllerPodSelector: "a in (b"}, &infraDeps{})
	require.ErrorContains(t, err, "--controller-pod-selector")

	_, err = setupGatewayInfraReconciler(nil,
		&Config{DisablePerGatewayDataPlanes: true, MonitoringNamespaceSelector: "a in (b"}, &infraDeps{})
	require.ErrorContains(t, err, "--monitoring-namespace-selector")
}
