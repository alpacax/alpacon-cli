package exec

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alpacax/alpacon-cli/api/event"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsRunningStatus(t *testing.T) {
	t.Parallel()
	running := []string{"queued", "scheduled", "delivered", "verifying", "running", "acked"}
	for _, s := range running {
		assert.True(t, event.IsRunningStatus(s), "expected %q to be running", s)
	}
	terminal := []string{"completed", "success", "stuck", "error", "cancelled"}
	for _, s := range terminal {
		assert.False(t, event.IsRunningStatus(s), "expected %q to be terminal", s)
	}
}

func TestIsStatusOnlyFailure(t *testing.T) {
	t.Parallel()
	statusOnly := []string{"stuck", "error", "cancelled"}
	for _, s := range statusOnly {
		assert.True(t, event.IsStatusOnlyFailure(s), "expected %q to carry no printable result", s)
	}
	// "failed" belongs to the other group: it carries the remote exit code and a
	// result, so its output is fetched and printed.
	withResult := []string{"completed", "success", "failed", "running", "queued", "awaiting_approval", "rejected"}
	for _, s := range withResult {
		assert.False(t, event.IsStatusOnlyFailure(s), "expected %q to not be a status-only failure", s)
	}
}

func TestLogsCommandOutcome(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name               string
		details            event.EventDetails
		wantStdoutLine     string
		wantStderrContains []string
		wantStderrEmpty    bool
		wantExitCode       int
	}{
		{
			name:            "completed with result",
			details:         event.EventDetails{ID: "job-1", Status: "completed", Result: "Packages updated."},
			wantStdoutLine:  "Packages updated.",
			wantStderrEmpty: true,
			wantExitCode:    0,
		},
		{
			name:            "completed empty result",
			details:         event.EventDetails{ID: "job-1", Status: "completed", Result: ""},
			wantStdoutLine:  "",
			wantStderrEmpty: true,
			wantExitCode:    0,
		},
		{
			name:               "stuck without phase",
			details:            event.EventDetails{ID: "job-1", Status: "stuck"},
			wantStdoutLine:     "",
			wantStderrContains: []string{"stuck"},
			wantExitCode:       1,
		},
		{
			name:               "stuck with agent_disconnected phase",
			details:            event.EventDetails{ID: "job-1", Status: "stuck", ErrorPhase: new("agent_disconnected")},
			wantStdoutLine:     "",
			wantStderrContains: []string{"agent_disconnected", "status=stuck"},
			wantExitCode:       1,
		},
		{
			name:               "cancelled",
			details:            event.EventDetails{ID: "job-1", Status: "cancelled"},
			wantStdoutLine:     "",
			wantStderrContains: []string{"cancelled"},
			wantExitCode:       1,
		},
		{
			name:               "cancelled with phase",
			details:            event.EventDetails{ID: "job-1", Status: "cancelled", ErrorPhase: new("agent_disconnected")},
			wantStdoutLine:     "",
			wantStderrContains: []string{"agent_disconnected", "status=cancelled"},
			wantExitCode:       1,
		},
		{
			name: "error with agent_disconnected phase",
			details: event.EventDetails{
				ID:         "job-1",
				Status:     "error",
				ErrorPhase: new("agent_disconnected"),
			},
			wantStdoutLine:     "",
			wantStderrContains: []string{"agent_disconnected", "status=error"},
			wantExitCode:       1,
		},
		{
			name: "remote failure exit 23",
			details: event.EventDetails{
				ID:       "job-1",
				Status:   "completed",
				Success:  new(false),
				ExitCode: new(23),
				Result:   "partial transfer",
			},
			wantStdoutLine:  "partial transfer",
			wantStderrEmpty: true,
			wantExitCode:    23,
		},
		{
			name: "remote failure with phase",
			details: event.EventDetails{
				ID:         "job-1",
				Status:     "completed",
				Success:    new(false),
				ExitCode:   new(124),
				ErrorPhase: new("remote_command_exceeded_timeout"),
				Result:     "timed out",
			},
			wantStdoutLine:     "timed out",
			wantStderrContains: []string{"remote_command_exceeded_timeout"},
			wantExitCode:       124,
		},
		{
			name: "remote failure null exit code falls back to 1",
			details: event.EventDetails{
				ID:      "job-1",
				Status:  "completed",
				Success: new(false),
				Result:  "old alpamon output",
			},
			wantStdoutLine:  "old alpamon output",
			wantStderrEmpty: true,
			wantExitCode:    1,
		},
		{
			name:            "failed status with nil Success keeps the exit code",
			details:         event.EventDetails{ID: "job-1", Status: "failed", ExitCode: new(23), Result: "boom"},
			wantStdoutLine:  "boom",
			wantStderrEmpty: true,
			wantExitCode:    23,
		},
		{
			name:            "success status with nil Success",
			details:         event.EventDetails{ID: "job-1", Status: "success", Result: "ok"},
			wantStdoutLine:  "ok",
			wantStderrEmpty: true,
			wantExitCode:    0,
		},
		{
			name:               "unrecognised terminal status with nil Success exits 1",
			details:            event.EventDetails{ID: "job-1", Status: "future_status"},
			wantStdoutLine:     "",
			wantStderrContains: []string{"unrecognised status", "future_status"},
			wantExitCode:       1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stdoutLine, stderrLine, exitCode := logsCommandOutcome(utils.Stdio, tt.details)

			assert.Equal(t, tt.wantStdoutLine, stdoutLine, "stdout line")
			assert.Equal(t, tt.wantExitCode, exitCode, "exit code")

			if tt.wantStderrEmpty {
				assert.Empty(t, stderrLine, "stderr should be empty")
			} else {
				for _, sub := range tt.wantStderrContains {
					assert.Contains(t, stderrLine, sub, "stderr should contain %q", sub)
				}
				assert.True(t, strings.HasSuffix(stderrLine, "\n"),
					"stderr line must end with a newline: %q", stderrLine)
			}
		})
	}
}

