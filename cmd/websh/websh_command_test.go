package websh

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/alpacax/alpacon-cli/api/websh"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stubClient answers every request from respond.
func stubClient(respond func(*http.Request) (status int, body string)) clientFactory {
	return func() (*client.AlpaconClient, error) {
		ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, UserAgent: "alpacon-test", HTTPClient: testutil.StubClient(respond)}
		ac.SetAccessToken("secret-token")
		return ac, nil
	}
}

// answer responds to every request with status and a JSON body.
func answer(status int, body string) func(*http.Request) (int, string) {
	return func(*http.Request) (int, string) { return status, body }
}

// noClient stands in for a factory a usage error must never reach.
func noClient() (*client.AlpaconClient, error) { return nil, errors.New("no client in this test") }

// executeWebsh runs the websh command in process under a root, as in the real tree, and prints its
// ExitError the way cmd.Execute does.
func executeWebsh(newClient clientFactory, args ...string) (stderr string, code int) {
	_, stderr, failure, code := executeWebshCaptured(newClient, args...)
	return stderr + failure, code
}

func executeWebshCaptured(newClient clientFactory, args ...string) (stdout, stderr, failure string, code int) {
	ios, outBuf, errBuf := utils.TestIOStreams()
	command := &cobra.Command{Use: "alpacon"}
	command.AddCommand(NewWebshCmd(newClient, ios))
	command.SetArgs(append([]string{"websh"}, args...))
	command.SetOut(ios.Out)
	command.SetErr(ios.ErrOut)
	err := command.Execute()
	if err == nil {
		return outBuf.String(), errBuf.String(), "", 0
	}
	exitErr, ok := errors.AsType[*utils.ExitError](err)
	if !ok {
		return outBuf.String(), errBuf.String(), err.Error(), -1
	}
	var rendered strings.Builder
	ios.FprintExitError(&rendered, exitErr)
	return outBuf.String(), errBuf.String(), rendered.String(), exitErr.Code
}

func TestWebshRefusesABadCommandLineWithExit2(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		args       []string
		wantStderr string
	}{
		{name: "no server", args: []string{}, wantStderr: "Server name is required."},
		{name: "share with a remote command", args: []string{"--share", "my-server", "whoami"}, wantStderr: "The --share flag cannot be used with remote commands."},
		{name: "unknown flag", args: []string{"--bogus", "my-server"}, wantStderr: "unknown flag: --bogus\nRun 'alpacon websh --help' for usage."},
		{name: "flag without its value", args: []string{"--work-session"}, wantStderr: "--work-session requires a value"},
		{name: "invite without an email", args: []string{"invite", "550e8400-e29b-41d4-a716-446655440000"}, wantStderr: "At least one --email is required."},
		{name: "ls with a zero tail", args: []string{"ls", "--tail", "0"}, wantStderr: "--tail must be a positive integer."},
		{name: "records with a zero limit", args: []string{"records", "550e8400-e29b-41d4-a716-446655440000", "--limit", "0"}, wantStderr: "--limit must be a positive integer."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			stderr, code := executeWebsh(noClient, tt.args...)

			assert.Equal(t, utils.ExitCodeUsageError, code)
			assert.Contains(t, stderr, tt.wantStderr)
		})
	}
}

func TestWebshSubcommandsReportAClientThatCannotBeBuilt(t *testing.T) {
	t.Parallel()
	const id = "550e8400-e29b-41d4-a716-446655440000"
	tests := []struct {
		name string
		args []string
	}{
		{name: "ls", args: []string{"ls"}},
		{name: "describe", args: []string{"describe", id}},
		{name: "close", args: []string{"close", id}},
		{name: "force-close", args: []string{"force-close", id}},
		{name: "invite", args: []string{"invite", id, "--email", "alice@example.com"}},
		{name: "join", args: []string{"join", "--url", "https://myws.us1.alpacon.io/websh/shared/abcd1234", "--password", "my-session-pass"}},
		{name: "watch", args: []string{"watch", id}},
		{name: "records", args: []string{"records", id}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			stderr, code := executeWebsh(noClient, tt.args...)

			assert.Equal(t, utils.ExitCodeGeneralError, code)
			assert.Contains(t, stderr, "Connection to Alpacon API failed: no client in this test. Try logging in again.\n")
			assert.Contains(t, stderr, "For issues, check the latest version or report on")
		})
	}
}

