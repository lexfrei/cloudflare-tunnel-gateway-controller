package controller

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
