package kube

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	deleteClusterID     = "550e8400-e29b-41d4-a716-446655440000"
	deleteListRoute     = "GET /api/kubernetes/clusters/"
	deleteDetailRoute   = "DELETE /api/kubernetes/clusters/" + deleteClusterID + "/"
	deleteClusterList   = `{"count":1,"current":1,"next":null,"previous":null,"last":1,"results":[{"id":"` + deleteClusterID + `","name":"prod-east","is_connected":false}]}`
	replacedClusterList = `{"count":1,"current":1,"next":null,"previous":null,"last":1,"results":[{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","name":"prod-east","is_connected":false}]}`
	emptyClusterList    = `{"count":0,"current":1,"next":null,"previous":null,"last":1,"results":[]}`
)

// deleteBuild builds 'kube delete' against f with the given seams. confirm nil
// fails the test if the prompt is reached.
func deleteBuild(t *testing.T, f *cmdtest.Fake, confirm func(string, ...any) (bool, error), leftHere bool) cmdtest.Build {
	t.Helper()
	if confirm == nil {
		confirm = func(string, ...any) (bool, error) {
			t.Errorf("the prompt was shown")
			return false, nil
		}
	}
	return func(ios *utils.IOStreams) *cobra.Command {
		return newKubeDeleteCmdWith(f.Factory(), ios, kubeDeleteOptions{
			confirm:  confirm,
			leftHere: func(string, string) bool { return leftHere },
		})
	}
}

func TestKubeDeleteRemovesTheCluster(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		args      []string
		leftHere  bool
		wantInfo  string
		wantNoTip bool
	}{
		{name: "with yes", args: []string{"prod-east", "--yes"}, wantNoTip: true},
		{name: "short flag", args: []string{"prod-east", "-y"}, wantNoTip: true},
		{name: "context left here", args: []string{"prod-east", "-y"}, leftHere: true, wantInfo: "run 'alpacon kube logout prod-east' to remove it"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := cmdtest.Server(t, map[string]cmdtest.Reply{
				deleteListRoute:   {Status: http.StatusOK, Body: deleteClusterList},
				deleteDetailRoute: {Status: http.StatusNoContent},
			})

			stdout, stderr, code := cmdtest.RunCaptured(deleteBuild(t, f, nil, tt.leftHere), tt.args...)

			assert.Equal(t, 0, code, stderr)
			assert.Empty(t, stdout)
			assert.Contains(t, stderr, "Cluster deleted: prod-east")
			assert.Equal(t, 1, f.Hits(deleteDetailRoute))
			if tt.wantNoTip {
				assert.NotContains(t, stderr, "kube logout")
			} else {
				assert.Contains(t, stderr, tt.wantInfo)
			}
		})
	}
}

