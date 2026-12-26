package cmd

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/logging"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.DiscardHandler)
}

// TestSetupTracing_Disabled pins that the disabled path returns a callable
// no-op and does not install a propagator (the global stays untouched).
func TestSetupTracing_Disabled(t *testing.T) {
	// no t.Parallel: setupTracing mutates process-global OTel state when enabled;
	// keep the setupTracing tests serial.
	prevProp := otel.GetTextMapPropagator()

	shutdown := setupTracing(context.Background(), discardLogger(), false)
	require.NotNil(t, shutdown, "shutdown must be non-nil even when disabled")

	assert.Equal(t, prevProp.Fields(), otel.GetTextMapPropagator().Fields(),
		"disabled setup must not install a propagator")
	assert.NotPanics(t, shutdown, "the disabled shutdown must be a callable no-op")
}

// TestSetupTracing_Enabled pins that the enabled path installs the composite
// propagator and returns a shutdown that flushes without panicking (no live
// collector needed — the OTLP gRPC client dials lazily).
func TestSetupTracing_Enabled(t *testing.T) {
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()

	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	})

	viper.Reset()
	initConfig()

	shutdown := setupTracing(context.Background(), discardLogger(), true)
	require.NotNil(t, shutdown)

	assert.Contains(t, otel.GetTextMapPropagator().Fields(), "traceparent",
		"enabled setup must install the W3C TraceContext propagator")

	done := make(chan struct{})
	go func() {
		defer close(done)
		shutdown()
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("tracing shutdown did not return within 10s")
	}
}

// A manager that stopped on an error may still have reconciles running,
// and once its lease is lost another replica may already lead: the
// process must exit at once rather than wait out the tracing flush.
func TestRunThenFlush_SkipsTheFlushWhenTheRunFails(t *testing.T) {
	t.Parallel()

	flushed := false
	err := runThenFlush(func() error { return errors.New("leader election lost") }, func() { flushed = true })

	require.Error(t, err)
	assert.False(t, flushed)
}

func TestRunThenFlush_FlushesAfterACleanRun(t *testing.T) {
	t.Parallel()

	flushed := false
	err := runThenFlush(func() error { return nil }, func() { flushed = true })

	require.NoError(t, err)
	assert.True(t, flushed)
}

func TestSetVersion(t *testing.T) {
	// Save original values
	originalVersion := version
	originalGitsha := gitsha

	defer func() {
		// Restore original values
		version = originalVersion
		gitsha = originalGitsha
	}()

	SetVersion("v1.2.3", "abc123")

	assert.Equal(t, "v1.2.3", version)
	assert.Equal(t, "abc123", gitsha)
}

func TestRootCmd_Properties(t *testing.T) {
	assert.Equal(t, "cloudflare-tunnel-gateway-controller", rootCmd.Use)
	assert.Equal(t, "Kubernetes Gateway API controller for Cloudflare Tunnel", rootCmd.Short)
	assert.True(t, rootCmd.SilenceUsage)
	assert.True(t, rootCmd.SilenceErrors)
}

func TestInitConfig_Defaults(t *testing.T) {
	// Reset viper state
	viper.Reset()

	// Call init config
	initConfig()

	// Verify defaults are set
	assert.Equal(t, "cf.k8s.lex.la/tunnel-controller", viper.GetString("controller-name"))
	assert.Equal(t, ":8080", viper.GetString("metrics-addr"))
	assert.Equal(t, ":8081", viper.GetString("health-addr"))
	assert.Equal(t, "info", viper.GetString("log-level"))
	assert.Equal(t, "json", viper.GetString("log-format"))
	assert.False(t, viper.GetBool("leader-elect"))
	assert.Equal(t, "cloudflare-tunnel-gateway-controller-leader", viper.GetString("leader-election-name"))
}

func TestInitConfig_EnvPrefix(t *testing.T) {
	viper.Reset()

	// Initialize to pick up env
	initConfig()

	// Verify the env prefix is set correctly
	assert.Equal(t, "CF", viper.GetEnvPrefix())
}

