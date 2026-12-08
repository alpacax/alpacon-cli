package kube

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alpacax/alpacon-cli/config"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	prodCluster = `{"id":"c-prod","name":"prod-east","provider":"eks","kube_version":"v1.31.2","agent_version":"0.1.0",
		"node_count":3,"status":null,"enabled":true,"groups":["g-1","g-2"],"tags":{"env":"prod","team":"infra"},
		"is_connected":true,"last_connectivity":"2026-09-30T08:15:42Z","last_synced_at":null,
		"added_at":"2026-09-18T01:02:03Z","updated_at":"2026-09-30T00:00:00Z"}`
	freshCluster = `{"id":"c-new","name":"fresh","provider":"unknown","kube_version":null,"agent_version":"",
		"node_count":null,"status":null,"enabled":true,"groups":[],"tags":{},
		"is_connected":false,"last_connectivity":null,"last_synced_at":null,
		"added_at":"2026-09-18T01:02:03Z","updated_at":"2026-09-30T00:00:00Z"}`
)

type namedCluster struct {
	name string
	body string
}

var (
	prod  = namedCluster{name: "prod-east", body: prodCluster}
	fresh = namedCluster{name: "fresh", body: freshCluster}
)

type fakeServer struct {
	clusters    []namedCluster
	detail      string
	failGroups  bool
	groupCalls  atomic.Int32
	detailCalls atomic.Int32
}

func (f *fakeServer) handler(t *testing.T) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/kubernetes/clusters/":
			var matched []string
			name := r.URL.Query().Get("name")
			for _, c := range f.clusters {
				if name == "" || name == c.name {
					matched = append(matched, c.body)
				}
			}
			_, _ = fmt.Fprintf(w, `{"count":%d,"current":1,"next":null,"previous":null,"last":1,"results":[%s]}`,
				len(matched), strings.Join(matched, ","))
		case "/api/kubernetes/clusters/c-prod/":
			f.detailCalls.Add(1)
			detail := f.detail
			if detail == "" {
				detail = prodCluster
			}
			_, _ = w.Write([]byte(detail))
		case "/api/iam/groups/":
			f.groupCalls.Add(1)
			if f.failGroups {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`{"count":2,"current":1,"next":null,"previous":null,"last":1,
				"results":[{"id":"g-1","name":"platform"},{"id":"g-2","name":"sre"}]}`))
		default:
			t.Errorf("unexpected request %s", r.URL.String())
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func setupKubeCommandConfig(t *testing.T, workspaceURL string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	require.NoError(t, config.CreateConfig(workspaceURL, "ws", "token", "", "", "", "", 0, false))
}

func withOutputFormat(t *testing.T, format string) {
	t.Helper()
	old := utils.OutputFormat
	utils.OutputFormat = format
	t.Cleanup(func() { utils.OutputFormat = old })
}

func clusterWithRBACDrift(state string) namedCluster {
	if state == "" {
		return prod
	}
	return namedCluster{name: prod.name, body: fmt.Sprintf(`%s,"rbac_drift":%q}`, strings.TrimSuffix(prod.body, "}"), state)}
}

// rbacDriftStates are the cluster rbac_drift values the list and describe
// tests cover: the three the server sends, a field an older server leaves
// out, and a value this build does not know, which is shown as sent.
var rbacDriftStates = []struct{ name, state, json string }{
	{name: "unverified", state: "unverified", json: `"unverified"`},
	{name: "clear", state: "clear", json: `"clear"`},
	{name: "degraded", state: "degraded", json: `"degraded"`},
	{name: "missing", json: "null"},
	{name: "future value", state: "new-state", json: `"new-state"`},
}

func TestKubeListRBACDriftTable(t *testing.T) {
	t.Parallel()
	for _, tt := range rbacDriftStates {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := &fakeServer{clusters: []namedCluster{clusterWithRBACDrift(tt.state), fresh}}
			ts := httptest.NewServer(f.handler(t))
			defer ts.Close()

			stdout, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command {
				return NewKubeCmd(apiClientTo(ts), ios)
			}, "ls")

			require.Equal(t, 0, code, stderr)
			assert.Regexp(t, `NAME\s+PROVIDER\s+KUBE VERSION\s+NODES\s+CONNECTED\s+ENABLED\s+RBAC DRIFT\s+AGENT VERSION`, stdout)
			assert.Regexp(t, `(?m)^prod-east +eks +v1\.31\.2 +3 +true +true +`+tt.state+` *0\.1\.0$`, stdout)
			assert.Regexp(t, `fresh\s+unknown\s+false\s+true`, stdout)
		})
	}
}

func TestKubeListRBACDriftJSON(t *testing.T) {
	t.Parallel()
	for _, tt := range rbacDriftStates {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := &fakeServer{clusters: []namedCluster{clusterWithRBACDrift(tt.state), fresh}}
			ts := httptest.NewServer(f.handler(t))
			defer ts.Close()

			stdout, stderr, code := cmdtest.RunJSON(func(ios *utils.IOStreams) *cobra.Command {
				return NewKubeCmd(apiClientTo(ts), ios)
			}, "ls")

			require.Equal(t, 0, code, stderr)
			assert.JSONEq(t, fmt.Sprintf(`[
				{"name":"prod-east","provider":"eks","kube_version":"v1.31.2","node_count":3,"connected":true,"enabled":true,"rbac_drift":%s,"agent_version":"0.1.0"},
				{"name":"fresh","provider":"unknown","kube_version":null,"node_count":null,"connected":false,"enabled":true,"rbac_drift":null,"agent_version":""}
			]`, tt.json), stdout)
		})
	}
}

func TestKubeListEmptyJSON(t *testing.T) {
	t.Parallel()
	f := &fakeServer{}
	ts := httptest.NewServer(f.handler(t))
	defer ts.Close()
	stdout, stderr, code := cmdtest.RunJSON(func(ios *utils.IOStreams) *cobra.Command {
		return NewKubeCmd(apiClientTo(ts), ios)
	}, "ls")

	require.Equal(t, 0, code, stderr)

	assert.JSONEq(t, `[]`, stdout)
}

func TestKubeDescribePrintsRows(t *testing.T) {
	t.Parallel()
	f := &fakeServer{clusters: []namedCluster{prod}}
	ts := httptest.NewServer(f.handler(t))
	defer ts.Close()
	stdout, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command {
		return NewKubeCmd(apiClientTo(ts), ios)
	}, "describe", "prod-east")

	require.Equal(t, 0, code, stderr)

	assert.Regexp(t, `FIELD\s+VALUE`, stdout)
	assert.Regexp(t, `ID\s+c-prod`, stdout)
	assert.Regexp(t, `Kube version\s+v1\.31\.2`, stdout)
	assert.Regexp(t, `Nodes\s+3`, stdout)
	assert.Regexp(t, `Connected\s+true`, stdout)
	assert.Regexp(t, `Groups\s+platform, sre`, stdout)
	assert.Regexp(t, `Tags\s+env=prod, team=infra`, stdout)
	assert.Equal(t, int32(1), f.groupCalls.Load())
}

func TestKubeDescribeRBACDrift(t *testing.T) {
	t.Parallel()
	for _, tt := range rbacDriftStates {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := &fakeServer{clusters: []namedCluster{prod}, detail: clusterWithRBACDrift(tt.state).body}
			ts := httptest.NewServer(f.handler(t))
			defer ts.Close()
			stdout, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command {
				return NewKubeCmd(apiClientTo(ts), ios)
			}, "describe", "prod-east")
			require.Equal(t, 0, code, stderr)
			assert.Regexp(t, `(?m)^RBAC drift +`+tt.state+`$`, stdout)
		})
	}
}

func TestKubeDescribeJSONIsRawBody(t *testing.T) {
	t.Parallel()
	detail := clusterWithRBACDrift("degraded").body
	f := &fakeServer{clusters: []namedCluster{prod}, detail: detail}
	ts := httptest.NewServer(f.handler(t))
	defer ts.Close()
	stdout, stderr, code := cmdtest.RunJSON(func(ios *utils.IOStreams) *cobra.Command {
		return NewKubeCmd(apiClientTo(ts), ios)
	}, "describe", "prod-east")

	require.Equal(t, 0, code, stderr)

	assert.JSONEq(t, detail, stdout)
	assert.Equal(t, int32(1), f.detailCalls.Load())
	assert.Equal(t, int32(0), f.groupCalls.Load(), "the raw response keeps group IDs, so no name lookup is needed")
}

// Serial: the group lookup warning comes from api/kubernetes, which writes to the process stderr.
func TestKubeDescribeGroupLookupFailureShowsUUIDs(t *testing.T) {
	f := &fakeServer{clusters: []namedCluster{prod}, failGroups: true}
	ts := httptest.NewServer(f.handler(t))
	defer ts.Close()
	stdout, stderr, code := runKubeCommandWith(t, apiClientTo(ts), utils.OutputFormatTable, "describe", "prod-east")

	require.Equal(t, 0, code, stderr)

	assert.Regexp(t, `Groups\s+g-1, g-2`, stdout)
	assert.Contains(t, stderr, "Could not resolve group names")
}

// Serial: it reads the package-level KubeCmd.
func TestKubeCommandNamesAndAliases(t *testing.T) {
	t.Parallel()
	kubeCmd := NewKubeCmd(cmdtest.NoClient, utils.Stdio)
	assert.Equal(t, "kube", kubeCmd.Name())
	assert.Equal(t, []string{"k8s", "clusters"}, kubeCmd.Aliases)
	for name, aliases := range map[string][]string{"ls": {"list"}, "describe": {"desc"}} {
		sub, _, err := kubeCmd.Find([]string{name})
		require.NoError(t, err)
		assert.Equal(t, aliases, sub.Aliases)
	}

	for _, path := range [][]string{{"ls"}, {"list"}, {"describe"}, {"desc"}, {"config"}, {"login"}, {"credentials"}, {"proxy"}, {"logout"}, {"sessions"}, {"mfa"}} {
		found, _, err := kubeCmd.Find(path)
		require.NoError(t, err, "%v", path)
		assert.NotSame(t, kubeCmd, found, "%v must resolve to a subcommand", path)
	}
}

func TestKubeConfigNextStepNamesAFileKubectlDoesNotRead(t *testing.T) {
	dir := t.TempDir()
	read := filepath.Join(dir, "read")
	t.Setenv("KUBECONFIG", read)
	withOutputFormat(t, utils.OutputFormatTable)

	tests := []struct {
		name    string
		written string
		want    string
	}{
		{name: "file kubectl reads", written: read, want: "Next: kubectl get pods -A"},
		{name: "separate file", written: filepath.Join(dir, "alpacon"), want: "Next: kubectl --kubeconfig " + mustShellWord(t, filepath.Join(dir, "alpacon")) + " get pods -A"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, stderr := testutil.CaptureOutput(t, func() {
				_ = printKubeConfigResult(utils.Stdio, os.Stdout, &kubeConfigResult{Context: "alpacon-prod-east", Kubeconfig: tt.written}, false)
			})

			assert.Contains(t, stderr, tt.want)
		})
	}
}

func TestShellQuoteFor(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		goos string
		in   string
		want string
	}{
		{name: "plain path", goos: "linux", in: "/home/alice/.kube/alpacon", want: "/home/alice/.kube/alpacon"},
		{name: "space", goos: "linux", in: "/tmp/my kube", want: "'/tmp/my kube'"},
		{name: "single quote", goos: "darwin", in: "/tmp/it's", want: `'/tmp/it'\''s'`},
		{name: "leading tilde stays literal", goos: "linux", in: "~/kc", want: "'~/kc'"},
		{name: "dollar sign", goos: "linux", in: "/tmp/$HOME", want: "'/tmp/$HOME'"},
		{name: "empty", goos: "linux", in: "", want: "''"},
		{name: "windows plain path", goos: "windows", in: `C:\Users\alice\.kube\alpacon`, want: `C:\Users\alice\.kube\alpacon`},
		{name: "windows space", goos: "windows", in: `C:\Users\Alice Kim\kc`, want: `"C:\Users\Alice Kim\kc"`},
		{name: "windows apostrophe", goos: "windows", in: `C:\Users\o'brien\kc`, want: `"C:\Users\o'brien\kc"`},
		{name: "windows empty", goos: "windows", in: "", want: `""`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, shellQuoteFor(tt.goos, tt.in))
		})
	}
}

