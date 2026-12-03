package cmd

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/alpacax/alpacon-cli/cmd/kube"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func noop(*cobra.Command, []string) error { return nil }

func buildRootWith(built **cobra.Command, extend func(ios *utils.IOStreams, root *cobra.Command)) cmdtest.Build {
	return func(ios *utils.IOStreams) *cobra.Command {
		root := newRootCmd(cmdtest.NoClient, ios)
		if extend != nil {
			extend(ios, root)
		}
		if built != nil {
			*built = root
		}
		return root
	}
}

func runCatalog(t *testing.T, build cmdtest.Build, args ...string) catalog {
	t.Helper()
	stdout, stderr, code := cmdtest.RunCaptured(build, append([]string{"commands"}, args...)...)
	require.Equal(t, 0, code, stderr)
	var doc catalog
	require.NoError(t, json.Unmarshal([]byte(stdout), &doc), "stdout: %s", stdout)
	return doc
}

func mustCatalogEntry(t *testing.T, doc catalog, path string) catalogCommand {
	t.Helper()
	at := slices.IndexFunc(doc.Commands, func(c catalogCommand) bool { return c.Path == path })
	require.GreaterOrEqual(t, at, 0, "no catalog entry for %s", path)
	return doc.Commands[at]
}

func catalogPaths(doc catalog) []string {
	paths := make([]string, len(doc.Commands))
	for i, c := range doc.Commands {
		paths[i] = c.Path
	}
	return paths
}

func catalogFlagNames(c catalogCommand) []string {
	names := make([]string, len(c.Flags))
	for i, f := range c.Flags {
		names[i] = f.Name
	}
	return names
}

func treeVisible(c *cobra.Command, fn func(*cobra.Command)) {
	fn(c)
	for _, sub := range c.Commands() {
		if !sub.Hidden && sub.Deprecated == "" {
			treeVisible(sub, fn)
		}
	}
}

func TestCatalogListsExactlyTheVisibleFlagsEachCommandDeclares(t *testing.T) {
	t.Parallel()
	var root *cobra.Command

	doc := runCatalog(t, buildRootWith(&root, nil))

	checked, visited := 0, 0
	treeVisible(root, func(c *cobra.Command) {
		visited++
		var want []string
		c.LocalFlags().VisitAll(func(f *pflag.Flag) {
			if !f.Hidden && f.Deprecated == "" && f.Name != "help" {
				want = append(want, f.Name)
			}
		})
		if !c.DisableFlagParsing {
			want = append(want, "help")
		}
		checked += len(want)
		assert.ElementsMatch(t, want, catalogFlagNames(mustCatalogEntry(t, doc, c.CommandPath())), "flags of %s", c.CommandPath())
	})
	assert.Len(t, doc.Commands, visited)
	assert.Greater(t, visited, 150, "the walk reached too little of the tree")
	assert.Greater(t, checked, 100, "the walk reached too few flags")
}

