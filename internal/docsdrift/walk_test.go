package docsdrift_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/cockroachdb/errors"
)

// walkRegularFiles calls visit for every regular file under root. Symlinks
// are neither followed nor visited: a link to a directory reads as a file
// and fails with "is a directory", and a link back up the tree would loop.
// skipDir, when non-nil, prunes a directory by its path and base name.
func walkRegularFiles(root string, skipDir func(path, name string) bool, visit func(path string) error) error {
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		if entry.IsDir() {
			if skipDir != nil && skipDir(path, entry.Name()) {
				return fs.SkipDir
			}

			return nil
		}

		if entry.Type()&fs.ModeSymlink != 0 {
			return nil
		}

		return visit(path)
	})
	if err != nil {
		return errors.Wrapf(err, "walk %s", root)
	}

	return nil
}

func TestWalkRegularFilesSkipsSymlinks(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	mustWrite := func(rel string) {
		t.Helper()

		path := filepath.Join(root, rel)

		err := os.MkdirAll(filepath.Dir(path), 0o750)
		if err != nil {
			t.Fatal(err)
		}

		err = os.WriteFile(path, []byte("x"), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}
	mustLink := func(target, rel string) {
		t.Helper()

		err := os.Symlink(target, filepath.Join(root, rel))
		if err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
	}

	mustWrite("a.md")
	mustWrite("sub/b.md")
	mustWrite("pruned/c.md")
	mustLink("sub", "dirlink")
	mustLink("a.md", "filelink.md")
	mustLink(".", "sub/loop")
	mustLink("missing", "dangling")

	var visited []string

	err := walkRegularFiles(root,
		func(_, name string) bool { return name == "pruned" },
		func(path string) error {
			_, readErr := os.ReadFile(path)
			if readErr != nil {
				return errors.Wrapf(readErr, "read %s", path)
			}

			rel, relErr := filepath.Rel(root, path)
			if relErr != nil {
				return errors.Wrapf(relErr, "relativize %s", path)
			}

			visited = append(visited, filepath.ToSlash(rel))

			return nil
		})
	if err != nil {
		t.Fatalf("walk failed on a tree with symlinks: %v", err)
	}

	slices.Sort(visited)

	if want := []string{"a.md", "sub/b.md"}; !slices.Equal(visited, want) {
		t.Fatalf("visited %v, want %v", visited, want)
	}
}