// TestInitConfig_EnvKeyReplacer pins that hyphenated config keys are reachable
// via CF_-prefixed environment variables. Without an env-key replacer, viper
// maps the bound key `tracing-enabled` to the impossible env name
// `CF_TRACING-ENABLED` (literal hyphen) and the env is silently ignored — which
// would make the documented CF_TRACING_ENABLED / CF_LOG_LEVEL toggles dead.
func TestInitConfig_EnvKeyReplacer(t *testing.T) {
	viper.Reset()

	t.Setenv("CF_TRACING_ENABLED", "true")
	t.Setenv("CF_LOG_LEVEL", "debug")

	initConfig()

	assert.True(t, viper.GetBool("tracing-enabled"),
		"CF_TRACING_ENABLED must map to the tracing-enabled key via the - -> _ replacer")
	assert.Equal(t, "debug", viper.GetString("log-level"),
		"CF_LOG_LEVEL must map to the log-level key via the - -> _ replacer")
}

func TestSetupLogger_Levels(t *testing.T) {
	tests := []struct {
		name   string
		level  string
		format string
		want   slog.Level
	}{
		{name: "debug_json", level: "debug", format: "json", want: slog.LevelDebug},
		{name: "info_json", level: "info", format: "json", want: slog.LevelInfo},
		{name: "empty_is_info", level: "", format: "json", want: slog.LevelInfo},
		{name: "warn_text", level: "warn", format: "text", want: slog.LevelWarn},
		{name: "error_text", level: "error", format: "text", want: slog.LevelError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			viper.Reset()
			viper.Set("log-level", tt.level)
			viper.Set("log-format", tt.format)

			logger, err := setupLogger(io.Discard)
			require.NoError(t, err)
			assert.True(t, logger.Enabled(context.Background(), tt.want))
			assert.False(t, logger.Enabled(context.Background(), tt.want-1))
		})
	}
}

// TestSetupLogger_RendersEveryLevelBelowInfoAsDebug pins what a log filter
// sees from controller-runtime and client-go, which log at their own logr
// verbosities: every one renders as "DEBUG".
func TestSetupLogger_RendersEveryLevelBelowInfoAsDebug(t *testing.T) {
	for _, format := range []string{"json", "text"} {
		t.Run(format, func(t *testing.T) {
			viper.Reset()
			viper.Set("log-level", "debug")
			viper.Set("log-format", format)

			var buf bytes.Buffer

			logger, err := setupLogger(&buf)
			require.NoError(t, err)

			logger.Log(context.Background(), slog.LevelDebug+3, "event occurred")

			assert.Regexp(t, `"?level"?[:=]"?DEBUG"?[ ,]`, buf.String())
			assert.NotContains(t, buf.String(), "DEBUG+3")
		})
	}
}

func TestSetupLogger_RejectsAnUnknownLevel(t *testing.T) {
	viper.Reset()
	viper.Set("log-level", "verbose")

	logger, err := setupLogger(io.Discard)
	require.ErrorIs(t, err, logging.ErrUnknownLevel)
	assert.NotNil(t, logger, "the refusal still needs a logger to report through")
}

// TestRunController_RefusesAnUnknownLogLevel pins that a typo in --log-level
// stops the controller before it starts, instead of running at info.
func TestRunController_RefusesAnUnknownLogLevel(t *testing.T) {
	viper.Reset()
	viper.Set("log-level", "verbose")

	err := runController(nil, nil)
	require.ErrorIs(t, err, logging.ErrUnknownLevel)
	assert.Contains(t, err.Error(), "--log-level")
	assert.Contains(t, err.Error(), "debug, info, warn, error")
}

func TestResolveClusterDomain_Configured(t *testing.T) {
	viper.Reset()
	viper.Set("cluster-domain", "custom.local")

	logger, err := setupLogger(io.Discard)
	require.NoError(t, err)

	domain := resolveClusterDomain(logger)

	assert.Equal(t, "custom.local", domain)
}

func TestResolveClusterDomain_AutoDetect(t *testing.T) {
	viper.Reset()
	// Don't set cluster-domain, let it auto-detect

	logger, err := setupLogger(io.Discard)
	require.NoError(t, err)

	domain := resolveClusterDomain(logger)

	// Should either auto-detect or fallback to default
	assert.NotEmpty(t, domain)
}