func TestWebshAgentTerminalAdvice(t *testing.T) {
	t.Parallel()
	const (
		id      = "550e8400-e29b-41d4-a716-446655440000"
		detail  = "GET /api/websh/sessions/" + id + "/"
		connect = "POST /api/websh/user-channels/"
		invite  = "POST /api/websh/sessions/" + id + "/invite/"
		advice  = "An AI agent can't use a terminal opened by a person. That person can share it from the console or their own CLI."
	)
	tests := []struct {
		name  string
		args  []string
		route string
	}{
		{"watch session details", []string{"watch", id}, detail},
		{"watch connection", []string{"watch", id}, connect},
		{"invite", []string{"invite", id, "--email", "alice@example.com"}, invite},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			for _, status := range []int{http.StatusBadRequest, http.StatusForbidden} {
				t.Run(http.StatusText(status), func(t *testing.T) {
					t.Parallel()
					routes := map[string]cmdtest.Reply{
						tt.route: {Status: status, Body: `{"code":"work_session_agent_session_required"}`},
					}
					if tt.route == connect {
						routes[detail] = cmdtest.Reply{Status: http.StatusOK, Body: `{}`}
					}
					server := cmdtest.Server(t, routes)
					build := func(ios *utils.IOStreams) *cobra.Command { return NewWebshCmd(server.Factory(), ios) }

					stdout, stderr, code := cmdtest.RunCaptured(build, tt.args...)
					assert.Equal(t, utils.ExitCodeGeneralError, code)
					assert.Empty(t, stdout)
					assert.Equal(t, "Error: "+advice+"\n", stderr)

					stdout, stderr, code = cmdtest.RunJSON(build, tt.args...)
					assert.Equal(t, utils.ExitCodeGeneralError, code)
					assert.Empty(t, stdout)
					assert.Equal(t, 1, strings.Count(stderr, "\n"))
					var envelope utils.JSONErrorEnvelope[map[string]any]
					require.NoError(t, json.Unmarshal([]byte(stderr), &envelope))
					assert.Equal(t, code, envelope.ExitCode)
					assert.Equal(t, utils.WorkSessionAgentSessionRequired, envelope.ErrorCode)
					assert.Equal(t, status, envelope.HTTPStatus)
					assert.Equal(t, advice, envelope.Message)
					assert.Empty(t, envelope.NextActions)
				})
			}
		})
	}
}

func TestWebshKeepsOtherRefusalAdvice(t *testing.T) {
	t.Parallel()
	const (
		id     = "550e8400-e29b-41d4-a716-446655440000"
		token  = `{"code":"auth_interactive_channel_requires_presence"}`
		footer = "\nFor issues, check the latest version or report on https://github.com/alpacax/alpacon-cli/issues"
	)
	tests := []struct {
		name   string
		args   []string
		status int
		body   string
		want   string
	}{
		{"watch", []string{"watch", id}, http.StatusForbidden, token,
			"Failed to watch websh session: a token cannot watch a Websh session; run " + utils.LoginWithoutTokenHint + " and try again." + footer},
		{"invite", []string{"invite", id, "--email", "alice@example.com"}, http.StatusForbidden, token,
			"Failed to invite users to websh session: a token cannot invite users to a Websh session; run " + utils.LoginWithoutTokenHint + " and try again." + footer},
		{"invite with a hint", []string{"invite", id, "--email", "alice@example.com"}, http.StatusForbidden,
			`{"code":"work_session_agent_session_required","hint":"Share the terminal from the console."}`,
			"Failed to invite users to websh session: permission denied (HTTP 403, code: work_session_agent_session_required).\nHint: Share the terminal from the console."},
		{"describe", []string{"describe", id}, http.StatusBadRequest, `{"code":"work_session_agent_session_required"}`,
			"Failed to retrieve websh session details: this CLI runs under an AI agent, and the work session is a user session—create an agent session with 'alpacon work-session create' and pass its ID with --work-session."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			newClient := stubClient(func(r *http.Request) (int, string) {
				if tt.args[0] == "watch" && r.Method == http.MethodGet {
					return http.StatusOK, `{}`
				}
				return tt.status, tt.body
			})
			_, _, failure, code := executeWebshCaptured(newClient, tt.args...)
			assert.Equal(t, utils.ExitCodeGeneralError, code)
			assert.Equal(t, "Error: "+tt.want+"\n", failure)
		})
	}
}

