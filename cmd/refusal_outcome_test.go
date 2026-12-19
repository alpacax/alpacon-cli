package cmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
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
	refusalDetail       = "/api/events/commands/" + refusalCommandID + "/"
	refusalStep         = `{"kind":"wait_for_command","command":"` + refusalCommandID + `","status_path":"` + refusalDetail + `"}`
	legacyHintAction    = `{"description":"` + refusalHint + `"}`
	explicitStatusRead  = `{"command":"alpacon --output json exec logs ` + refusalCommandID + `","argv":["alpacon","--output","json","exec","logs","` + refusalCommandID + `"]}`
)

func TestExecRefusalOutputGoldens(t *testing.T) {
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := execRefusalServer(t, http.StatusForbidden, tc.body)
			args := []string{"exec", "--detach", "my-server", "id"}
			stdout, stderr, code := runRefusalCommand(t, server.URL, args...)
			assert.Equal(t, utils.ExitCodeGeneralError, code)
			assert.Empty(t, stdout)
			assert.Equal(t, tc.table, stderr)

			stdout, stderr, code = runRefusalCommand(t, server.URL, append([]string{"--output", "json"}, args...)...)
			assert.Equal(t, utils.ExitCodeGeneralError, code)
			assert.Empty(t, stdout)
			assert.Equal(t, 1, strings.Count(stderr, "\n"))
			assert.True(t, strings.HasSuffix(stderr, "\n"), "stderr must end in a newline: %q", stderr)
			assert.JSONEq(t, tc.json, stderr)
			assert.Equal(t, 2, server.Hits("POST /api/events/commands/"))
		})
	}
}

func TestExecRefusalOutcomeGoldens(t *testing.T) {
	legacyTable, err := os.ReadFile("testdata/refusal-outcome-original-cli.stderr")
	require.NoError(t, err)
	legacyPrefix := strings.ReplaceAll(string(legacyTable), "\r\n", "\n")
	legacyJSON, err := os.ReadFile("testdata/refusal-outcome-original-cli.json")
	require.NoError(t, err)
	for _, tc := range []struct {
		name, body, tableOutcome, jsonOutcome, jsonAction, jsonGolden string
	}{
		{
			name: "issued step", body: strings.Replace(refusalOutcomeBody, `"kind":"wait_for_command"`, `"kind":"wait_for_command","rule_body":"CANARY"`, 1),
			tableOutcome: "Reason: execution_order\nNext: alpacon exec logs " + refusalCommandID + "\n",
			jsonGolden:   strings.Replace(string(legacyJSON), legacyHintAction, explicitStatusRead, 1),
		},
		{
			name: "unknown class", body: strings.ReplaceAll(refusalOutcomeBody, "execution_order", "future_order"),
			tableOutcome: "Reason: future_order\nNext: alpacon exec logs " + refusalCommandID + "\n",
			jsonOutcome:  `,"reason_class":"future_order","next_step":` + refusalStep,
			jsonAction:   explicitStatusRead,
		},
		{
			name: "unknown step", body: strings.TrimSuffix(refusalOldBody, "}") + `,"reason_class":"future_order","next_step":{"kind":"use_file_exec","rule_body":"CANARY"}}`,
			tableOutcome: "Reason: future_order\nNext step: use_file_exec\n",
			jsonOutcome:  `,"reason_class":"future_order","next_step":{"kind":"use_file_exec"}`,
			jsonAction:   legacyHintAction,
		},
		{
			name: "missing step", body: strings.TrimSuffix(refusalOldBody, "}") + `,"reason_class":"execution_order"}`,
			tableOutcome: "Reason: execution_order\n",
			jsonOutcome:  `,"reason_class":"execution_order"`,
			jsonAction:   legacyHintAction,
		},
		{
			name: "missing class", body: strings.ReplaceAll(refusalOutcomeBody, `"reason_class":"execution_order",`, ""),
			tableOutcome: "Next step: wait_for_command\n",
			jsonOutcome:  `,"next_step":` + refusalStep,
			jsonAction:   legacyHintAction,
		},
		{
			name: "invalid class", body: strings.ReplaceAll(refusalOutcomeBody, `"execution_order"`, `"Not an identifier"`),
			tableOutcome: "Next step: wait_for_command\n",
			jsonOutcome:  `,"next_step":` + refusalStep,
			jsonAction:   legacyHintAction,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := execRefusalServer(t, http.StatusForbidden, tc.body)
			stdout, stderr, code := runRefusalCommand(t, server.URL, "exec", "--detach", "my-server", "id")
			assert.Equal(t, utils.ExitCodeGeneralError, code)
			assert.Empty(t, stdout)
			assert.Equal(t, legacyPrefix+tc.tableOutcome, stderr)

			stdout, stderr, code = runRefusalCommand(t, server.URL, "exec", "--output=json", "--detach", "my-server", "id")
			assert.Equal(t, utils.ExitCodeGeneralError, code)
			assert.Empty(t, stdout)
			assert.Equal(t, 1, strings.Count(stderr, "\n"))
			assert.True(t, strings.HasSuffix(stderr, "\n"), "stderr must end in a newline: %q", stderr)
			wantJSON := tc.jsonGolden
			if wantJSON == "" {
				wantJSON = `{"ok":false,"exit_code":1,"error_code":"rbac_permission_required","message":"` + refusalHeadline + `","command":"exec","context":{"operation":"exec"},"http_status":403,"server":{"gate":"role","hint":"` + refusalHint + `","missing":"role"` + tc.jsonOutcome + `},"next_actions":[` + tc.jsonAction + `]}`
			}
			assert.JSONEq(t, wantJSON, stderr)
			assert.NotContains(t, stdout+stderr, "CANARY")
			assert.Equal(t, 2, server.Hits("POST /api/events/commands/"))
		})
	}
}

