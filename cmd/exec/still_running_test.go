package exec

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alpacax/alpacon-cli/api/event"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const acknowledgedJob = `{"status":"stuck","error_phase":"agent_timeout","success":false}`

const (
	deliveredJob     = `{"id":"` + logsWaitJobID + `","status":"delivered"}`
	endedSessionID   = "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47"
	expiredSession   = `,"work_session":{"id":"` + endedSessionID + `","status":"expired"}}`
	fileSuggestion   = `,"file_execution_suggestion":{"path":"/opt/deploy.sh","interpreter":"/bin/bash"}`
	waitJobAction    = "alpacon exec logs --wait " + logsWaitJobID
	readJobAction    = "alpacon exec logs " + logsWaitJobID
	waitPathRunLimit = time.Minute
	waitPathStream   = "stream"
	waitPathEarlyFin = "stream_with_an_early_fin"
	waitPathPolling  = "polling"
)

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

func TestExecWaitClassifiesCommandStatuses(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", waitPathRunLimit.String())
	const approvalWait = 30 * time.Second
	held, running, delivered, finished := ok(heldJob), ok(runningJob), ok(deliveredJob), ok(finishedJob)
	with := func(job, fields string) jobRead { return ok(strings.TrimSuffix(job, "}") + fields) }
	status := func(name string) jobRead { return ok(`{"id":"` + logsWaitJobID + `","status":"` + name + `"}`) }
	for _, tc := range []struct {
		name         string
		approval     bool // --wait-approval on a command whose first two reads are held
		firstRead    bool // use reads from the first request
		session      bool // --work-session names the session the reads carry
		skipEarlyFin bool // the fin read is already covered by the TestStreamSubscribed_FinOn tests
		reads        []jobRead
		wantCode     int
		wantOutput   string
		wantAction   string
		wantText     string
		within       time.Duration
	}{
		{name: "failed_without_success", reads: []jobRead{running, with(`{"status":"failed"}`, `,"result":"boom"}`)}, wantCode: 1, wantOutput: "boom"},
		{name: "failed_keeps_the_remote_exit_code", approval: true, reads: []jobRead{with(`{"status":"failed"}`, `,"success":null,"exit_code":23,"result":"boom"}`)}, wantCode: 23, wantOutput: "boom"},

		{name: "queued_at_the_approval_deadline", approval: true, reads: []jobRead{ok(approvedQueuedJob)}, wantCode: 4, wantAction: waitJobAction, wantText: "was approved and has not started yet", within: approvalWait},
		{name: "queued_with_no_verification_at_the_approval_deadline", approval: true, reads: []jobRead{status("queued")}, wantCode: 4, wantAction: waitJobAction, wantText: "was approved and has not started yet", within: approvalWait},
		{name: "scheduled_at_the_approval_deadline", approval: true, reads: []jobRead{status("scheduled")}, wantCode: 4, wantAction: waitJobAction, wantText: "was approved and has not started yet", within: approvalWait},
		{name: "approved_error_at_the_approval_deadline", approval: true, reads: []jobRead{ok(handoffJob)}, wantCode: 4, wantAction: waitJobAction, wantText: "was approved and has not started yet", within: approvalWait},
		{name: "verifying_at_the_approval_deadline", approval: true, reads: []jobRead{status("verifying")}, wantCode: 4, wantAction: waitJobAction, wantText: "is still being verified", within: approvalWait},

		{name: "running_past_the_exec_timeout_after_approval", skipEarlyFin: true, approval: true, reads: []jobRead{running}, wantCode: 10, wantAction: waitJobAction, wantText: "is still running", within: waitPathRunLimit},
		{name: "queued_past_the_exec_timeout", reads: []jobRead{status("queued")}, wantCode: 1, wantAction: readJobAction, wantText: "[client_timeout]", within: waitPathRunLimit},

		{name: "approved_delivery_rolls_back_after_a_hold", approval: true, reads: []jobRead{held, delivered, ok(handoffJob), finished}, wantOutput: "hello"},
		{name: "delivery_reads_a_phaseless_error", reads: []jobRead{status("queued"), delivered, ok(transientJob), finished}, wantOutput: "hello"},
		{name: "delivery_reads_a_phaseless_error_after_a_hold", approval: true, reads: []jobRead{delivered, ok(transientJob), finished}, wantOutput: "hello"},
		{name: "phaseless_error_outlasts_the_run_limit", reads: []jobRead{delivered, ok(transientJob)}, wantCode: 1, wantAction: readJobAction, wantText: "[client_timeout]", within: waitPathRunLimit},
		{name: "phaseless_error_outlasts_the_run_limit_after_a_hold", approval: true, reads: []jobRead{delivered, ok(transientJob)}, wantCode: 1, wantAction: readJobAction, wantText: "[client_timeout]", within: waitPathRunLimit},
		{name: "phaseless_error_before_any_delivery", reads: []jobRead{ok(transientJob)}, wantCode: 1, within: 10 * time.Second},
		{name: "phased_error_ends_the_run", reads: []jobRead{delivered, with(transientJob, `,"error_phase":"file_too_large"}`)}, wantCode: 1, wantText: "[file_too_large]", within: 10 * time.Second},

		{name: "held_in_an_ended_session", approval: true, session: true, reads: []jobRead{held, with(heldJob, fileSuggestion+expiredSession)}, wantCode: 4, wantAction: readJobAction, wantText: "the work session has ended (expired)", within: 10 * time.Second},
		{name: "first_read_held_in_an_ended_session", skipEarlyFin: true, approval: true, firstRead: true, session: true, reads: []jobRead{with(heldJob, expiredSession), {unanswered: true}}, wantCode: 4, wantAction: readJobAction, wantText: "the work session has ended (expired)", within: time.Second},
		{name: "script_body_held_in_an_ended_session", approval: true, session: true, reads: []jobRead{with(heldJob, `,"script_body_suggestion":{"signal":"embedded_script"}`+expiredSession)}, wantCode: 4, wantAction: readJobAction, wantText: "the work session has ended (expired)", within: 10 * time.Second},
		{name: "approved_in_an_ended_session", approval: true, session: true, reads: []jobRead{with(approvedQueuedJob, expiredSession)}, wantCode: 4, wantAction: readJobAction, wantText: "was approved and has not started yet", within: 10 * time.Second},
		{name: "delivery_rolls_back_into_an_ended_session", session: true, reads: []jobRead{delivered, with(transientJob, expiredSession)}, wantCode: 4, wantAction: readJobAction, wantText: "has not started yet", within: 10 * time.Second},
		{name: "running_in_an_ended_session", session: true, reads: []jobRead{with(runningJob, expiredSession), finished}, wantOutput: "hello"},

		{name: "no_status", reads: []jobRead{ok(`{"success":true}`)}, wantCode: 1, wantAction: readJobAction, wantText: "was submitted and not cancelled"},
		{name: "no_status_after_a_hold", approval: true, reads: []jobRead{held, ok(`{}`)}, wantCode: 1, wantAction: readJobAction, wantText: "was submitted and not cancelled"},
	} {
		for _, path := range []string{waitPathStream, waitPathEarlyFin, waitPathPolling} {
			if path == waitPathEarlyFin && tc.skipEarlyFin {
				continue
			}
			for _, format := range []string{utils.OutputFormatTable, utils.OutputFormatJSON} {
				t.Run(tc.name+"/"+path+"/"+format, func(t *testing.T) {
					reads, args := tc.reads, []string{"my-server", "--", "uptime"}
					if tc.session {
						args = append([]string{"--work-session", endedSessionID}, args...)
					}
					if tc.approval {
						if !tc.firstRead {
							reads = append([]jobRead{held, held}, reads...)
						}
						args = append([]string{"--wait-approval", approvalWait.String()}, args...)
					}

					stdout, stderr, code, elapsed := runExecCommandInBubble(t, waitPathHandler(t, path, reads...), "", format, args...)

					assert.Equal(t, tc.wantCode, code, "stdout: %s\nstderr: %s", stdout, stderr)
					assert.Contains(t, stdout+stderr, tc.wantText)
					if tc.within != 0 {
						assert.LessOrEqual(t, elapsed, tc.within+10*time.Second)
					}
					if code != utils.ExitCodePendingApproval {
						assert.Equal(t, tc.wantOutput, stdout)
					}
					if tc.session && code != 0 {
						assert.NotContains(t, stdout+stderr, "--work-session", "the session has ended")
					}
					if tc.wantAction == "" {
						assert.NotContains(t, stderr, "alpacon exec logs")
						return
					}
					if format == utils.OutputFormatTable {
						assert.Regexp(t, `(?m)`+tc.wantAction+`\b`, stdout+stderr)
						return
					}
					assert.Equal(t, tc.wantAction, firstNextAction(t, stdout, stderr))
				})
			}
		}
	}
}

