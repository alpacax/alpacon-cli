package exec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alpacax/alpacon-cli/api/event"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/localsignal"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	heldRequestUUID = "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47"
	heldStatusPath  = "/api/events/commands/8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f/"
	heldDeadline    = "2999-11-06T17:20:00+09:00"
)

var (
	reRunAction   = utils.NextAction{Command: "alpacon exec prod -- sudo reboot"}
	consoleAction = utils.NextAction{Description: "Approve it in the Alpacon web console or Slack. Where supported, --wait (or --wait-approval DURATION for a longer timeout) blocks until approval only when passed on the first run."}
	heldActions   = []utils.NextAction{
		{Description: "Approval request: " + heldRequestUUID},
		{Description: "The request must be approved or rejected by " + heldDeadline},
		{Command: "alpacon api " + heldStatusPath, Description: "Where to check the command's sudo_grant_status while waiting; once it shows authorized, re-run the command"},
	}
)

// newApprovalDenialServer returns a test server that resolves one server and
// always answers an exec command with the given plugin denial line
// (success=false), so the command stays pending.
func newApprovalDenialServer(denialLine string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/servers/servers/":
			_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"srv-1","name":"prod"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/events/commands/":
			_, _ = fmt.Fprintf(w, `[{"id":"8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f"}]`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/events/commands/8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f/":
			resp := map[string]any{
				"id":          "8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f",
				"status":      "completed",
				"success":     false,
				"exit_code":   1,
				"result":      denialLine,
				"error_phase": nil,
			}
			_ = json.NewEncoder(w).Encode(resp)
		default:
			http.NotFound(w, r)
		}
	}))
}

// newAwaitingApprovalServer returns a test server whose exec command parks at the
// server-side "awaiting_approval" status (HITL hold), so the command is pending
// human approval without ever producing a denial line.
func newAwaitingApprovalServer() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/servers/servers/":
			_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"srv-1","name":"prod"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/events/commands/":
			_, _ = fmt.Fprintf(w, `[{"id":"8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f"}]`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/events/commands/8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f/":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":     "8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f",
				"status": "awaiting_approval",
			})
		default:
			http.NotFound(w, r)
		}
	}))
}

// pendingApprovalSignal is the machine-readable half of the pending-approval
// contract these tests assert on.
type pendingApprovalSignal struct {
	OK          bool               `json:"ok"`
	Status      string             `json:"status"`
	ExitCode    int                `json:"exit_code"`
	Message     string             `json:"message"`
	RequestID   string             `json:"request_id"`
	NextActions []utils.NextAction `json:"next_actions"`
}

type approvalWaitNotifier struct{ path string }

func (n approvalWaitNotifier) Notify(_ context.Context, title, _, _ string) error {
	f, err := os.OpenFile(n.path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	_, err = fmt.Fprintln(f, title)
	return err
}

// runExecHelper drives the real exec command in process against a fake server and returns its
// stdout, stderr, and exit code; the caller asserts the exit code it expects.
func runExecHelper(t *testing.T, workspaceURL string, args ...string) (stdout, stderr string, exitCode int) {
	t.Helper()
	return runInProcess(t, workspaceURL, "", "", args)
}

// runExecLogsHelper is runExecHelper for `exec logs`, whose --output lives on the root command
// this tree does not build, so the format is set directly.
func runExecLogsHelper(t *testing.T, workspaceURL, outputFormat string, args ...string) (stdout, stderr string, exitCode int) {
	t.Helper()
	return runInProcess(t, workspaceURL, "logs", outputFormat, args)
}

// runExecWaitHelper is runExecHelper with the approval-wait poll interval cut to
// milliseconds, so a test that drives the wait loop does not pay the 5s default
// per tick.
func runExecWaitHelper(t *testing.T, workspaceURL string, args ...string) (stdout, stderr string, exitCode int) {
	t.Helper()
	orig := approvalWaitPollInterval
	t.Cleanup(func() { approvalWaitPollInterval = orig })
	approvalWaitPollInterval = 10 * time.Millisecond
	return runExecHelper(t, workspaceURL, args...)
}

// TestExecStatusAwaitingApprovalExits4WithJSONSignal drives the status-level HITL
// hold (server status "awaiting_approval", no denial line) through the real exec
// command and asserts it converges on the same pending-approval contract as the
// denial-code path: exit 4 and a {"status":"pending_approval", ...} envelope.
func TestExecStatusAwaitingApprovalExits4WithJSONSignal(t *testing.T) {
	ts := newAwaitingApprovalServer()
	defer ts.Close()

	stdout, _, exitCode := runExecHelper(t, ts.URL, "--output", "json", "prod", "--", "sudo", "reboot")
	assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "pending approval must exit 4")

	var got pendingApprovalSignal
	require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %s", stdout)
	assert.False(t, got.OK)
	assert.Equal(t, utils.PendingApprovalStatus, got.Status)
	assert.Equal(t, utils.ExitCodePendingApproval, got.ExitCode)
	require.NotEmpty(t, got.NextActions)
	assert.Equal(t, utils.NextAction{
		Command:     "alpacon exec logs --wait 8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f",
		Description: "Wait for the held command to be decided; running the command again would submit it a second time",
	}, got.NextActions[0])
}

func TestPausedApprovalOutputKeepsPauseAndResumeGuidance(t *testing.T) {
	for _, tc := range []struct {
		name string
		logs bool
		json bool
		wait bool
	}{
		{name: "exec JSON", json: true},
		{name: "exec table"},
		{name: "exec wait JSON", json: true, wait: true},
		{name: "logs JSON", logs: true, json: true},
		{name: "logs table", logs: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := newHeldCommandServer(t, `,"work_session_paused":true,"work_session_id":"550e8400-e29b-41d4-a716-446655440000"`)
			format := utils.OutputFormatTable
			if tc.json {
				format = utils.OutputFormatJSON
			}
			var stdout, stderr string
			var exitCode int
			jobID := "8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f"
			if tc.logs {
				jobID = assigneeJobID
				stdout, stderr, exitCode = runExecLogsHelper(t, ts.URL, format, jobID)
			} else {
				args := []string{"--output", format}
				if tc.wait {
					args = append(args, "--wait-approval", "1ms")
				}
				args = append(args, "prod", "--", "sudo", "reboot")
				stdout, stderr, exitCode = runExecHelper(t, ts.URL, args...)
			}
			assert.Equal(t, utils.ExitCodePendingApproval, exitCode)
			if !tc.json {
				assert.Contains(t, stderr, "Approval or confirmation alone will not run this command")
				assert.Contains(t, stderr, "Resume")
				assert.NotContains(t, stderr, "runs automatically")
				return
			}
			var got struct {
				Status      string             `json:"status"`
				ExitCode    int                `json:"exit_code"`
				Message     string             `json:"message"`
				Server      map[string]any     `json:"server"`
				NextActions []utils.NextAction `json:"next_actions"`
			}
			require.NoError(t, json.Unmarshal([]byte(stdout), &got))
			assert.Equal(t, utils.PendingApprovalStatus, got.Status)
			assert.Equal(t, utils.ExitCodePendingApproval, got.ExitCode)
			assert.Equal(t, map[string]any{
				"work_session_paused": true,
				"work_session_id":     "550e8400-e29b-41d4-a716-446655440000",
				"console_url":         ts.URL + "/commands/" + jobID,
			}, got.Server)
			assert.Contains(t, got.Message, "Resume")
			assert.NotContains(t, got.Message, "runs automatically")
			require.Len(t, got.NextActions, 2)
			assert.Contains(t, got.NextActions[1].Description, "Resume")
		})
	}
}

