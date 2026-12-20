package render_test

import (
	"encoding/json"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/render"
)

func egressTestRanges() []netip.Prefix {
	return []netip.Prefix{
		netip.MustParsePrefix("173.245.48.0/20"),
		netip.MustParsePrefix("2400:cb00::/32"),
	}
}

func egressPolicyInput(restrict bool, ranges []netip.Prefix) *render.NetworkPolicyInput {
	return &render.NetworkPolicyInput{
		Gateway:             testInput("edge").Gateway,
		ControllerNamespace: "cf-system",
		RestrictEgress:      restrict,
		CloudflareIPRanges:  ranges,
	}
}

func policyPort(protocol corev1.Protocol, port int32) networkingv1.NetworkPolicyPort {
	value := intstr.FromInt32(port)

	return networkingv1.NetworkPolicyPort{Protocol: &protocol, Port: &value}
}

// TestProxyNetworkPolicy_RestrictedEgressRules pins the exact egress rule set
// of a restricted per-Gateway plane, which must equal the shared proxy's: DNS
// anywhere, the Cloudflare ranges (IPv4 and IPv6) on the Tunnel API and both
// tunnel transports, and TCP to pods in every namespace on any port.
func TestProxyNetworkPolicy_RestrictedEgressRules(t *testing.T) {
	t.Parallel()

	netpol := render.ProxyNetworkPolicy(egressPolicyInput(true, egressTestRanges()))

	assert.Equal(t,
		[]networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
		netpol.Spec.PolicyTypes)

	protocolTCP := corev1.ProtocolTCP

	want := []networkingv1.NetworkPolicyEgressRule{
		{
			Ports: []networkingv1.NetworkPolicyPort{
				policyPort(corev1.ProtocolUDP, 53),
				policyPort(corev1.ProtocolTCP, 53),
			},
		},
		{
			To: []networkingv1.NetworkPolicyPeer{
				{IPBlock: &networkingv1.IPBlock{CIDR: "173.245.48.0/20"}},
				{IPBlock: &networkingv1.IPBlock{CIDR: "2400:cb00::/32"}},
			},
			Ports: []networkingv1.NetworkPolicyPort{
				policyPort(corev1.ProtocolTCP, 443),
				policyPort(corev1.ProtocolTCP, 7844),
				policyPort(corev1.ProtocolUDP, 7844),
			},
		},
		{
			To:    []networkingv1.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{}}},
			Ports: []networkingv1.NetworkPolicyPort{{Protocol: &protocolTCP}},
		},
	}

	assert.Equal(t, want, netpol.Spec.Egress)

	unrestricted := render.ProxyNetworkPolicy(egressPolicyInput(false, nil))
	assert.Equal(t, unrestricted.Spec.Ingress, netpol.Spec.Ingress, "the restriction leaves ingress as it is")
}

// unrestrictedPolicyJSON is the policy the renderer produced for this input
// before restrictPerGatewayEgress existed.
const unrestrictedPolicyJSON = `{"metadata":{"name":"cf-proxy-edge-netpol","namespace":"tenant-a","labels":{"app.kubernetes.io/component":"proxy","app.kubernetes.io/managed-by":"cloudflare-tunnel-gateway-controller","app.kubernetes.io/name":"cloudflare-tunnel-gateway-proxy","cf.k8s.lex.la/gateway":"edge","gateway.networking.k8s.io/gateway-class-name":"cloudflare-tunnel","gateway.networking.k8s.io/gateway-name":"edge"}},"spec":{"podSelector":{"matchLabels":{"app.kubernetes.io/name":"cloudflare-tunnel-gateway-proxy","cf.k8s.lex.la/gateway":"edge"}},"ingress":[{"ports":[{"protocol":"TCP","port":8081}],"from":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"cf-system"}}}]}],"policyTypes":["Ingress"]}}`

// TestProxyNetworkPolicy_UnrestrictedIsUnchanged pins that a plane whose class
// does not ask for the restriction renders, byte for byte, what it rendered
// before the option existed, ranges known or not, so an upgrade changes no
// running plane.
func TestProxyNetworkPolicy_UnrestrictedIsUnchanged(t *testing.T) {
	t.Parallel()

	for _, ranges := range [][]netip.Prefix{nil, egressTestRanges()} {
		rendered, err := json.Marshal(render.ProxyNetworkPolicy(egressPolicyInput(false, ranges)))
		require.NoError(t, err)
		assert.Equal(t, unrestrictedPolicyJSON, string(rendered))
	}
}
