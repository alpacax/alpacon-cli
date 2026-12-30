package cmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/alpacax/alpacon-cli/cmd/iam"
	"github.com/alpacax/alpacon-cli/cmd/server"
	"github.com/alpacax/alpacon-cli/cmd/token"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const approvalID = "550e8400-e29b-41d4-a716-446655440000"
const recordID = "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47"

func TestPendingGroupCreate(t *testing.T) {
	in, writer, err := os.Pipe()
	require.NoError(t, err)
	old := os.Stdin
	os.Stdin = in
	t.Cleanup(func() { os.Stdin = old; _ = in.Close() })
	_, err = writer.WriteString("ops\nOperations\n\n\n1\nn\n")
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	fake := cmdtest.Server(t, map[string]cmdtest.Reply{
		"GET /api/iam/users/-/":     {Status: 200, Body: `{"is_staff":true}`},
		"GET /api/servers/servers/": {Status: 200, Body: `{"count":1,"results":[{"id":"` + recordID + `","name":"my-server"}]}`},
		"POST /api/iam/groups/":     {Status: 202, Body: `{"status":"pending_approval","approval_request_id":"` + approvalID + `","resource":{"name":"ops","servers":[]}}`},
	})
	stdout, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command { return iam.NewGroupCmd(fake.Factory(), ios) }, "create")
	assert.Equal(t, 4, code)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "waiting for approval")
	assert.Contains(t, stderr, "group was created")
	assert.Contains(t, stderr, approvalID)
	assert.Contains(t, stderr, "not been applied")
	assert.NotContains(t, stderr, "Success")
}

func TestPendingAssignmentUpdate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in editor is a shell script")
	}
	editor := filepath.Join(t.TempDir(), "editor")
	require.NoError(t, os.WriteFile(editor, []byte("#!/bin/sh\n/usr/bin/sed 's/\\[\\]/[\""+recordID+"\"]/' \"$1\" > \"$1.new\" && /bin/mv \"$1.new\" \"$1\"\n"), 0o700))
	t.Setenv("EDITOR", editor)
	for _, tc := range []struct{ name, path, field string }{
		{"group", "/api/iam/groups/", "servers"},
		{"server", "/api/servers/servers/", "groups"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.path + recordID + "/"
			resource := `{"name":"my-target","id":"` + recordID + `","` + tc.field + `":[]}`
			for _, result := range []struct {
				name   string
				status int
				body   string
			}{
				{"held", 202, `{"status":"pending_approval","resource":` + resource + `}`},
				{"saved", 200, resource},
			} {
				t.Run(result.name, func(t *testing.T) {
					fake := cmdtest.Server(t, map[string]cmdtest.Reply{
						"GET " + tc.path: {Status: 200, Body: `{"count":1,"results":[` + resource + `]}`},
						"GET " + path:    {Status: 200, Body: resource},
						"PATCH " + path:  {Status: result.status, Body: result.body},
					})
					stdout, stderr, code := cmdtest.RunJSON(func(ios *utils.IOStreams) *cobra.Command {
						if tc.name == "group" {
							return iam.NewGroupCmd(fake.Factory(), ios)
						}
						return server.NewServerCmd(fake.Factory(), ios)
					}, "update", "my-target")
					assert.Equal(t, 1, fake.Hits("PATCH "+path))
					if result.status == 200 {
						assert.Equal(t, 0, code)
						assert.Contains(t, stderr, "updated")
						assert.JSONEq(t, resource, stdout)
						return
					}
					assert.Equal(t, 4, code)
					assert.Empty(t, stderr)
					assert.Contains(t, stdout, "not been applied")
					assert.Contains(t, stdout, "The "+strings.TrimSuffix(tc.field, "s")+" assignments are waiting for approval")
					assert.Contains(t, stdout, "Approvals")
					assert.NotContains(t, stdout, "--wait")
					assert.NotContains(t, stdout, "Slack")
				})
			}
		})
	}
}

