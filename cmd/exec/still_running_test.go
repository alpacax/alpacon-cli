package exec

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alpacax/alpacon-cli/api/event"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const acknowledgedJob = `{"status":"stuck","error_phase":"agent_timeout","success":false}`

func TestAcknowledgedCommandWait(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "100ms")
	for _, tc := range []struct {
		name string
		body string
		code int
	}{
		{"completes", finishedJob, 0},
		{"still running", acknowledgedJob, 10},
		{"disconnected", `{"status":"stuck","error_phase":"agent_disconnected"}`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, path := range []struct {
				name, sub string
				args      []string
				wantPosts int64
				output    string
			}{
				{"foreground", "", []string{"my-server", "--", "uptime"}, 1, "hello"},
				{"logs", "logs", []string{"--wait", logsWaitJobID}, 0, "hello\n"},
			} {
				t.Run(path.name, func(t *testing.T) {
					for _, format := range []string{utils.OutputFormatTable, utils.OutputFormatJSON} {
						t.Run(format, func(t *testing.T) {
							handler, posts, reads := commandWaitHandler(t, acknowledgedJob, ok(tc.body))
							stdout, stderr, code, elapsed := runExecCommandInBubble(t, handler, path.sub, format, path.args...)
							assert.Equal(t, path.wantPosts, posts.Load())
							assert.Greater(t, reads.Load(), int64(1))
							assert.Equal(t, tc.code, code, "stderr: %s", stderr)
							switch tc.code {
							case 0:
								assert.Equal(t, path.output, stdout)
								assert.Contains(t, stderr, "still running")
								assert.NotContains(t, stderr, "stuck")
							case 1:
								assert.Contains(t, stderr, "[agent_disconnected]")
							case 10:
								assert.GreaterOrEqual(t, elapsed, 100*time.Millisecond)
								assertCommandWaitEnded(t, format, stdout, stderr)
							}
						})
					}
				})
			}
		})
	}
}

func TestExecChecksForARunningCommandBeforeAShortWaitEnds(t *testing.T) {
	const wait = 5 * time.Millisecond // less than the first polling interval
	t.Setenv("ALPACON_EXEC_TIMEOUT", wait.String())
	for _, tc := range []struct {
		name    string
		last    jobRead
		code    int
		output  string
		elapsed time.Duration
	}{
		{"finished", ok(finishedJob), 0, "hello", wait},
		{"remote failure", ok(`{"status":"completed","success":false,"exit_code":23,"result":"partial"}`), 23, "partial", wait},
		{"running", ok(runningJob), 10, "", wait},
		{"gate denied", jobRead{code: http.StatusForbidden, body: `{"code":"work_session_required","source":"command","detail":"WorkSession required"}`}, utils.ExitCodeWorkSessionDenied, "", wait},
		{"unavailable", jobRead{code: http.StatusServiceUnavailable, body: `{"detail":"unavailable"}`}, 10, "", wait},
		{"unanswered", jobRead{unanswered: true}, 10, "", wait + time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler, posts, reads := commandWaitHandler(t, runningJob, tc.last)
			stdout, stderr, code, elapsed := runExecCommandInBubble(t, handler, "", utils.OutputFormatJSON, "my-server", "--", "uptime")
			assert.Equal(t, int64(1), posts.Load())
			assert.Equal(t, int64(2), reads.Load())
			assert.Equal(t, tc.elapsed, elapsed)
			assert.Equal(t, tc.code, code, "stderr: %s", stderr)
			assert.Equal(t, tc.output, stdout)
			assert.Contains(t, stderr, "real-time output unavailable (failed to create event session:")
			if tc.code == 10 {
				assertCommandWaitEnded(t, utils.OutputFormatJSON, stdout, stderr)
			}
		})
	}
}

func TestExecDeliveryRollsBackAtTheDeadline(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "5ms")
	for _, format := range []string{utils.OutputFormatTable, utils.OutputFormatJSON} {
		t.Run(format, func(t *testing.T) {
			handler, posts, reads := commandWaitHandler(t, `{"status":"delivered"}`, ok(handoffJob))
			stdout, stderr, code, elapsed := runExecCommandInBubble(t, handler, "", format, "my-server", "--", "uptime")
			assert.Equal(t, int64(1), posts.Load())
			assert.Equal(t, int64(2), reads.Load())
			assert.Equal(t, 5*time.Millisecond, elapsed)
			assert.Equal(t, 1, code)
			assert.Empty(t, stdout)
			assert.Contains(t, stderr, "[client_timeout]")
			assert.Contains(t, stderr, "alpacon exec logs "+logsWaitJobID)
			assert.NotContains(t, stderr, "command failed")
			assert.NotContains(t, stderr, "still running")
			if format == utils.OutputFormatJSON {
				assert.Contains(t, stderr, `"error_code":"cli_error"`)
				assert.Contains(t, stderr, `"command_id":"`+logsWaitJobID+`"`)
			}
		})
	}
}

