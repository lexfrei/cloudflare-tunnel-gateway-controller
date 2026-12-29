package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
)

// tunnelSiblingGateway is a second Gateway on the same tunnel as
// isolationGateway, with a listener of its own.
func tunnelSiblingGateway() *gatewayv1.Gateway {
	return allowingListenerSets(&gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "sibling", Namespace: "infra"},
		Spec: gatewayv1.GatewaySpec{
			Listeners: []gatewayv1.Listener{
				isolationListener("sibling", "sibling.example.com", gatewayv1.HTTPProtocolType),
			},
		},
	})
}

// TestProxySyncer_ListenerMembershipFollowsTheTunnel pins that a plane on a
// tunnel carries the listeners of every Gateway on that tunnel: the edge
// spreads a tunnel's requests over all its connectors, so a plane there
// answers through all of them, not only the opted-in Gateway's.
func TestProxySyncer_ListenerMembershipFollowsTheTunnel(t *testing.T) {
	t.Parallel()

	syncer := NewProxySyncer("cluster.local", "token", "", isolationClient(t, isolationGateway(), tunnelSiblingGateway()), nil)

	built := syncer.buildProxyConfig(context.Background(), []*gatewayv1.HTTPRoute{
		isolationRoute("empty", "empty"),
	}, nil, nil, nil, clientCertParents{}, []string{isolationGatewayKey, "infra/sibling"})

	assert.ElementsMatch(t, []proxy.Listener{
		{Port: 80, Scheme: "http"},
		{Hostname: "*.example.com", Port: 80, Scheme: "http"},
		{Hostname: "*.foo.example.com", Port: 80, Scheme: "http"},
		{Hostname: "abc.foo.example.com", Port: 80, Scheme: "http"},
	}, built.GatewayListeners[isolationGatewayKey])

	assert.ElementsMatch(t, []proxy.Listener{
		{Hostname: "sibling.example.com", Port: 80, Scheme: "http"},
	}, built.GatewayListeners["infra/sibling"], "the sibling Gateway's listeners ride along")
}

// TestProxySyncer_ListenerMembershipDropsOtherTunnels pins the other half: a
// Gateway on another tunnel is not part of this plane's membership even
// though the config carries every managed Gateway's listeners.
func TestProxySyncer_ListenerMembershipDropsOtherTunnels(t *testing.T) {
	t.Parallel()

	syncer := NewProxySyncer("cluster.local", "token", "", isolationClient(t, isolationGateway(), tunnelSiblingGateway()), nil)

	built := syncer.buildProxyConfig(context.Background(), []*gatewayv1.HTTPRoute{
		isolationRoute("empty", "empty"),
	}, nil, nil, nil, clientCertParents{}, []string{isolationGatewayKey})

	assert.Contains(t, built.GatewayListeners, isolationGatewayKey)
	assert.NotContains(t, built.GatewayListeners, "infra/sibling")
}

// TestRestrictListenerMembershipReadsARouteLessGateway pins that membership
// comes from the Gateways and not from the partitions routes produce: a
// Gateway on the tunnel that no rule mentions is still read and kept.
func TestRestrictListenerMembershipReadsARouteLessGateway(t *testing.T) {
	t.Parallel()

	cli := isolationClient(t, isolationGateway(), tunnelSiblingGateway())
	views := newListenerViewCache(cli, nil)

	got := restrictListenerMembership(context.Background(), cli, views, nil,
		[]string{isolationGatewayKey, "infra/sibling"}, map[string][]proxy.Listener{})

	require.Contains(t, got, "infra/sibling")
	assert.ElementsMatch(t, []proxy.Listener{
		{Hostname: "sibling.example.com", Port: 80, Scheme: "http"},
	}, got["infra/sibling"])
}

// TestRestrictListenerMembershipWithoutATunnelKeepsTheConfig pins the
// fallback: with no membership known the config is left as built, so a caller
// that cannot resolve tunnels loses no isolation.
func TestRestrictListenerMembershipWithoutATunnelKeepsTheConfig(t *testing.T) {
	t.Parallel()

	cli := isolationClient(t, isolationGateway())
	views := newListenerViewCache(cli, nil)
	in := map[string][]proxy.Listener{isolationGatewayKey: {{Port: 80, Scheme: "http"}}}

	assert.Equal(t, in, restrictListenerMembership(context.Background(), cli, views, nil, nil, in))
}
