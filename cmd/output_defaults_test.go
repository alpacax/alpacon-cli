package cmd

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alpacax/alpacon-cli/api/event"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/aiagent"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type invocationResult struct {
	stdout string
	stderr string
	code   int
}

func invokeWithEnv(t *testing.T, newClient clientFactory, surface bool, env map[string]string, args ...string) invocationResult {
	t.Helper()
	ios, stdout, stderr := utils.TestIOStreams()
	root := newRootCmd(newClient, ios)
	root.SetOut(stdout)
	root.SetErr(stderr)
	detected := aiagent.Detect(func(key string) (string, bool) {
		value, ok := env[key]
		return value, ok
	})
	reads := 0
	cmd, err := executeInvocation(root, ios, args, func(key string) string {
		assert.Equal(t, "ALPACON_OUTPUT", key)
		reads++
		return env[key]
	}, detected.Detected(), func() bool { return surface }, nil)
	assert.Equal(t, 1, reads)
	if err == nil {
		return invocationResult{stdout.String(), stderr.String(), 0}
	}
	exit := ios.CommandExitError(cmd, args, err)
	ios.PrintExitError(exit)
	return invocationResult{stdout.String(), stderr.String(), exit.Code}
}

func TestOutputDefaultPrecedence(t *testing.T) {
	t.Parallel()
	const table = "NAME   IP   OS   CONNECTED   TAGS\n"
	const jsonList = "[]\n"
	for _, tc := range []struct {
		name  string
		env   map[string]string
		flags []string
		want  string
	}{
		{name: "piped", want: table},
		{name: "CI", env: map[string]string{"CI": "true"}, want: table},
		{name: "empty environment", env: map[string]string{"ALPACON_OUTPUT": ""}, want: table},
		{name: "environment", env: map[string]string{"ALPACON_OUTPUT": "json"}, want: jsonList},
		{name: "agent", env: map[string]string{"AI_AGENT": "codex"}, want: jsonList},
		{name: "agent marker", env: map[string]string{"CODEX_CI": "1"}, want: jsonList},
		{name: "empty environment under detection", env: map[string]string{"ALPACON_OUTPUT": "", "AI_AGENT": "codex"}, want: jsonList},
		{name: "table env overrides detection", env: map[string]string{"ALPACON_OUTPUT": "table", "AI_AGENT": "codex"}, want: table},
		{name: "table flag overrides env and detection", env: map[string]string{"ALPACON_OUTPUT": "json", "AI_AGENT": "codex"}, flags: []string{"--output", "table"}, want: table},
		{name: "flag overrides invalid env", env: map[string]string{"ALPACON_OUTPUT": "yaml"}, flags: []string{"--output=json"}, want: jsonList},
		{name: "repeated flags", flags: []string{"--output=", "--output=json"}, want: jsonList},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := cmdtest.Server(t, map[string]cmdtest.Reply{
				"GET /api/servers/servers/": {Status: http.StatusOK, Body: `{"count":0,"results":[]}`},
			})
			result := invokeWithEnv(t, server.Factory(), true, tc.env, append([]string{"server", "ls"}, tc.flags...)...)
			assert.Equal(t, invocationResult{stdout: tc.want}, result)
			assert.Equal(t, 1, server.Hits("GET /api/servers/servers/"))
		})
	}
}

func TestOutputDefaultErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		env  string
		args []string
		want string
		json bool
	}{
		{name: "invalid environment", env: "yaml", args: []string{"server", "ls"}, want: `invalid ALPACON_OUTPUT value "yaml" (expected "table" or "json")`},
		{name: "case is literal", env: "JSON", args: []string{"server", "ls"}, want: "invalid ALPACON_OUTPUT"},
		{name: "space is invalid", env: " ", args: []string{"server", "ls"}, want: "invalid ALPACON_OUTPUT"},
		{name: "environment checked on help", env: "yaml", args: []string{"server", "ls", "--help"}, want: "invalid ALPACON_OUTPUT"},
		{name: "bad explicit format uses env to render", env: "json", args: []string{"server", "ls", "--output", "yaml"}, want: "invalid --output value", json: true},
		{name: "bad explicit format on help", env: "json", args: []string{"server", "ls", "--output=yaml", "--help"}, want: "invalid --output value", json: true},
		{name: "empty explicit format", env: "json", args: []string{"server", "ls", "--output="}, want: "invalid --output value", json: true},
		{name: "missing explicit format", env: "yaml", args: []string{"server", "ls", "--output"}, want: "flag needs an argument"},
		{name: "early parser failure", env: "json", args: []string{"server", "ls", "--bogus"}, want: "unknown flag: --bogus", json: true},
		{name: "flag after parser failure", env: "json", args: []string{"server", "ls", "--bogus", "--output", "table"}, want: "unknown flag: --bogus"},
		{name: "invalid output parsed first", env: "json", args: []string{"server", "ls", "--output=yaml", "--bogus"}, want: "invalid --output value", json: true},
		{name: "invalid output after parser failure", env: "json", args: []string{"server", "ls", "--bogus", "--output=yaml"}, want: "unknown flag: --bogus", json: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			factory := func() (*client.AlpaconClient, error) {
				t.Error("invoked the client factory on a local error")
				return cmdtest.NoClient()
			}
			got := invokeWithEnv(t, factory, true, map[string]string{"ALPACON_OUTPUT": tc.env}, tc.args...)
			assert.Equal(t, 2, got.code)
			assert.Empty(t, got.stdout)
			assert.Contains(t, got.stderr, tc.want)
			assert.Equal(t, tc.json, strings.HasPrefix(got.stderr, "{"), got.stderr)
			if tc.name == "invalid environment" {
				assert.Equal(t, "Error: "+tc.want+"\n", got.stderr)
			}
		})
	}
}

func TestOutputDefaultBeforeCobraHooks(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{"server", "ls", "--help"},
		{"help", "server", "ls"},
		{"server"},
		{"api"},
		{"server", "ls", "--bogus"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			t.Parallel()
			env := invokeWithEnv(t, cmdtest.NoClient, true, map[string]string{"ALPACON_OUTPUT": "json"}, args...)
			explicit := invokeWithEnv(t, cmdtest.NoClient, true, nil, append(slices.Clone(args), "--output=json")...)
			assert.Equal(t, explicit, env)
			assert.Empty(t, env.stdout)
			assert.NotEmpty(t, env.stderr)
		})
	}
}

func TestManualParserOutputDefault(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"exec", "websh"} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			explicit := invokeWithEnv(t, cmdtest.NoClient, true, map[string]string{"ALPACON_OUTPUT": "yaml"}, command, "--output=json", "--bogus")
			assert.Equal(t, 2, explicit.code)
			assert.Contains(t, explicit.stderr, `"message":"unknown flag: --bogus"`)

			for _, tc := range []struct {
				name     string
				args     []string
				code     int
				envelope bool
			}{
				{"remote command arguments", []string{"my-server", "printf", "%s", "--output=table"}, 1, true},
				{"username flag value", []string{"-u", "--output=table", "my-server", "true"}, 1, true},
				{"help with username flag value", []string{"--help", "-u", "--output=table"}, 0, false},
				{"help with remote arguments", []string{"--help", "--", "--output=table"}, 0, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					t.Parallel()
					result := invokeWithEnv(t, cmdtest.NoClient, true, map[string]string{"ALPACON_OUTPUT": "json"}, append([]string{command}, tc.args...)...)
					assert.Equal(t, tc.code, result.code, result.stderr)
					assert.Empty(t, result.stdout)
					assert.NotEmpty(t, result.stderr)
					assert.Equal(t, tc.envelope, json.Valid([]byte(result.stderr)), result.stderr)
					assert.Equal(t, tc.envelope, strings.Contains(result.stderr, `"ok":false`), result.stderr)
				})
			}
		})
	}
	got := invokeWithEnv(t, cmdtest.NoClient, true, map[string]string{"ALPACON_OUTPUT": "json"}, "tunnel", "my-server", "--", "printf", "%s", "--output=table")
	assert.Equal(t, 2, got.code, got.stderr)
	assert.Contains(t, got.stderr, `"ok":false`)
}

func TestManualHelpReportsMissingOutputValue(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		command string
		message string
	}{
		{command: "exec", message: "flag needs an argument: --output"},
		{command: "websh", message: "--output requires a value"},
	} {
		t.Run(tc.command, func(t *testing.T) {
			t.Parallel()
			env := map[string]string{"ALPACON_OUTPUT": "yaml"}
			for _, test := range []struct {
				name  string
				flags []string
				json  bool
			}{
				{"missing value with invalid environment", []string{"--help", "--output"}, false},
				{"json before help", []string{"--output=json", "--help", "--output"}, true},
				{"json after help", []string{"--help", "--output=json", "--output"}, true},
			} {
				t.Run(test.name, func(t *testing.T) {
					t.Parallel()
					result := invokeWithEnv(t, cmdtest.NoClient, true, env, append([]string{tc.command}, test.flags...)...)
					assert.Equal(t, 2, result.code)
					assert.Empty(t, result.stdout)
					assert.Contains(t, result.stderr, tc.message)
					assert.NotContains(t, result.stderr, "Usage:")
					assert.Equal(t, test.json, json.Valid([]byte(result.stderr)), result.stderr)
					if test.json {
						assert.Contains(t, result.stderr, `"error_code":"usage_error"`)
						assert.Equal(t, 1, strings.Count(result.stderr, "\n"))
					}
				})
			}
		})
	}
}

