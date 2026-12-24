package docsdrift_test

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const controllerRuntimeModule = "sigs.k8s.io/controller-runtime"

// controller-runtime v0.N is built against Kubernetes v0.(N+12). Nothing but
// upstream's habit keeps that pairing, so when it breaks this test fails on a
// batch that is complete and the constant is what to change.
const kubernetesMinorAheadOfControllerRuntime = 12

// The Kubernetes libraries are the k8s.io modules tagged v0.MINOR.PATCH with
// each Kubernetes release. That leaves out k8s.io modules on their own
// schedule: klog is on v2, utils and kube-openapi carry v0.0.0 pseudo-versions.
// controller-runtime tags its releases in the same form.
var releaseVersion = regexp.MustCompile(`^v0\.([1-9]\d*)\.\d+$`)

// A version of a release line that is not a release: v0.38.0-rc.1, or a
// pseudo-version cut from one. It cannot be compared, and skipping it would
// let a library sit on another minor unseen.
var unreleasedVersion = regexp.MustCompile(`^v0\.[1-9]\d*\.\d+[-+]`)

// TestKubernetesLibrariesMoveAsOneBatch keeps a Kubernetes bump from landing
// in pieces. Renovate groups k8s.io/* with controller-runtime, but a group
// only bundles what has been released: when the Kubernetes libraries have a
// new minor and controller-runtime does not yet, the group pull request
// arrives with the libraries alone, and it automerges if its required checks
// pass. This test holds that pull request red until controller-runtime joins.
func TestKubernetesLibrariesMoveAsOneBatch(t *testing.T) {
	t.Parallel()

	problem := kubernetesBatchProblem(goModRequirements(t, findRepoRoot(t)))
	if problem != "" {
		t.Fatal(problem)
	}
}

func TestKubernetesBatchProblem(t *testing.T) {
	t.Parallel()

	aligned := map[string]string{
		"k8s.io/api":                          "v0.37.4",
		"k8s.io/apimachinery":                 "v0.37.4",
		"k8s.io/client-go":                    "v0.37.0",
		"k8s.io/klog/v2":                      "v2.140.0",
		"k8s.io/utils":                        "v0.0.0-20261209134722-0fdc4ec4e9cd",
		"sigs.k8s.io/controller-runtime":      "v0.25.3",
		"sigs.k8s.io/gateway-api":             "v1.7.1",
		"github.com/cloudflare/cloudflare-go": "v7.16.0",
	}

	tests := []struct {
		name    string
		change  map[string]string
		wantAll []string
	}{
		{name: "one minor across the libraries, matching controller-runtime"},
		{
			name:   "patch versions may differ",
			change: map[string]string{"k8s.io/api": "v0.37.9", "sigs.k8s.io/controller-runtime": "v0.25.0"},
		},
		{
			name: "libraries moved without controller-runtime",
			change: map[string]string{
				"k8s.io/api": "v0.38.0", "k8s.io/apimachinery": "v0.38.0", "k8s.io/client-go": "v0.38.0",
			},
			wantAll: []string{"k8s.io/* is on v0.38", "controller-runtime v0.25.3", "built against v0.37", "controller-runtime v0.26"},
		},
		{
			name:    "controller-runtime moved without the libraries",
			change:  map[string]string{"sigs.k8s.io/controller-runtime": "v0.26.0"},
			wantAll: []string{"k8s.io/* is on v0.37", "controller-runtime v0.26.0", "built against v0.38"},
		},
		{
			name:    "libraries on two minors",
			change:  map[string]string{"k8s.io/client-go": "v0.38.0"},
			wantAll: []string{"more than one minor", "k8s.io/client-go v0.38.0", "k8s.io/api v0.37.4"},
		},
		{
			name:    "no controller-runtime requirement",
			change:  map[string]string{"sigs.k8s.io/controller-runtime": ""},
			wantAll: []string{"no requirement for sigs.k8s.io/controller-runtime"},
		},
		{
			name: "no Kubernetes library requirement",
			change: map[string]string{
				"k8s.io/api": "", "k8s.io/apimachinery": "", "k8s.io/client-go": "",
			},
			wantAll: []string{"no k8s.io library"},
		},
		{
			name:    "a library on a release candidate of another minor",
			change:  map[string]string{"k8s.io/api": "v0.38.0-rc.1"},
			wantAll: []string{"k8s.io/api v0.38.0-rc.1", "not a release"},
		},
		{
			name:    "a library on a pseudo-version cut from a release line",
			change:  map[string]string{"k8s.io/client-go": "v0.38.1-0.20261201000000-0123456789ab"},
			wantAll: []string{"k8s.io/client-go v0.38.1-0.20261201000000-0123456789ab", "not a release"},
		},
		{
			name:    "a pre-release of controller-runtime",
			change:  map[string]string{"sigs.k8s.io/controller-runtime": "v0.26.0-beta.0"},
			wantAll: []string{"sigs.k8s.io/controller-runtime v0.26.0-beta.0", "not a release"},
		},
		{
			name:    "a controller-runtime version this test cannot read",
			change:  map[string]string{"sigs.k8s.io/controller-runtime": "v1.0.0"},
			wantAll: []string{"sigs.k8s.io/controller-runtime v1.0.0", "v0.MINOR.PATCH"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			requirements := map[string]string{}
			for module, version := range aligned {
				requirements[module] = version
			}
			for module, version := range tt.change {
				if version == "" {
					delete(requirements, module)
				} else {
					requirements[module] = version
				}
			}

			got := kubernetesBatchProblem(requirements)
			if len(tt.wantAll) == 0 && got != "" {
				t.Fatalf("want no problem, got %q", got)
			}
			if len(tt.wantAll) > 0 && got == "" {
				t.Fatalf("want a problem naming %q, got none", tt.wantAll)
			}
			for _, want := range tt.wantAll {
				if !strings.Contains(got, want) {
					t.Errorf("problem %q does not name %q", got, want)
				}
			}
		})
	}
}