func TestExecWaitCountsTheRunLimitOnceFromDelivery(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", waitPathRunLimit.String())
	const lastPollGap = 55 * time.Second // the delivery limit ends before the next read beside a stream
	for _, deliveredAt := range []time.Duration{40 * time.Second, lastPollGap} {
		runningAt := deliveredAt + 30*time.Second
		for _, path := range []string{waitPathStream, waitPathPolling} {
			for _, format := range []string{utils.OutputFormatTable, utils.OutputFormatJSON} {
				t.Run(deliveredAt.String()+"/"+path+"/"+format, func(t *testing.T) {
					next := waitPathHandler(t, path, ok(runningJob))
					var started time.Time
					var once sync.Once
					handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						once.Do(func() { started = time.Now() })
						status := ""
						switch elapsed := time.Since(started); {
						case elapsed < deliveredAt:
							status = "queued"
						case elapsed < runningAt:
							status = "delivered"
						}
						if status == "" || r.URL.Path != "/api/events/commands/"+logsWaitJobID+"/" {
							next.ServeHTTP(w, r)
							return
						}
						w.Header().Set("Content-Type", "application/json")
						_, _ = w.Write([]byte(`{"id":"` + logsWaitJobID + `","status":"` + status + `"}`))
					})

					stdout, stderr, code, elapsed := runExecCommandInBubble(t, handler, "", format, "my-server", "--", "uptime")

					assert.Equal(t, utils.ExitCodeCommandRunning, code, "stderr: %s", stderr)
					assertCommandWaitEnded(t, format, stdout, stderr)
					assert.GreaterOrEqual(t, elapsed, deliveredAt+waitPathRunLimit, "the wait for delivery is not part of the run limit")
					assert.LessOrEqual(t, elapsed, deliveredAt+waitPathRunLimit+15*time.Second, "a later running read keeps the limit; the slack is one poll gap")
				})
			}
		}
	}
}

