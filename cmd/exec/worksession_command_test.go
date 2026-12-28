package exec

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alpacax/alpacon-cli/api/event"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/config"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/pkg/httpclient"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExecCommandWorkSessionGateExits3WithJSONDiagnostic(t *testing.T) {
	var sawCommandPost atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/servers/servers/":
			_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"srv-1","name":"prod"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/events/commands/":
			sawCommandPost.Store(true)
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{
				"code": "work_session_required",
				"source": "command",
				"detail": "WorkSession required"
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	stdout, stderr, exitCode := runExecHelper(t, ts.URL, "--output", "json", "prod", "id")

	assert.Equal(t, utils.ExitCodeWorkSessionDenied, exitCode)
	assert.Empty(t, stdout)
	assert.True(t, sawCommandPost.Load(), "expected exec command to submit the remote command request")

	var envelope struct {
		OK        bool   `json:"ok"`
		ExitCode  int    `json:"exit_code"`
		ErrorCode string `json:"error_code"`
		Reason    string `json:"reason"`
		Context   struct {
			AuthMethod    string   `json:"auth_method"`
			RequiredScope string   `json:"required_scope"`
			TargetServers []string `json:"target_servers"`
		} `json:"context"`
	}
	require.NoError(t, json.Unmarshal([]byte(stderr), &envelope), "stderr: %s", stderr)
	assert.False(t, envelope.OK)
	assert.Equal(t, utils.ExitCodeWorkSessionDenied, envelope.ExitCode)
	assert.Equal(t, utils.WorkSessionRequired, envelope.ErrorCode)
	assert.Equal(t, "no WorkSession selected for this shell", envelope.Reason)
	assert.Equal(t, "Browser login", envelope.Context.AuthMethod)
	assert.Equal(t, "command", envelope.Context.RequiredScope)
	assert.Equal(t, []string{"prod"}, envelope.Context.TargetServers)
}

func TestExecCommandNamesUnsetOnlyForTheRememberedSession(t *testing.T) {
	const sessionID = "550e8400-e29b-41d4-a716-446655440000"
	unset := "alpacon work-session use --unset"
	tests := []struct {
		name string
		args []string
		want bool
	}{
		{"remembered in the config", nil, true},
		{"named by the flag", []string{"--work-session", sessionID}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := cmdtest.Server(t, map[string]cmdtest.Reply{
				"GET /api/servers/servers/":  {Status: http.StatusOK, Body: `{"count":1,"results":[{"id":"srv-1","name":"prod"}]}`},
				"POST /api/events/sessions/": {Status: http.StatusNotFound, Body: `{}`}, // no output stream, so exec polls at once
				"POST /api/events/commands/": {Status: http.StatusForbidden, Body: `{"code":"work_session_not_active","source":"command","detail":"WorkSession is not active"}`},
			})
			newClient := func() (*client.AlpaconClient, error) {
				if err := config.SetActiveWorkSession(sessionID); err != nil { // HOME is the test's by now
					return nil, err
				}
				return testClientFactory(ts.URL)()
			}

			stdout, stderr, exitCode := runInProcessAround(t, ts.URL, newClient, func(run func()) { run() }, "", "", append(tt.args, "--output", "json", "prod", "id"))

			assert.Equal(t, utils.ExitCodeWorkSessionDenied, exitCode)
			assert.Empty(t, stdout)
			var envelope struct {
				ErrorCode   string             `json:"error_code"`
				NextActions []utils.NextAction `json:"next_actions"`
			}
			require.NoError(t, json.Unmarshal([]byte(stderr), &envelope), "stderr: %s", stderr)
			assert.Equal(t, utils.WorkSessionNotActive, envelope.ErrorCode)
			got := slices.ContainsFunc(envelope.NextActions, func(a utils.NextAction) bool { return a.Command == unset })
			assert.Equal(t, tt.want, got, "%+v", envelope.NextActions)
		})
	}
}

// The refusal answers the redirect hop, not the submission, so the diagnostic keeps the uncertainty and the listing to check.
func TestExecCommandRedirectedToAWorkSessionRefusalReportsTheOutcomeAsUnknown(t *testing.T) {
	var posts atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/servers/servers/":
			_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"srv-1","name":"prod"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/events/commands/":
			posts.Add(1)
			http.Redirect(w, r, "/api/events/commands/result/", http.StatusSeeOther)
		case r.URL.Path == "/api/events/commands/result/":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"code":"work_session_required","source":"command","detail":"WorkSession required"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	stdout, stderr, exitCode := runExecHelper(t, ts.URL, "--output", "json", "prod", "id")

	assert.Equal(t, utils.ExitCodeGeneralError, exitCode)
	assert.Empty(t, stdout)
	assert.Equal(t, int32(1), posts.Load())
	var envelope struct {
		OutcomeUnknown bool               `json:"outcome_unknown"`
		NextActions    []utils.NextAction `json:"next_actions"`
	}
	require.NoError(t, json.Unmarshal([]byte(stderr), &envelope), "stderr: %s", stderr)
	assert.True(t, envelope.OutcomeUnknown)
	assert.Equal(t, []utils.NextAction{{Command: "alpacon exec ls --server prod", Description: "Check whether the command was submitted before running it again"}}, envelope.NextActions)
}

