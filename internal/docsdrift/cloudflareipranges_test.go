package docsdrift_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// TestChartCloudflareIPRangesMatchPublishedList pins the chart's default
// egress allowlist to the copy of Cloudflare's published ranges kept in
// hack/cloudflare-ips. Both the controller's and the proxy's egress policies
// use this list, so a missing range blocks Cloudflare addresses inside it as
// soon as egress is restricted.
func TestChartCloudflareIPRangesMatchPublishedList(t *testing.T) {
	t.Parallel()

	repoRoot := findRepoRoot(t)

	valuesRaw, err := os.ReadFile(filepath.Join(repoRoot,
		"charts", "cloudflare-tunnel-gateway-controller", "values.yaml"))
	if err != nil {
		t.Fatalf("reading values.yaml: %v", err)
	}

	var values struct {
		NetworkPolicy struct {
			CloudflareIPRanges map[string][]string `json:"cloudflareIpRanges"`
		} `json:"networkPolicy"`
	}

	err = yaml.Unmarshal(valuesRaw, &values)
	if err != nil {
		t.Fatalf("parsing values.yaml: %v", err)
	}

	for _, family := range []string{"ipv4", "ipv6"} {
		published, err := os.ReadFile(filepath.Join(repoRoot, "hack", "cloudflare-ips", "ips-v"+family[3:]))
		if err != nil {
			t.Fatalf("reading the published %s list: %v", family, err)
		}

		want := strings.Fields(string(published))
		got := slices.Clone(values.NetworkPolicy.CloudflareIPRanges[family])

		slices.Sort(want)
		slices.Sort(got)

		if !slices.Equal(got, want) {
			t.Errorf("networkPolicy.cloudflareIpRanges.%s = %v, the published list is %v", family, got, want)
		}
	}
}