func TestKubeDeleteJSONNamesTheLogoutOnlyWhenALoginIsLeft(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		leftHere bool
		want     string
	}{
		{name: "nothing left", want: `{"cluster":"prod-east","id":"` + deleteClusterID + `","local_context":false}`},
		{name: "login left", leftHere: true, want: `{"cluster":"prod-east","id":"` + deleteClusterID + `","local_context":true,
			"next_actions":[{"command":"alpacon kube logout prod-east","description":"remove the cluster's kubeconfig context and saved kube session from this machine"}]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := cmdtest.Server(t, map[string]cmdtest.Reply{
				deleteListRoute:   {Status: http.StatusOK, Body: deleteClusterList},
				deleteDetailRoute: {Status: http.StatusNoContent},
			})

			stdout, stderr, code := cmdtest.RunJSON(deleteBuild(t, f, nil, tt.leftHere), "prod-east", "--yes")

			require.Equal(t, 0, code, stderr)
			assert.JSONEq(t, tt.want, stdout)
		})
	}
}

func TestKubeDeleteAsksBeforeAnyRequest(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		answer     bool
		wantDelete int
	}{
		{name: "declined", answer: false, wantDelete: 0},
		{name: "accepted", answer: true, wantDelete: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := cmdtest.Server(t, map[string]cmdtest.Reply{
				deleteListRoute:   {Status: http.StatusOK, Body: deleteClusterList},
				deleteDetailRoute: {Status: http.StatusNoContent},
			})
			var asked string
			confirm := func(msg string, args ...any) (bool, error) {
				asked = confirmText(msg, args...)
				return tt.answer, nil
			}

			_, stderr, code := cmdtest.RunCaptured(deleteBuild(t, f, confirm, false), "prod-east")

			assert.Equal(t, 0, code, stderr)
			assert.Equal(t, "Delete cluster 'prod-east', removing its role mappings and ending its open Kubernetes sessions?", asked)
			assert.Equal(t, tt.wantDelete, f.Hits(deleteDetailRoute))
			if tt.wantDelete == 0 {
				// Nothing at all reaches the server, the lookup included.
				assert.Zero(t, f.Hits(deleteListRoute))
			}
		})
	}
}

func confirmText(msg string, args ...any) string { return fmt.Sprintf(msg, args...) }

func TestKubeDeleteIsReachableAsRm(t *testing.T) {
	t.Parallel()
	ios, _, _ := utils.TestIOStreams()
	found, _, err := NewKubeCmd(cmdtest.NoClient, ios).Find([]string{"rm", "prod-east"})
	require.NoError(t, err)
	assert.Equal(t, "delete", found.Name())
}

// TestKubeDeleteWithoutATerminalNeedsYes uses the real prompt: go test has no
// terminal on stdin, so the confirmation fails before any request.
func TestKubeDeleteWithoutATerminalNeedsYes(t *testing.T) {
	t.Parallel()
	f := cmdtest.Server(t, map[string]cmdtest.Reply{})
	build := func(ios *utils.IOStreams) *cobra.Command {
		return newKubeDeleteCmdWith(f.Factory(), ios, kubeDeleteOptions{
			confirm:  utils.Confirm,
			leftHere: func(string, string) bool { return false },
		})
	}

	_, stderr, code := cmdtest.RunJSON(build, "prod-east")

	assert.Equal(t, utils.ExitCodeUsageError, code)
	assert.Contains(t, stderr, `"error_code":"confirmation_required"`)
}

func TestKubeDeleteRefusals(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		list          cmdtest.Reply
		del           *cmdtest.Reply
		wantCode      int
		wantMessage   string
		wantErrorCode string
		wantNoFooter  bool
		wantAbsent    string
	}{
		{
			name:          "connected cluster",
			list:          cmdtest.Reply{Status: http.StatusOK, Body: deleteClusterList},
			del:           &cmdtest.Reply{Status: http.StatusBadRequest, Body: `{"code":"cluster_cannot_be_deleted"}`},
			wantCode:      utils.ExitCodeGeneralError,
			wantMessage:   "Cluster 'prod-east' is connected, so it cannot be deleted. Uninstall the agent from the cluster first, with kubectl pointed at that cluster (by default 'helm uninstall alpamon-kube --namespace alpacon-system', or 'kubectl delete -f' with the manifest it was installed from), then run 'alpacon kube delete prod-east' again",
			wantErrorCode: "cluster_cannot_be_deleted",
		},
		{
			name:          "not a manager with a server hint",
			list:          cmdtest.Reply{Status: http.StatusOK, Body: deleteClusterList},
			del:           &cmdtest.Reply{Status: http.StatusForbidden, Body: `{"code":"permission_denied","detail":"Denied.","hint":"Ask a cluster manager."}`},
			wantCode:      utils.ExitCodeGeneralError,
			wantMessage:   "Ask a cluster manager.",
			wantErrorCode: "permission_denied",
			wantAbsent:    "You may not delete",
		},
		{
			name:          "not a manager",
			list:          cmdtest.Reply{Status: http.StatusOK, Body: deleteClusterList},
			del:           &cmdtest.Reply{Status: http.StatusForbidden, Body: `{"code":"permission_denied","detail":"You do not have permission to perform this action."}`},
			wantCode:      utils.ExitCodeGeneralError,
			wantMessage:   "You may not delete cluster 'prod-east'. A workspace admin, or an owner or manager of a group the cluster belongs to, can delete it.",
			wantErrorCode: "permission_denied",
		},
		{
			name:          "token without the scope",
			list:          cmdtest.Reply{Status: http.StatusOK, Body: deleteClusterList},
			del:           &cmdtest.Reply{Status: http.StatusForbidden, Body: `{"code":"api_token_scope_missing","detail":"The token lacks a scope."}`},
			wantCode:      utils.ExitCodeGeneralError,
			wantMessage:   "Failed to delete the cluster",
			wantErrorCode: "api_token_scope_missing",
		},
		{
			name:         "unknown cluster",
			list:         cmdtest.Reply{Status: http.StatusOK, Body: emptyClusterList},
			wantCode:     utils.ExitCodeGeneralError,
			wantMessage:  "Cluster 'prod-east' does not exist, or you cannot see it. Run 'alpacon kube ls' to list the clusters you can see.",
			wantNoFooter: true,
		},
		{
			name:         "kubernetes support off",
			list:         cmdtest.Reply{Status: http.StatusNotFound, Body: `{"detail":"Not found."}`},
			wantCode:     utils.ExitCodeGeneralError,
			wantMessage:  "Kubernetes support is not enabled on this workspace.",
			wantNoFooter: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			routes := map[string]cmdtest.Reply{deleteListRoute: tt.list}
			if tt.del != nil {
				routes[deleteDetailRoute] = *tt.del
			}
			f := cmdtest.Server(t, routes)

			stdout, stderr, code := cmdtest.RunCaptured(deleteBuild(t, f, nil, false), "prod-east", "--yes")

			assert.Equal(t, tt.wantCode, code)
			assert.Empty(t, stdout)
			assert.Contains(t, stderr, tt.wantMessage)
			assert.NotContains(t, stderr, "Cluster deleted")
			if tt.wantNoFooter {
				assert.NotContains(t, stderr, "report on")
			}
			if tt.wantAbsent != "" {
				assert.NotContains(t, stderr, tt.wantAbsent)
			}

			if tt.wantErrorCode == "" {
				return
			}
			_, jsonErr, jsonCode := cmdtest.RunJSON(deleteBuild(t, f, nil, false), "prod-east", "--yes")
			assert.Equal(t, tt.wantCode, jsonCode)
			var envelope struct {
				ErrorCode string `json:"error_code"`
			}
			require.NoError(t, json.Unmarshal([]byte(jsonErr), &envelope), jsonErr)
			assert.Equal(t, tt.wantErrorCode, envelope.ErrorCode)
		})
	}
}

// The help covers each way the agent is installed and the Secrets an uninstall
// leaves behind.
func TestKubeDeleteHelpCoversEveryInstall(t *testing.T) {
	t.Parallel()
	ios, _, _ := utils.TestIOStreams()
	long := newKubeDeleteCmd(cmdtest.NoClient, ios).Long
	for _, want := range []string{
		"helm uninstall alpamon-kube --namespace alpacon-system",
		"kubectl delete -f alpamon-kube.yaml",
		"kubectl delete secret alpamon-kube-credentials --namespace alpacon-system",
		"A registration Secret you created yourself",
	} {
		assert.Contains(t, long, want)
	}
}

func TestKubeDeleteRefusesABlankNameBeforeThePrompt(t *testing.T) {
	t.Parallel()
	f := cmdtest.Server(t, map[string]cmdtest.Reply{})

	_, stderr, code := cmdtest.RunCaptured(deleteBuild(t, f, nil, false), "  ")

	assert.Equal(t, utils.ExitCodeUsageError, code)
	assert.Contains(t, stderr, "cluster name is required")
}

func TestLoginLeftIn(t *testing.T) {
	t.Parallel()
	const (
		otherServer   = "https://other-ws.example.com/kube/c-9"
		unknownServer = "https://ws.example.com/kube/c-moved"
	)
	ours := kubeSessionRecord{Cluster: "prod-east", ClusterID: deleteClusterID, WorkspaceURL: "https://ws.example.com", ProxyURL: prodServer}
	theirs := kubeSessionRecord{Cluster: "prod-east", ClusterID: "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47", WorkspaceURL: "https://other-ws.example.com", ProxyURL: otherServer}
	tests := []struct {
		name    string
		servers []string // one kubeconfig file per server, each with an alpacon-prod-east context reaching it
		absent  bool     // read a kubeconfig path that does not exist
		records []kubeSessionRecord
		want    bool
	}{
		{name: "saved session for the cluster without a context", records: []kubeSessionRecord{ours}, want: true},
		{name: "context with no saved session", servers: []string{prodServer}, want: true},
		{name: "context of a same-named cluster in another workspace", servers: []string{otherServer}, records: []kubeSessionRecord{theirs}, want: false},
		{name: "saved session while the context reaches a same-named cluster", servers: []string{otherServer}, records: []kubeSessionRecord{ours, theirs}, want: false},
		{name: "saved session and its own context", servers: []string{prodServer}, records: []kubeSessionRecord{ours, theirs}, want: true},
		{name: "context reaching a server no saved session names", servers: []string{unknownServer}, records: []kubeSessionRecord{theirs}, want: true},
		{name: "saved session while the only context reaches a server no saved session names", servers: []string{unknownServer}, records: []kubeSessionRecord{ours}, want: false},
		{name: "own context beside one no saved session names", servers: []string{prodServer, unknownServer}, records: []kubeSessionRecord{ours}, want: false},
		{name: "two contexts no saved session names", servers: []string{prodServer, unknownServer}, want: false},
		{name: "own context in two files", servers: []string{prodServer, prodServer}, records: []kubeSessionRecord{ours}, want: true},
		{name: "context reaching no server with no saved session", servers: []string{""}, want: true},
		{name: "context reaching no server with its own saved session", servers: []string{""}, records: []kubeSessionRecord{ours}, want: true},
		{name: "context reaching no server with only another cluster's saved session", servers: []string{""}, records: []kubeSessionRecord{theirs}, want: false},
		{name: "nothing here", want: false},
		{name: "missing kubeconfig", absent: true, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var paths []string
			switch {
			case tt.absent:
				paths = []string{filepath.Join(t.TempDir(), "absent")}
			case len(tt.servers) == 0:
				paths = []string{kubeconfigWith(t, "other")}
			}
			for _, server := range tt.servers {
				paths = append(paths, kubeconfigWith(t, "other", [2]string{"prod-east", server}))
			}
			assert.Equal(t, tt.want, loginLeftIn(paths, tt.records, "prod-east", deleteClusterID))
		})
	}
}

// TestKubeDeleteReadsADeleteNotFoundAgain covers a 404 on the DELETE of a
// cluster the lookup had found: none of the second lookup's answers claims a delete.
func TestKubeDeleteReadsADeleteNotFoundAgain(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		second       cmdtest.Reply // the list's answer to the lookup after the 404
		wantMessage  string
		wantNoFooter bool
	}{
		{
			name:         "cluster gone",
			second:       cmdtest.Reply{Status: http.StatusOK, Body: emptyClusterList},
			wantMessage:  "Cluster 'prod-east' was not deleted by this command: it no longer exists, or you can no longer see it.",
			wantNoFooter: true,
		},
		{
			name:         "kubernetes support turned off",
			second:       cmdtest.Reply{Status: http.StatusNotFound, Body: `{"detail":"Not found."}`},
			wantMessage:  "Kubernetes support is not enabled on this workspace.",
			wantNoFooter: true,
		},
		{
			name:         "another cluster took the name",
			second:       cmdtest.Reply{Status: http.StatusOK, Body: replacedClusterList},
			wantMessage:  "Cluster 'prod-east' was not deleted by this command: the cluster it looked up (ID " + deleteClusterID + ") no longer exists or you can no longer see it, and another cluster (ID 3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47) now has that name. Run 'alpacon kube describe' with that name to check it before deleting anything.",
			wantNoFooter: true,
		},
		{
			name:        "agent blocked meanwhile",
			second:      cmdtest.Reply{Status: http.StatusForbidden, Body: testutil.AgentBlockedBody},
			wantMessage: testutil.AgentBlockedHint,
		},
		{
			name:        "cluster still listed",
			second:      cmdtest.Reply{Status: http.StatusOK, Body: deleteClusterList},
			wantMessage: "Failed to delete the cluster",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var lookups atomic.Int32
			build := deleteNotFoundBuild(t, tt.second, &lookups)

			_, stderr, code := cmdtest.RunCaptured(build, "prod-east", "--yes")

			assert.Equal(t, utils.ExitCodeGeneralError, code)
			assert.Contains(t, stderr, tt.wantMessage)
			assert.NotContains(t, stderr, "Cluster deleted")
			assert.NotContains(t, stderr, "was deleted")
			assert.Equal(t, int32(2), lookups.Load())
			if tt.wantNoFooter {
				assert.NotContains(t, stderr, "report on")
			}
		})
	}
}

// deleteNotFoundBuild builds 'kube delete' against a server whose DELETE
// answers 404 and whose cluster list answers second from the second lookup
// on, counting the lookups in lookups.
func deleteNotFoundBuild(t *testing.T, second cmdtest.Reply, lookups *atomic.Int32) cmdtest.Build {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case deleteListRoute:
			reply := cmdtest.Reply{Status: http.StatusOK, Body: deleteClusterList}
			if lookups.Add(1) > 1 {
				reply = second
			}
			w.WriteHeader(reply.Status)
			_, _ = w.Write([]byte(reply.Body))
		case deleteDetailRoute:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"detail":"Not found."}`))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(ts.Close)
	return func(ios *utils.IOStreams) *cobra.Command {
		return newKubeDeleteCmdWith(cmdtest.ClientFactory(ts), ios, kubeDeleteOptions{
			confirm:  func(string, ...any) (bool, error) { return true, nil },
			leftHere: func(string, string) bool { return false },
		})
	}
}