// firstNextAction reads the action from stdout for a pending command and from stderr otherwise.
func firstNextAction(t *testing.T, stdout, stderr string) string {
	t.Helper()
	envelope := stdout
	if envelope == "" {
		lines := strings.Split(strings.TrimSpace(stderr), "\n")
		envelope = lines[len(lines)-1]
	}
	var got struct {
		NextActions []utils.NextAction `json:"next_actions"`
	}
	require.NoError(t, json.Unmarshal([]byte(envelope), &got), "envelope: %s", envelope)
	require.NotEmpty(t, got.NextActions, "envelope: %s", envelope)
	return got.NextActions[0].Command
}

func waitPathHandler(t *testing.T, path string, reads ...jobRead) http.Handler {
	t.Helper()
	stream := path != waitPathPolling
	job, _ := jobReadHandler(reads...)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var submitted time.Time // set by the submission, which every read follows
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if stream && r.URL.Path == "/ws/" {
			conn, err := upgrader.Upgrade(w, r, nil)
			if !assert.NoError(t, err) {
				return
			}
			defer func() { _ = conn.Close() }()
			if path == waitPathEarlyFin {
				fin := time.AfterFunc(time.Second, func() { // after the first read behind the stream
					_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"event_type":"command_fin","payload":{"type":"event","id":"`+logsWaitJobID+`"}}`))
				})
				defer fin.Stop()
			}
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		switch route := r.Method + " " + r.URL.Path; {
		case route == "GET /api/servers/servers/":
			_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"srv-1","name":"my-server"}]}`))
		case route == "POST /api/events/commands/":
			submitted = time.Now()
			_, _ = w.Write([]byte(`[{"id":"` + logsWaitJobID + `","server":{"id":"srv-1"}}]`))
		case stream && route == "POST /api/events/sessions/":
			_, _ = w.Write([]byte(`{"id":"s","websocket_url":"ws` + strings.TrimPrefix(testutil.PipeServerURL, "http") + `/ws/","channel_id":"ch"}`))
		case stream && route == "POST /api/events/subscriptions/":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{}`))
		case stream && r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		case route == "GET /api/events/commands/"+logsWaitJobID+"/" && time.Since(submitted) > 5*waitPathRunLimit:
			_, _ = w.Write([]byte(finishedJob)) // End a wait that kept renewing its deadline.
		default:
			job.ServeHTTP(w, r)
		}
	})
}