func TestGoModRequirements(t *testing.T) {
	t.Parallel()

	got := parseGoModRequirements(strings.Join([]string{
		"module example.com/m",
		"",
		"go 1.27.5",
		"",
		"require example.com/single v1.2.3",
		"",
		"require (",
		"\texample.com/direct v0.37.4",
		"\texample.com/indirect v2.0.0 // indirect",
		")",
		"",
		"exclude example.com/excluded v9.9.9",
		"",
		"replace example.com/replaced => example.com/fork v0.0.1",
		"",
		"replace (",
		"\texample.com/other v1.0.0 => example.com/other-fork v1.0.1",
		")",
	}, "\n"))

	want := map[string]string{
		"example.com/single":   "v1.2.3",
		"example.com/direct":   "v0.37.4",
		"example.com/indirect": "v2.0.0",
	}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for module, version := range want {
		if got[module] != version {
			t.Errorf("%s: got %q, want %q", module, got[module], version)
		}
	}
}

// kubernetesBatchProblem says why the Kubernetes libraries and
// controller-runtime in requirements do not belong to one batch, or returns
// an empty string when they do.
func kubernetesBatchProblem(requirements map[string]string) string {
	libraries := map[int][]string{}
	for module, version := range requirements {
		if !strings.HasPrefix(module, "k8s.io/") {
			continue
		}
		if unreleasedVersion.MatchString(version) {
			return fmt.Sprintf(
				"%s %s is not a release, so its place in the batch is unknown; require a released version",
				module, version,
			)
		}
		match := releaseVersion.FindStringSubmatch(version)
		if match == nil {
			continue
		}
		minor, _ := strconv.Atoi(match[1])
		libraries[minor] = append(libraries[minor], module+" "+version)
	}

	minors := make([]int, 0, len(libraries))
	for minor := range libraries {
		sort.Strings(libraries[minor])
		minors = append(minors, minor)
	}
	sort.Ints(minors)

	switch len(minors) {
	case 0:
		return "go.mod requires no k8s.io library tagged v0.MINOR.PATCH, so this test has nothing to compare"
	case 1:
	default:
		parts := make([]string, 0, len(minors))
		for _, minor := range minors {
			parts = append(parts, strings.Join(libraries[minor], ", "))
		}

		return "the k8s.io libraries are on more than one minor: " + strings.Join(parts, "; ") +
			"; they are released together and have to move together"
	}

	return controllerRuntimeProblem(minors[0], requirements[controllerRuntimeModule])
}

func controllerRuntimeProblem(kubernetesMinor int, controllerRuntime string) string {
	if controllerRuntime == "" {
		return "go.mod has no requirement for " + controllerRuntimeModule
	}

	if unreleasedVersion.MatchString(controllerRuntime) {
		return fmt.Sprintf(
			"%s %s is not a release, so what it is built against is unknown; require a released version",
			controllerRuntimeModule, controllerRuntime,
		)
	}

	match := releaseVersion.FindStringSubmatch(controllerRuntime)
	if match == nil {
		return fmt.Sprintf(
			"%s %s is not a v0.MINOR.PATCH version, so its pairing with the Kubernetes libraries is unknown; "+
				"read its go.mod and rewrite this test",
			controllerRuntimeModule, controllerRuntime,
		)
	}

	minor, _ := strconv.Atoi(match[1])
	builtAgainst := minor + kubernetesMinorAheadOfControllerRuntime
	if builtAgainst == kubernetesMinor {
		return ""
	}

	return fmt.Sprintf(
		"k8s.io/* is on v0.%d, but controller-runtime %s is built against v0.%d; "+
			"the two move together: k8s.io/* v0.%d goes with controller-runtime v0.%d",
		kubernetesMinor, controllerRuntime, builtAgainst,
		kubernetesMinor, kubernetesMinor-kubernetesMinorAheadOfControllerRuntime,
	)
}

// goModRequirements returns every module go.mod requires, with its version.
func goModRequirements(t *testing.T, root string) map[string]string {
	t.Helper()

	body, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatalf("reading go.mod: %v", err)
	}

	return parseGoModRequirements(string(body))
}

func parseGoModRequirements(goMod string) map[string]string {
	const directive = "require"

	requirements := map[string]string{}
	inBlock := false

	for _, line := range strings.Split(goMod, "\n") {
		fields := strings.Fields(line)

		switch {
		case len(fields) == 0:
		case inBlock && fields[0] == ")":
			inBlock = false
		case inBlock && len(fields) >= 2:
			requirements[fields[0]] = fields[1]
		case fields[0] == directive && len(fields) == 2 && fields[1] == "(":
			inBlock = true
		case fields[0] == directive && len(fields) >= 3:
			requirements[fields[1]] = fields[2]
		}
	}

	return requirements
}
