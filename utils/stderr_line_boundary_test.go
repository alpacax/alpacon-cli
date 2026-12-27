package utils

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestNoUntrackedStderrWrite keeps every stderr write on TrackedStderr: one the tracker misses can
// leave a line open, and the JSON error envelope then lands on that line.
func TestNoUntrackedStderrWrite(t *testing.T) {
	t.Parallel()
	const repoRoot = ".."
	var offenders []string
	sawTracker := false

	err := filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := filepath.Rel(repoRoot, path)
		if relErr != nil {
			return relErr
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			// pkg/testutil swaps os.Stderr for a pipe, and cannot import utils, whose tests import it.
			if rel == "pkg/testutil" || rel == "docs" || (rel != "." && strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if rel == "utils/stderr_line.go" {
			sawTracker = true
			return nil
		}
		if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		file, parseErr := parser.ParseFile(fset, path, nil, 0)
		if parseErr != nil {
			return parseErr
		}
		for _, pos := range untrackedStderr(file) {
			offenders = append(offenders, rel+":"+strconv.Itoa(fset.Position(pos).Line))
		}
		return nil
	})

	require.NoError(t, err)
	require.True(t, sawTracker, "the walk from %s never reached utils/stderr_line.go", repoRoot)
	assert.Empty(t, offenders, "write through utils.TrackedStderr(), or hand a child process utils.StderrForChild()")
}

func TestUntrackedStderrFindsEveryWayToWrite(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		imports string
		body    string
		want    int
	}{
		{"fmt write", `import "os"`, `fmt.Fprintln(os.Stderr, "x")`, 1},
		{"io WriteString", `import "os"`, `io.WriteString(os.Stderr, "x")`, 1},
		{"Write call", `import "os"`, `os.Stderr.Write(nil)`, 1},
		{"WriteString call", `import "os"`, `os.Stderr.WriteString("x")`, 1},
		{"parenthesized Write call", `import "os"`, `(os.Stderr).Write(nil)`, 1},
		{"import alias", `import sys "os"`, `fmt.Fprintln(sys.Stderr, "x")`, 1},
		{"second import of os", "import \"os\"\nimport sys \"os\"", `fmt.Fprintln(sys.Stderr, "x")`, 1},
		{"dot import", `import . "os"`, `fmt.Fprintln(Stderr, "x")`, 1},
		{"stored in a variable", `import "os"`, `w := os.Stderr; w.Write(nil)`, 1},
		{"stored in a field", `import "os"`, `c := conn{notice: os.Stderr}`, 1},
		{"handed to another writer", `import "os"`, `w := io.MultiWriter(buf, os.Stderr)`, 1},
		{"method value", `import "os"`, `write := os.Stderr.Write`, 1},
		{"address taken", `import "os"`, `p := &os.Stderr`, 1},
		{"terminal check", `import "os"`, `term.IsTerminal(int(os.Stderr.Fd()))`, 0},
		{"aliased terminal check", `import sys "os"`, `term.IsTerminal(int(sys.Stderr.Fd()))`, 0},
		{"comparison", `import "os"`, `same := f == os.Stderr`, 0},
		{"tracked write", `import "os"`, `fmt.Fprintln(utils.TrackedStderr(), os.Args)`, 0},
		{"comment", `import "os"`, `// fmt.Fprintln(os.Stderr)`, 0},
		{"another package's Stderr", `import "example.com/os2"`, `fmt.Fprintln(os2.Stderr)`, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			src := "package p\n" + tt.imports + "\nfunc f() {\n" + tt.body + "\n}\n"
			file, err := parser.ParseFile(token.NewFileSet(), "p.go", src, 0)
			require.NoError(t, err)

			assert.Len(t, untrackedStderr(file), tt.want)
		})
	}
}

// untrackedStderr returns where file uses os.Stderr other than to call Fd on it or compare it. Any
// other use counts, since a value stored or passed on is written where this walk cannot follow.
func untrackedStderr(file *ast.File) []token.Pos {
	locals := map[string]bool{}
	var found []token.Pos
	for _, spec := range file.Imports {
		if path, err := strconv.Unquote(spec.Path.Value); err != nil || path != "os" {
			continue
		}
		switch {
		case spec.Name == nil:
			locals["os"] = true
		case spec.Name.Name == ".":
			found = append(found, spec.Pos()) // leaves Stderr a bare identifier, so the import is the offense
		default:
			locals[spec.Name.Name] = true
		}
	}
	allowed := map[ast.Expr]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.BinaryExpr:
			allowed[ast.Unparen(node.X)] = true
			allowed[ast.Unparen(node.Y)] = true
		case *ast.SelectorExpr:
			if node.Sel.Name == "Fd" {
				allowed[ast.Unparen(node.X)] = true
			}
			if ident, ok := node.X.(*ast.Ident); ok && locals[ident.Name] && node.Sel.Name == "Stderr" && !allowed[node] {
				found = append(found, node.Pos())
			}
		}
		return true
	})
	return found
}