func TestKubeConfigWarnsOnlyWhenAnEarlierFileCanOverride(t *testing.T) {
	dir := t.TempDir()
	first, second := filepath.Join(dir, "first"), filepath.Join(dir, "second")
	t.Setenv("KUBECONFIG", first+string(os.PathListSeparator)+second)
	withOutputFormat(t, utils.OutputFormatTable)

	tests := []struct {
		name    string
		written string
		warned  bool
	}{
		{name: "first file", written: first},
		{name: "later file", written: second, warned: true},
		{name: "file outside KUBECONFIG", written: filepath.Join(dir, "other")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, stderr := testutil.CaptureOutput(t, func() {
				_ = printKubeConfigResult(utils.Stdio, os.Stdout, &kubeConfigResult{Context: "alpacon-prod-east", Kubeconfig: tt.written}, false)
			})

			if tt.warned {
				assert.Contains(t, stderr, "KUBECONFIG lists files before")
			} else {
				assert.NotContains(t, stderr, "KUBECONFIG lists files before")
			}
		})
	}
}

func TestKubeConfigWarnsWhenTheSessionOpenedOnADriftedCluster(t *testing.T) {
	t.Parallel()
	const (
		complete   = `{"cluster_external_grants":2,"namespaced_external_grants":1,"incomplete":false,"checked_at":"2026-11-10T09:00:00Z","policy":"warn"}`
		incomplete = `{"cluster_external_grants":0,"namespaced_external_grants":3,"incomplete":true,"checked_at":"2026-11-10T09:00:00Z","policy":"warn"}`
	)
	tests := []struct {
		name    string
		format  string
		warning string
		want    string // "" means no warning line at all
	}{
		{name: "no warning", format: utils.OutputFormatTable},
		{name: "null warning", format: utils.OutputFormatTable, warning: `null`},
		{
			name: "warning", format: utils.OutputFormatTable, warning: complete,
			want: `Warning: Cluster "prod-east" has RBAC bindings made outside Alpacon that widen what this session's identity may do (external grants: 2 cluster-wide, 1 namespaced); the workspace policy allows the session anyway.`,
		},
		{
			name: "warning under json output", format: utils.OutputFormatJSON, warning: complete,
			want: `Warning: Cluster "prod-east" has RBAC bindings made outside Alpacon that widen what this session's identity may do (external grants: 2 cluster-wide, 1 namespaced); the workspace policy allows the session anyway.`,
		},
		{
			name: "incomplete check", format: utils.OutputFormatTable, warning: incomplete,
			want: `Warning: Cluster "prod-east" has RBAC bindings made outside Alpacon that widen what this session's identity may do (external grants: at least 3 namespaced; the cluster's check did not finish); the workspace policy allows the session anyway.`,
		},
		{
			name: "warning that does not decode", format: utils.OutputFormatTable, warning: `"degraded"`,
			want: `Warning: Cluster "prod-east" has RBAC bindings made outside Alpacon that widen what this session's identity may do; the workspace policy allows the session anyway.`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result := kubeLoginResult{kubeConfigResult: kubeConfigResult{
				Context: "alpacon-prod-east", Kubeconfig: filepath.Join(t.TempDir(), "config"), clusterName: "prod-east",
			}}
			if tt.warning != "" {
				result.RBACDriftWarning = json.RawMessage(tt.warning)
			}
			for _, p := range []struct {
				name string
				run  func(*utils.IOStreams)
			}{
				{name: "kube config", run: func(ios *utils.IOStreams) { _ = printKubeConfigResult(ios, ios.Out, &result.kubeConfigResult, false) }},
				{name: "kube login", run: func(ios *utils.IOStreams) { _ = printKubeLoginResult(ios, ios.Out, result, false, time.Now()) }},
			} {
				t.Run(p.name, func(t *testing.T) {
					t.Parallel()
					ios, out, errOut := utils.TestIOStreams()
					require.NoError(t, ios.SetOutputFormat(tt.format))
					p.run(ios)
					stdout, stderr := out.String(), errOut.String()
					if tt.want == "" {
						assert.NotContains(t, stderr, "RBAC", p.name)
					} else {
						assert.Contains(t, stderr, tt.want+"\n", p.name)
						assert.NotContains(t, stdout, "Warning:", p.name)
					}
					if tt.format == utils.OutputFormatJSON {
						var fields map[string]json.RawMessage
						require.NoError(t, json.Unmarshal([]byte(stdout), &fields), p.name)
						assert.JSONEq(t, tt.warning, string(fields["rbac_drift_warning"]), p.name)
					}
				})
			}
		})
	}
}

func mustShellWord(t *testing.T, s string) string {
	t.Helper()
	word, ok := shellWord(s)
	require.True(t, ok, "test path %q has no literal shell word here", s)
	return word
}

func TestShellWordForRefusesWhatAWindowsShellWouldExpand(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, goos, in, want string
		ok                   bool
	}{
		{"windows plain path", "windows", `C:\Users\alice\config`, `C:\Users\alice\config`, true},
		{"windows space", "windows", `C:\Team Name\config`, `"C:\Team Name\config"`, true},
		{"windows dollar", "windows", `C:\Team $Name\config`, "", false},
		{"windows backtick", "windows", "C:\\a`b\\config", "", false},
		{"windows percent", "windows", `C:\%USERPROFILE%\config`, "", false},
		{"posix dollar is quoted literally", "linux", "/home/a $b/config", `'/home/a $b/config'`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := shellWordFor(tt.goos, tt.in)
			assert.Equal(t, tt.ok, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}
