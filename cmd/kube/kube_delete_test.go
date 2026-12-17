package kube

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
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
		args          []string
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
			wantMessage:   "Cluster 'prod-east' is connected, so it cannot be deleted. Uninstall the agent from the cluster first",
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
// cluster the lookup had found: the lookup runs again to tell a cluster that
// went from a surface that was turned off, and neither claims a delete.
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
			wantMessage:  "Cluster 'prod-east' was not deleted by this command: the cluster it looked up (ID " + deleteClusterID + ") is gone, and another cluster (ID 3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47) now has that name.",
			wantNoFooter: true,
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
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.Method + " " + r.URL.Path {
				case deleteListRoute:
					reply := cmdtest.Reply{Status: http.StatusOK, Body: deleteClusterList}
					if lookups.Add(1) > 1 {
						reply = tt.second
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
			build := func(ios *utils.IOStreams) *cobra.Command {
				return newKubeDeleteCmdWith(cmdtest.ClientFactory(ts), ios, kubeDeleteOptions{
					confirm:  func(string, ...any) (bool, error) { return true, nil },
					leftHere: func(string, string) bool { return false },
				})
			}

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
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case deleteListRoute:
			body := deleteClusterList
			if lookups.Add(1) > 1 {
				body = emptyClusterList
			}
			_, _ = w.Write([]byte(body))
		case deleteDetailRoute:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"detail":"Not found."}`))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(ts.Close)
	build := func(ios *utils.IOStreams) *cobra.Command {
		return newKubeDeleteCmdWith(cmdtest.ClientFactory(ts), ios, kubeDeleteOptions{
			confirm:  func(string, ...any) (bool, error) { return true, nil },
			leftHere: func(string, string) bool { return false },
		})
	}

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
	assert.NotEqual(t, "cli_error", envelope.ErrorCode)
}