// The stderr line bypasses the Cli* helpers, so each case injects into the one field the server
// controls on that branch: Status must equal a known value to reach the failed branches, so
// ErrorPhase carries the payload there, while the unrecognized-status fallback
// renders Status itself.
func TestLogsCommandOutcomeSanitizesServerText(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		details    event.EventDetails
		wantStderr string
	}{
		{
			name:       "stuck branch strips escape in unknown phase",
			details:    event.EventDetails{ID: "job-1", Status: "stuck", ErrorPhase: new("boom\x1b[31m\u202e")},
			wantStderr: utils.Red("Error") + ": [boom] boom (status=stuck)\n",
		},
		{
			name: "failure branch strips escape in unknown phase",
			details: event.EventDetails{
				ID:         "job-1",
				Status:     "completed",
				Success:    new(false),
				ExitCode:   new(2),
				ErrorPhase: new("phase\x1b]0;pwn\x07\u202e"),
			},
			wantStderr: utils.Red("Error") + ": [phase] phase\n",
		},
		{
			name:       "unrecognised status renders sanitized",
			details:    event.EventDetails{ID: "job-1", Status: "future\x1b[2K\u202estatus"},
			wantStderr: utils.Red("Error") + ": command ended with unrecognised status: futurestatus\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, stderrLine, _ := logsCommandOutcome(utils.Stdio, tt.details)

			assert.Equal(t, tt.wantStderr, stderrLine)
		})
	}
}

// TestExecLogsChunkFetchFailureExitsNonZero pins the failure a discarded chunk
// error hides. Output lives in chunks under the streaming contract, so a 500
// there leaves Result empty and nothing to print, and exit 0 tells the caller
// the command finished having produced no output.
func TestExecLogsChunkFetchFailureExitsNonZero(t *testing.T) {
	const jobID = "a1b2c3d4-5678-abcd-ef01-234567890abc"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/events/commands/" + jobID + "/chunks/":
			w.WriteHeader(http.StatusInternalServerError)
		case "/api/events/commands/" + jobID + "/":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": jobID, "status": "completed", "success": true, "exit_code": 0, "result": "",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	stdout, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, jobID)
	assert.Equal(t, 1, exitCode, "unreadable output is a failure, not a command that printed nothing")
	assert.Contains(t, stderr, "failed to read command output")
	// A bad verb would leave the marker in place of the reason the read failed.
	assert.NotContains(t, stderr, "%!", "the fetch error must render, not print a bad-verb marker")
	assert.Empty(t, stdout)
}