func TestOutputDefaultCompletionQuery(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"__complete"}, {"__completeNoDesc"}, {"--output=json", "__complete"}, {"--output", "json", "__completeNoDesc"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			t.Parallel()
			got := invokeWithEnv(t, cmdtest.NoClient, true, map[string]string{"AI_AGENT": "codex"}, append(slices.Clone(args), "exec", "my-server", "--output=yaml")...)
			assert.Equal(t, 0, got.code)
			assert.Contains(t, got.stdout, ":0\n")
			assert.NotContains(t, got.stderr, "invalid --output")
		})
	}
}

func TestOutputDefaultBeforeSurfaceRead(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		args  []string
		color bool
	}{
		{name: "default", args: []string{"authority", "create"}},
		{name: "manual JSON", args: []string{"exec", "--output=json", "--help"}},
		{name: "manual table", args: []string{"exec", "--output=table", "--help"}, color: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ios, stdout, stderr := utils.TestIOStreams()
			ios.ColorEnabled = true
			root := newRootCmd(cmdtest.NoClient, ios)
			root.SetOut(stdout)
			root.SetErr(stderr)
			_, _ = executeInvocation(root, ios, tc.args, func(string) string { return "" }, true, func() bool {
				ios.Warning("config diagnostic")
				return true
			}, nil)
			assert.Contains(t, stderr.String(), "config diagnostic")
			assert.Equal(t, tc.color, strings.Contains(stderr.String(), "\x1b["))
		})
	}
}

func TestDisabledKubeOutputDefault(t *testing.T) {
	t.Parallel()
	env := map[string]string{"ALPACON_OUTPUT": "json"}
	for _, args := range [][]string{
		{"kube", "ls"},
		{"kube", "login", "--kubeconfig", "--output=table", "my-cluster"},
		{"help", "kube"},
	} {
		got := invokeWithEnv(t, cmdtest.NoClient, false, env, args...)
		assert.Equal(t, 1, got.code)
		assert.Empty(t, got.stdout)
		assert.Contains(t, got.stderr, `"ok":false`)
	}
}

func TestImplicitJSONMatchesExplicitJSON(t *testing.T) {
	t.Parallel()
	server := cmdtest.Server(t, map[string]cmdtest.Reply{
		"GET /api/servers/servers/":         {Status: http.StatusOK, Body: `{"count":0,"results":[]}`},
		"GET /api/plain/":                   {Status: http.StatusForbidden, Body: "plain refusal\n"},
		"GET /api/iam/users/-/":             {Status: http.StatusOK, Body: `{"id":"550e8400-e29b-41d4-a716-446655440000","username":"alice"}`},
		"GET /api/iam/users/-/permissions/": {Status: http.StatusOK, Body: `{"allowed":false}`},
		"POST /api/auth/tokens/":            {Status: http.StatusCreated, Body: `{"key":"fixture-token"}`},
	})
	for _, args := range [][]string{{"server", "ls"}, {"server", "ls", "--help"}, {"api", "/api/plain/"}, {"user", "permission", "can-i", "server:update", "-q"}, {"token", "create", "--name", "fixture"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			t.Parallel()
			explicit := invokeWithEnv(t, server.Factory(), true, nil, append(slices.Clone(args), "--output=json")...)
			implicit := invokeWithEnv(t, server.Factory(), true, map[string]string{"ALPACON_OUTPUT": "json"}, args...)
			assert.Equal(t, explicit, implicit)
			if args[0] == "api" {
				assert.Equal(t, "plain refusal\n", implicit.stdout)
				assert.Equal(t, 1, implicit.code)
				assert.Contains(t, implicit.stderr, `"exit_code":1`)
			}
			if args[0] == "user" {
				assert.Equal(t, invocationResult{code: 1}, implicit)
			}
			if args[0] == "token" {
				assert.Equal(t, 0, implicit.code)
				assert.Empty(t, implicit.stdout)
				assert.Contains(t, implicit.stderr, "Success: API token created: fixture-token")
			}
		})
	}
}