func TestPendingRegistrationToken(t *testing.T) {
	t.Parallel()
	const route = "POST /api/servers/registration-tokens/"
	const key = "example-once"
	const resource = `{"id":"` + recordID + `","name":"my-token","key":"` + key + `"}`
	args := []string{"token", "create", "--name", "my-token", "--groups", recordID}
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		code     int
		keyCount int
	}{
		{"pending", 202, `{"status":"pending_approval","approval_request_id":"` + approvalID + `","review_url":"LINK","resource":` + resource + `}`, 4, 1},
		{"missing review", 202, `{"status":"pending_approval","resource":` + resource + `}`, 4, 1},
		{"missing details", 202, `{"status":"pending_approval"}`, 4, 0},
		{"missing key", 201, `{"name":"my-token"}`, 1, 0},
		{"created", 201, resource, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, route, r.Method+" "+r.URL.Path)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(strings.ReplaceAll(tc.body, "LINK", "http://"+r.Host+"/approvals?selected="+approvalID)))
			}))
			defer ts.Close()
			build := func(ios *utils.IOStreams) *cobra.Command { return server.NewServerCmd(cmdtest.ClientFactory(ts), ios) }
			out, stderr, code := cmdtest.RunCaptured(build, args...)
			assert.Equal(t, tc.code, code)
			assert.Empty(t, out)
			assert.Equal(t, tc.keyCount, strings.Count(stderr, key))
			if tc.name == "missing key" {
				assert.Contains(t, stderr, "was created")
				assert.Contains(t, stderr, "alpacon server token ls")
			}
			if tc.code == 4 {
				assert.NotContains(t, stderr, "Success")
				assert.Contains(t, stderr, "cannot register servers")
				if tc.keyCount == 1 {
					assert.Contains(t, stderr, "Save this key now")
				}
				if tc.name == "pending" {
					assert.Contains(t, stderr, ts.URL+"/approvals?selected="+approvalID)
				}
			}
			out, stderr, code = cmdtest.RunJSON(build, args...)
			assert.Equal(t, tc.code, code)
			assert.Equal(t, tc.keyCount, strings.Count(out, key))
			assert.NotContains(t, stderr, key)
			if tc.name == "missing key" {
				assert.Contains(t, stderr, "was created")
				assert.Contains(t, stderr, "alpacon server token ls")
			}
			if tc.code == 4 {
				assert.Empty(t, stderr)
				var got map[string]any
				decoder := json.NewDecoder(strings.NewReader(out))
				decoder.UseNumber()
				require.NoError(t, decoder.Decode(&got))
				assert.Equal(t, false, got["ok"])
				assert.Equal(t, false, got["applied"])
				assert.Equal(t, json.Number("4"), got["exit_code"])
				assert.Equal(t, "pending_approval", got["status"])
				assert.Contains(t, got["message"], "cannot register servers")
				assert.NotContains(t, out, "Slack")
				assert.NotContains(t, out, "--wait")
				if tc.keyCount == 1 {
					token, ok := got["resource"].(map[string]any)
					require.True(t, ok)
					assert.Equal(t, key, token["key"])
				}
				if tc.name == "pending" {
					assert.Equal(t, map[string]any{"request_id": approvalID}, got["context"])
					assert.Equal(t, approvalID, got["request_id"])
					actions, ok := got["next_actions"].([]any)
					require.True(t, ok)
					require.Len(t, actions, 1)
					assert.Contains(t, actions[0], "url")
					assert.Contains(t, out, ts.URL+"/approvals?selected="+approvalID)
				}
			}
		})
	}
}

func TestPendingMemberAndACLAdds(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ command, endpoint string }{
		{"member add --group ops --user alex --role manager", "iam/memberships"},
		{"acl command add " + recordID + " --command uptime", "security/command-acl"},
		{"acl add " + recordID + " --command uptime", "security/command-acl"},
		{"acl file add " + recordID + " --path /tmp/example --action download", "security/file-acl"},
		{"acl server add " + recordID + " --server web", "security/server-acl"},
		{"acl server add " + recordID + " --servers web", "security/server-acl/bulk"},
	} {
		t.Run(tc.command, func(t *testing.T) {
			t.Parallel()
			route := "POST /api/" + tc.endpoint + "/"
			fake := cmdtest.Server(t, map[string]cmdtest.Reply{
				"GET /api/iam/groups/":      {Status: 200, Body: `{"count":1,"results":[{"name":"ops","id":"` + recordID + `"}]}`},
				"GET /api/iam/users/":       {Status: 200, Body: `{"count":1,"results":[{"username":"alex","id":"` + recordID + `"}]}`},
				"GET /api/servers/servers/": {Status: 200, Body: `{"count":1,"results":[{"name":"web","id":"` + recordID + `"}]}`},
				route:                       {Status: 202, Body: `{"status":"pending_approval","approval_request_id":"` + approvalID + `"}`},
			})
			build := func(ios *utils.IOStreams) *cobra.Command {
				if strings.HasPrefix(tc.command, "member") {
					return iam.NewGroupCmd(fake.Factory(), ios)
				}
				return token.NewTokenCmd(fake.Factory(), ios)
			}
			args := strings.Fields(tc.command)
			out, stderr, code := cmdtest.RunCaptured(build, args...)
			assert.Equal(t, 4, code, stderr)
			assert.Empty(t, out)
			assert.Contains(t, stderr, approvalID)
			assert.Contains(t, stderr, "waiting for approval")
			assert.Contains(t, stderr, "not been applied")
			assert.NotContains(t, stderr, "added")
			out, stderr, code = cmdtest.RunJSON(build, args...)
			assert.Equal(t, 2, fake.Hits(route))
			assert.Equal(t, 4, code, stderr)
			if strings.HasPrefix(tc.command, "acl add ") {
				assert.Equal(t, "Command \"add\" is deprecated, use 'alpacon token acl command add' instead\n", stderr)
			} else {
				assert.Empty(t, stderr)
			}
			var result struct {
				Applied *bool  `json:"applied"`
				Status  string `json:"status"`
				Message string `json:"message"`
				Exit    int    `json:"exit_code"`
				Context struct {
					ID string `json:"request_id"`
				} `json:"context"`
				Actions []utils.NextAction `json:"next_actions"`
			}
			require.NoError(t, json.Unmarshal([]byte(out), &result))
			require.NotNil(t, result.Applied)
			assert.False(t, *result.Applied)
			assert.Equal(t, "pending_approval", result.Status)
			assert.Equal(t, 4, result.Exit)
			assert.Equal(t, approvalID, result.Context.ID)
			assert.Contains(t, result.Message, "not been applied")
			require.Len(t, result.Actions, 1)
			assert.Contains(t, result.Actions[0].Description, "Approvals")
		})
	}
}
