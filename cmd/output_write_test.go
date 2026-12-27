package cmd

import (
	"encoding/json"
	"errors"
	"io"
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