// runInProcess runs runInProcessAround against workspaceURL on the real clock.
func runInProcess(t *testing.T, workspaceURL, sub, outputFormat string, args []string) (stdout, stderr string, exitCode int) {
	t.Helper()
	return runInProcessAround(t, workspaceURL, testClientFactory(workspaceURL), func(run func()) { run() }, sub, outputFormat, args)
}

func runExecInBubble(t *testing.T, h http.Handler, args ...string) (stdout, stderr string, exitCode int) {
	t.Helper()
	stdout, stderr, exitCode, _ = runExecCommandInBubble(t, h, "", "", args...)
	return stdout, stderr, exitCode
}

func runExecCommandInBubble(t *testing.T, h http.Handler, sub, outputFormat string, args ...string) (stdout, stderr string, exitCode int, elapsed time.Duration) {
	t.Helper()
	var ps *testutil.PipeServer
	newClient := func() (*client.AlpaconClient, error) {
		ac, err := testClientFactory(ps.URL)()
		if err != nil {
			return nil, err
		}
		ac.HTTPClient = ps.Client()
		return ac, nil
	}
	around := func(run func()) {
		synctest.Test(t, func(t *testing.T) {
			ps = testutil.NewPipeServer(t, h)
			start := time.Now()
			run()
			elapsed = time.Since(start)
		})
	}
	stdout, stderr, exitCode = runInProcessAround(t, testutil.PipeServerURL, newClient, around, sub, outputFormat, args)
	return stdout, stderr, exitCode, elapsed
}

// runInProcessAround runs the exec command tree inside around as cmd.Execute would, returning its output and exit code.
// It sets HOME, the output format and the poll tick and swaps stdio, so callers stay serial; an empty outputFormat keeps the flag's.
func runInProcessAround(t *testing.T, workspaceURL string, newClient clientFactory, around func(run func()), sub, outputFormat string, args []string) (stdout, stderr string, exitCode int) {
	t.Helper()
	home := t.TempDir()
	writeExecCommandTestConfig(t, home, workspaceURL)
	t.Setenv("HOME", home)
	t.Setenv("ALPACON_WORK_SESSION", "")
	origFormat, origTick := utils.OutputFormat, event.CommandPollTick
	t.Cleanup(func() { utils.OutputFormat, event.CommandPollTick = origFormat, origTick })
	utils.OutputFormat = utils.OutputFormatTable
	if outputFormat != "" {
		utils.OutputFormat = outputFormat
	}
	event.CommandPollTick = 10 * time.Millisecond

	root := NewExecCmd(newClient, utils.Stdio)
	var err error
	run := func() {
		if sub == "" {
			err = root.RunE(root, args) // as exec runs: Cobra's subcommand lookup is cmd.Execute's to skip
		} else {
			root.SetArgs(append([]string{sub}, args...))
			err = root.Execute()
		}
		if exitErr, ok := errors.AsType[*utils.ExitError](err); ok {
			utils.FprintExitError(os.Stderr, exitErr)
		}
	}
	stdout, stderr = testutil.CaptureOutput(t, func() { around(run) })
	if err == nil {
		return stdout, stderr, 0
	}
	exitErr, ok := errors.AsType[*utils.ExitError](err)
	require.True(t, ok, "a failure must reach cmd.Execute as utils.ExitError: %v", err)
	return stdout, stderr, exitErr.Code
}

// testClientFactory builds the client cmd.Execute would build from the config runInProcess writes.
func testClientFactory(workspaceURL string) clientFactory {
	return func() (*client.AlpaconClient, error) {
		ac := &client.AlpaconClient{HTTPClient: httpclient.New(false), BaseURL: workspaceURL, WorkspaceName: "test", UserAgent: "alpacon-test"}
		ac.SetAccessToken("access-token")
		return ac, nil
	}
}

func writeExecCommandTestConfig(t *testing.T, home, workspaceURL string) {
	t.Helper()
	cfgDir := filepath.Join(home, ".alpacon")
	require.NoError(t, os.MkdirAll(cfgDir, 0700))

	cfg := map[string]any{
		"workspace_url":           workspaceURL,
		"workspace_name":          "test",
		"access_token":            "access-token",
		"refresh_token":           "refresh-token",
		"access_token_expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		"active_work_sessions":    map[string]string{},
		"insecure":                false,
	}
	data, err := json.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(cfgDir, "config.json"), data, 0600))
}
