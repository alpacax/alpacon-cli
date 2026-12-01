package cmd

import (
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	refusalHelperMarker = "refusal-helper"
	refusalWorkspaceURL = "TEST_REFUSAL_WORKSPACE_URL"
	refusalCommandID    = "0b9d2f4e-6c1a-4e8b-8f3d-7a2c5e9b1d04"
	refusalHint         = "Your roles do not allow this action; it needs a role that covers it."
	refusalOldBody      = `{"code":"rbac_permission_required","gate":"role","missing":"role","hint":"` + refusalHint + `"}`
	refusalOutcomeBody  = `{"code":"rbac_permission_required","gate":"role","missing":"role","hint":"` + refusalHint + `","reason_class":"execution_order","next_step":{"kind":"wait_for_command","command":"` + refusalCommandID + `","status_path":"/api/events/commands/` + refusalCommandID + `/"}}`
	refusalHeadline     = "failed to submit command on 'my-server': permission denied by the role gate (HTTP 403, code: rbac_permission_required): missing role"
	bareRefusalHeadline = "failed to submit command on 'my-server': permission denied: you do not have the required privileges for this action"
)

func TestExecRefusalOutputGoldens(t *testing.T) {
	legacyTable, err := os.ReadFile("testdata/refusal-outcome-original-cli.stderr")
	require.NoError(t, err)
	legacyJSON, err := os.ReadFile("testdata/refusal-outcome-original-cli.json")
	require.NoError(t, err)
	for _, tc := range []struct {
		name, body, table, json string
	}{
		{
			name: "old shape", body: refusalOldBody,
			table: "Error: " + refusalHeadline + "\nHint: " + refusalHint + "\n",
			json:  `{"ok":false,"exit_code":1,"error_code":"rbac_permission_required","message":"` + refusalHeadline + `","command":"exec","context":{"operation":"exec"},"http_status":403,"server":{"gate":"role","hint":"` + refusalHint + `","missing":"role"},"next_actions":[{"description":"` + refusalHint + `"}]}`,
		},
		{
			name:  "missing envelope",
			table: "Error: " + bareRefusalHeadline + "\nFor issues, check the latest version or report on https://github.com/alpacax/alpacon-cli/issues\n",
			json:  `{"ok":false,"exit_code":1,"error_code":"http_403","message":"` + bareRefusalHeadline + `","command":"exec","context":{"operation":"exec"},"http_status":403}`,
		},
		{name: "new shape on the original reader", body: refusalOutcomeBody, table: string(legacyTable), json: string(legacyJSON)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := execRefusalServer(t, http.StatusForbidden, tc.body)
			args := []string{"exec", "--detach", "my-server", "id"}
			stdout, stderr, code := runRefusalCommand(t, server, args...)
			assert.Equal(t, utils.ExitCodeGeneralError, code)
			assert.Empty(t, stdout)
			assert.Equal(t, tc.table, stderr)

			stdout, stderr, code = runRefusalCommand(t, server, append([]string{"--output", "json"}, args...)...)
			assert.Equal(t, utils.ExitCodeGeneralError, code)
			assert.Empty(t, stdout)
			assert.Equal(t, 1, strings.Count(stderr, "\n"))
			assert.True(t, strings.HasSuffix(stderr, "\n"), "stderr must end in a newline: %q", stderr)
			assert.JSONEq(t, tc.json, stderr)
			assert.Equal(t, 2, server.Hits("POST /api/events/commands/"))
		})
	}
}

func execRefusalServer(t *testing.T, status int, body string) *cmdtest.Fake {
	t.Helper()
	return cmdtest.Server(t, map[string]cmdtest.Reply{
		"GET /api/servers/servers/":  {Status: http.StatusOK, Body: `{"count":1,"results":[{"id":"550e8400-e29b-41d4-a716-446655440000","name":"my-server"}]}`},
		"POST /api/events/commands/": {Status: status, Body: body},
	})
}

func runRefusalCommand(t *testing.T, server *cmdtest.Fake, args ...string) (string, string, int) {
	t.Helper()
	return runHelperProcess(t, "TestRefusalHelperProcess", refusalHelperMarker, args,
		refusalWorkspaceURL+"="+server.URL, homeEnvVar()+"="+t.TempDir(), "NO_COLOR=1", "ALPACON_OUTPUT=")
}

func TestRefusalHelperProcess(t *testing.T) {
	args, ok := helperArgsAfter(os.Args, refusalHelperMarker)
	if !ok {
		return
	}
	require.NoError(t, writeExitHelperConfig(os.Getenv(refusalWorkspaceURL)))
	os.Args = append([]string{"alpacon"}, args...)
	Execute()
	os.Exit(0)
}