// TestExecLogsChunkFetchFailureYieldsToTheCommandsOwnFailure pins the order
// runCommandFallbackFromID keeps on the polling path: the command's own failure
// carries the exit code a script branches on, so an unreadable output must not
// take its place. A status-only failure prints no output at all, so it is never
// fetched for.
func TestExecLogsChunkFetchFailureYieldsToTheCommandsOwnFailure(t *testing.T) {
	const jobID = "a1b2c3d4-5678-abcd-ef01-234567890abc"
	tests := []struct {
		name          string
		detail        map[string]any
		wantExitCode  int
		wantStderr    string
		wantChunkRead bool
	}{
		{
			name:          "a remote failure keeps its own exit code",
			detail:        map[string]any{"status": "completed", "success": false, "exit_code": 2, "result": ""},
			wantExitCode:  2,
			wantChunkRead: true,
		},
		{
			name:         "a stuck command keeps its status line",
			detail:       map[string]any{"status": "stuck", "result": ""},
			wantExitCode: 1,
			wantStderr:   "command failed with status: stuck",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var chunkReads atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/events/commands/" + jobID + "/chunks/":
					chunkReads.Add(1)
					w.WriteHeader(http.StatusInternalServerError)
				case "/api/events/commands/" + jobID + "/":
					w.Header().Set("Content-Type", "application/json")
					detail := map[string]any{"id": jobID}
					maps.Copy(detail, tt.detail)
					_ = json.NewEncoder(w).Encode(detail)
				default:
					http.NotFound(w, r)
				}
			}))
			defer ts.Close()

			stdout, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, jobID)
			assert.Equal(t, tt.wantExitCode, exitCode)
			assert.NotContains(t, stderr, "failed to read command output")
			if tt.wantStderr != "" {
				assert.Contains(t, stderr, tt.wantStderr)
			}
			if tt.wantChunkRead {
				assert.Positive(t, chunkReads.Load(), "the outcome prints the output, so it is read")
			} else {
				assert.Zero(t, chunkReads.Load(), "the outcome prints no output, so nothing is fetched")
			}
			assert.Empty(t, stdout)
		})
	}
}

func TestExecLogsSuccessfulCompletionLine(t *testing.T) {
	cases := []struct {
		name      string
		status    string
		purpose   string
		expiresAt any
		wantLine  bool
	}{
		{name: "ordinary completed", status: "completed"},
		{name: "ordinary success", status: "success"},
		{name: "supplied purpose", status: "completed", purpose: "check disk space"},
		{name: "answered purpose demand", status: "completed", purpose: "check disk space", expiresAt: "2026-10-01T12:00:00Z", wantLine: true},
		{name: "lapsed purpose demand", status: "completed", expiresAt: "2026-10-01T12:00:00Z", wantLine: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": rejectedCommandID, "status": tc.status, "result": "done",
					"purpose": tc.purpose, "purpose_expires_at": tc.expiresAt,
				})
			}))
			defer ts.Close()

			stdout, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, rejectedCommandID)
			assert.Equal(t, 0, exitCode)
			assert.Equal(t, "done\n", strings.TrimSuffix(stdout, "PASS\n"))
			if tc.wantLine {
				assert.Contains(t, stderr, "command finished (status: "+tc.status+").\n")
			} else {
				assert.NotContains(t, stderr, "command finished")
				if tc.purpose == "" {
					assert.Empty(t, stderr)
				}
			}
		})
	}
}

func TestExecLogsPendingSudoApprovalSignals(t *testing.T) {
	const jobID = "a1b2c3d4-5678-abcd-ef01-234567890abc"
	const output = "Alpacon denied this sudo command (SUDO_APPROVAL_REQUIRED)."
	for _, tc := range []struct {
		name, grantStatus string
		success           bool
		exitCode          int
		wantSignal        bool
	}{
		{name: "successful with pending grant", success: true, grantStatus: "pending_approval", wantSignal: true},
		{name: "failed with pending grant", exitCode: 23, grantStatus: "pending_approval", wantSignal: true},
		{name: "failed without grant", exitCode: 23},
		{name: "failed with denied grant", exitCode: 23, grantStatus: "denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.Contains(r.URL.Path, "/chunks/") {
					_, _ = w.Write([]byte(`{"count":0,"results":[]}`))
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": jobID, "status": "completed", "success": tc.success, "exit_code": tc.exitCode,
					"result": output, "line": "sudo id", "username": "alice",
					"server":       map[string]string{"name": "my-server"},
					"work_session": map[string]string{"id": "ses-1"}, "sudo_grant_status": tc.grantStatus,
				})
			}))
			t.Cleanup(ts.Close)

			stdout, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, jobID)

			assert.Equal(t, tc.exitCode, exitCode)
			assert.Equal(t, output+"\n", strings.TrimSuffix(stdout, "PASS\n"))
			wantStderr := ""
			if tc.wantSignal {
				wantStderr = "==== ALPACON: APPROVAL PENDING ====\nsudo on my-server as alice is waiting for approval. Session ses-1. Open the approval or wait for an approver.\n================================\n"
			}
			assert.Equal(t, wantStderr, stderr)
		})
	}
}