func TestOutputDefaultProductionErrors(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{args: []string{"server", "ls", "--bogus"}, want: `"command":"server ls"`},
		{args: []string{"api"}, want: `{"ok":false,"exit_code":2,"error_code":"usage_error","message":"expected one ENDPOINT","command":"api","context":{"operation":"api"}}`},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			stdout, stderr, code := runHelperProcess(t, "TestExitCodeHelperProcess", exitHelperMarker, tc.args, exitHelperEnv+"=1", homeEnvVar()+"="+t.TempDir(), "ALPACON_OUTPUT=json")
			assert.Empty(t, stdout)
			assert.Equal(t, 2, code)
			assert.Contains(t, stderr, tc.want)
			assert.Equal(t, 1, strings.Count(stderr, "\n"))
		})
	}
}

func TestAgentPromptInputs(t *testing.T) {
	t.Parallel()
	const id = "550e8400-e29b-41d4-a716-446655440000"
	for _, tc := range []struct {
		args []string
		want string
	}{
		{args: []string{"login"}, want: "HOST or use --workspace and --region"},
		{args: []string{"authority", "create"}, want: "--output table"},
		{args: []string{"authority", "update", id}, want: "--output table"},
		{args: []string{"authority", "download-crt", id}, want: "--out"},
		{args: []string{"authority", "download-crl", id}, want: "--out"},
		{args: []string{"group", "create"}, want: "--output table"},
		{args: []string{"group", "update", "ops"}, want: "--output table"},
		{args: []string{"group", "member", "add"}, want: "--group"},
		{args: []string{"group", "member", "add", "--group", "ops"}, want: "--user"},
		{args: []string{"group", "member", "add", "--group", "ops", "--user", "alice"}, want: "--role"},
		{args: []string{"group", "member", "delete"}, want: "--group"},
		{args: []string{"group", "member", "delete", "--group", "ops"}, want: "--user"},
		{args: []string{"user", "create"}, want: "--output table"},
		{args: []string{"user", "update", "alice"}, want: "--output table"},
		{args: []string{"user", "invite"}, want: "EMAIL argument"},
		{args: []string{"server", "update", "my-server"}, want: "--output table"},
		{args: []string{"server", "create"}, want: "--platform"},
		{args: []string{"server", "create", "--platform", "debian"}, want: "--token or --new-token"},
		{args: []string{"server", "token", "create"}, want: "--name"},
		{args: []string{"token", "create"}, want: "--name"},
		{args: []string{"note", "create"}, want: "--server"},
		{args: []string{"note", "create", "--server", "my-server"}, want: "--content"},
		{args: []string{"note", "update", id}, want: "--output table"},
		{args: []string{"webhook", "create"}, want: "--name"},
		{args: []string{"webhook", "create", "--name", "hook"}, want: "--url"},
		{args: []string{"webhook", "create", "--name", "hook", "--url", "https://example.com"}, want: "--provider"},
		{args: []string{"webhook", "create", "--name", "hook", "--url", "https://example.com", "--provider", "custom"}, want: "--ssl-verify"},
		{args: []string{"webhook", "update", "hook"}, want: "--output table"},
		{args: []string{"csr", "create"}, want: "--domain or --ip"},
		{args: []string{"csr", "download-crt", id}, want: "--out"},
		{args: []string{"cert", "download", id}, want: "--out"},
		{args: []string{"revoke", "create"}, want: "--certificate"},
		{args: []string{"revoke", "create", "--certificate", id}, want: "--reason"},
		{args: []string{"work-session", "create"}, want: "--purpose"},
		{args: []string{"work-session", "create", "--purpose", "Test"}, want: "--scope"},
		{args: []string{"work-session", "create", "--purpose", "Test", "--scope", "command"}, want: "--server"},
		{args: []string{"work-session", "create", "--purpose", "Test", "--scope", "command", "--server", "my-server"}, want: "--expires-in"},
		{args: []string{"work-session", "extend", id, "--reason", "Test"}, want: "--expires-in"},
		{args: []string{"workspace", "access-control", "update"}, want: "--output table"},
		{args: []string{"workspace", "authentication", "update"}, want: "--output table"},
		{args: []string{"workspace", "preferences", "update"}, want: "--output table"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			t.Parallel()
			got := invokeWithEnv(t, cmdtest.NoClient, true, map[string]string{"AI_AGENT": "codex"}, tc.args...)
			assert.Equal(t, 2, got.code, got.stderr)
			assert.Empty(t, got.stdout)
			assert.Contains(t, got.stderr, `"error_code":"usage_error"`)
			assert.Contains(t, got.stderr, tc.want)
			assert.Equal(t, 1, strings.Count(got.stderr, "\n"), got.stderr)
		})
	}
}