func TestCatalogPrintsTheDocumentShape(t *testing.T) {
	t.Parallel()
	build := buildRootWith(nil, func(_ *utils.IOStreams, root *cobra.Command) {
		probe := &cobra.Command{Use: "probe", Aliases: []string{"pr"}, Short: "Probe group", Long: "Probe long.", RunE: noop}
		probe.PersistentFlags().Bool("verbose", false, "say more")
		run := &cobra.Command{Use: "run NAME", Short: "Run a probe", Example: "  alpacon probe run x", RunE: noop}
		run.Flags().StringP("name", "n", "", "probe name")
		run.Flags().Int("count", 3, "how many")
		run.Flags().StringSlice("tags", nil, "tags to add")
		run.Flags().String("mode", "", "probe mode (required)")
		if err := run.MarkFlagRequired("name"); err != nil {
			panic(err)
		}
		raw := &cobra.Command{Use: "raw [flags] SERVER", Short: "Parse flags by hand", DisableFlagParsing: true, RunE: noop}
		run.Flags().Bool("sneaky", false, "a hidden flag")
		run.Flags().Bool("stale", false, "a deprecated flag")
		if err := run.Flags().MarkHidden("sneaky"); err != nil {
			panic(err)
		}
		if err := run.Flags().MarkDeprecated("stale", "use --mode"); err != nil {
			panic(err)
		}
		topic := &cobra.Command{Use: "topic", Short: "Read about probes"}
		secret := &cobra.Command{Use: "secret", Hidden: true, RunE: noop}
		secret.AddCommand(&cobra.Command{Use: "child", RunE: noop})
		old := &cobra.Command{Use: "old", Deprecated: "use run", RunE: noop}
		probe.AddCommand(run, raw, topic, secret, old)
		root.AddCommand(probe)
	})

	stdout, stderr, code := cmdtest.RunCaptured(build, "commands", "probe")

	require.Equal(t, 0, code, stderr)
	exitCodesJSON, err := json.Marshal(exitCodes)
	require.NoError(t, err)
	assert.JSONEq(t, fmt.Sprintf(`{
	  "version": %q,
	  "exit_codes": %s,
	  "inherited_flags": [
	    {"name": "output", "type": "string", "default": "", "usage": "Output format (table or json). Defaults to ALPACON_OUTPUT, then json for detected agents, otherwise table.", "required": false, "persistent": true}
	  ],
	  "commands": [
	    {"path": "alpacon probe", "kind": "group", "runnable": true, "aliases": ["pr"], "use": "probe", "short": "Probe group", "long": "Probe long.",
	     "flags": [
	       {"name": "help", "shorthand": "h", "type": "bool", "default": "false", "usage": "help for probe", "required": false, "persistent": false},
	       {"name": "verbose", "type": "bool", "default": "false", "usage": "say more", "required": false, "persistent": true}
	     ]},
	    {"path": "alpacon probe raw", "kind": "leaf", "runnable": true, "aliases": [], "use": "raw [flags] SERVER", "short": "Parse flags by hand",
	     "manual_flag_parsing": true, "flags": []},
	    {"path": "alpacon probe run", "kind": "leaf", "runnable": true, "aliases": [], "use": "run NAME", "short": "Run a probe", "example": "  alpacon probe run x",
	     "flags": [
	       {"name": "count", "type": "int", "default": "3", "usage": "how many", "required": false, "persistent": false},
	       {"name": "mode", "type": "string", "default": "", "usage": "probe mode (required)", "required": true, "persistent": false},
	       {"name": "name", "shorthand": "n", "type": "string", "default": "", "usage": "probe name", "required": true, "persistent": false},
	       {"name": "tags", "type": "stringSlice", "default": "[]", "usage": "tags to add", "required": false, "persistent": false},
	       {"name": "help", "shorthand": "h", "type": "bool", "default": "false", "usage": "help for run", "required": false, "persistent": false}
	     ]},
	    {"path": "alpacon probe topic", "kind": "topic", "runnable": false, "aliases": [], "use": "topic", "short": "Read about probes", "flags": [
	       {"name": "help", "shorthand": "h", "type": "bool", "default": "false", "usage": "help for topic", "required": false, "persistent": false}
	     ]}
	  ]
	}`, utils.Version, exitCodesJSON), stdout)
}

func TestCatalogPrintsJSONWhateverTheOutputFlag(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args []string
	}{
		{name: "table", args: []string{"--output", "table", "commands"}},
		{name: "json", args: []string{"commands", "--output", "json"}},
	}
	want, _, code := cmdtest.RunCaptured(buildRoot, "commands")
	require.Equal(t, 0, code)
	require.True(t, json.Valid([]byte(want)), "default output: %s", want)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			stdout, stderr, code := cmdtest.RunCaptured(buildRoot, tt.args...)

			require.Equal(t, 0, code, stderr)
			assert.Empty(t, stderr)
			assert.Equal(t, want, stdout)
		})
	}
}

func TestCatalogLimitsOutputToASubtree(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		args     []string
		wantRoot string
	}{
		{name: "group", args: []string{"work-session"}, wantRoot: "alpacon work-session"},
		{name: "group alias", args: []string{"ws"}, wantRoot: "alpacon workspace"},
		{name: "leaf", args: []string{"work-session", "create"}, wantRoot: "alpacon work-session create"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			doc := runCatalog(t, buildRoot, tt.args...)

			require.NotEmpty(t, doc.Commands)
			assert.Equal(t, tt.wantRoot, doc.Commands[0].Path)
			for _, path := range catalogPaths(doc) {
				assert.True(t, path == tt.wantRoot || strings.HasPrefix(path, tt.wantRoot+" "), "path outside the subtree: %s", path)
			}
			names := make([]string, len(doc.InheritedFlags))
			for i, f := range doc.InheritedFlags {
				names[i] = f.Name
			}
			assert.Equal(t, []string{"output"}, names)
		})
	}
}

