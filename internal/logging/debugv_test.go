package logging_test

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/logging"
)

func TestDebugV_RendersAtExactlySlogDebug(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	handler := slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})
	logr.FromSlogHandler(handler).V(logging.DebugV).Info("probe")

	assert.Contains(t, buf.String(), `"level":"DEBUG","msg":"probe"`)
}

// TestLogrVerbosityIsAlwaysDebugV scans the project's own Go sources for logr
// V(...) calls: a verbosity above DebugV maps below slog's debug level and is
// dropped even when the binary runs at debug.
func TestLogrVerbosityIsAlwaysDebugV(t *testing.T) {
	t.Parallel()

	var offenders []string

	for _, root := range []string{"../../internal", "../../cmd"} {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}

			offenders = append(offenders, nonDebugVCalls(t, path)...)

			return nil
		})
		require.NoError(t, err)
	}

	assert.Empty(t, offenders, "logr V() calls must use logging.DebugV")
}

func nonDebugVCalls(t *testing.T, path string) []string {
	t.Helper()

	fset := token.NewFileSet()

	file, err := parser.ParseFile(fset, path, nil, 0)
	require.NoError(t, err)

	var found []string

	ast.Inspect(file, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok || len(call.Args) != 1 {
			return true
		}

		selector, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || selector.Sel.Name != "V" {
			return true
		}

		arg, ok := call.Args[0].(*ast.SelectorExpr)
		if !ok || arg.Sel.Name != "DebugV" {
			found = append(found, fset.Position(call.Pos()).String())
		}

		return true
	})

	return found
}