func TestAgentModeFollowsEffectiveFormat(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		env       string
		flags     []string
		agentMode bool
	}{
		{name: "detected default", agentMode: true},
		{name: "explicit JSON", flags: []string{"--output=json"}, agentMode: true},
		{name: "environment JSON", env: "json", agentMode: true},
		{name: "explicit table", env: "json", flags: []string{"--output=table"}},
		{name: "environment table", env: "table"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := invokeWithEnv(t, cmdtest.NoClient, true, map[string]string{"AI_AGENT": "codex", "ALPACON_OUTPUT": tc.env}, append([]string{"authority", "create"}, tc.flags...)...)
			if tc.agentMode {
				assert.Equal(t, 2, got.code)
				assert.Contains(t, got.stderr, "--output table")
			} else {
				assert.Equal(t, 1, got.code)
				assert.Contains(t, got.stderr, "Connection to Alpacon API failed")
				assert.NotContains(t, got.stderr, "--output table")
			}
		})
	}
}

func TestOutputDefaultRemoteResults(t *testing.T) {
	const id = "550e8400-e29b-41d4-a716-446655440000"
	for _, tc := range []struct {
		name   string
		args   []string
		detail string
		line   string
		stdout string
		stderr string
		exit   int
	}{
		{name: "exec remote arguments", args: []string{"exec", "my-server", "--", "printf", "%s", "--output=table"}, detail: `{"status":"completed","success":true,"exit_code":0,"result":"--output=table"}`, line: "printf %s --output=table", stdout: "--output=table"},
		{name: "websh remote arguments", args: []string{"websh", "my-server", "printf", "%s", "--output=table"}, detail: `{"status":"completed","success":true,"exit_code":0,"result":"--output=table"}`, line: "printf %s --output=table", stdout: "--output=table"},
		{name: "remote failure", args: []string{"exec", "my-server", "--", "true"}, detail: `{"status":"completed","success":false,"exit_code":3,"result":"ready\n"}`, line: "true", stdout: "ready\n", stderr: `"remote_exit_code":3`, exit: 3},
		{name: "pending", args: []string{"exec", "my-server", "--", "true"}, detail: `{"status":"awaiting_approval"}`, line: "true", exit: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := cmdtest.Server(t, map[string]cmdtest.Reply{
				"GET /api/servers/servers/":  {Status: http.StatusOK, Body: `{"results":[{"id":"` + id + `","name":"my-server"}]}`},
				"POST /api/events/sessions/": {Status: http.StatusNotFound, Body: `{"detail":"not available"}`},
				"POST /api/events/commands/": {Status: http.StatusCreated, Body: `[{"id":"` + id + `"}]`, Inspect: func(r *http.Request) {
					var request event.CommandRequest
					if assert.NoError(t, json.NewDecoder(r.Body).Decode(&request)) {
						assert.Equal(t, tc.line, request.Line)
					}
				}},
				"GET /api/events/commands/" + id + "/":        {Status: http.StatusOK, Body: tc.detail},
				"GET /api/events/commands/" + id + "/chunks/": {Status: http.StatusNotFound, Body: `{"detail":"not available"}`},
			})
			run := func(env string, args []string) invocationResult {
				stdout, stderr, exit := runHelperProcess(t, "TestOutputDefaultFixtureProcess", "output-fixture", args,
					"ALPACON_OUTPUT_FIXTURE="+server.URL, homeEnvVar()+"="+t.TempDir(), "ALPACON_WORK_SESSION=", "ALPACON_OUTPUT="+env)
				return invocationResult{stdout, stderr, exit}
			}
			implicit := run("json", tc.args)
			explicit := run("", append([]string{"--output=json"}, tc.args...))
			assert.Equal(t, explicit, implicit)
			assert.Equal(t, tc.exit, implicit.code, implicit.stderr)
			if tc.exit == 4 {
				assert.Contains(t, implicit.stdout, `"status": "pending_approval"`)
			} else {
				assert.Equal(t, tc.stdout, implicit.stdout)
			}
			if tc.stderr != "" {
				assert.Contains(t, implicit.stderr, tc.stderr)
			}
			assert.Equal(t, 2, server.Hits("POST /api/events/commands/"))
			if tc.name == "exec remote arguments" {
				stdout, stderr, exit := runHelperProcess(t, "TestOutputDefaultFixtureProcess", "output-fixture", tc.args,
					"ALPACON_OUTPUT_FIXTURE="+server.URL, homeEnvVar()+"="+t.TempDir(), "ALPACON_WORK_SESSION=", "AI_AGENT=codex")
				assert.Equal(t, tc.stdout, stdout)
				assert.Equal(t, "Command ID: "+id+"\n", stderr)
				assert.Equal(t, 0, exit)
				assert.Equal(t, 3, server.Hits("POST /api/events/commands/"))
			}
		})
	}
}

