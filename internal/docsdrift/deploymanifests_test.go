package docsdrift_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// TestDeploySampleTunnelIDMatchesCRDPattern applies the CRD's tunnelID
// pattern to the raw-manifest sample. A placeholder that is not a UUID makes
// `kubectl apply` of the sample fail validation before the reader has edited
// anything.
func TestDeploySampleTunnelIDMatchesCRDPattern(t *testing.T) {
	t.Parallel()

	root := findRepoRoot(t)

	tunnelID, ok := gatewayClassConfigSpecProperties(t)["tunnelID"].(map[string]any)
	if !ok {
		t.Fatal("CRD spec has no tunnelID property — the extraction shape drifted")
	}

	pattern, ok := tunnelID["pattern"].(string)
	if !ok || pattern == "" {
		t.Fatal("CRD tunnelID carries no pattern — the extraction shape drifted")
	}

	raw, err := os.ReadFile(filepath.Join(root, "deploy", "samples", "gatewayclassconfig.yaml"))
	if err != nil {
		t.Fatalf("reading sample: %v", err)
	}

	var sample struct {
		Spec struct {
			TunnelID string `json:"tunnelID"` //nolint:tagliatelle // CRD field name
		} `json:"spec"`
	}

	err = yaml.Unmarshal(raw, &sample)
	if err != nil {
		t.Fatalf("parsing sample: %v", err)
	}

	if !regexp.MustCompile(pattern).MatchString(sample.Spec.TunnelID) {
		t.Errorf("deploy/samples/gatewayclassconfig.yaml tunnelID %q does not match the CRD pattern %s", sample.Spec.TunnelID, pattern)
	}
}

// deployImageRef matches every reference to one of the project's images in
// the raw manifests, whether as `image:` or as the --proxy-image flag value,
// and by tag or by digest.
var deployImageRef = regexp.MustCompile(`ghcr\.io/lexfrei/cloudflare-tunnel-gateway-controller(?:-proxy)?[:@]([^\s"']+)`)

// deployImageTagPlaceholder is the tag the raw Deployment carries instead of
// a release. It is not a valid image reference, so an unedited apply leaves
// the pod in InvalidImageName naming the image, rather than running a stale
// release or retrying a pull of a tag that does not exist.
const deployImageTagPlaceholder = "<IMAGE_TAG>"

// TestDeployManifestImagesCarryTagPlaceholder keeps every project image
// reference in the raw Deployment on the placeholder. Nothing moves a real
// tag there on release, so any release it named would go stale.
func TestDeployManifestImagesCarryTagPlaceholder(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join(findRepoRoot(t), "deploy", "controller", "deployment.yaml"))
	if err != nil {
		t.Fatalf("reading deployment: %v", err)
	}

	refs := deployImageRef.FindAllStringSubmatch(string(raw), -1)
	if len(refs) == 0 {
		t.Fatal("no project image reference found in deploy/controller/deployment.yaml — the extraction regex drifted")
	}

	for _, ref := range refs {
		if ref[1] != deployImageTagPlaceholder {
			t.Errorf("%s: tag %q is not the placeholder %q", ref[0], ref[1], deployImageTagPlaceholder)
		}
	}
}

// TestManualInstallSedReplacesTagPlaceholder keeps the manual installation
// page's image-tag edit in step with the placeholder: a sed that does not
// match it leaves the file unapplyable while reporting success.
func TestManualInstallSedReplacesTagPlaceholder(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join(findRepoRoot(t), "docs", "operations", "manual-installation.md"))
	if err != nil {
		t.Fatalf("reading manual installation page: %v", err)
	}

	edits := regexp.MustCompile(`(?m)^sed .*deploy/controller/deployment\.yaml$`).FindAllString(string(raw), -1)
	if len(edits) == 0 {
		t.Fatal("no sed edit of deploy/controller/deployment.yaml found on the manual installation page — the extraction regex drifted")
	}

	for _, edit := range edits {
		if !strings.Contains(edit, deployImageTagPlaceholder) {
			t.Errorf("sed edit does not match the placeholder %q: %s", deployImageTagPlaceholder, edit)
		}
	}
}
