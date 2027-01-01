package cmd

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"

	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInvocationOutputFailure(t *testing.T) {
	t.Parallel()
	const id = "550e8400-e29b-41d4-a716-446655440000"
	full := errors.New("disk full")
	for _, tc := range []struct {
		name, format string
		args         []string
		writeErr     error
		want         string
	}{
		{"list", "json", []string{"note", "ls"}, full, "disk full"},
		{"detail", "json", []string{"note", "describe", id}, full, "disk full"},
		{"table", "table", []string{"note", "ls"}, full, "disk full"},
		{"empty list", "json", []string{"server", "ls"}, nil, io.ErrShortWrite.Error()},
		{"completion", "json", []string{"completion", "bash"}, full, "disk full"},
		{"closed pipe", "json", []string{"note", "ls"}, syscall.EPIPE, ""},
		{"refused response", "json", []string{"api", "/test"}, full, "disk full"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := cmdtest.Server(t, map[string]cmdtest.Reply{
				"GET /api/servers/notes/":            {Status: 200, Body: `{"count":1,"results":[{"content":"hello"}]}`},
				"GET /api/servers/notes/" + id + "/": {Status: 200, Body: `{"content":"hello"}`},
				"GET /api/servers/servers/":          {Status: 200, Body: `{"count":0,"results":[]}`},
				"GET /test":                          {Status: 403, Body: `{"code":"permission_denied"}`},
			})
			ios, _, stderr := utils.TestIOStreams()
			out := &testutil.LimitedOutput{Remaining: 2, Err: tc.writeErr}
			ios.Out = out
			root := newRootCmd(fake.Factory(), ios)
			root.SetOut(out)
			cmd, err := executeInvocation(root, ios, tc.args, func(string) string { return tc.format }, false, func() bool { return true }, nil)
			require.Zero(t, out.Remaining, stderr.String())
			if tc.want == "" {
				require.NoError(t, err)
				assert.Empty(t, stderr.String())
				return
			}
			require.Error(t, err)
			exit := ios.CommandExitError(cmd, tc.args, err)
			require.Equal(t, 1, exit.Code)
			ios.PrintExitError(exit)
			assert.Contains(t, stderr.String(), tc.want)
			if ios.IsJSON() {
				var envelope utils.JSONErrorEnvelope[map[string]any]
				require.NoError(t, json.Unmarshal(stderr.Bytes(), &envelope), stderr.String())
				assert.Contains(t, envelope.Message, tc.want)
				if tc.args[0] == "api" {
					assert.Equal(t, 403, envelope.HTTPStatus)
					assert.Equal(t, "permission_denied", envelope.ErrorCode)
					assert.Contains(t, envelope.Message, "HTTP 403")
				}
			}
		})
	}
}

func TestMutationOutputFailure(t *testing.T) {
	t.Parallel()
	t.Run("pending registration token", func(t *testing.T) {
		t.Parallel()
		const key = "example-once"
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "POST /api/servers/registration-tokens/", r.Method+" "+r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"status":"pending_approval","approval_request_id":"` + approvalID + `","review_url":"http://` + r.Host + `/approvals?selected=` + approvalID + `","resource":{"id":"` + recordID + `","key":"` + key + `"}}`))
		}))
		defer ts.Close()
		ios, _, stderr := utils.TestIOStreams()
		ios.Out = &testutil.LimitedOutput{Remaining: 4, Err: errors.New("disk full")}
		args := []string{"server", "token", "create", "--name", "my-token", "--groups", recordID}
		root := newRootCmd(cmdtest.ClientFactory(ts), ios)
		cmd, err := executeInvocation(root, ios, args, func(string) string { return "json" }, false, func() bool { return true }, nil)
		require.Error(t, err)
		exit := ios.CommandExitError(cmd, args, err)
		assert.Equal(t, utils.ExitCodePendingApproval, exit.Code)
		ios.PrintExitError(exit)
		notice := stderr.String()
		assert.Contains(t, notice, "disk full")
		assert.Contains(t, notice, "Request ID: "+approvalID)
		assert.Contains(t, notice, ts.URL+"/approvals?selected="+approvalID)
		assert.Contains(t, notice, recordID)
		assert.Contains(t, notice, "alpacon server token ls")
		assert.NotContains(t, notice, key)
		assert.NotContains(t, notice, "Save the one-time key")
	})
	const id = "550e8400-e29b-41d4-a716-446655440000"
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"tag", []string{"server", "tag", "set", "my-server", "team=qa"}, "Tags on server"},
		{"api write", []string{"api", "-X", "POST", "/test"}, "HTTP 201"},
		{"upload trigger", []string{"api", "/api/webftp/uploads/" + id + "/upload/"}, "HTTP 202"},
		{"read", []string{"api", "/test"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := cmdtest.Server(t, map[string]cmdtest.Reply{
				"GET /api/servers/servers/":                   {Status: 200, Body: `{"results":[{"id":"` + id + `","name":"my-server","tags":{}}]}`},
				"PATCH /api/servers/servers/" + id + "/tags/": {Status: 200, Body: `{"tags":{"team":"qa"}}`},
				"POST /test": {Status: 201, Body: `{"result":"private value"}`},
				"GET /api/webftp/uploads/" + id + "/upload/": {Status: 202, Body: `{"result":"private value"}`},
				"GET /test": {Status: 200, Body: `{"result":"private value"}`},
			})
			ios, _, stderr := utils.TestIOStreams()
			ios.Out = &testutil.LimitedOutput{Remaining: 2, Err: errors.New("disk full")}
			root := newRootCmd(fake.Factory(), ios)
			cmd, err := executeInvocation(root, ios, tc.args, func(string) string { return "json" }, false, func() bool { return true }, nil)
			require.Error(t, err)
			exit := ios.CommandExitError(cmd, tc.args, err)
			assert.Equal(t, utils.ExitCodeGeneralError, exit.Code)
			ios.PrintExitError(exit)
			var envelope utils.JSONErrorEnvelope[map[string]any]
			require.NoError(t, json.Unmarshal(stderr.Bytes(), &envelope), stderr.String())
			assert.NotContains(t, stderr.String(), "private value")
			assert.Equal(t, 1, strings.Count(envelope.Message, "disk full"), envelope.Message)
			if tc.want == "" {
				assert.Equal(t, "could not write output to stdout: disk full", envelope.Message)
			} else {
				assert.Contains(t, envelope.Message, tc.want)
				assert.Contains(t, envelope.Message, ", but Alpacon could not write")
			}
		})
	}
}