func TestResumedApprovalKeepsTriggerWithoutResumeGuidance(t *testing.T) {
	for _, tc := range []struct {
		name string
		logs bool
		wait bool
	}{
		{name: "exec"},
		{name: "logs", logs: true},
		{name: "wait", wait: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := newHeldCommandServer(t, `,"work_session_paused":true,"work_session_id":"550e8400-e29b-41d4-a716-446655440000","work_session":{"id":"550e8400-e29b-41d4-a716-446655440000","status":"active"}`)
			var stdout string
			var code int
			if tc.logs {
				stdout, _, code = runExecLogsHelper(t, ts.URL, utils.OutputFormatJSON, assigneeJobID)
			} else {
				args := []string{"--output", "json"}
				if tc.wait {
					args = append(args, "--wait-approval", "1ms")
				}
				stdout, _, code = runExecHelper(t, ts.URL, append(args, "prod", "--", "sudo", "reboot")...)
			}
			assert.Equal(t, utils.ExitCodePendingApproval, code)
			var got struct {
				Status string         `json:"status"`
				Server map[string]any `json:"server"`
			}
			require.NoError(t, json.Unmarshal([]byte(stdout), &got))
			assert.Equal(t, utils.PendingApprovalStatus, got.Status)
			assert.Equal(t, true, got.Server["work_session_paused"])
			assert.Equal(t, "550e8400-e29b-41d4-a716-446655440000", got.Server["work_session_id"])
			assert.NotContains(t, stdout, "Resume")
			assert.NotContains(t, stdout, "The work session is paused")
			assert.Contains(t, stdout, "runs automatically once approved")
		})
	}
}

func TestCurrentPauseGuidanceDoesNotRequireATrigger(t *testing.T) {
	for _, name := range []string{"exec", "logs"} {
		t.Run(name, func(t *testing.T) {
			ts := newHeldCommandServer(t, `,"work_session":{"id":"550e8400-e29b-41d4-a716-446655440000","status":"paused"}`)
			var stdout string
			var code int
			if name == "logs" {
				stdout, _, code = runExecLogsHelper(t, ts.URL, utils.OutputFormatJSON, assigneeJobID)
			} else {
				stdout, _, code = runExecHelper(t, ts.URL, "--output", "json", "prod", "--", "sudo", "reboot")
			}
			assert.Equal(t, utils.ExitCodePendingApproval, code)
			assert.Contains(t, stdout, "Resume")
			assert.NotContains(t, stdout, `"work_session_paused"`)
			assert.NotContains(t, stdout, "runs automatically once approved")
		})
	}
}

func TestApprovalWaitProgressUsesCurrentSessionStatus(t *testing.T) {
	for _, status := range []string{"paused", "active"} {
		for _, lane := range []string{"single_approver", "assignee"} {
			t.Run(status+"/"+lane, func(t *testing.T) {
				ts := newHeldCommandServer(t, fmt.Sprintf(`,"approval_lane":%q,"work_session":{"id":%q,"status":%q}`, lane, assigneeJobID, status))
				stdout, stderr, code := runExecHelper(t, ts.URL, "--output", "json", "--wait-approval", "1ms", "prod", "--", "uptime")
				assert.Equal(t, utils.ExitCodePendingApproval, code)
				assert.NotContains(t, stdout, `"work_session_paused"`)
				var progress []string
				for line := range strings.SplitSeq(stderr, "\n") {
					if strings.HasPrefix(line, "Waiting for ") {
						progress = append(progress, line)
					}
				}
				require.Len(t, progress, 1, "stderr: %s", stderr)
				waiting := "Waiting for approval"
				if lane == "assignee" {
					waiting = "Waiting for the assignee's confirmation"
				}
				assert.Contains(t, progress[0], waiting)
				if status == "paused" {
					assert.Contains(t, progress[0], "authorized person")
					assert.Contains(t, progress[0], "Resume")
					assert.NotContains(t, progress[0], "output streams once")
				} else {
					assert.Contains(t, progress[0], "output streams once")
					assert.NotContains(t, progress[0], "Resume")
				}
			})
		}
	}
}

func TestEndedSessionApprovalDoesNotPromiseExecution(t *testing.T) {
	for _, status := range []string{"completed", "expired", "revoked", "rejected", "cancelled"} {
		for _, surface := range []string{"exec", "logs", "wait"} {
			t.Run(status+"/"+surface, func(t *testing.T) {
				ts := newHeldCommandServer(t, fmt.Sprintf(`,"work_session":{"id":%q,"status":%q}`, assigneeJobID, status))
				var stdout, stderr string
				var code int
				jobID := "8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f"
				if surface == "logs" {
					jobID = assigneeJobID
					stdout, stderr, code = runExecLogsHelper(t, ts.URL, utils.OutputFormatJSON, assigneeJobID)
				} else {
					args := []string{"--output", "json"}
					if surface == "wait" {
						args = append(args, "--wait-approval", "1ms")
					}
					stdout, stderr, code = runExecHelper(t, ts.URL, append(args, "prod", "--", "uptime")...)
				}
				assert.Equal(t, utils.ExitCodePendingApproval, code)
				var got struct {
					Message     string             `json:"message"`
					NextActions []utils.NextAction `json:"next_actions"`
				}
				require.NoError(t, json.Unmarshal([]byte(stdout), &got))
				assert.Contains(t, got.Message, "work session has ended")
				assert.NotContains(t, got.Message, "runs automatically")
				assert.NotContains(t, stdout, "Resume")
				assert.NotContains(t, stderr, "output streams once")
				require.Len(t, got.NextActions, 2)
				assert.Equal(t, utils.NextAction{
					Command:     "alpacon exec logs " + jobID,
					Description: "Check the held command's status. It can't run because its Work Session has ended",
				}, got.NextActions[0])
				assert.NotContains(t, got.NextActions[1].Description, "Approve it in the Alpacon web console")
			})
		}
	}
}

func TestPausedLogsKeepAssigneeConfirmation(t *testing.T) {
	for _, format := range []string{utils.OutputFormatJSON, utils.OutputFormatTable} {
		t.Run(format, func(t *testing.T) {
			ts := newHeldCommandServer(t, `,"approval_lane":"assignee","work_session":{"id":"session-1","status":"paused"}`)
			stdout, stderr, code := runExecLogsHelper(t, ts.URL, format, assigneeJobID)
			assert.Equal(t, utils.ExitCodePendingApproval, code)
			text := stderr
			if format == utils.OutputFormatJSON {
				text = stdout
			}
			assert.Contains(t, text, "Confirmation required")
			assert.Contains(t, text, "assignee's own confirmation")
			assert.Contains(t, text, "Resume")
			assert.NotContains(t, text, "held for human approval")
		})
	}
}