func TestRefusalUsesResolvedOutputFormat(t *testing.T) {
	legacyJSON, err := os.ReadFile("testdata/refusal-outcome-original-cli.json")
	require.NoError(t, err)
	legacyTable, err := os.ReadFile("testdata/refusal-outcome-original-cli.stderr")
	require.NoError(t, err)
	const statusRead = `{"command":"alpacon exec logs ` + refusalCommandID + `","argv":["alpacon","exec","logs","` + refusalCommandID + `"]}`
	for _, tc := range []struct {
		name string
		args []string
		want string
		json bool
	}{
		{
			name: "agent defaults to JSON",
			args: []string{"exec", "--detach", "my-server", "id"},
			want: strings.Replace(string(legacyJSON), legacyHintAction, statusRead, 1),
			json: true,
		},
		{
			name: "agent selects table",
			args: []string{"exec", "--output", "table", "--detach", "my-server", "id"},
			want: strings.ReplaceAll(string(legacyTable), "\r\n", "\n") + "Reason: execution_order\nNext: alpacon exec logs " + refusalCommandID + "\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := execRefusalServer(t, http.StatusForbidden, refusalOutcomeBody)
			stdout, stderr, code := runRefusalCommandWithEnv(t, server.URL, tc.args, "AI_AGENT=codex")
			assert.Equal(t, utils.ExitCodeGeneralError, code)
			assert.Empty(t, stdout)
			if tc.json {
				assert.JSONEq(t, tc.want, stderr)
				assert.Equal(t, 1, strings.Count(stderr, "\n"))
				assert.True(t, strings.HasSuffix(stderr, "\n"), "stderr must end in a newline: %q", stderr)
			} else {
				assert.Equal(t, tc.want, stderr)
			}
			assert.Equal(t, 1, server.Hits("POST /api/events/commands/"))
			assert.Zero(t, server.Hits("GET "+refusalDetail))
		})
	}
}

func TestIssuedWaitPreservesExitAndStreams(t *testing.T) {
	script := filepath.Join(t.TempDir(), "deploy.sh")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nid\n"), 0o600))
	for _, tc := range []struct {
		name string
		args []string
		code int
		body string
	}{
		{name: "waiting exec", args: []string{"exec", "--wait-approval", "1s", "my-server", "id"}, code: 1, body: refusalOutcomeBody},
		{name: "file execution", args: []string{"exec", "--detach", "--file", "/opt/deploy.sh", "--file-from", script, "my-server"}, code: 1, body: refusalOutcomeBody},
		{name: "Websh command mode", args: []string{"websh", "my-server", "id"}, code: 1, body: refusalOutcomeBody},
		{name: "work session gate", args: []string{"exec", "--detach", "my-server", "id"}, code: 3, body: strings.Replace(refusalOutcomeBody, "rbac_permission_required", "work_session_required", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := execRefusalServer(t, http.StatusForbidden, tc.body)
			stdout, stderr, code := runRefusalCommand(t, server.URL, append([]string{"--output", "json"}, tc.args...)...)
			assert.Equal(t, tc.code, code, stderr)
			assert.Empty(t, stdout)
			var env struct {
				NextActions []utils.NextAction `json:"next_actions"`
			}
			lastLine := strings.TrimSuffix(stderr, "\n")
			if i := strings.LastIndexByte(lastLine, '\n'); i >= 0 {
				lastLine = lastLine[i+1:]
			}
			require.NoError(t, json.Unmarshal([]byte(lastLine), &env), stderr)
			require.Len(t, env.NextActions, 1)
			assert.Equal(t, []string{"alpacon", "--output", "json", "exec", "logs", refusalCommandID}, env.NextActions[0].Argv)
			assert.Equal(t, 1, server.Hits("POST /api/events/commands/"))
		})
	}
}