func TestCatalogRefusesAPathThatNamesNoVisibleCommand(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		args       []string
		wantStderr string
	}{
		{name: "unknown child", args: []string{"work-session", "nope"}, wantStderr: `unknown command "nope" for "alpacon work-session"`},
		{name: "hidden command", args: []string{"kube", "credentials"}, wantStderr: `unknown command "credentials" for "alpacon kube"`},
		{name: "deprecated command", args: []string{"token", "acl", "ls"}, wantStderr: `unknown command "ls" for "alpacon token acl"`},
		{name: "typo", args: []string{"work-sesion"}, wantStderr: "Did you mean this?\n\twork-session"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			stdout, stderr, code := cmdtest.RunCaptured(buildRoot, append([]string{"commands"}, tt.args...)...)

			assert.Equal(t, utils.ExitCodeUsageError, code)
			assert.Empty(t, stdout)
			assert.Contains(t, stderr, tt.wantStderr)
		})
	}
}

func TestCatalogMarksCommandsThatParseTheirOwnFlags(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		path string
	}{
		{name: "exec", path: "alpacon exec"},
		{name: "websh", path: "alpacon websh"},
	}
	doc := runCatalog(t, buildRoot)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			entry := mustCatalogEntry(t, doc, tt.path)

			assert.Equal(t, "group", entry.Kind)
			assert.True(t, entry.Runnable, "%s runs on its own", tt.path)
			assert.True(t, entry.ManualFlagParsing, "%s parses its own flags", tt.path)
			assert.NotContains(t, catalogFlagNames(entry), "help")
			assert.Contains(t, entry.Long+entry.Example, "--work-session")
		})
	}
}

func TestCatalogListsEveryExitCodeConstantOnce(t *testing.T) {
	t.Parallel()
	file, err := parser.ParseFile(token.NewFileSet(), "../utils/error.go", nil, 0)
	require.NoError(t, err)
	want := []int{0}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			value := spec.(*ast.ValueSpec)
			name := value.Names[0].Name
			if !strings.HasPrefix(name, "ExitCode") {
				continue
			}
			require.Len(t, value.Values, 1, "%s must be a literal for this test to read it", name)
			lit, ok := value.Values[0].(*ast.BasicLit)
			require.True(t, ok, "%s must be a literal for this test to read it", name)
			code, err := strconv.Atoi(lit.Value)
			require.NoError(t, err, name)
			want = append(want, code)
		}
	}
	require.Greater(t, len(want), 1, "no ExitCode constants found; the walk matched nothing")

	doc := runCatalog(t, buildRoot)

	got := make([]int, len(doc.ExitCodes))
	for i, e := range doc.ExitCodes {
		got[i] = e.Code
		assert.NotEmpty(t, e.Meaning, "exit code %d", e.Code)
	}
	assert.ElementsMatch(t, want, got)
}

func TestCatalogLeavesOutKubeWhenTheSurfaceIsOff(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		enabled  bool
		wantKube bool
	}{
		{name: "surface on", enabled: true, wantKube: true},
		{name: "surface off", enabled: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			build := buildRootWith(nil, func(ios *utils.IOStreams, root *cobra.Command) {
				kube.ApplySurfaceGate(root, ios, tt.enabled)
			})

			doc := runCatalog(t, build)
			_, _, subtreeCode := cmdtest.RunCaptured(build, "commands", "kube")

			assert.Equal(t, tt.wantKube, slices.Contains(catalogPaths(doc), "alpacon kube"))
			assert.Equal(t, tt.wantKube, subtreeCode == 0, "commands kube exited %d", subtreeCode)
		})
	}
}

func TestQuickStartNamesTheCatalog(t *testing.T) {
	t.Parallel()
	ios, _, _ := utils.TestIOStreams()

	long := newRootCmd(cmdtest.NoClient, ios).Long

	_, quickStart, found := strings.Cut(long, "Quick start")
	require.True(t, found, "root Long lost its quick start: %s", long)
	assert.Contains(t, quickStart, "'alpacon commands'")
}