func TestLogoutActionQuotesTheClusterName(t *testing.T) {
	t.Parallel()
	const what = "remove the cluster's kubeconfig context and saved kube session from this machine"
	tests := []struct {
		name    string
		goos    string
		cluster string
		want    utils.NextAction
	}{
		{name: "plain name", goos: "linux", cluster: "prod-east", want: utils.NextAction{Command: "alpacon kube logout prod-east", Description: what}},
		{name: "posix quoting", goos: "linux", cluster: "prod east", want: utils.NextAction{Command: "alpacon kube logout 'prod east'", Description: what}},
		{name: "windows quoting", goos: "windows", cluster: "prod east", want: utils.NextAction{Command: `alpacon kube logout "prod east"`, Description: what}},
		{name: "windows name with no safe quoting", goos: "windows", cluster: "prod%east", want: utils.NextAction{Description: "run 'alpacon kube logout' with this cluster's name to " + what}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, logoutActionFor(tt.goos, tt.cluster))
		})
	}
}

func TestKubeDeleteGoneClusterKeepsTheDeleteNotFoundInJSON(t *testing.T) {
	t.Parallel()
	var lookups atomic.Int32
	build := deleteNotFoundBuild(t, cmdtest.Reply{Status: http.StatusOK, Body: emptyClusterList}, &lookups)

	_, stderr, code := cmdtest.RunJSON(build, "prod-east", "--yes")

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	var envelope struct {
		ErrorCode  string `json:"error_code"`
		HTTPStatus int    `json:"http_status"`
		Context    struct {
			Operation string `json:"operation"`
		} `json:"context"`
	}
	require.NoError(t, json.Unmarshal([]byte(stderr), &envelope), stderr)
	assert.Equal(t, http.StatusNotFound, envelope.HTTPStatus)
	assert.Equal(t, opKubeDelete, envelope.Context.Operation)
	assert.Equal(t, "http_404", envelope.ErrorCode)
}