func TestRootCmd_Flags(t *testing.T) {
	// Test that all expected flags are registered
	flags := rootCmd.Flags()

	// Command flags
	flag := flags.Lookup("cluster-domain")
	assert.NotNil(t, flag)
	assert.Empty(t, flag.DefValue)

	flag = flags.Lookup("controller-name")
	assert.NotNil(t, flag)
	assert.Equal(t, "cf.k8s.lex.la/tunnel-controller", flag.DefValue)

	flag = flags.Lookup("metrics-addr")
	assert.NotNil(t, flag)
	assert.Equal(t, ":8080", flag.DefValue)

	flag = flags.Lookup("health-addr")
	assert.NotNil(t, flag)
	assert.Equal(t, ":8081", flag.DefValue)

	flag = flags.Lookup("leader-elect")
	assert.NotNil(t, flag)
	assert.Equal(t, "false", flag.DefValue)

	flag = flags.Lookup("leader-election-namespace")
	assert.NotNil(t, flag)
	assert.Empty(t, flag.DefValue)

	flag = flags.Lookup("leader-election-name")
	assert.NotNil(t, flag)
	assert.Equal(t, "cloudflare-tunnel-gateway-controller-leader", flag.DefValue)

	flag = flags.Lookup("proxy-auth-secret-ref")
	assert.NotNil(t, flag)
	assert.Empty(t, flag.DefValue)

	flag = flags.Lookup("proxy-auth-secret-key")
	assert.NotNil(t, flag)
	assert.Equal(t, "auth-token", flag.DefValue)

	flag = flags.Lookup("proxy-auth-secret-generate")
	assert.NotNil(t, flag)
	assert.Equal(t, "false", flag.DefValue)

	flag = flags.Lookup("proxy-config-api-port")
	require.NotNil(t, flag)
	assert.Equal(t, "8081", flag.DefValue)
}

// TestRootCmd_ProxyTokenFromFile pins that handing the proxy its connector
// token as a file is off unless asked for, and that the flag reaches the
// controller config the per-Gateway renderer reads.
func TestRootCmd_ProxyTokenFromFile(t *testing.T) {
	flag := rootCmd.Flags().Lookup("proxy-token-from-file")
	require.NotNil(t, flag)
	assert.Equal(t, "false", flag.DefValue)

	tests := []struct {
		name  string
		value any
		want  bool
	}{
		{name: "unset is off", value: nil, want: false},
		{name: "true opts in", value: true, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			viper.Reset()
			t.Cleanup(viper.Reset)

			if tt.value != nil {
				viper.Set("proxy-token-from-file", tt.value)
			}

			cfg := controllerConfig(discardLogger(), false)
			assert.Equal(t, tt.want, cfg.ProxyTokenFromFile)
		})
	}
}

// TestControllerConfig_DataPlaneScope pins how the per-Gateway data-plane
// switch, the Secret cache scope and the proxy Deployment name reach the
// controller config. The switch is stored inverted (Disable...), so a flipped
// negation or a lost default would silently turn dedicated planes off for
// everyone, or on for installs whose RBAC cannot serve them.
func TestControllerConfig_DataPlaneScope(t *testing.T) {
	flag := rootCmd.Flags().Lookup("per-gateway-data-planes")
	require.NotNil(t, flag)
	assert.Equal(t, "true", flag.DefValue)

	tests := []struct {
		name         string
		set          map[string]any
		flags        map[string]string
		wantDisabled bool
		wantSecretNS []string
		wantName     string
	}{
		{name: "nothing set leaves planes on", set: nil, wantDisabled: false},
		{name: "false disables planes", set: map[string]any{"per-gateway-data-planes": false}, wantDisabled: true},
		{
			name:         "secret namespaces split on commas",
			flags:        map[string]string{"secret-namespaces": "a,b"},
			wantSecretNS: []string{"a", "b"},
		},
		{
			name:     "proxy deployment name passes through",
			flags:    map[string]string{"proxy-deployment-name": "release-proxy"},
			wantName: "release-proxy",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			viper.Reset()
			t.Cleanup(viper.Reset)
			initConfig()

			// Flags are how the chart passes these, so set them through the
			// flag set viper is bound to; a plain viper.Set would skip the
			// comma splitting of a slice flag.
			if len(tt.flags) > 0 {
				require.NoError(t, viper.BindPFlags(rootCmd.Flags()))
			}

			for name, value := range tt.flags {
				flag := rootCmd.Flags().Lookup(name)
				require.NotNil(t, flag)
				require.NoError(t, flag.Value.Set(value))
				flag.Changed = true

				t.Cleanup(func() {
					if slice, ok := flag.Value.(pflag.SliceValue); ok {
						_ = slice.Replace(nil)
					} else {
						_ = flag.Value.Set(flag.DefValue)
					}

					flag.Changed = false
				})
			}

			for key, value := range tt.set {
				viper.Set(key, value)
			}

			cfg := controllerConfig(discardLogger(), false)
			assert.Equal(t, tt.wantDisabled, cfg.DisablePerGatewayDataPlanes)
			if tt.wantSecretNS == nil {
				assert.Empty(t, cfg.SecretNamespaces)
			} else {
				assert.Equal(t, tt.wantSecretNS, cfg.SecretNamespaces)
			}

			assert.Equal(t, tt.wantName, cfg.ProxyDeploymentName)
		})
	}
}