func TestWebshCloseReportsTheServersRefusalWithExit1(t *testing.T) {
	t.Parallel()

	stderr, code := executeWebsh(stubClient(answer(http.StatusInternalServerError, `{"detail": "boom"}`)), "close", "550e8400-e29b-41d4-a716-446655440000")

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	assert.Contains(t, stderr, "Failed to close websh session:")
}

// Serial: HOME points at an empty directory so the auth line reads no real config.
func TestWebshSessionRefusedByTheWorkSessionGateExits3WithTheDiagnostic(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ALPACON_WORK_SESSION", "")

	stderr, code := executeWebsh(stubClient(answer(http.StatusForbidden, `{"code": "work_session_required"}`)),
		"--work-session", "550e8400-e29b-41d4-a716-446655440000", "my-server")

	assert.Equal(t, utils.ExitCodeWorkSessionDenied, code)
	assert.Contains(t, stderr, "the websh operation requires an active WorkSession with this authentication method.")
	assert.Contains(t, stderr, "  target server : my-server\n")
}

// Serial: HOME points at an empty directory, and the denial banner goes to the process stderr.
func TestWebshCommandRefusedByTheWorkSessionGateExits3WithTheDiagnostic(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ALPACON_WORK_SESSION", "")
	newClient := stubClient(func(req *http.Request) (int, string) {
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/api/servers/servers/":
			return http.StatusOK, `{"count":1,"results":[{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","name":"my-server"}]}`
		case req.Method == http.MethodPost && req.URL.Path == "/api/events/commands/":
			return http.StatusForbidden, `{"code": "work_session_required", "source": "command"}`
		default: // the output stream is refused, so the run falls back to polling at once
			return http.StatusNotFound, `{}`
		}
	})

	var stderr string
	var code int
	_, banner := testutil.CaptureOutput(t, func() {
		stderr, code = executeWebsh(newClient, "--work-session", "550e8400-e29b-41d4-a716-446655440000", "my-server", "whoami")
	})

	assert.Equal(t, utils.ExitCodeWorkSessionDenied, code)
	assert.Contains(t, stderr, "  target server : my-server\n")
	assert.Contains(t, banner, "whoami on my-server was refused by the work_session gate and did not run.")
}

// Serial: HOME points at an empty directory so no real config is read, and
// TerminalSize is pinned so the interactive path reaches its session create.
func TestWebshSplitsTheInlineUserOffTheServer(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ALPACON_WORK_SESSION", "")
	original := websh.TerminalSize
	websh.TerminalSize = func() (int, int, error) { return 24, 80, nil }
	t.Cleanup(func() { websh.TerminalSize = original })
	tests := []struct {
		name       string
		args       []string
		wantServer string
		wantUser   string
	}{
		{name: "interactive", args: []string{"root@prod-docker"}, wantServer: "prod-docker", wantUser: "root"},
		{name: "username flag wins interactive", args: []string{"-u", "override", "root@prod-docker"}, wantServer: "prod-docker", wantUser: "override"},
		{name: "command", args: []string{"admin@web-server", "docker", "ps"}, wantServer: "web-server", wantUser: "admin"},
		{name: "username flag wins", args: []string{"-u", "override", "root@prod-docker", "ls"}, wantServer: "prod-docker", wantUser: "override"},
		{name: "dotted host", args: []string{"deploy@web-server-01.example.com", "uptime"}, wantServer: "web-server-01.example.com", wantUser: "deploy"},
		{name: "colon left untouched", args: []string{"user@host:8080", "ls"}, wantServer: "user@host:8080"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				lookedUp  string
				submitted struct {
					Username string `json:"username"`
				}
			)
			newClient := stubClient(func(req *http.Request) (int, string) {
				switch {
				case req.Method == http.MethodGet && req.URL.Path == "/api/servers/servers/":
					lookedUp = req.URL.Query().Get("name")
					return http.StatusOK, `{"count":1,"results":[{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","name":"my-server"}]}`
				case req.Method == http.MethodPost && (req.URL.Path == "/api/events/commands/" || req.URL.Path == "/api/websh/sessions/"):
					assert.NoError(t, json.NewDecoder(req.Body).Decode(&submitted))
					return http.StatusBadRequest, `{"detail": "boom"}` // refused, so no terminal or WebSocket is opened
				default: // the output stream is refused
					return http.StatusNotFound, `{}`
				}
			})

			_, code := executeWebsh(newClient, tt.args...)

			assert.Equal(t, utils.ExitCodeGeneralError, code)
			assert.Equal(t, tt.wantServer, lookedUp)
			assert.Equal(t, tt.wantUser, submitted.Username)
		})
	}
}