func TestExecSubmissionRecovery(t *testing.T) {
	const mfaRefusal = `{"code":"auth_mfa_required"}`
	for _, tc := range []struct {
		name, body   string
		posts, links int32
		exitCode     int
	}{
		{"ordinary refusal", mfaRefusal, 2, 1, 0},
		{"issued outcome", `{"code":"auth_mfa_required","reason_class":"execution_order","next_step":` + refusalStep + `}`, 1, 0, 1},
		{"step alone", `{"code":"auth_mfa_required","next_step":` + refusalStep + `}`, 1, 0, 1},
		{"step with invalid class", `{"code":"auth_mfa_required","reason_class":"Not an identifier","next_step":` + refusalStep + `}`, 1, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts, links atomic.Int32
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.Method + " " + r.URL.Path {
				case "GET /api/servers/servers/":
					_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"550e8400-e29b-41d4-a716-446655440000","name":"my-server"}]}`))
				case "GET /api/auth0/mfa/":
					links.Add(1)
					_, _ = w.Write([]byte(`{"mfa_url":"https://example.com/mfa"}`))
				case "POST /api/events/commands/":
					if posts.Add(1) == 1 {
						w.WriteHeader(http.StatusForbidden)
						_, _ = w.Write([]byte(tc.body))
						return
					}
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(`[{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47"}]`))
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusInternalServerError)
				}
			})
			t.Setenv(homeEnvVar(), t.TempDir())
			t.Setenv("ALPACON_NO_BROWSER", "1")
			t.Setenv("ALPACON_WORK_SESSION", "")
			require.NoError(t, writeExitHelperConfig(testutil.PipeServerURL))
			var result invocationResult
			synctest.Test(t, func(t *testing.T) {
				ps := testutil.NewPipeServer(t, handler)
				newClient := func() (*client.AlpaconClient, error) {
					ac := &client.AlpaconClient{HTTPClient: ps.Client(), BaseURL: ps.URL, WorkspaceName: "ws"}
					ac.SetAccessToken("access-token")
					return ac, nil
				}
				result = invokeWithEnv(t, newClient, true, nil, "--output", "json", "exec", "--detach", "my-server", "id")
			})
			assert.Equal(t, tc.exitCode, result.code, result.stderr)
			assert.Equal(t, tc.posts, posts.Load())
			assert.Equal(t, tc.links, links.Load())
		})
	}
}

func TestExecRefusalWithUnreadableBody(t *testing.T) {
	const body = `{"next_step":{"rule_body":"CANARY"},"code":"api_rate_limited"}`
	for _, tc := range []struct{ name, body string }{
		{"object sequence", body + " {}"},
		{"array", "[" + body + "]"},
		{"prefixed response", "response\n" + body},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := execRefusalServer(t, http.StatusTooManyRequests, tc.body)
			for _, format := range []string{"table", "json"} {
				t.Run(format, func(t *testing.T) {
					stdout, stderr, code := runRefusalCommand(t, server.URL, "--output", format, "exec", "--detach", "my-server", "id")
					assert.Equal(t, utils.ExitCodeGeneralError, code)
					assert.Empty(t, stdout)
					assert.NotContains(t, stderr, "CANARY")
					assert.Contains(t, stderr, "HTTP 429")
					if format == "json" {
						assert.Contains(t, stderr, `"http_status":429`)
					}
				})
			}
		})
	}
}