func TestRootCmd_RejectsGatewayClassNameFlag(t *testing.T) {
	flags := pflag.NewFlagSet("controller", pflag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.AddFlagSet(rootCmd.Flags())
	flags.AddFlagSet(rootCmd.PersistentFlags())

	err := flags.Parse([]string{"--gateway-class-name=cloudflare-tunnel"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown flag: --gateway-class-name")
}

func TestRootCmd_PersistentFlags(t *testing.T) {
	flags := rootCmd.PersistentFlags()

	flag := flags.Lookup("log-level")
	assert.NotNil(t, flag)
	assert.Equal(t, "info", flag.DefValue)

	flag = flags.Lookup("log-format")
	assert.NotNil(t, flag)
	assert.Equal(t, "json", flag.DefValue)
}

func TestVersion_InitialValues(t *testing.T) {
	// These are the default values in development
	// Note: Tests may run with different values if SetVersion was called
	// Just verify they are non-empty
	assert.NotEmpty(t, version)
	assert.NotEmpty(t, gitsha)
}

// TestControllerConfig_CloudflareIPRanges pins both spellings the controller
// reads the Cloudflare ranges in: comma-separated on the flag the chart
// passes, space-separated in the environment variable.
func TestControllerConfig_CloudflareIPRanges(t *testing.T) {
	want := []string{"173.245.48.0/20", "2400:cb00::/32"}

	t.Run("flag", func(t *testing.T) {
		viper.Reset()
		t.Cleanup(viper.Reset)

		registered := rootCmd.Flags().Lookup("cloudflare-ip-ranges")
		require.NotNil(t, registered)
		t.Cleanup(func() { _ = registered.Value.(pflag.SliceValue).Replace(nil) })

		flags := pflag.NewFlagSet("controller", pflag.ContinueOnError)
		flags.AddFlag(registered)
		require.NoError(t, flags.Parse([]string{"--cloudflare-ip-ranges=173.245.48.0/20,2400:cb00::/32"}))
		require.NoError(t, viper.BindPFlags(flags))

		assert.Equal(t, want, controllerConfig(discardLogger(), false).CloudflareIPRanges)
	})

	t.Run("environment", func(t *testing.T) {
		viper.Reset()
		t.Cleanup(viper.Reset)
		t.Setenv("CF_CLOUDFLARE_IP_RANGES", "173.245.48.0/20 2400:cb00::/32")
		initConfig()

		assert.Equal(t, want, controllerConfig(discardLogger(), false).CloudflareIPRanges)
	})
}

// TestControllerConfig_SharedProxyEgressRestricted pins that the flag the
// chart derives from the shared proxy's egress restriction reaches the
// controller config, and that it is off when not passed.
func TestControllerConfig_SharedProxyEgressRestricted(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)

	registered := rootCmd.Flags().Lookup("shared-proxy-egress-restricted")
	require.NotNil(t, registered)
	assert.Equal(t, "false", registered.DefValue)
	t.Cleanup(func() { _ = registered.Value.Set(registered.DefValue) })

	flags := pflag.NewFlagSet("controller", pflag.ContinueOnError)
	flags.AddFlag(registered)
	require.NoError(t, viper.BindPFlags(flags))
	assert.False(t, controllerConfig(discardLogger(), false).SharedProxyEgressRestricted)

	require.NoError(t, flags.Parse([]string{"--shared-proxy-egress-restricted=true"}))
	assert.True(t, controllerConfig(discardLogger(), false).SharedProxyEgressRestricted)
}
