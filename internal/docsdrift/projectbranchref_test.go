package docsdrift_test

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

const projectRepo = "lexfrei/cloudflare-tunnel-gateway-controller"

// projectRefPattern matches a URL into this repository that names a git
// ref, capturing the form (raw, blob, tree or a kustomize ?ref=) and the
// ref. A raw.githubusercontent.com URL may spell a branch as refs/heads/X.
var projectRefPattern = regexp.MustCompile(
	`raw\.githubusercontent\.com/` + regexp.QuoteMeta(projectRepo) + `/((?:refs/heads/)?[^/\s]+)/` +
		`|github\.com/` + regexp.QuoteMeta(projectRepo) + `/(raw|blob|tree)/([^/\s)#]+)` +
		`|github\.com/` + regexp.QuoteMeta(projectRepo) + `(?:\.git)?(?://[^\s?]*)?\?ref=([^&\s)"'` + "`" + `]+)`,
)

// browseOnMovingBranch lists the files allowed to link to this repository's
// files on a moving branch through blob/ or tree/, each with the reason. A
// page there points the reader at the source to read, not at a file to
// apply, and the newest copy is the one worth reading. Fetching forms (raw
// and ?ref=) on a moving branch are never allowed: the reader would install
// whatever the branch holds that day, not the release they run.
var browseOnMovingBranch = map[string]string{
	".github/pull_request_template.md":                                "links the contribution rules, which apply as they stand on master",
	"docs/development/contributing.md":                                "links the contribution rules, which apply as they stand on master",
	"docs/index.md":                                                   "links the license",
	"docs/reference/helm-chart.md":                                    "links the chart source and its README to browse",
	"docs/configuration/helm-values.md":                               "links the chart README to browse",
	"charts/cloudflare-tunnel-gateway-controller/README.md":           "links the example values files to browse",
	"charts/cloudflare-tunnel-gateway-controller/README.md.gotmpl":    "links the example values files to browse",
	"charts/cloudflare-tunnel-gateway-controller/templates/NOTES.txt": "links the example values files to browse",
}

type projectRef struct {
	file   string
	url    string
	ref    string
	browse bool
}

// pinnedRefPattern matches the refs that cannot move: a release tag, a
// full commit, or a placeholder the reader replaces with a tag. Every other
// ref is treated as a branch.
var pinnedRefPattern = regexp.MustCompile(`^(?:v\d+\.\d+\.\d+|[0-9a-f]{40}|\$\{VERSION\}|<tag>)$`)

func movingRef(ref string) bool {
	return !pinnedRefPattern.MatchString(ref)
}

func findProjectRefs(file, body string) []projectRef {
	matches := projectRefPattern.FindAllStringSubmatch(body, -1)
	found := make([]projectRef, 0, len(matches))
	for _, match := range matches {
		ref := projectRef{file: file, url: match[0]}
		switch {
		case match[1] != "":
			ref.ref = match[1]
		case match[3] != "":
			ref.ref = match[3]
			ref.browse = match[2] != "raw"
		default:
			ref.ref = match[4]
		}
		found = append(found, ref)
	}

	return found
}

func scanProjectRefs(t *testing.T) []projectRef {
	t.Helper()

	root := findRepoRoot(t)

	var found []projectRef
	err := walkRegularFiles(root, func(_, name string) bool { return skipWalkDir(name) }, func(path string) error {
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return fmt.Errorf("relativising %s: %w", path, relErr)
		}

		body, readErr := os.ReadFile(path)
		if readErr != nil {
			return fmt.Errorf("reading %s: %w", path, readErr)
		}
		found = append(found, findProjectRefs(filepath.ToSlash(rel), string(body))...)

		return nil
	})
	if err != nil {
		t.Fatalf("walking %s: %v", root, err)
	}

	return found
}