func TestExecLogsFollowsIssuedPredecessor(t *testing.T) {
	var submits, reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /api/servers/servers/":
			_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"550e8400-e29b-41d4-a716-446655440000","name":"my-server"}]}`))
		case "POST /api/events/commands/":
			submits.Add(1)
			assert.Equal(t, "Bearer access-token", r.Header.Get("Authorization"))
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(refusalOutcomeBody))
		case "GET " + refusalDetail:
			assert.Equal(t, "Bearer access-token", r.Header.Get("Authorization"))
			if reads.Add(1) == 2 {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`{"id":"` + refusalCommandID + `","status":"running"}`))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(server.Close)
	_, stderr, exit := runRefusalCommand(t, server.URL, "--output", "json", "exec", "--detach", "my-server", "id")
	require.Equal(t, 1, exit)
	assert.Zero(t, reads.Load())
	var failure struct {
		NextActions []utils.NextAction `json:"next_actions"`
	}
	require.NoError(t, json.Unmarshal([]byte(stderr), &failure))
	require.Len(t, failure.NextActions, 1)
	argv := failure.NextActions[0].Argv
	require.NotEmpty(t, argv)
	assert.Equal(t, "alpacon", argv[0])
	stdout, stderr, code := runRefusalCommand(t, server.URL, argv[1:]...)
	assert.Zero(t, code, stderr)
	assert.Contains(t, stdout, `"status": "running"`)

	stdout, stderr, code = runRefusalCommand(t, server.URL, argv[1:]...)
	assert.Equal(t, utils.ExitCodeGeneralError, code, stderr)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, `"http_status":403`)

	stdout, stderr, code = runRefusalCommand(t, server.URL, argv[1:]...)
	assert.Zero(t, code, stderr)
	assert.Contains(t, stdout, `"status": "running"`)
	assert.Equal(t, int32(3), reads.Load())
	assert.Equal(t, int32(1), submits.Load())
}

// Websh command mode shares exec's path: a held plan step reads the previous step's command and
// exits 10 with its state, and the held command is sent once.
func TestWebshHeldPlanStepReportsThePreviousStep(t *testing.T) {
	const held = `{"code":"command_execution_plan_step_waiting","decision":"held","reason_class":"execution_order","next_step":` + refusalStep + `}`
	server := cmdtest.Server(t, map[string]cmdtest.Reply{
		"GET /api/servers/servers/":  {Status: http.StatusOK, Body: `{"count":1,"results":[{"id":"550e8400-e29b-41d4-a716-446655440000","name":"my-server"}]}`},
		"POST /api/events/commands/": {Status: http.StatusConflict, Body: held},
		"POST /api/events/sessions/": {Status: http.StatusForbidden},
		"GET " + refusalDetail:       {Status: http.StatusOK, Body: `{"id":"` + refusalCommandID + `","status":"completed","success":true,"exit_code":0}`},
	})
	stdout, stderr, code := runRefusalCommand(t, server.URL, "--output", "json", "websh", "my-server", "id")
	assert.Equal(t, utils.ExitCodePlanStepWaiting, code, stderr)
	var report struct {
		Status          string `json:"status"`
		PreviousCommand struct {
			ID       string `json:"id"`
			Finished bool   `json:"finished"`
			ExitCode *int   `json:"exit_code"`
		} `json:"previous_command"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &report), stdout)
	assert.Equal(t, utils.PlanStepWaitingStatus, report.Status)
	assert.Equal(t, refusalCommandID, report.PreviousCommand.ID)
	assert.True(t, report.PreviousCommand.Finished, "previous command must read as finished: %s", stdout)
	require.NotNil(t, report.PreviousCommand.ExitCode)
	assert.Zero(t, *report.PreviousCommand.ExitCode)
	assert.Equal(t, 1, server.Hits("POST /api/events/commands/"))
	assert.Equal(t, 1, server.Hits("GET "+refusalDetail))
}

func execRefusalServer(t *testing.T, status int, body string) *cmdtest.Fake {
	t.Helper()
	return cmdtest.Server(t, map[string]cmdtest.Reply{
		"GET /api/servers/servers/":  {Status: http.StatusOK, Body: `{"count":1,"results":[{"id":"550e8400-e29b-41d4-a716-446655440000","name":"my-server"}]}`},
		"POST /api/events/commands/": {Status: status, Body: body},
		"POST /api/events/sessions/": {Status: http.StatusForbidden},
	})
}

func runRefusalCommand(t *testing.T, serverURL string, args ...string) (string, string, int) {
	t.Helper()
	return runRefusalCommandWithEnv(t, serverURL, args)
}

func runRefusalCommandWithEnv(t *testing.T, serverURL string, args []string, env ...string) (string, string, int) {
	t.Helper()
	defaults := []string{refusalWorkspaceURL + "=" + serverURL, homeEnvVar() + "=" + t.TempDir(), "NO_COLOR=1", "ALPACON_OUTPUT=", "ALPACON_NO_BROWSER=1"}
	return runHelperProcess(t, "TestRefusalHelperProcess", refusalHelperMarker, args, append(defaults, env...)...)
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