func TestApprovalWaitKeepsLatestFileGuidance(t *testing.T) {
	const fileField = `,"file_execution_suggestion":{"path":"/opt/deploy.sh","interpreter":"/bin/bash"}`
	const clearedFields = `,"file_execution_suggestion":null,"script_body_suggestion":null`
	for _, tc := range []struct{ name, field, refresh, want, absent string }{
		{"file after failed refresh", fileField, "", "--file /opt/deploy.sh --from-server", ""},
		{"script body after failed refresh", scriptBodyField, "", "--upload --file /path/to/script.sh", ""},
		{"new script suggestion", fileField, scriptBodyField, "--upload --file /path/to/script.sh", "--from-server"},
		{"new file suggestion", scriptBodyField, fileField, "--file /opt/deploy.sh --from-server", "--upload"},
		{"withdrawn file suggestion", fileField, clearedFields, "", "--file"},
		{"withdrawn script suggestion", scriptBodyField, clearedFields, "", "--file"},
		{"omitted suggestions in a successful read", fileField, " ", "", "--file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/servers/servers/":
					_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"srv-1","name":"prod"}]}`))
				case "/api/events/commands/":
					_, _ = w.Write([]byte(`[{"id":"8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f"}]`))
				case "/api/events/commands/8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f/":
					field := tc.refresh
					if reads.Add(1) == 1 {
						field = tc.field
					}
					if field != "" {
						_, _ = fmt.Fprintf(w, `{"id":"8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f","status":"awaiting_approval"%s}`, field)
						return
					}
					w.WriteHeader(http.StatusServiceUnavailable)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(ts.Close)
			stdout, _, code := runExecHelper(t, ts.URL, "--output", "json", "--wait-approval", "50ms", "root@prod", "--", "bash", "/opt/deploy.sh")
			assert.Equal(t, utils.ExitCodePendingApproval, code)
			assert.GreaterOrEqual(t, reads.Load(), int32(2))
			var got pendingApprovalSignal
			require.NoError(t, json.Unmarshal([]byte(stdout), &got))
			var commands []string
			for _, action := range got.NextActions {
				commands = append(commands, action.Command)
			}
			if tc.want == "" {
				assert.Len(t, got.NextActions, 2)
			} else {
				assert.Contains(t, strings.Join(commands, "\n"), tc.want)
			}
			if tc.absent != "" {
				assert.NotContains(t, strings.Join(commands, "\n"), tc.absent)
			}
		})
	}
}

func TestExecPendingApprovalExits4WithJSONSignal(t *testing.T) {
	ts := newApprovalDenialServer(denialLine("SUDO_APPROVAL_REQUIRED"))
	defer ts.Close()

	stdout, stderr, exitCode := runExecHelper(t, ts.URL, "--output", "json", "prod", "--", "sudo", "reboot")
	assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "pending approval must exit 4")

	var got pendingApprovalSignal
	require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %s", stdout)
	assert.False(t, got.OK)
	assert.Equal(t, utils.PendingApprovalStatus, got.Status)
	assert.Equal(t, utils.ExitCodePendingApproval, got.ExitCode)
	// A re-run shares the open request but never reports its status, so --wait only helps on the first run.
	assert.Equal(t, "Approval required—a human must approve this sudo command in the Alpacon web console. "+
		"Re-run after approval. Next time, run sudo commands with 'alpacon exec --wait' (or --wait-approval DURATION for a longer wait) from the start to block until they are approved.",
		got.Message)
	require.NotEmpty(t, got.NextActions)
	assert.Equal(t, "alpacon exec prod -- sudo reboot", got.NextActions[0].Command, "re-run hint should reconstruct the invocation")

	// The pending message already says to re-run after approval, and this code
	// offers nothing past that wait, so printing its hint would say it twice.
	assert.NotContains(t, stderr, "Hint:")
}

func TestPausedApprovalSurvivesFailedTimeoutRefresh(t *testing.T) {
	for _, tc := range []struct {
		name         string
		initialPause bool
		wait         time.Duration
	}{
		{"initial hold", true, time.Millisecond},
		{"later poll", false, time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			synctest.Test(t, func(t *testing.T) {
				const sessionID = "550e8400-e29b-41d4-a716-446655440000"
				const consoleURL = "https://alpacon.io/acme/commands/8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f"
				var reads atomic.Int32
				var finalRefresh atomic.Bool
				pollEnded := make(chan struct{})
				ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/api/events/commands/8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f/" {
						http.NotFound(w, r)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					if !tc.initialPause {
						switch reads.Add(1) {
						case 1:
							_, _ = fmt.Fprintf(w, `{"id":"8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f","status":"awaiting_approval","work_session_paused":true,"work_session_id":%q,"console_url":%q}`, sessionID, consoleURL)
							return
						case 2:
							select {
							case <-r.Context().Done():
							case <-time.After(2 * tc.wait):
							}
							close(pollEnded)
							w.WriteHeader(http.StatusServiceUnavailable)
							return
						default:
							<-pollEnded
						}
					}
					finalRefresh.Store(true)
					w.WriteHeader(http.StatusServiceUnavailable)
				}))
				ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
				originalTick := event.CommandPollTick
				t.Cleanup(func() { event.CommandPollTick = originalTick })
				event.CommandPollTick = 10 * time.Millisecond
				initial := &event.PendingApprovalError{CommandID: "8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f", WorkSessionPaused: tc.initialPause, WorkSessionID: sessionID, ConsoleURL: consoleURL}
				ios, stdout, _ := utils.TestIOStreams()
				require.NoError(t, ios.SetOutputFormat(utils.OutputFormatJSON))
				err := runWithApprovalWait(ios, ac, func() error { return initial }, tc.wait, io.Discard)
				assert.True(t, finalRefresh.Load(), "the final refresh must run after the approval wait")
				result := pendingApprovalFailure(ios, io.Discard, err, RemoteExecArgs{})
				var exitErr *utils.ExitError
				require.ErrorAs(t, result, &exitErr)
				assert.Equal(t, utils.ExitCodePendingApproval, exitErr.Code)
				var got struct {
					Message string         `json:"message"`
					Server  map[string]any `json:"server"`
				}
				require.NoError(t, json.Unmarshal(stdout.Bytes(), &got))
				assert.Equal(t, map[string]any{
					"work_session_paused": true,
					"work_session_id":     sessionID,
					"console_url":         consoleURL,
				}, got.Server)
				assert.Contains(t, got.Message, "Resume")
			})
		})
	}
}

// TestExecIntentDeviationWithholdsTheDenialHint pins that the pending-approval
// path, which exits 4 before commandResultFailure, prints no denial-code hint
// for an intent deviation: its only way out is the reviewer, which the pending
// message already names.
func TestExecIntentDeviationWithholdsTheDenialHint(t *testing.T) {
	stdout, stderr := runIntentDeviationHelper(t)

	assert.NotContains(t, stderr, "off-purpose")
	assert.NotContains(t, stderr, "--title")

	// The machine signal on stdout stays parseable.
	var got struct {
		Status string `json:"status"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %s", stdout)
	assert.Equal(t, utils.PendingApprovalStatus, got.Status)
}