// A workspace that requires MFA refuses the first DELETE with 401
// auth_mfa_required. The command takes the workspace's step-up and sends the
// DELETE again, and reports the delete when the second one passes.
// Serial: t.Setenv keeps the step-up from opening a browser.
func TestKubeDeleteSendsTheDeleteAgainAfterMFA(t *testing.T) {
	t.Setenv("ALPACON_NO_BROWSER", "1")
	var (
		mu       sync.Mutex
		deletes  int
		mfaLinks []string
	)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case deleteListRoute:
			_, _ = w.Write([]byte(deleteClusterList))
		case deleteDetailRoute:
			mu.Lock()
			deletes++
			call := deletes
			mu.Unlock()
			if call == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"code":"auth_mfa_required"}`))
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case "GET /api/auth0/mfa/":
			mu.Lock()
			mfaLinks = append(mfaLinks, r.URL.RawQuery)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"mfa_url":"https://auth.example.com/mfa?ticket=t-1"}`))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	newClient := func() (*client.AlpaconClient, error) {
		return &client.AlpaconClient{
			HTTPClient:    testutil.HandlerClient(handler),
			BaseURL:       testutil.StubBaseURL,
			WorkspaceName: "my-workspace",
		}, nil
	}
	build := func(ios *utils.IOStreams) *cobra.Command {
		return newKubeDeleteCmdWith(newClient, ios, kubeDeleteOptions{
			confirm:  func(string, ...any) (bool, error) { return true, nil },
			leftHere: func(string, string) bool { return false },
		})
	}

	var (
		stderr string
		code   int
	)
	synctest.Test(t, func(t *testing.T) {
		_, stderr, code = cmdtest.RunCaptured(build, "prod-east", "--yes")
	})

	assert.Equal(t, 0, code, stderr)
	assert.Contains(t, stderr, "Cluster deleted: prod-east")
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 2, deletes)
	require.Len(t, mfaLinks, 1)
	// A cluster belongs to the workspace, so the link names no server.
	assert.NotContains(t, mfaLinks[0], "server=")
}