func TestOutputDefaultFixtureProcess(t *testing.T) {
	workspace := os.Getenv("ALPACON_OUTPUT_FIXTURE")
	if workspace == "" {
		return
	}
	args, ok := helperArgsAfter(os.Args, "output-fixture")
	require.True(t, ok)
	require.NoError(t, writeExitHelperConfig(workspace))
	event.CommandPollTick = 10 * time.Millisecond
	os.Args = append([]string{"alpacon"}, args...)
	Execute()
	os.Exit(0)
}

func TestDetectedAgentGetsMFARecoveryInTheEnvelope(t *testing.T) {
	const (
		serverList = `{"results":[{"id":"550e8400-e29b-41d4-a716-446655440000","name":"my-server"}]}`
		refusal    = `{"code":"auth_mfa_required","detail":"MFA required"}`
	)
	tests := []struct {
		name      string
		linkReply cmdtest.Reply
		done      *cmdtest.Reply
		wantNext  string
		wantPosts int
	}{
		{
			name:      "returned link is handed to a person",
			linkReply: cmdtest.Reply{Status: http.StatusOK, Body: `{"mfa_url":"https://auth.example.com/mfa?ticket=t1"}`},
			wantNext:  `"next_actions":[{"url":"https://auth.example.com/mfa?ticket=t1","description":"Ask a person to complete MFA at this link"}]`,
			wantPosts: 1,
		},
		{
			name:      "fresh MFA refused again on the resend keeps the local hint",
			linkReply: cmdtest.Reply{Status: http.StatusOK, Body: `{}`},
			done:      &cmdtest.Reply{Status: http.StatusOK, Body: `{"completed":true}`},
			wantNext:  `"next_actions":[{"description":"Ask a person to run the command with --output table and complete MFA in a browser."}]`,
			wantPosts: 2,
		},
		{
			name:      "failed link fetch keeps the local hint",
			linkReply: cmdtest.Reply{Status: http.StatusServiceUnavailable, Body: `{}`},
			wantNext:  `"next_actions":[{"description":"Ask a person to run the command with --output table and complete MFA in a browser."}]`,
			wantPosts: 1,
		},
		{
			name:      "non-https link keeps the local hint",
			linkReply: cmdtest.Reply{Status: http.StatusOK, Body: `{"mfa_url":"javascript:alert(1)"}`},
			wantNext:  `"next_actions":[{"description":"Ask a person to run the command with --output table and complete MFA in a browser."}]`,
			wantPosts: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			routes := map[string]cmdtest.Reply{
				"GET /api/servers/servers/":  {Status: http.StatusOK, Body: serverList},
				"POST /api/events/commands/": {Status: http.StatusUnauthorized, Body: refusal},
				"GET /api/auth0/mfa/":        tt.linkReply,
			}
			if tt.done != nil {
				routes["GET /api/auth0/mfa/completion/"] = *tt.done
			}
			server := cmdtest.Server(t, routes)

			stdout, stderr, code := runHelperProcess(t, "TestOutputDefaultFixtureProcess", "output-fixture",
				[]string{"exec", "--detach", "my-server", "--", "true"}, "AI_AGENT=codex",
				"ALPACON_OUTPUT_FIXTURE="+server.URL, homeEnvVar()+"="+t.TempDir(), "ALPACON_WORK_SESSION=")

			assert.Equal(t, 1, code)
			assert.Empty(t, stdout)
			assert.Contains(t, stderr, `"error_code":"auth_mfa_required"`)
			assert.Contains(t, stderr, `"command":"exec"`)
			assert.Contains(t, stderr, tt.wantNext)
			assert.Equal(t, 1, strings.Count(stderr, "\n"))
			assert.Equal(t, tt.wantPosts, server.Hits("POST /api/events/commands/"))
		})
	}
}