// TestExecIntentDeviationWithholdsTheDenialHintAfterWaitTimeout covers the other
// way into pendingApprovalFailure: a --wait that ran out of window returns the
// last denial to the same handler, which must withhold the hint there too.
func TestExecIntentDeviationWithholdsTheDenialHintAfterWaitTimeout(t *testing.T) {
	// Shorter than the poll interval, so the window closes on the timer without
	// the loop re-attempting the command.
	_, stderr := runIntentDeviationHelper(t, "--wait-approval", "1ms")

	assert.Contains(t, stderr, "Approval wait timed out")
	assert.NotContains(t, stderr, "off-purpose")
	assert.NotContains(t, stderr, "--title")
}

// TestExecWaitTimeoutCarriesTheApprovalRequestID checks through a subprocess that the request id
// the wait loop picked up while polling reaches the JSON envelope, not only the in-process return
// value that TestRunExecWithApprovalWait_TimeoutCarriesTheApprovalRequestID checks.
func TestExecWaitTimeoutCarriesTheApprovalRequestID(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/servers/servers/":
			_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"srv-1","name":"prod"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/events/commands/":
			_, _ = fmt.Fprintf(w, `[{"id":"8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f"}]`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/events/commands/8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f/":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                       "8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f",
				"status":                   "completed",
				"success":                  false,
				"exit_code":                1,
				"result":                   denialLine("SUDO_APPROVAL_REQUIRED"),
				"sudo_approval_request_id": "req-9",
				"sudo_grant_status":        "pending_approval",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	// Wide enough that the wait outlives a slow first poll: the request id only
	// reaches the envelope once a poll has read it, and every tick here pays a
	// real HTTP round trip inside a subprocess.
	stdout, _, exitCode := runExecWaitHelper(t, ts.URL, "--output", "json", "--wait-approval", "300ms", "prod", "--", "sudo", "reboot")
	assert.Equal(t, utils.ExitCodePendingApproval, exitCode)

	var got pendingApprovalSignal
	require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %s", stdout)
	assert.Equal(t, "req-9", got.RequestID)
}

// runIntentDeviationHelper drives the real exec command against a server that
// answers with an intent-deviation denial, and returns its stdout and stderr
// after asserting the pending-approval exit code. extraArgs go before the
// server name.
func runIntentDeviationHelper(t *testing.T, extraArgs ...string) (stdout, stderr string) {
	t.Helper()

	ts := newApprovalDenialServer(denialLine("SUDO_INTENT_DEVIATION"))
	defer ts.Close()

	args := append([]string{"--output", "json"}, extraArgs...)
	args = append(args, "prod", "--", "sudo", "reboot")

	stdout, stderr, exitCode := runExecHelper(t, ts.URL, args...)
	assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "pending approval must exit 4; stderr: %s", stderr)

	return stdout, stderr
}

// Exit 0 would tell a consumer reading the code alone that the command finished.
func TestExecLogsAwaitingApprovalExits4(t *testing.T) {
	const jobID = "a1b2c3d4-5678-abcd-ef01-234567890abc"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/api/events/commands/"+jobID+"/" {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": jobID, "status": "awaiting_approval"})
			return
		}
		http.NotFound(w, r)
	}))
	defer ts.Close()

	t.Run("table", func(t *testing.T) {
		_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, jobID)
		assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "a held job is pending, not finished")
		assert.Contains(t, stderr, "Approval required")
	})

	t.Run("json", func(t *testing.T) {
		stdout, _, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatJSON, jobID)
		assert.Equal(t, utils.ExitCodePendingApproval, exitCode)

		var got pendingApprovalSignal
		require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %s", stdout)
		assert.False(t, got.OK)
		assert.Equal(t, utils.PendingApprovalStatus, got.Status)
		assert.Equal(t, utils.ExitCodePendingApproval, got.ExitCode)
		require.NotEmpty(t, got.NextActions)
		assert.Equal(t, heldJobAction(jobID, ""), got.NextActions[0])
	})
}

// The sibling exit-6 paths (exec, work-session create) answer --output json with
// an error envelope, so prose here would break a consumer polling exec logs.
func TestExecLogsRejectedExits6(t *testing.T) {
	const jobID = "a1b2c3d4-5678-abcd-ef01-234567890abc"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/api/events/commands/"+jobID+"/" {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": jobID, "status": "rejected", "rejection_gate": "approval"})
			return
		}
		http.NotFound(w, r)
	}))
	defer ts.Close()

	t.Run("table", func(t *testing.T) {
		_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, jobID)
		assert.Equal(t, utils.ExitCodeNotApproved, exitCode, "a rejection is final; exit 1 reads as retryable")
		assert.Contains(t, stderr, "was rejected; the server did not record why")
		assert.Contains(t, stderr, "==== ALPACON: COMMAND DENIED ====\n")
	})

	t.Run("json", func(t *testing.T) {
		_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatJSON, jobID)
		assert.Equal(t, utils.ExitCodeNotApproved, exitCode)

		var got struct {
			OK       bool   `json:"ok"`
			ExitCode int    `json:"exit_code"`
			Message  string `json:"message"`
		}
		require.NoError(t, json.Unmarshal([]byte(stderr), &got), "stderr: %s", stderr)
		assert.False(t, got.OK)
		assert.Equal(t, utils.ExitCodeNotApproved, got.ExitCode)
		assert.Contains(t, got.Message, "was rejected; the server did not record why")
	})
}

