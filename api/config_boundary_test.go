package api

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alpacax/alpacon-cli/config"
)

const configPkgPath = "github.com/alpacax/alpacon-cli/config"

// configReaders answer a question out of the config file, LoadConfig by way of
// the others calling it inside. Writes load it too but hand nothing back.
var configReaders = map[string]bool{
	"LoadConfig":              true,
	"IsSaaS":                  true,
	"GetActiveWorkSession":    true,
	"GetActiveWorkSessionFor": true,
	"ResolveAuthMethod":       true,
}

// The walk matches on name, so renaming a reader would leave it nothing to find
// and the guard would pass with nothing checked. These break the build instead.
var (
	_ = config.LoadConfig
	_ = config.IsSaaS
	_ = config.GetActiveWorkSession
	_ = config.GetActiveWorkSessionFor
	_ = config.ResolveAuthMethod
)

type configRead struct {
	path, fn, reader string
}

// TestConfigIsReadOnlyWhereAllowed protects the workspace identity pinned to the client.
func TestConfigIsReadOnlyWhereAllowed(t *testing.T) {
	t.Parallel()
	allowed := []configRead{
		{path: "client/client.go", fn: "NewAlpaconAPIClient", reader: "LoadConfig"},            // Pin the workspace to the client.
		{path: "client/client.go", fn: "(*AlpaconClient).refreshLocked", reader: "LoadConfig"}, // Get the stored refresh token, refuse a changed login, reuse another process's renewal.
	}
	var found []configRead
	var offenders []string
	// Not go list, which leaves out files built only for another platform.
	for _, root := range []string{".", "../client"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
			if err != nil {
				return err
			}
			repoPath := filepath.ToSlash(filepath.Join("api", path))
			switch local := importName(file, configPkgPath); local {
			case "":
			case ".":
				// A dot import makes readers bare identifiers the selector walk cannot attribute.
				offenders = append(offenders, repoPath+" dot-imports config")
			default:
				found = append(found, readsConfig(file, repoPath, local)...)
			}
			return nil
		})
		require.NoError(t, err)
	}

	assert.Empty(t, offenders, "import config by name so its reads can be checked")
	assert.ElementsMatch(t, allowed, found, "take the workspace from the client instead of a new config read; drop an allowed entry whose read is gone")
}

// readsConfig also counts readers handed off as values.
func readsConfig(file *ast.File, path, local string) []configRead {
	var reads []configRead
	for _, decl := range file.Decls {
		var fn string
		if function, ok := decl.(*ast.FuncDecl); ok {
			fn = function.Name.Name
			if function.Recv != nil {
				fn = "(" + types.ExprString(function.Recv.List[0].Type) + ")." + fn
			}
		}
		ast.Inspect(decl, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok || !configReaders[sel.Sel.Name] {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == local {
				reads = append(reads, configRead{path: path, fn: fn, reader: sel.Sel.Name})
			}
			return true
		})
	}
	return reads
}