// TestProjectFilesAreNotFetchedFromAMovingBranch fails on a URL that fetches
// this repository's files from a branch, such as the CRD upgrade commands:
// Helm never upgrades crds/, so those commands are what moves the CRDs, and
// they must apply the CRDs of the release being installed.
func TestProjectFilesAreNotFetchedFromAMovingBranch(t *testing.T) {
	t.Parallel()

	found := scanProjectRefs(t)
	if len(found) == 0 {
		t.Fatal("the scan found no URL into this repository, so this test would pass without checking anything")
	}

	for _, ref := range found {
		if !movingRef(ref.ref) {
			continue
		}
		if ref.browse && browseOnMovingBranch[ref.file] != "" {
			continue
		}
		t.Errorf("%s points at %q on the moving ref %q; name a release tag, or a $VERSION the reader sets", ref.file, ref.url, ref.ref)
	}
}

// TestBrowseOnMovingBranchEntriesAreUsed keeps the allow-list from outliving
// the links it excuses.
func TestBrowseOnMovingBranchEntriesAreUsed(t *testing.T) {
	t.Parallel()

	used := map[string]bool{}
	for _, ref := range scanProjectRefs(t) {
		if ref.browse && movingRef(ref.ref) {
			used[ref.file] = true
		}
	}

	for file, why := range browseOnMovingBranch {
		if !used[file] {
			t.Errorf("browseOnMovingBranch names %s (%s), which has no blob/ or tree/ link on a moving branch", file, why)
		}
	}
}

func TestFindProjectRefsClassifiesForms(t *testing.T) {
	t.Parallel()

	raw := "https://raw.githubusercontent.com/" + projectRepo
	web := "https://github.com/" + projectRepo

	tests := []struct {
		name   string
		body   string
		ref    string
		browse bool
		moving bool
		none   bool
	}{
		{name: "raw on master", body: raw + "/master/charts/x.yaml", ref: "master", moving: true},
		{name: "raw on refs/heads", body: raw + "/refs/heads/main/x.yaml", ref: "refs/heads/main", moving: true},
		{name: "raw on a tag", body: raw + "/v6.2.1/x.yaml", ref: "v6.2.1"},
		{name: "raw on a reader variable", body: raw + "/${VERSION}/x.yaml", ref: "${VERSION}"},
		{name: "web raw on HEAD", body: web + "/raw/HEAD/x.yaml", ref: "HEAD", moving: true},
		{name: "blob on master", body: web + "/blob/master/LICENSE", ref: "master", browse: true, moving: true},
		{name: "tree on a tag", body: web + "/tree/v3.2.0/deploy", ref: "v3.2.0", browse: true},
		{name: "kustomize ref", body: web + "//deploy/rbac?ref=master", ref: "master", moving: true},
		{name: "kustomize ref with .git", body: web + ".git//deploy?ref=v6.2.1", ref: "v6.2.1"},
		{name: "raw on another branch", body: raw + "/gh-pages/x.yaml", ref: "gh-pages", moving: true},
		{name: "raw on a commit", body: raw + "/65d9f0e17a6d2f0c8f4e5b0a1c3d2e4f5a6b7c8d/x.yaml", ref: "65d9f0e17a6d2f0c8f4e5b0a1c3d2e4f5a6b7c8d"},
		{name: "raw on a tag placeholder", body: raw + "/<tag>/x.yaml", ref: "<tag>"},
		{name: "kustomize ref into another repository", body: web + "-fork//deploy?ref=master", none: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			found := findProjectRefs("f", tt.body)
			if tt.none {
				if len(found) != 0 {
					t.Fatalf("found %v in %q, want none", found, tt.body)
				}

				return
			}
			if len(found) != 1 {
				t.Fatalf("found %d refs in %q, want 1", len(found), tt.body)
			}
			got := found[0]
			if got.ref != tt.ref || got.browse != tt.browse || movingRef(got.ref) != tt.moving {
				t.Fatalf("got ref %q browse %v moving %v, want %q %v %v", got.ref, got.browse, movingRef(got.ref), tt.ref, tt.browse, tt.moving)
			}
		})
	}
}