func TestWebshRecordsShowsTheRecordsReadBeforeAFailureAndExits1WithNoErrorLine(t *testing.T) {
	t.Parallel()
	newClient := stubClient(func(req *http.Request) (int, string) {
		if req.URL.Query().Get("cursor") == "" {
			return http.StatusOK, `{"next": "TOKEN2", "results": [{"added_at": "2026-11-10T09:00:00Z", "record": "ls -la"}]}`
		}
		return http.StatusBadRequest, `{"detail": "boom"}`
	})
	stdout, warning, stderr, code := executeWebshCaptured(newClient, "records", "550e8400-e29b-41d4-a716-446655440000")

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	assert.Empty(t, stderr)
	assert.Contains(t, warning, "Showing only the 1 records read before the request failed:")
	assert.Contains(t, stdout, "ls -la")
}

// Serial: HOME points at an empty directory so no real config is read.
func TestWebshInlineCredentialEnvelopeShowsTheWebshRewrite(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	newClient := stubClient(func(r *http.Request) (int, string) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/servers/servers/":
			return http.StatusOK, `{"count":1,"results":[{"id":"srv-1","name":"my-server"}]}`
		case r.Method == http.MethodPost && r.URL.Path == "/api/events/commands/":
			return http.StatusBadRequest, `{"code":"command_inline_credential","source":"command"}`
		default:
			return http.StatusNotFound, `{}`
		}
	})

	stdout, stderr, failure, code := executeWebshCaptured(newClient, "--output", "json", "my-server", "mysql -phunter2")

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	assert.Empty(t, stdout)
	output := stderr + failure
	var envelope utils.JSONErrorEnvelope[map[string]any]
	require.NoError(t, json.Unmarshal([]byte(output), &envelope), "stderr: %s", output)
	assert.Equal(t, utils.CommandInlineCredential, envelope.ErrorCode)
	require.Len(t, envelope.NextActions, 1)
	assert.Equal(t, `alpacon websh --env="SECRET_NAME" db-server '<command>'`, envelope.NextActions[0].Command)
	assert.NotContains(t, output, "mysql")
	assert.NotContains(t, output, "hunter2")
}

// Serial: HOME points at an empty directory so no real config is read.
func TestWebshCommandEnvironmentRefusalNamesRefusedKeys(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ALPACON_WORK_SESSION", "")
	newClient := stubClient(func(req *http.Request) (int, string) {
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/api/servers/servers/":
			return http.StatusOK, `{"count":1,"results":[{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","name":"my-server"}]}`
		case req.Method == http.MethodPost && req.URL.Path == "/api/events/commands/":
			return http.StatusBadRequest, `{"code":"command_dangerous_env","refused_keys":["PATH"]}`
		default: // the output stream is refused, so the run falls back to polling at once
			return http.StatusNotFound, `{}`
		}
	})

	var stderr string
	var code int
	testutil.CaptureOutput(t, func() {
		stderr, code = executeWebsh(newClient, "--env=PATH=ENV_VALUE_MUST_NOT_APPEAR", "my-server", "whoami")
	})

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	assert.Contains(t, stderr, "Refused variables: PATH.")
	assert.NotContains(t, stderr, "ENV_VALUE_MUST_NOT_APPEAR")
}