// Exit 1 reads as transient, so an agent re-runs a rejected command forever.
func TestExecRejectedExits6(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/servers/servers/":
			_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"srv-1","name":"prod"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/events/commands/":
			_, _ = fmt.Fprintf(w, `[{"id":"8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f"}]`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/events/commands/8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f/":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f", "status": "rejected"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	_, stderr, exitCode := runExecHelper(t, ts.URL, "prod", "--", "sudo", "reboot")
	assert.Equal(t, utils.ExitCodeNotApproved, exitCode)
	assert.Contains(t, stderr, "Error: command 8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f was rejected; the server did not record why.\n")
}

// TestExecRejectedMidWaitExits6 traces the wait loop's rejection branch out to
// process exit: TestRunExecWithApprovalWait_RejectionMidWaitEndsTheWait stops at
// the returned error, and TestExecRejectedExits6 enters through the no-wait path.
func TestExecRejectedMidWaitExits6(t *testing.T) {
	var detailReads atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/servers/servers/":
			_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"srv-1","name":"prod"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/events/commands/":
			_, _ = fmt.Fprintf(w, `[{"id":"8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f"}]`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/events/commands/8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f/":
			// The first read is the submission's own completion poll: denied with
			// an approval request in flight, so --wait enters the loop. A reviewer
			// rejects it while the loop is waiting, seen on the next detail read.
			resp := map[string]any{
				"id":        "8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f",
				"status":    "completed",
				"success":   false,
				"exit_code": 1,
				"result":    denialLine("SUDO_APPROVAL_REQUIRED"),
			}
			if detailReads.Add(1) > 1 {
				resp["sudo_grant_status"] = "rejected"
			}
			_ = json.NewEncoder(w).Encode(resp)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	_, stderr, exitCode := runExecWaitHelper(t, ts.URL, "--wait-approval", "30s", "prod", "--", "sudo", "reboot")

	assert.Equal(t, utils.ExitCodeNotApproved, exitCode, "a mid-wait rejection is final; stderr: %s", stderr)
	assert.Contains(t, stderr, "rejected by a reviewer")
}

func TestExecExpiredGrantSignalsOnlyNonLapseRejection(t *testing.T) {
	cases := []struct {
		name, cause, gate, message, hint string
		denied                           bool
	}{
		{
			name:    "risk denial",
			cause:   "risk_denied",
			gate:    "risk",
			message: "was rejected: Alpacon's risk review refused it (rejection_cause: risk_denied, rejection_gate: risk)",
			hint:    "The workspace risk policy refuses this command; the same command is refused the same way.",
			denied:  true,
		},
		{
			name:    "no cause",
			gate:    "approval",
			message: "was not approved before the approval request expired",
		},
		{
			name:    "explicit lapse",
			cause:   "approval_expired",
			gate:    "approval",
			message: "was rejected: its approval request expired with no decision (rejection_cause: approval_expired, rejection_gate: approval)",
			hint:    "Ask an approver why the request went undecided.",
		},
	}
	for _, tc := range cases {
		for _, format := range []string{utils.OutputFormatTable, utils.OutputFormatJSON} {
			t.Run(tc.name+"/"+format, func(t *testing.T) {
				extra := map[string]any{"rejection_gate": tc.gate}
				if tc.cause != "" {
					extra["rejection_cause"] = tc.cause
				}
				ts, reads := newRejectedCommandSequenceServer("root", "wheel", extra, true, "expired")
				defer ts.Close()
				logPath := filepath.Join(t.TempDir(), "notifications")
				require.NoError(t, os.WriteFile(logPath, nil, 0600))

				origNotifier := localsignal.NewNotifier
				t.Cleanup(func() { localsignal.NewNotifier = origNotifier })
				localsignal.NewNotifier = func() localsignal.Notifier { return approvalWaitNotifier{path: logPath} }
				stdout, stderr, exitCode := runExecWaitHelper(t, ts.URL, "--output", format, "--wait-approval", "30s", "prod", "--", "sudo", "reboot")
				assert.Greater(t, reads.Load(), int64(2))
				assert.Equal(t, utils.ExitCodeNotApproved, exitCode)
				assert.Equal(t, denialLine("SUDO_APPROVAL_REQUIRED"), stdout)
				notifications, err := os.ReadFile(logPath)
				require.NoError(t, err)
				wantDenied := 0
				if tc.denied {
					wantDenied = 1
				}
				assert.Equal(t, wantDenied, strings.Count(string(notifications), "Alpacon: command denied\n"), "DENIED notification calls")
				message := "command " + rejectedCommandID + " " + tc.message
				if tc.cause != "" {
					message += "."
				}
				if format == utils.OutputFormatTable {
					assert.Equal(t, wantDenied, strings.Count(stderr, "==== ALPACON: COMMAND DENIED ====\n"), "DENIED banners")
					assert.Contains(t, stderr, "Error: "+message+"\n")
					if tc.hint != "" {
						assert.Contains(t, stderr, "Hint: "+tc.hint+"\n")
					}
					return
				}
				envelope := lastEnvelope(t, stderr)
				assert.False(t, envelope.OK)
				assert.Equal(t, utils.ExitCodeNotApproved, envelope.ExitCode)
				code := tc.cause
				if code == "" {
					code = "approval_expired"
				}
				assert.Equal(t, code, envelope.ErrorCode)
				assert.Equal(t, message, envelope.Message)
			})
		}
	}
}

// newResultPollRefusalServer accepts the command but throttles every read of
// its result, so the result poll runs into its client timeout with that
// refusal last seen. Any other refusal would end the poll at once.
func newResultPollRefusalServer(hint string) *httptest.Server {
	return newResultPollServer(func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusTooManyRequests)
		body := map[string]any{"code": utils.APIRateLimited, "gate": "rate"}
		if hint != "" {
			body["hint"] = hint
		}
		_ = json.NewEncoder(w).Encode(body)
	})
}

// newResultPollServer accepts the command and answers every read of its result with result.
func newResultPollServer(result func(http.ResponseWriter)) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/servers/servers/":
			_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"srv-1","name":"prod"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/events/commands/":
			_, _ = fmt.Fprintf(w, `[{"id":"8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f"}]`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/events/commands/8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f/":
			result(w)
		default:
			http.NotFound(w, r)
		}
	}))
}

// A result poll that times out stays a client timeout (exit 1, [client_timeout])
// even when the reads it timed out on were throttled: only the refusal's hint
// goes with the timeout, printed once, never its code.
func TestExecResultPollTimeoutStaysATimeout(t *testing.T) {
	const hint = "Too many requests were made in a short time; wait, then retry."
	for _, tt := range []struct {
		name string
		hint string
	}{{name: "with a hint", hint: hint}, {name: "without a hint"}} {
		t.Run(tt.name, func(t *testing.T) {
			ts := newResultPollRefusalServer(tt.hint)
			defer ts.Close()

			t.Setenv("ALPACON_EXEC_TIMEOUT", "300ms")
			_, stderr, exitCode := runExecHelper(t, ts.URL, "prod", "--", "uptime")

			assert.Equal(t, 1, exitCode, "stderr: %s", stderr)
			assert.Contains(t, stderr, "[client_timeout]")
			assert.NotContains(t, stderr, utils.APIRateLimited, "a timeout must not read as the throttle refusal")
			if tt.hint != "" {
				assert.Equal(t, 1, strings.Count(stderr, "Hint: "+hint), "stderr: %s", stderr)
				return
			}
			assert.NotContains(t, stderr, "Hint:")
		})
	}
}

