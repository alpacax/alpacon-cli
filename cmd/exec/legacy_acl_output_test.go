package exec

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These strings were captured from 7bccde3c with the same server fixture.
func TestLegacyCommandACLRefusalOutput(t *testing.T) {
	const rejectedResult = "legacy rejected result\n"
	const deniedResult = "\x1b[31mlegacy\x1b[0m\n denied\tresult."
	const execPrefix = `Command ID: a1b2c3d4-5678-abcd-ef01-234567890abc
Warning: real-time output unavailable (failed to create event session: server returned an empty error response); falling back to polling
`
	const rejectedExecTable = execPrefix + `==== ALPACON: COMMAND DENIED ====
uptime on prod was refused by the command_acl gate and did not run.
================================
Error: command a1b2c3d4-5678-abcd-ef01-234567890abc was rejected: the command ACL did not admit it (rejection_cause: command_acl_denied, rejection_gate: command_acl).
Hint: The command needs a pre-approved command entry in this workspace; without one it is refused the same way.
`
	const rejectedExecJSON = execPrefix + `{"ok":false,"exit_code":6,"error_code":"command_acl_denied","message":"command a1b2c3d4-5678-abcd-ef01-234567890abc was rejected: the command ACL did not admit it (rejection_cause: command_acl_denied, rejection_gate: command_acl).","context":{"operation":"command"},"server":{"rejection_cause":"command_acl_denied","rejection_gate":"command_acl"},"next_actions":[{"description":"The command needs a pre-approved command entry in this workspace; without one it is refused the same way."}]}` + "\n"
	const rejectedLogsTable = `==== ALPACON: COMMAND DENIED ====
Command on prod was refused by the command_acl gate and did not run.
================================
Error: command was rejected: the command ACL did not admit it (rejection_cause: command_acl_denied, rejection_gate: command_acl).
Hint: The command needs a pre-approved command entry in this workspace; without one it is refused the same way.
`
	const rejectedLogsJSON = `{"ok":false,"exit_code":6,"error_code":"command_acl_denied","message":"command was rejected: the command ACL did not admit it (rejection_cause: command_acl_denied, rejection_gate: command_acl).","context":{"operation":"command"},"server":{"rejection_cause":"command_acl_denied","rejection_gate":"command_acl"},"next_actions":[{"description":"The command needs a pre-approved command entry in this workspace; without one it is refused the same way."}]}` + "\n"
	const deniedExecTable = execPrefix + `==== ALPACON: COMMAND DENIED ====
uptime on prod was refused by the command_acl gate and did not run.
================================
Error: command a1b2c3d4-5678-abcd-ef01-234567890abc was denied; the command did not run (rejection_cause: command_acl_denied). legacy denied result.
`
	const deniedExecJSON = execPrefix + `{"ok":false,"exit_code":6,"error_code":"command_acl_denied","message":"command a1b2c3d4-5678-abcd-ef01-234567890abc was denied; the command did not run (rejection_cause: command_acl_denied). legacy denied result.","context":{"operation":"command"},"server":{"rejection_cause":"command_acl_denied","rejection_gate":"command_acl","result":"\u001b[31mlegacy\u001b[0m\n denied\tresult."}}` + "\n"
	const deniedLogsTable = `==== ALPACON: COMMAND DENIED ====
Command on prod was refused by the command_acl gate and did not run.
================================
Error: command was denied; the command did not run (rejection_cause: command_acl_denied). legacy denied result.
`
	const deniedLogsJSON = `{"ok":false,"exit_code":6,"error_code":"command_acl_denied","message":"command was denied; the command did not run (rejection_cause: command_acl_denied). legacy denied result.","context":{"operation":"command"},"server":{"rejection_cause":"command_acl_denied","rejection_gate":"command_acl","result":"\u001b[31mlegacy\u001b[0m\n denied\tresult."}}` + "\n"

	cases := []struct {
		name, status, result string
		execStdout           string
		execTable, execJSON  string
		logsTable, logsJSON  string
	}{
		{
			name: "rejected with result", status: "rejected", result: rejectedResult,
			execStdout: "legacy rejected result\n",
			execTable:  rejectedExecTable, execJSON: rejectedExecJSON,
			logsTable: rejectedLogsTable, logsJSON: rejectedLogsJSON,
		},
		{
			name: "rejected without result", status: "rejected",
			execTable: rejectedExecTable, execJSON: rejectedExecJSON,
			logsTable: rejectedLogsTable, logsJSON: rejectedLogsJSON,
		},
		{
			name: "denied with result", status: "denied", result: deniedResult,
			execTable: deniedExecTable, execJSON: deniedExecJSON,
			logsTable: deniedLogsTable, logsJSON: deniedLogsJSON,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts := legacyCommandACLServer(t, tc.status, tc.result)
			for _, format := range []struct {
				name, execStderr, logsStderr string
			}{
				{utils.OutputFormatTable, tc.execTable, tc.logsTable},
				{utils.OutputFormatJSON, tc.execJSON, tc.logsJSON},
			} {
				t.Run("exec/"+format.name, func(t *testing.T) {
					stdout, stderr, code := runExecHelper(t, ts.URL, "--output", format.name, "prod", "--", "uptime")
					assert.Equal(t, 6, code)
					assert.Equal(t, tc.execStdout, stdout)
					assert.Equal(t, format.execStderr, stderr)
				})
				t.Run("logs/"+format.name, func(t *testing.T) {
					stdout, stderr, code := runExecLogsHelper(t, ts.URL, format.name, rejectedCommandID)
					assert.Equal(t, 6, code)
					assert.Empty(t, stdout)
					assert.Equal(t, format.logsStderr, stderr)
				})
			}
		})
	}
}

func legacyCommandACLServer(t *testing.T, status, result string) *cmdtest.Fake {
	t.Helper()
	detail := map[string]any{
		"id": rejectedCommandID, "status": status, "rejection_cause": "command_acl_denied",
		"rejection_gate": "command_acl", "server": map[string]string{"id": "srv-1", "name": "prod"},
	}
	if result != "" {
		detail["result"] = result
	}
	body, err := json.Marshal(detail)
	require.NoError(t, err)
	return cmdtest.Server(t, map[string]cmdtest.Reply{
		"POST /api/events/sessions/":                                 {Status: http.StatusNotFound},
		"GET /api/servers/servers/":                                  {Status: http.StatusOK, Body: `{"count":1,"results":[{"id":"srv-1","name":"prod"}]}`},
		"POST /api/events/commands/":                                 {Status: http.StatusCreated, Body: `[{"id":"` + rejectedCommandID + `"}]`},
		"GET /api/events/commands/" + rejectedCommandID + "/":        {Status: http.StatusOK, Body: string(body)},
		"GET /api/events/commands/" + rejectedCommandID + "/chunks/": {Status: http.StatusNotFound},
	})
}