func TestDetectedAgentRefusedForMFAAfterTheUploadNamesTheUpload(t *testing.T) {
	const uploadID = "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47"
	tests := []struct {
		name    string
		refusal string
	}{
		{name: "plain refusal", refusal: `{"code":"auth_mfa_required","source":"webftp"}`},
		// cp must not take an MFA refusal whose detail mentions permission for a filesystem error.
		{name: "refusal detail mentions permission", refusal: `{"code":"auth_mfa_required","detail":"permission denied until MFA"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			storage := cmdtest.Server(t, map[string]cmdtest.Reply{"PUT /put": {Status: http.StatusOK}})
			server := cmdtest.Server(t, map[string]cmdtest.Reply{
				"GET /api/servers/servers/":                        {Status: http.StatusOK, Body: `{"results":[{"id":"550e8400-e29b-41d4-a716-446655440000","name":"my-server"}]}`},
				"POST /api/webftp/uploads/":                        {Status: http.StatusCreated, Body: `{"id":"` + uploadID + `","upload_url":"` + storage.URL + `/put"}`},
				"GET /api/webftp/uploads/" + uploadID + "/upload/": {Status: http.StatusForbidden, Body: tt.refusal},
				"GET /api/auth0/mfa/":                              {Status: http.StatusOK, Body: `{"mfa_url":"https://auth.example.com/mfa?ticket=t1"}`},
			})
			source := filepath.Join(t.TempDir(), "a.txt")
			require.NoError(t, os.WriteFile(source, []byte("hello"), 0o600))

			stdout, stderr, code := runHelperProcess(t, "TestOutputDefaultFixtureProcess", "output-fixture",
				[]string{"cp", source, "my-server:/home/alice/a.txt"}, "AI_AGENT=codex",
				"ALPACON_OUTPUT_FIXTURE="+server.URL, homeEnvVar()+"="+t.TempDir(), "ALPACON_WORK_SESSION=")

			assert.Equal(t, 1, code)
			assert.Contains(t, stdout, `"file_id": "`+uploadID+`"`)
			assert.Contains(t, stdout, `"status": "failed"`)
			assert.Contains(t, stderr, `"error_code":"auth_mfa_required"`)
			assert.Contains(t, stderr, `"created":[{"step":"upload","id":"`+uploadID+`"}]`)
			assert.Contains(t, stderr, `{"url":"https://auth.example.com/mfa?ticket=t1","description":"Ask a person to complete MFA at this link"}`)
			assert.NotContains(t, stderr, "Upload as root")
			assert.Equal(t, 1, server.Hits("POST /api/webftp/uploads/"))
		})
	}
}

func TestDetectedAgentRefusedForMFAOnTheUploadStatusNamesTheStatusCheck(t *testing.T) {
	const uploadID = "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47"
	storage := cmdtest.Server(t, map[string]cmdtest.Reply{"PUT /put": {Status: http.StatusOK}})
	server := cmdtest.Server(t, map[string]cmdtest.Reply{
		"GET /api/servers/servers/":                        {Status: http.StatusOK, Body: `{"results":[{"id":"550e8400-e29b-41d4-a716-446655440000","name":"my-server"}]}`},
		"POST /api/webftp/uploads/":                        {Status: http.StatusCreated, Body: `{"id":"` + uploadID + `","upload_url":"` + storage.URL + `/put"}`},
		"GET /api/webftp/uploads/" + uploadID + "/upload/": {Status: http.StatusOK, Body: `{}`},
		"GET /api/webftp/uploads/" + uploadID + "/status/": {Status: http.StatusForbidden, Body: `{"code":"auth_mfa_required","source":"webftp"}`},
		"GET /api/auth0/mfa/":                              {Status: http.StatusServiceUnavailable, Body: `{}`},
	})
	source := filepath.Join(t.TempDir(), "a.txt")
	require.NoError(t, os.WriteFile(source, []byte("hello"), 0o600))

	stdout, stderr, code := runHelperProcess(t, "TestOutputDefaultFixtureProcess", "output-fixture",
		[]string{"cp", source, "my-server:/home/alice/a.txt"}, "AI_AGENT=codex",
		"ALPACON_OUTPUT_FIXTURE="+server.URL, homeEnvVar()+"="+t.TempDir(), "ALPACON_WORK_SESSION=")

	assert.Equal(t, 1, code)
	assert.Contains(t, stdout, `"status": "pending"`)
	assert.Contains(t, stderr, `"error_code":"auth_mfa_required"`)
	assert.Contains(t, stderr, `"command":"alpacon api /api/webftp/uploads/`+uploadID+`/status/"`)
	assert.Contains(t, stderr, `{"description":"Ask a person to run the status check with --output table and complete MFA in a browser."}`)
	assert.NotContains(t, stderr, "run the command with --output table")
	assert.Equal(t, 1, server.Hits("POST /api/webftp/uploads/"))
}

func TestOutputDefaultPartialList(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/servers/servers/":
			_, _ = io.WriteString(w, `{"results":[{"id":"550e8400-e29b-41d4-a716-446655440000","name":"my-server"}]}`)
		case "/api/history/logs/":
			if r.URL.Query().Get("cursor") != "" {
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `{"code":"no_permission","detail":"permission denied"}`)
				return
			}
			_, _ = io.WriteString(w, `{"next":"next-page","results":[{"id":7,"program":"alpamon","level":20,"msg":"connected","date":"2020-01-01T00:00:00Z"}]}`)
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer server.Close()
	factory := cmdtest.ClientFactory(server)
	implicit := invokeWithEnv(t, factory, true, map[string]string{"ALPACON_OUTPUT": "json"}, "log", "my-server", "--tail=2")
	explicit := invokeWithEnv(t, factory, true, nil, "log", "my-server", "--tail=2", "--output=json")

	assert.Equal(t, explicit, implicit)
	assert.Equal(t, 1, implicit.code)
	assert.Contains(t, implicit.stdout, "connected")
	assert.Contains(t, implicit.stderr, `"partial":{"count":1}`)
}

func TestAgentEditAcceptsConfiguredEditor(t *testing.T) {
	t.Setenv("EDITOR", "vi")
	t.Setenv("VISUAL", "vi")
	for _, tc := range []struct {
		editor  string
		name    string
		code    int
		message string
	}{
		{" ", "generic editor does not opt in", 2, "--editor or ALPACON_EDITOR"},
		{"zed --wait", "dedicated editor opts in", 1, "Connection to Alpacon API failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ALPACON_EDITOR", tc.editor)
			got := invokeWithEnv(t, cmdtest.NoClient, true, map[string]string{"AI_AGENT": "codex"}, "edit", "my-server:/test")
			assert.Equal(t, tc.code, got.code)
			assert.Contains(t, got.stderr, tc.message)
		})
	}
}

func TestAgentLoginNamesCredentialFlags(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ method, flags string }{
		{"auth0", "--token"},
		{"legacy", "--token, or --username and --password"},
	} {
		t.Run(tc.method, func(t *testing.T) {
			t.Parallel()
			ts := cmdtest.Server(t, map[string]cmdtest.Reply{
				"GET /api/auth/env/": {Status: http.StatusOK, Body: `{"auth0":{"method":"` + tc.method + `"}}`},
			})
			got := invokeWithEnv(t, cmdtest.NoClient, true, map[string]string{"AI_AGENT": "codex"}, "login", ts.URL)
			assert.Equal(t, 2, got.code, got.stderr)
			assert.Empty(t, got.stdout)
			assert.Contains(t, got.stderr, "Supply "+tc.flags+" to run without interactive input.")
		})
	}
}

func TestOutputFlagHelpDescribesDynamicDefault(t *testing.T) {
	t.Parallel()
	got := invokeWithEnv(t, cmdtest.NoClient, true, nil, "--help")
	assert.Equal(t, 0, got.code)
	assert.Contains(t, got.stdout, "Defaults to ALPACON_OUTPUT, then json for detected agents, otherwise table.")
	assert.NotContains(t, got.stdout, `(default "table")`)
}

func TestInvalidOutputEnvironmentInCompletion(t *testing.T) {
	t.Parallel()
	env := map[string]string{"ALPACON_OUTPUT": "JSON"}
	bad := invokeWithEnv(t, cmdtest.NoClient, true, env, "__complete", "server", "")
	assert.Equal(t, 2, bad.code)
	assert.Empty(t, bad.stdout)
	assert.Contains(t, bad.stderr, "invalid ALPACON_OUTPUT")
	good := invokeWithEnv(t, cmdtest.NoClient, true, env, "--output=table", "__complete", "server", "")
	assert.Equal(t, 0, good.code, good.stderr)
	assert.Contains(t, good.stdout, ":")
}