func TestExecWaitEndingKeepsOnlyRemoteOutputOnRedirectedStdout(t *testing.T) {
	const output = "first line\npartial line"
	installSubmittingStream(t, submittedRun{
		id: logsWaitJobID, output: output,
		err: &event.ClientTimeoutError{CommandID: logsWaitJobID, CommandStatus: "running"},
	})
	handler, _, _ := commandWaitHandler(t, runningJob, ok(runningJob))
	stdout, stderr, code, _ := runExecCommandInBubble(t, handler, "", utils.OutputFormatJSON, "my-server", "cat", "file")
	assert.Equal(t, 10, code, stderr)
	assert.Equal(t, output, stdout)
	assertCommandWaitEnvelope(t, stderr)
}

func commandWaitHandler(t *testing.T, first string, last jobRead) (http.Handler, *atomic.Int64, *atomic.Int64) {
	t.Helper()
	var posts atomic.Int64
	job, reads := jobReadHandler(ok(first), last)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /api/servers/servers/":
			_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"srv-1","name":"my-server"}]}`))
		case "POST /api/events/commands/":
			posts.Add(1)
			_, _ = w.Write([]byte(`[{"id":"` + logsWaitJobID + `"}]`))
		default:
			if reads.Load() > 20 {
				t.Error("the same acknowledgement kept renewing the wait")
				http.NotFound(w, r)
				return
			}
			job.ServeHTTP(w, r)
		}
	})

	return handler, &posts, reads
}

func assertCommandWaitEnded(t *testing.T, format, stdout, stderr string) {
	t.Helper()
	assert.Empty(t, stdout)
	assert.NotContains(t, stderr, "stuck")
	assert.NotContains(t, stderr, "command failed")
	assert.NotContains(t, stderr, "client_timeout")
	if format == utils.OutputFormatJSON {
		assertCommandWaitEnvelope(t, stderr)
		return
	}
	const message = "Command " + logsWaitJobID + " is still running and may still finish. Do not run it again."
	const follow = "alpacon exec logs --wait " + logsWaitJobID
	assert.Contains(t, stderr, message+"\n"+follow+"\n")
}

func assertCommandWaitEnvelope(t *testing.T, stderr string) {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(stderr, "\n"), "\n")
	assert.Equal(t, 1, strings.Count(stderr, "Do not run it again."))
	assert.Equal(t, 1, strings.Count(stderr, "alpacon exec logs --wait "+logsWaitJobID))
	assert.JSONEq(t, `{
		"ok":false, "exit_code":10, "error_code":"command_still_running",
		"message":"Command `+logsWaitJobID+` is still running and may still finish. Do not run it again.",
		"context":{"operation":"command","command_id":"`+logsWaitJobID+`","command_status":"running"},
		"next_actions":[{"command":"alpacon exec logs --wait `+logsWaitJobID+`","description":"Wait for this command to finish"}]
	}`, lines[len(lines)-1])
}

func TestExecDetachIgnoresZeroTimeout(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "0")
	for _, format := range []string{utils.OutputFormatTable, utils.OutputFormatJSON} {
		t.Run(format, func(t *testing.T) {
			handler, posts, reads := commandWaitHandler(t, runningJob, ok(runningJob))
			stdout, stderr, code, _ := runExecCommandInBubble(t, handler, "", format, "--detach", "my-server", "--", "uptime")
			assert.Equal(t, int64(1), posts.Load())
			assert.Zero(t, reads.Load())
			assert.Zero(t, code, stderr)
			assert.NotContains(t, stderr, "ALPACON_EXEC_TIMEOUT")
			if format == utils.OutputFormatJSON {
				assert.JSONEq(t, `{"job_id":"`+logsWaitJobID+`"}`, stdout)
			} else {
				assert.Equal(t, "Job submitted: "+logsWaitJobID+"\n", stdout)
			}
		})
	}
}

func TestNonpositiveExecTimeoutSendsNoRequests(t *testing.T) {
	for _, value := range []string{"0", "-5m", " 0s ", " -5m "} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("ALPACON_EXEC_TIMEOUT", value)
			for _, tc := range []struct {
				name, sub string
				args      []string
			}{
				{"foreground", "", []string{"my-server", "--", "uptime"}},
				{"logs", "logs", []string{"--wait", logsWaitJobID}},
				{"download before detach", "", []string{"--detach", "--from-server", "--file", "/tmp/deploy.sh", "my-server"}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					var requests atomic.Int64
					handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						requests.Add(1)
						http.NotFound(w, r)
					})
					stdout, stderr, code, _ := runExecCommandInBubble(t, handler, tc.sub, utils.OutputFormatJSON, tc.args...)
					assert.Zero(t, requests.Load())
					assert.Equal(t, 2, code)
					assert.Empty(t, stdout)
					assert.Contains(t, stderr, "ALPACON_EXEC_TIMEOUT")
					assert.Contains(t, stderr, `"error_code":"usage_error"`)
				})
			}
		})
	}
}

// An upload doesn't wait for a command, so it starts with any setting.
func TestExecDetachedUploadIgnoresZeroTimeout(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "0")
	script := filepath.Join(t.TempDir(), "deploy.sh")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nuptime\n"), 0o600))
	var requests atomic.Int64
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.NotFound(w, r)
	})
	_, stderr, _, _ := runExecCommandInBubble(t, handler, "", utils.OutputFormatJSON,
		"--detach", "--upload", "--file", "/tmp/deploy.sh", "--file-from", script, "my-server")
	assert.NotZero(t, requests.Load())
	assert.NotContains(t, stderr, "ALPACON_EXEC_TIMEOUT")
}
