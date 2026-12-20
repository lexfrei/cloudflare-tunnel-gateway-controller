package render_test

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/render"
)

const controllerNetworkPolicyTemplate = "../../charts/cloudflare-tunnel-gateway-controller/templates/networkpolicy.yaml"

// TestControllerNetworkPolicyMatchesRenderedPlanes pins the chart's egress rule
// for per-Gateway config pushes to what the renderer actually produces. The
// template cannot import Go, so it repeats the pod label; if it moves here and
// not there, the controller policy stops admitting pushes to every per-Gateway
// plane. The port is the chart value the controller renders the planes with.
func TestControllerNetworkPolicyMatchesRenderedPlanes(t *testing.T) {
	t.Parallel()

	deployment := render.ProxyDeployment(testInput("edge"))

	name := deployment.Spec.Template.Labels["app.kubernetes.io/name"]
	require.NotEmpty(t, name, "rendered pod template carries no app.kubernetes.io/name label")

	raw, err := os.ReadFile(controllerNetworkPolicyTemplate)
	require.NoError(t, err)

	// The per-Gateway rule is the only one whose peer spans all namespaces.
	_, rule, found := strings.Cut(string(raw), "- namespaceSelector: {}")
	require.True(t, found, "per-Gateway egress rule not found in %s", controllerNetworkPolicyTemplate)

	rule, _, _ = strings.Cut(rule, "{{- end }}")

	// Whole-line matches, so a value that is a prefix of the other side's
	// (a shortened label) still counts as drift.
	assert.Regexp(t, `(?m)^\s*app\.kubernetes\.io/name: `+regexp.QuoteMeta(name)+`\s*$`, rule,
		"chart egress rule selects a different pod label than the renderer sets")
	assert.Regexp(t, `(?m)^\s*port: \{\{ \.Values\.proxy\.configAPIPort \}\}\s*$`, rule,
		"chart egress rule opens a port other than the one the controller renders planes with")
}

const proxyNetworkPolicyTemplate = "../../charts/cloudflare-tunnel-gateway-controller/templates/networkpolicy-proxy.yaml"

// TestProxyNetworkPolicyEgressMatchesChart pins the restricted egress rules a
// per-Gateway plane renders to the shared proxy's in the chart, rule by rule
// on ports and protocols. Both read the same Cloudflare ranges, so the peers
// cannot drift; the ports can, because each side spells them out.
func TestProxyNetworkPolicyEgressMatchesChart(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(proxyNetworkPolicyTemplate)
	require.NoError(t, err)

	_, section, found := strings.Cut(string(raw), "\n  egress:\n")
	require.True(t, found, "egress section not found in %s", proxyNetworkPolicyTemplate)

	var chartRules [][]string

	portLine := regexp.MustCompile(`^\s*port: (\d+)\s*$`)
	protocolLine := regexp.MustCompile(`^\s*- protocol: (\w+)\s*$`)

	for line := range strings.SplitSeq(section, "\n") {
		switch {
		case strings.HasPrefix(line, "    - "):
			chartRules = append(chartRules, nil)
		case protocolLine.MatchString(line):
			require.NotEmpty(t, chartRules, "a port precedes the first egress rule")
			last := len(chartRules) - 1
			chartRules[last] = append(chartRules[last], protocolLine.FindStringSubmatch(line)[1])
		case portLine.MatchString(line):
			last := len(chartRules) - 1
			require.NotEmpty(t, chartRules[last], "a port line without a protocol")
			chartRules[last][len(chartRules[last])-1] += "/" + portLine.FindStringSubmatch(line)[1]
		}
	}

	netpol := render.ProxyNetworkPolicy(egressPolicyInput(true, egressTestRanges()))

	renderedRules := make([][]string, 0, len(netpol.Spec.Egress))
	for _, rule := range netpol.Spec.Egress {
		var ports []string

		for _, port := range rule.Ports {
			entry := string(*port.Protocol)
			if port.Port != nil {
				entry += "/" + port.Port.String()
			}

			ports = append(ports, entry)
		}

		renderedRules = append(renderedRules, ports)
	}

	assert.Equal(t, chartRules, renderedRules,
		"per-Gateway egress rules differ from the chart's shared-proxy rules")
}