// The refusal answers the address the DELETE was redirected to, so it says nothing of the cluster.
func TestKubeDeleteRedirectedToARefusalReportsTheOutcomeAsUnknown(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{name: "not_found", status: http.StatusNotFound, body: `{"detail":"Not found."}`},
		{name: "forbidden", status: http.StatusForbidden, body: `{"code":"permission_denied"}`},
		{name: "connected_cluster", status: http.StatusBadRequest, body: `{"code":"cluster_cannot_be_deleted"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var deletes atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.Method + " " + r.URL.Path {
				case deleteListRoute:
					if deletes.Load() > 0 {
						_, _ = w.Write([]byte(emptyClusterList))
						return
					}
					_, _ = w.Write([]byte(deleteClusterList))
				case deleteDetailRoute:
					deletes.Add(1)
					http.Redirect(w, r, "/result/", http.StatusSeeOther)
				default:
					w.WriteHeader(tt.status)
					_, _ = w.Write([]byte(tt.body))
				}
			}))
			defer ts.Close()
			build := func(ios *utils.IOStreams) *cobra.Command {
				return newKubeDeleteCmdWith(cmdtest.ClientFactory(ts), ios, kubeDeleteOptions{leftHere: func(string, string) bool { return false }})
			}

			_, stderr, code := cmdtest.RunJSON(build, "prod-east", "--yes")

			assert.Equal(t, utils.ExitCodeGeneralError, code)
			assert.Contains(t, stderr, `"outcome_unknown":true`)
			assert.Contains(t, stderr, "the server may already have acted on it")
			assert.Equal(t, int32(1), deletes.Load())
		})
	}
}