// A poll that stops on a failed read leaves the command behind, so the report must
// not read as if it never ran: running it again could run it twice.
func TestExecResultPollFailureSaysTheCommandWasNotCancelled(t *testing.T) {
	ts := newResultPollServer(func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"detail":"Not found."}`))
	})
	defer ts.Close()

	_, stderr, exitCode := runExecHelper(t, ts.URL, "prod", "--", "uptime")

	assert.Equal(t, 1, exitCode, "stderr: %s", stderr)
	assert.Contains(t, stderr, "command 8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f was submitted and not cancelled")
	assert.Contains(t, stderr, "alpacon exec logs 8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f")
	assert.NotContains(t, stderr, "failed to execute command")
}

func TestExecLogsApprovalLookupFallback(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		body    string
		warning bool
	}{
		{name: "forbidden", status: http.StatusForbidden, body: `{}`},
		{name: "not found", status: http.StatusNotFound, body: `{}`},
		{name: "missing metadata", status: http.StatusOK, body: `{"results":[{"id":"apr-1"}]}`},
		{name: "missing command id", status: http.StatusOK, body: `{"results":[{"id":"apr-1","metadata":{}}]}`},
		{name: "server failure", status: http.StatusInternalServerError, body: `{}`, warning: true},
		{name: "invalid body", status: http.StatusOK, body: `{`, warning: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/events/commands/" + rejectedCommandID + "/":
					_ = json.NewEncoder(w).Encode(map[string]any{"id": rejectedCommandID, "status": "awaiting_approval"})
				case "/api/approvals/approvals/-/":
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				default:
					http.NotFound(w, r)
				}
			}))
			defer ts.Close()

			_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, rejectedCommandID)
			assert.Equal(t, utils.ExitCodePendingApproval, exitCode)
			assert.Contains(t, stderr, "awaiting human approval in the Alpacon web console")
			assert.NotContains(t, stderr, "(approval request:")
			if tc.warning {
				assert.Contains(t, stderr, "failed to read approval request")
			} else {
				assert.NotContains(t, stderr, "failed to read approval request")
			}
		})
	}
}

// newHeldDenialServer answers an exec command with a sudo approval denial whose
// detail carries held, or no held key at all when held is nil.
func newHeldDenialServer(held map[string]any) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/servers/servers/":
			_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"srv-1","name":"prod"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/events/commands/":
			_, _ = fmt.Fprintf(w, `[{"id":"8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f"}]`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/events/commands/8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f/":
			resp := map[string]any{
				"id":        "8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f",
				"status":    "completed",
				"success":   false,
				"exit_code": 1,
				"result":    denialLine("SUDO_APPROVAL_REQUIRED"),
			}
			if held != nil {
				resp["held"] = held
			}
			_ = json.NewEncoder(w).Encode(resp)
		default:
			http.NotFound(w, r)
		}
	}))
}

func fullHeld() map[string]any {
	return map[string]any{"approval_request": heldRequestUUID, "expires_at": heldDeadline, "status_path": heldStatusPath}
}

func TestExecPendingApproval_HeldReachesTheJSONEnvelope(t *testing.T) {
	ts := newHeldDenialServer(fullHeld())
	defer ts.Close()

	stdout, _, exitCode := runExecHelper(t, ts.URL, "--output", "json", "prod", "--", "sudo", "reboot")

	assert.Equal(t, utils.ExitCodePendingApproval, exitCode)
	var got pendingApprovalSignal
	require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %s", stdout)
	assert.Equal(t, heldRequestUUID, got.RequestID)
	assert.Equal(t, append([]utils.NextAction{reRunAction, consoleAction}, heldActions...), got.NextActions)
}

func TestExecPendingApproval_HeldIsPrintedInTableOutput(t *testing.T) {
	ts := newHeldDenialServer(fullHeld())
	defer ts.Close()

	_, stderr, exitCode := runExecHelper(t, ts.URL, "prod", "--", "sudo", "reboot")

	assert.Equal(t, utils.ExitCodePendingApproval, exitCode)
	for _, action := range heldActions {
		assert.Contains(t, stderr, "  "+action.PlainText()+"\n")
	}
}

// An older server sends no held key; the envelope keeps the actions it had before.
func TestExecPendingApproval_NoHeldKeyKeepsTodaysOutput(t *testing.T) {
	ts := newHeldDenialServer(nil)
	defer ts.Close()

	stdout, stderr, exitCode := runExecHelper(t, ts.URL, "--output", "json", "prod", "--", "sudo", "reboot")

	assert.Equal(t, utils.ExitCodePendingApproval, exitCode)
	var got pendingApprovalSignal
	require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %s", stdout)
	assert.Empty(t, got.RequestID)
	assert.Equal(t, []utils.NextAction{reRunAction, consoleAction}, got.NextActions)
	assert.NotContains(t, stderr, "alpacon api")
}

func TestExecPendingApproval_BadStatusPathIsDropped(t *testing.T) {
	cases := []struct{ name, path string }{
		{"dot-dot segment", "/api/events/../servers/"},
		{"absolute URL", "https://evil.example.com/api/events/commands/8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f/"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			held := fullHeld()
			held["status_path"] = tc.path
			ts := newHeldDenialServer(held)
			defer ts.Close()

			stdout, _, exitCode := runExecHelper(t, ts.URL, "--output", "json", "prod", "--", "sudo", "reboot")

			assert.Equal(t, utils.ExitCodePendingApproval, exitCode)
			var got pendingApprovalSignal
			require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %s", stdout)
			assert.Equal(t, append([]utils.NextAction{reRunAction, consoleAction}, heldActions[:2]...), got.NextActions)
		})
	}
}

// A held command runs on its own once approved, so its guidance names the held job and never
// a re-run with --wait, which would submit the command a second time.
func TestHeldCommandGuidanceNamesTheHeldJobNotARerunWithWait(t *testing.T) {
	for _, tc := range []struct {
		name  string
		logs  bool
		json  bool
		wait  bool
		lane  string
		jobID string
	}{
		{name: "exec table", jobID: "8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f"},
		{name: "exec JSON", json: true, jobID: "8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f"},
		{name: "exec assignee JSON", json: true, lane: "assignee", jobID: "8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f"},
		{name: "exec wait timeout JSON", json: true, wait: true, jobID: "8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f"},
		{name: "logs table", logs: true, jobID: assigneeJobID},
		{name: "logs JSON", logs: true, json: true, jobID: assigneeJobID},
		{name: "logs assignee JSON", logs: true, json: true, lane: "assignee", jobID: assigneeJobID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			laneField := ""
			if tc.lane != "" {
				laneField = fmt.Sprintf(`,"approval_lane":%q`, tc.lane)
			}
			ts := newHeldCommandServer(t, laneField)
			format := utils.OutputFormatTable
			if tc.json {
				format = utils.OutputFormatJSON
			}

			var stdout, stderr string
			var exitCode int
			if tc.logs {
				stdout, stderr, exitCode = runExecLogsHelper(t, ts.URL, format, tc.jobID)
			} else {
				args := []string{"--output", format}
				if tc.wait {
					args = append(args, "--wait-approval", "1ms")
				}
				stdout, stderr, exitCode = runExecHelper(t, ts.URL, append(args, "prod", "--", "sudo", "reboot")...)
			}

			assert.Equal(t, utils.ExitCodePendingApproval, exitCode)
			heldWait := "alpacon exec logs --wait " + tc.jobID
			assert.NotContains(t, strings.ReplaceAll(stdout+stderr, heldWait, ""), "--wait", "only the wait on the held job may name --wait")
			want := []utils.NextAction{
				{Command: heldWait, Description: "Wait for the held command to be decided; running the command again would submit it a second time"},
				{Description: "Approve it in the Alpacon web console or Slack."},
			}
			if tc.lane == "assignee" {
				want[1] = utils.NextAction{URL: ts.URL + "/commands/" + tc.jobID, Description: "The work session's assignee must confirm or reject it in the Alpacon web console; an agent cannot decide it."}
			}
			if tc.json {
				var got pendingApprovalSignal
				require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %s", stdout)
				assert.Equal(t, want, got.NextActions)
				return
			}
			assert.Contains(t, stderr, "  "+want[0].PlainText()+"\n  "+want[1].PlainText()+"\n")
		})
	}
}

func TestExecWaitNamesTheSubmittedJobWhenAReadAfterSubmissionIsRefused(t *testing.T) {
	const jobID = "8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f"
	var reads atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/servers/servers/":
			_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"srv-1","name":"prod"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/events/commands/":
			_, _ = w.Write([]byte(`[{"id":"` + jobID + `"}]`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/events/commands/"+jobID+"/":
			if reads.Add(1) == 1 { // the hold, then a refusal on whichever read follows it
				_, _ = w.Write([]byte(`{"id":"` + jobID + `","status":"awaiting_approval"}`))
				return
			}
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"code":"work_session_required","source":"command","detail":"WorkSession required"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)

	_, stderr, exitCode := runExecHelper(t, ts.URL, "--wait-approval", "1m", "prod", "--", "sudo", "reboot")

	assert.Equal(t, utils.ExitCodeWorkSessionDenied, exitCode, "stderr: %s", stderr)
	assert.Contains(t, stderr, "alpacon exec logs "+jobID)
	assert.NotContains(t, stderr, "--work-session", "a run with a session would submit the command a second time")
}

// Serial: pendingApprovalFailure emits the local signal on the process's own stderr.
func TestExecSudoApprovalDenialReportsTheGrantInJSON(t *testing.T) {
	ios, stdout, _ := utils.TestIOStreams()
	require.NoError(t, ios.SetOutputFormat(utils.OutputFormatJSON))
	held := `{"approval_request":"` + heldRequestUUID + `","expires_at":"2999-11-06T17:20:00+09:00","status_path":"` + heldStatusPath + `","reviewer_hint":"kept"}`
	denial := &event.RemoteCommandError{
		Output:           denialLine("SUDO_APPROVAL_REQUIRED"),
		ReportedExitCode: new(1),
		CommandID:        "8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f",
		Held:             &utils.HeldRequest{ApprovalRequest: heldRequestUUID, StatusPath: heldStatusPath},
		SudoGrant:        event.SudoGrantWire{Status: json.RawMessage(`"pending_approval"`), Held: json.RawMessage(held)},
	}

	err := pendingApprovalFailure(ios, io.Discard, denial, RemoteExecArgs{})

	var exitErr *utils.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, utils.ExitCodePendingApproval, exitErr.Code)
	assert.JSONEq(t, `{"ok":false,"status":"pending_approval","exit_code":4,
		"message":"Approval required—a human must approve this sudo command in the Alpacon web console. Re-run after approval. Next time, run sudo commands with 'alpacon exec --wait' (or --wait-approval DURATION for a longer wait) from the start to block until they are approved.",
		"request_id":"`+heldRequestUUID+`","context":{"request_id":"`+heldRequestUUID+`"},
		"next_actions":[{"command":"alpacon exec '' -- "},{"description":"Approve it in the Alpacon web console or Slack. Where supported, --wait (or --wait-approval DURATION for a longer timeout) blocks until approval only when passed on the first run."},{"description":"Approval request: `+heldRequestUUID+`"},{"command":"alpacon api `+heldStatusPath+`","description":"Where to check the command's sudo_grant_status while waiting; once it shows authorized, re-run the command"}],
		"sudo_grant_status":"pending_approval","held":`+held+`,"sudo_denial":{"category":"SUDO_APPROVAL_REQUIRED"}}`, stdout.String())
}

func TestApprovalWaitTimeoutCarriesTheLastReadGrant(t *testing.T) {
	t.Parallel()
	denial := &event.RemoteCommandError{
		Output:    denialLine("SUDO_APPROVAL_REQUIRED"),
		Held:      &utils.HeldRequest{ApprovalRequest: heldRequestUUID},
		SudoGrant: event.SudoGrantWire{Status: json.RawMessage(`"pending_approval"`), Held: json.RawMessage(`{}`)},
	}
	lastRead := event.SudoGrantWire{Status: json.RawMessage(`"used"`), Held: json.RawMessage(`null`)}

	err := pendingWithApprovalDetails(denial, "" /* requestID */, nil /* held */, lastRead)

	remoteErr, ok := errors.AsType[*event.RemoteCommandError](err)
	require.True(t, ok, "the timeout must still return the denial: %v", err)
	assert.Nil(t, remoteErr.Held)
	assert.Equal(t, lastRead, remoteErr.SudoGrant)
	assert.JSONEq(t, `"pending_approval"`, string(denial.SudoGrant.Status), "the caller's denial must not be mutated")
}

func TestApprovalWaitTimeoutKeepsTheDenialWhenNothingMoved(t *testing.T) {
	t.Parallel()
	held := &utils.HeldRequest{ApprovalRequest: heldRequestUUID}
	denial := &event.RemoteCommandError{
		Held:      held,
		SudoGrant: event.SudoGrantWire{Status: json.RawMessage(`"pending_approval"`)},
	}

	err := pendingWithApprovalDetails(denial, "" /* requestID */, held, event.SudoGrantWire{Status: json.RawMessage(`"pending_approval"`)})

	assert.Same(t, denial, err)
}

const sampleWaitHint = "Run the command on its own line first."

func TestHeldCommandShowsTheServerHintOnce(t *testing.T) {
	const jobID = "8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f"
	for _, tc := range []struct {
		name, lane     string
		json, viaLogs  bool
		wait           []string
		wantStderrHint int
	}{
		{name: "exec table", wantStderrHint: 1},
		{name: "exec assignee table", lane: "assignee", wantStderrHint: 1},
		{name: "exec wait timeout table", wait: []string{"--wait-approval", "50ms"}, wantStderrHint: 1},
		{name: "exec JSON", json: true},
		{name: "exec wait timeout JSON", json: true, wait: []string{"--wait-approval", "50ms"}, wantStderrHint: 1},
		{name: "logs table", viaLogs: true, wantStderrHint: 1},
		{name: "logs assignee table", viaLogs: true, lane: "assignee", wantStderrHint: 1},
		{name: "logs wait timeout table", viaLogs: true, wait: []string{"--wait", "--timeout", "50ms"}, wantStderrHint: 1},
		{name: "logs JSON", viaLogs: true, json: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(fields string) (stdout, stderr string) {
				ts := newHeldCommandServer(t, fields)
				format := utils.OutputFormatTable
				if tc.json {
					format = utils.OutputFormatJSON
				}
				var code int
				if tc.viaLogs {
					stdout, stderr, code = runExecLogsHelper(t, ts.URL, format, append(tc.wait, jobID)...)
				} else {
					args := append([]string{"--output", format}, tc.wait...)
					stdout, stderr, code = runExecHelper(t, ts.URL, append(args, "prod", "--", "uptime")...)
				}
				assert.Equal(t, utils.ExitCodePendingApproval, code)
				return strings.ReplaceAll(stdout, ts.URL, ""), strings.ReplaceAll(stderr, ts.URL, "")
			}
			lane := ""
			if tc.lane != "" {
				lane = fmt.Sprintf(`,"approval_lane":%q`, tc.lane)
			}
			// The escape byte is removed, so the hint cannot redraw the terminal.
			stdout, stderr := run(lane + `,"hint":"Run the command\u001b[2K on its own line first."`)
			plainStdout, plainStderr := run(lane)

			assert.Equal(t, tc.wantStderrHint, strings.Count(stderr, "Hint: "+sampleWaitHint+"\n"), "stderr: %s", stderr)
			assert.Equal(t, plainStderr, strings.ReplaceAll(stderr, "Hint: "+sampleWaitHint+"\n", ""), "nothing else changes")
			assert.NotContains(t, plainStderr, "Hint:")
			if !tc.json {
				assert.Equal(t, plainStdout, stdout)
				return
			}
			var hinted, plain map[string]any
			require.NoError(t, json.Unmarshal([]byte(stdout), &hinted), "stdout: %s", stdout)
			require.NoError(t, json.Unmarshal([]byte(plainStdout), &plain), "stdout: %s", plainStdout)
			server, _ := hinted["server"].(map[string]any)
			assert.Equal(t, sampleWaitHint, server["hint"])
			delete(server, "hint")
			assert.Equal(t, plain, hinted, "nothing else changes")
		})
	}
}

func TestApprovalWaitShowsTheServerHintBeforeTheCommandRuns(t *testing.T) {
	t.Run("exec", func(t *testing.T) {
		_ = stubApprovalWaitSeams(t, time.Second, "SUDO_APPROVAL_REQUIRED")
		streamApprovedCommand = func(*client.AlpaconClient, *event.PendingApprovalError, io.Writer, time.Duration) error { return nil }
		ios, _, stderr := utils.TestIOStreams()
		run := func() error { return &event.PendingApprovalError{CommandID: "held", Hint: sampleWaitHint} }

		require.NoError(t, runWithApprovalWait(ios, nil, run, time.Second, io.Discard))
		assert.Equal(t, 1, strings.Count(stderr.String(), "Hint: "+sampleWaitHint+"\n"))
	})
	t.Run("logs", func(t *testing.T) {
		held := ok(strings.TrimSuffix(heldJob, "}") + `,"hint":"` + sampleWaitHint + `"}`)
		ts, _ := newJobServer(t, held, held, ok(finishedJob))

		stdout, stderr, code := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", logsWaitJobID)
		assert.Equal(t, 0, code)
		assert.Equal(t, "hello\n", stdout)
		assert.Equal(t, 1, strings.Count(stderr, "Hint: "+sampleWaitHint+"\n"), "stderr: %s", stderr)
	})
}

func TestMergePendingApprovalMetadataKeepsTheHintState(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		latest    event.PendingApprovalError
		wantHint  string
		wantShown bool
	}{
		{name: "no later read", wantHint: sampleWaitHint, wantShown: true},
		{name: "same hint", latest: event.PendingApprovalError{CommandStatus: "awaiting_approval", Hint: sampleWaitHint}, wantHint: sampleWaitHint, wantShown: true},
		{name: "new hint", latest: event.PendingApprovalError{CommandStatus: "awaiting_approval", Hint: "Split the script."}, wantHint: "Split the script."},
		{name: "withdrawn hint", latest: event.PendingApprovalError{CommandStatus: "awaiting_approval"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			latest := tc.latest
			mergePendingApprovalMetadata(&latest, &event.PendingApprovalError{Hint: sampleWaitHint, HintShown: true})
			assert.Equal(t, tc.wantHint, latest.Hint)
			assert.Equal(t, tc.wantShown, latest.HintShown)
		})
	}
}

func TestApprovalWaitShowsAHintThatArrivesDuringTheWait(t *testing.T) {
	const jobID = "8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f"
	const held = `{"id":"` + jobID + `","status":"awaiting_approval"}`
	const hinted = `{"id":"` + jobID + `","status":"awaiting_approval","hint":"` + sampleWaitHint + `"}`
	const rehinted = `{"id":"` + jobID + `","status":"awaiting_approval","hint":"Split the script."}`
	const finished = `{"id":"` + jobID + `","status":"completed","success":true,"exit_code":0,"result":"hello"}`
	hintLine, secondLine := "Hint: "+sampleWaitHint+"\n", "Hint: Split the script.\n"
	for _, tc := range []struct {
		name, format string
		viaLogs      bool
		reads        []string
		wantSecond   int
		wantExit     int
	}{
		{name: "exec table", format: "table", reads: []string{held, hinted, hinted, finished}},
		{name: "exec JSON", format: "json", reads: []string{held, hinted, hinted, finished}},
		{name: "exec second hint", format: "table", reads: []string{hinted, rehinted, hinted, finished}, wantSecond: 1},
		{name: "exec timeout", format: "table", reads: []string{held, hinted}, wantExit: utils.ExitCodePendingApproval},
		{name: "logs table", format: "table", viaLogs: true, reads: []string{held, hinted, hinted, finished}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads atomic.Int32
			ts := newResultPollServer(func(w http.ResponseWriter) {
				_, _ = io.WriteString(w, tc.reads[min(int(reads.Add(1)), len(tc.reads))-1])
			})
			t.Cleanup(ts.Close)
			wait := "10s"
			if tc.wantExit != 0 {
				wait = "300ms"
			}

			var stdout, stderr string
			var code int
			if tc.viaLogs {
				stdout, stderr, code = runExecLogsHelper(t, ts.URL, tc.format, "--wait", "--timeout", wait, jobID)
			} else {
				stdout, stderr, code = runExecHelper(t, ts.URL, "--output", tc.format, "--wait-approval", wait, "prod", "--", "uptime")
			}

			assert.Equal(t, tc.wantExit, code, "stderr: %s", stderr)
			assert.Equal(t, 1, strings.Count(stderr, hintLine), "stderr: %s", stderr)
			assert.Equal(t, tc.wantSecond, strings.Count(stderr, secondLine), "stderr: %s", stderr)
			if tc.wantExit == 0 {
				assert.Equal(t, "hello", strings.TrimSuffix(stdout, "\n"))
			}
		})
	}
}

func TestHintsDuringWaitStopWithTheWait(t *testing.T) {
	t.Parallel()
	ios, _, stderr := utils.TestIOStreams()
	pending := &event.PendingApprovalError{CommandID: "held"}
	finish := printHintsDuringWait(ios, pending)
	pending.OnHint(sampleWaitHint)
	finish()
	pending.OnHint("Split the script.")

	assert.Equal(t, "Hint: "+sampleWaitHint+"\n", stderr.String())
	assert.Equal(t, sampleWaitHint, pending.Hint)
	assert.True(t, pending.HintShown)
}

func TestABlockedHintWriteDoesNotHoldUpTheEndOfTheWait(t *testing.T) {
	t.Parallel()
	ios, _, _ := utils.TestIOStreams()
	reader, writer := io.Pipe()
	ios.ErrOut = writer
	pending := &event.PendingApprovalError{CommandID: "held"}
	finish := printHintsDuringWait(ios, pending)
	printed := make(chan struct{})
	go func() {
		defer close(printed)
		pending.OnHint(sampleWaitHint)
	}()
	first := make([]byte, 1)
	_, err := reader.Read(first) // the write has started and stays blocked on the rest
	require.NoError(t, err)

	finished := make(chan struct{})
	go func() {
		defer close(finished)
		finish()
	}()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Error("the wait did not end while stderr was blocked")
	}
	require.NoError(t, reader.Close())
	<-printed
	<-finished
}