func TestExecLogsReportsRemoteFailureInJSON(t *testing.T) {
	t.Parallel()
	const jobID = "550e8400-e29b-41d4-a716-446655440000"
	tests := []struct {
		name, body, stdout, prefix, envelope string
		code                                 int
	}{
		{name: "remote exit", body: `{"id":"550e8400-e29b-41d4-a716-446655440000","status":"completed","success":false,"exit_code":23,"result":"remote output","purpose":"inspect service"}`, stdout: "remote output\n", prefix: "Stated purpose: inspect service\n", code: 23, envelope: `{"ok":false,"exit_code":23,"error_code":"remote_command_failed","message":"the remote command exited with status 23","context":{"operation":"command"},"remote_exit_code":23}`},
		{name: "status only", body: `{"id":"550e8400-e29b-41d4-a716-446655440000","status":"stuck"}`, code: 1, envelope: `{"ok":false,"exit_code":1,"error_code":"remote_command_failed","message":"the command failed with status stuck","context":{"operation":"command"}}`},
		{name: "no exit code reported", body: `{"id":"550e8400-e29b-41d4-a716-446655440000","status":"completed","success":false}`, code: 1, envelope: `{"ok":false,"exit_code":1,"error_code":"remote_command_failed","message":"the remote command failed","context":{"operation":"command"}}`},
		{name: "failure reported with exit code zero", body: `{"id":"550e8400-e29b-41d4-a716-446655440000","status":"completed","success":false,"exit_code":0}`, code: 1, envelope: `{"ok":false,"exit_code":1,"error_code":"remote_command_failed","message":"the remote command failed","context":{"operation":"command"},"remote_exit_code":0}`},
		{name: "status only with an exit code", body: `{"id":"550e8400-e29b-41d4-a716-446655440000","status":"cancelled","exit_code":23}`, code: 1, envelope: `{"ok":false,"exit_code":1,"error_code":"remote_command_failed","message":"the command failed with status cancelled","context":{"operation":"command"},"remote_exit_code":23}`},
		{name: "failed with no success", body: `{"id":"550e8400-e29b-41d4-a716-446655440000","status":"failed","exit_code":23}`, code: 23, envelope: `{"ok":false,"exit_code":23,"error_code":"remote_command_failed","message":"the remote command exited with status 23","context":{"operation":"command"},"remote_exit_code":23}`},
		{name: "unrecognised status with an exit code", body: `{"id":"550e8400-e29b-41d4-a716-446655440000","status":"reticulating","exit_code":23}`, code: 1, envelope: `{"ok":false,"exit_code":1,"error_code":"cli_error","message":"the command ended with unrecognised status reticulating","context":{"operation":"command"},"remote_exit_code":23}`},
		{name: "unrecognised status", body: `{"id":"550e8400-e29b-41d4-a716-446655440000","status":"reticulating"}`, code: 1, envelope: `{"ok":false,"exit_code":1,"error_code":"cli_error","message":"the command ended with unrecognised status reticulating","context":{"operation":"command"}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server := cmdtest.Server(t, map[string]cmdtest.Reply{
				"GET /api/events/commands/" + jobID + "/":        {Status: http.StatusOK, Body: tt.body},
				"GET /api/events/commands/" + jobID + "/chunks/": {Status: http.StatusNotFound, Body: ""},
			})

			stdout, stderr, code := cmdtest.RunJSON(func(ios *utils.IOStreams) *cobra.Command { return newLogsCommand(server.Factory(), ios) }, jobID)

			assert.Equal(t, tt.code, code)
			assert.Equal(t, tt.stdout, stdout)
			assert.Equal(t, 1+strings.Count(tt.prefix, "\n"), strings.Count(stderr, "\n"))
			assert.True(t, strings.HasPrefix(stderr, tt.prefix), "stderr must begin with %q: %q", tt.prefix, stderr)
			assert.JSONEq(t, tt.envelope, strings.TrimPrefix(stderr, tt.prefix))
		})
	}
}

func TestExecLogsTellsRunningFromFinishedWithNoOutput(t *testing.T) {
	t.Parallel()
	const jobID = "550e8400-e29b-41d4-a716-446655440000"
	runningObject := func(status string) string {
		return `{"ok":true,"status":"running","exit_code":0,"message":"command is still running (status: ` + status + `).","command_id":"` + jobID + `","context":{"command_id":"` + jobID + `","command_status":"` + status + `"},"next_actions":[{"command":"alpacon exec logs ` + jobID + `","description":"Read the result once the command finishes; do not re-submit it"}]}`
	}
	tests := []struct {
		name, body, wantStdout, wantStderr string
		json, stdoutIsJSON, finished       bool
	}{
		{
			name:         "acknowledged timeout under json prints the status object",
			body:         acknowledgedJob,
			json:         true,
			stdoutIsJSON: true,
			wantStdout:   runningObject("running"),
		},
		{
			name:       "acknowledged timeout in table mode keeps the stderr sentence",
			body:       acknowledgedJob,
			wantStderr: "command is still running (status: running).\nRun `alpacon exec logs " + jobID + "` again to check later.\n",
		},
		{
			name:         "running under json prints the status object",
			body:         `{"id":"` + jobID + `","status":"running"}`,
			json:         true,
			stdoutIsJSON: true,
			wantStdout:   runningObject("running"),
		},
		{
			name:         "queued under json names the server status",
			body:         `{"id":"` + jobID + `","status":"queued"}`,
			json:         true,
			stdoutIsJSON: true,
			wantStdout:   runningObject("queued"),
		},
		{
			name:         "running under json names the requested ID, not the one the server returned",
			body:         `{"id":"x; rm -rf ~","status":"running"}`,
			json:         true,
			stdoutIsJSON: true,
			wantStdout:   runningObject("running"),
		},
		{
			name:         "running with a stated purpose keeps the purpose on stderr under json",
			body:         `{"id":"` + jobID + `","status":"running","purpose":"inspect service"}`,
			json:         true,
			stdoutIsJSON: true,
			wantStdout:   runningObject("running"),
			wantStderr:   "Stated purpose: inspect service\n",
		},
		{
			name:       "running in table mode keeps the stderr sentence",
			body:       `{"id":"` + jobID + `","status":"running"}`,
			wantStderr: "command is still running (status: running).\nRun `alpacon exec logs " + jobID + "` again to check later.\n",
		},
		{
			name:     "finished with no output under json prints nothing",
			finished: true,
			body:     `{"id":"` + jobID + `","status":"completed","success":true,"exit_code":0,"result":""}`,
			json:     true,
		},
		{
			name:       "finished with output under json prints it raw",
			finished:   true,
			body:       `{"id":"` + jobID + `","status":"completed","success":true,"exit_code":0,"result":"{\"status\":\"ok\"}"}`,
			json:       true,
			wantStdout: "{\"status\":\"ok\"}\n",
		},
		{
			name:       "finished with output in table mode prints it raw",
			finished:   true,
			body:       `{"id":"` + jobID + `","status":"completed","success":true,"exit_code":0,"result":"Packages updated."}`,
			wantStdout: "Packages updated.\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			// Given: a running command must not fetch output, and the fake fails any unlisted route.
			routes := map[string]cmdtest.Reply{
				"GET /api/events/commands/" + jobID + "/": {Status: http.StatusOK, Body: tt.body},
			}
			if tt.finished {
				routes["GET /api/events/commands/"+jobID+"/chunks/"] = cmdtest.Reply{Status: http.StatusNotFound}
			}
			server := cmdtest.Server(t, routes)
			build := func(ios *utils.IOStreams) *cobra.Command { return newLogsCommand(server.Factory(), ios) }

			// When
			run := cmdtest.RunCaptured
			if tt.json {
				run = cmdtest.RunJSON
			}
			stdout, stderr, code := run(build, jobID)

			// Then
			assert.Equal(t, 0, code)
			if tt.stdoutIsJSON {
				assert.JSONEq(t, tt.wantStdout, stdout)
			} else {
				assert.Equal(t, tt.wantStdout, stdout)
			}
			assert.Equal(t, tt.wantStderr, stderr)
		})
	}
}

func TestExecLogsPrintsTheMaskedResultOverRawChunks(t *testing.T) {
	t.Parallel()
	const (
		jobID     = "550e8400-e29b-41d4-a716-446655440000"
		rawChunks = `{"count":1,"results":[{"seq":0,"content":"token=s3cret"}]}`
	)
	tests := []struct {
		name, detail, wantStdout string
		wantChunkReads           int
	}{
		{name: "result and chunks print the result", detail: `{"id":"` + jobID + `","status":"completed","success":true,"exit_code":0,"result":"token=****"}`, wantStdout: "token=****\n"},
		{name: "no result prints the chunks", detail: `{"id":"` + jobID + `","status":"completed","success":true,"exit_code":0,"result":""}`, wantStdout: "token=s3cret\n", wantChunkReads: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server := cmdtest.Server(t, map[string]cmdtest.Reply{
				"GET /api/events/commands/" + jobID + "/":        {Status: http.StatusOK, Body: tt.detail},
				"GET /api/events/commands/" + jobID + "/chunks/": {Status: http.StatusOK, Body: rawChunks},
			})

			stdout, _, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command { return newLogsCommand(server.Factory(), ios) }, jobID)

			assert.Equal(t, 0, code)
			assert.Equal(t, tt.wantStdout, stdout)
			assert.Equal(t, tt.wantChunkReads, server.Hits("GET /api/events/commands/"+jobID+"/chunks/"))
		})
	}
}

func TestExecLogsReportsTheSudoGrantInJSON(t *testing.T) {
	t.Parallel()
	const jobID = "550e8400-e29b-41d4-a716-446655440000"
	const held = `{"approval_request":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","expires_at":"2026-12-15T09:00:00+09:00","status_path":"/api/events/commands/550e8400-e29b-41d4-a716-446655440000/","reviewer_hint":"kept verbatim"}`
	approval := denialLine("SUDO_APPROVAL_REQUIRED")
	tests := []struct {
		name, output, grantFields, want string
	}{
		{name: "pending approval", output: approval, grantFields: `"sudo_grant_status":"pending_approval","held":` + held, want: `{"sudo_grant_status":"pending_approval","held":` + held + `,"sudo_denial":{"category":"SUDO_APPROVAL_REQUIRED"}}`},
		{name: "authorized", output: approval, grantFields: `"sudo_grant_status":"authorized","held":null`, want: `{"sudo_grant_status":"authorized","held":null,"sudo_denial":{"category":"SUDO_APPROVAL_REQUIRED"}}`},
		{name: "rejected", output: approval, grantFields: `"sudo_grant_status":"rejected","held":null`, want: `{"sudo_grant_status":"rejected","held":null,"sudo_denial":{"category":"SUDO_APPROVAL_REQUIRED"}}`},
		{name: "expired", output: approval, grantFields: `"sudo_grant_status":"expired","held":null`, want: `{"sudo_grant_status":"expired","held":null,"sudo_denial":{"category":"SUDO_APPROVAL_REQUIRED"}}`},
		{name: "used by another submission", output: approval, grantFields: `"sudo_grant_status":"used","held":null`, want: `{"sudo_grant_status":"used","held":null,"sudo_denial":{"category":"SUDO_APPROVAL_REQUIRED"}}`},
		{name: "cancelled while pending", output: approval, grantFields: `"sudo_grant_status":"pending_approval","held":null`, want: `{"sudo_grant_status":"pending_approval","held":null,"sudo_denial":{"category":"SUDO_APPROVAL_REQUIRED"}}`},
		{name: "no grant bound", output: approval, grantFields: `"sudo_grant_status":null,"held":null`, want: `{"sudo_grant_status":null,"held":null,"sudo_denial":{"category":"SUDO_APPROVAL_REQUIRED"}}`},
		{name: "newest of two approvals", output: denialLine("SUDO_INTENT_DEVIATION") + approval, grantFields: `"sudo_grant_status":"pending_approval","held":` + held, want: `{"sudo_grant_status":"pending_approval","held":` + held + `,"sudo_denial":{"category":"SUDO_APPROVAL_REQUIRED"}}`},
		{name: "approval beside a hard denial", output: denialLine("SUDO_RISK_DENIED") + approval, grantFields: `"sudo_grant_status":"pending_approval","held":` + held, want: `{"sudo_grant_status":"pending_approval","held":` + held + `,"sudo_denial":{"category":"SUDO_APPROVAL_REQUIRED"}}`},
		{name: "denial a person clears without an approval", output: denialLine("SUDO_PRESENCE_REQUIRED"), grantFields: `"sudo_grant_status":null,"held":null`, want: `{"sudo_denial":{"category":"SUDO_PRESENCE_REQUIRED"}}`},
		{name: "newest of two denials without an approval", output: denialLine("SUDO_PRESENCE_REQUIRED") + denialLine("SUDO_NO_WORKSESSION_POLICY"), grantFields: `"sudo_grant_status":null,"held":null`, want: `{"sudo_denial":{"category":"SUDO_NO_WORKSESSION_POLICY"}}`},
		{name: "server that sends neither key", output: approval, want: `{"sudo_denial":{"category":"SUDO_APPROVAL_REQUIRED"}}`},
		{name: "server that leaves held out", output: approval, grantFields: `"sudo_grant_status":"pending_approval"`, want: `{"sudo_grant_status":"pending_approval","sudo_denial":{"category":"SUDO_APPROVAL_REQUIRED"}}`},
		{name: "hard denial alone", output: denialLine("SUDO_RISK_DENIED"), grantFields: `"sudo_grant_status":null,"held":null`, want: `{}`},
		{name: "no sudo at all", output: "permission denied\n", grantFields: `"sudo_grant_status":null,"held":null`, want: `{}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result, err := json.Marshal(tt.output)
			require.NoError(t, err)
			body := `{"id":"` + jobID + `","status":"completed","success":false,"exit_code":1,"result":` + string(result)
			if tt.grantFields != "" {
				body += `,` + tt.grantFields
			}
			body += `}`

			stdout, stderr, code := runLogsJSONOnDetail(t, jobID, body)

			assert.Equal(t, 1, code)
			assert.Equal(t, tt.output+"\n", stdout)
			assert.JSONEq(t, tt.want, sudoKeys(t, stderr))
		})
	}
}

func TestExecLogsReportsTheWholeEnvelopeWithTheSudoGrant(t *testing.T) {
	t.Parallel()
	const jobID = "550e8400-e29b-41d4-a716-446655440000"
	body := `{"id":"` + jobID + `","status":"completed","success":false,"exit_code":1,"result":"Alpacon denied this sudo command (SUDO_APPROVAL_REQUIRED).\n","sudo_grant_status":"pending_approval","held":null}`

	_, stderr, code := runLogsJSONOnDetail(t, jobID, body)

	assert.Equal(t, 1, code)
	assert.JSONEq(t, `{"ok":false,"exit_code":1,"error_code":"remote_command_failed","message":"the remote command exited with status 1","context":{"operation":"command"},"remote_exit_code":1,
		"next_actions":[{"description":"sudo needs approval: an approval request was created. Re-run after a reviewer approves it."}],
		"sudo_grant_status":"pending_approval","held":null,"sudo_denial":{"category":"SUDO_APPROVAL_REQUIRED"}}`, stderr)
}

func TestExecLogsDropsTheApprovalAdviceOfAClosedRequest(t *testing.T) {
	t.Parallel()
	const jobID = "550e8400-e29b-41d4-a716-446655440000"
	for _, code := range []string{"SUDO_APPROVAL_REQUIRED", "SUDO_INTENT_DEVIATION"} {
		for _, grant := range []string{
			`"sudo_grant_status":"expired","sudo_grant_reason":"approval_cancelled","held":null`,
			`"sudo_grant_status":"rejected","sudo_grant_reason":null,"held":null`,
			`"sudo_grant_status":"used","sudo_grant_reason":null,"held":null`,
		} {
			t.Run(code+grant, func(t *testing.T) {
				t.Parallel()
				body := `{"id":"` + jobID + `","status":"completed","success":false,"exit_code":3,"error_phase":"system_home_conflict","result":"Alpacon denied this sudo command (` + code + `).\n",` + grant + `}`

				_, stderr, exitCode := runLogsJSONOnDetail(t, jobID, body)

				assert.Equal(t, 3, exitCode)
				assert.JSONEq(t, `{"ok":false,"exit_code":3,"error_code":"remote_command_failed","message":"[system_home_conflict] the account could not be created because its home directory already belongs to another account","context":{"operation":"command"},"remote_exit_code":3,
					"next_actions":[{"description":"Ask a server administrator to archive or clean up that directory."}],
					`+grant+`,"sudo_denial":{"category":"`+code+`"}}`, stderr)
			})
		}
	}
}

func TestExecLogsKeepsOtherSudoAdviceBesideAClosedRequest(t *testing.T) {
	t.Parallel()
	const jobID = "550e8400-e29b-41d4-a716-446655440000"
	result, err := json.Marshal(denialLine("SUDO_SESSION_MISSING") + denialLine("SUDO_APPROVAL_REQUIRED"))
	require.NoError(t, err)
	body := `{"id":"` + jobID + `","status":"completed","success":false,"exit_code":1,"result":` + string(result) + `,"sudo_grant_status":"expired","sudo_grant_reason":"approval_cancelled","held":null}`

	_, stderr, _ := runLogsJSONOnDetail(t, jobID, body)

	assert.Contains(t, stderr, "could not match this sudo call")
}

func TestExecLogsReportsTheSudoGrantOfACommandThatExitedZero(t *testing.T) {
	t.Parallel()
	const jobID = "550e8400-e29b-41d4-a716-446655440000"
	output := denialLine("SUDO_APPROVAL_REQUIRED") + "done\n"
	result, err := json.Marshal(output)
	require.NoError(t, err)
	tests := []struct {
		name, grantFields, wantStderr string
	}{
		{name: "approval filed", grantFields: `"sudo_grant_status":"pending_approval","held":null`, wantStderr: `{"ok":true,"exit_code":0,"context":{"operation":"command"},"sudo_grant_status":"pending_approval","held":null,"sudo_denial":{"category":"SUDO_APPROVAL_REQUIRED"}}` + "\n"},
		{name: "older server", wantStderr: `{"ok":true,"exit_code":0,"context":{"operation":"command"},"sudo_denial":{"category":"SUDO_APPROVAL_REQUIRED"}}` + "\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			body := `{"id":"` + jobID + `","status":"completed","success":true,"result":` + string(result)
			if tt.grantFields != "" {
				body += `,` + tt.grantFields
			}
			body += `}`

			stdout, stderr, code := runLogsJSONOnDetail(t, jobID, body)

			assert.Equal(t, 0, code)
			assert.Equal(t, output+"\n", stdout)
			assert.Equal(t, tt.wantStderr, stderr)
		})
	}
}

func TestExecLogsReportsAReadWithNoStatusAsFailed(t *testing.T) {
	t.Parallel()
	for _, format := range []string{utils.OutputFormatTable, utils.OutputFormatJSON} {
		t.Run(format, func(t *testing.T) {
			server := cmdtest.Server(t, map[string]cmdtest.Reply{
				"GET /api/events/commands/" + logsWaitJobID + "/":        {Status: http.StatusOK, Body: `{"id":"` + logsWaitJobID + `","success":true,"result":"hello"}`},
				"GET /api/events/commands/" + logsWaitJobID + "/chunks/": {Status: http.StatusNotFound},
			})
			build := func(ios *utils.IOStreams) *cobra.Command { return newLogsCommand(server.Factory(), ios) }
			run := cmdtest.RunCaptured
			if format == utils.OutputFormatJSON {
				run = cmdtest.RunJSON
			}

			stdout, stderr, exitCode := run(build, logsWaitJobID)

			assert.Equal(t, utils.ExitCodeGeneralError, exitCode, "stderr: %s", stderr)
			assert.Empty(t, stdout)
			assert.Contains(t, stderr, "the command details included no status")
			if format == utils.OutputFormatJSON {
				assert.Equal(t, readJobAction, firstNextAction(t, stdout, stderr))
				return
			}
			assert.Contains(t, stderr, readJobAction)
		})
	}
}

// runLogsJSONOnDetail runs exec logs --output json against a server whose command detail is body.
func runLogsJSONOnDetail(t *testing.T, jobID, body string) (stdout, stderr string, code int) {
	t.Helper()
	server := cmdtest.Server(t, map[string]cmdtest.Reply{
		"GET /api/events/commands/" + jobID + "/":        {Status: http.StatusOK, Body: body},
		"GET /api/events/commands/" + jobID + "/chunks/": {Status: http.StatusNotFound, Body: ""},
	})
	return cmdtest.RunJSON(func(ios *utils.IOStreams) *cobra.Command { return newLogsCommand(server.Factory(), ios) }, jobID)
}

// sudoKeys keeps only the sudo approval keys, so a test asserts them whole without pinning guidance text.
func sudoKeys(t *testing.T, envelope string) string {
	t.Helper()
	var all map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(envelope), &all))
	picked := map[string]json.RawMessage{}
	for _, key := range []string{"sudo_grant_status", "held", "sudo_denial"} {
		if value, ok := all[key]; ok {
			picked[key] = value
		}
	}
	out, err := json.Marshal(picked)
	require.NoError(t, err)
	return string(out)
}
