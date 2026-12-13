package controller

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

// otelhttp.NewTransport returns an unexported type, so the wrap is detected by
// its type name.
const otelhttpTransportType = "*otelhttp.transport"

// TestProxyPushClient_TracingTogglesTransport pins that the config-push client
// wraps its transport with otelhttp only when tracing is enabled. Transport
// isolation (never the shared http.DefaultTransport) is pinned separately in
// TestProxyPushClient_OwnsIsolatedTransport.
func TestProxyPushClient_TracingTogglesTransport(t *testing.T) {
	t.Parallel()

	plain := proxyPushClient(false)

	assert.NotEqual(t, otelhttpTransportType, fmt.Sprintf("%T", plain.Transport), "tracing disabled must not wrap the transport with otelhttp")

	traced := proxyPushClient(true)

	assert.Equal(t, otelhttpTransportType, fmt.Sprintf("%T", traced.Transport), "tracing enabled must wrap the transport with otelhttp")
}

// TestWithSyncerTracing_SetsFlag pins the option wiring.
func TestWithSyncerTracing_SetsFlag(t *testing.T) {
	t.Parallel()

	var settings proxySyncerSettings

	assert.False(t, settings.tracing)

	WithSyncerTracing()(&settings)
	assert.True(t, settings.tracing)
}
