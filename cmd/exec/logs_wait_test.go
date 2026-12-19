package exec

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alpacax/alpacon-cli/api/event"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const logsWaitJobID = "550e8400-e29b-41d4-a716-446655440000"

type jobRead struct {
	code int
	body string
}

const (
	heldJob           = `{"id":"` + logsWaitJobID + `","status":"awaiting_approval"}`
	runningJob        = `{"id":"` + logsWaitJobID + `","status":"running"}`
	transientJob      = `{"id":"` + logsWaitJobID + `","status":"error"}`
	handoffJob        = `{"id":"` + logsWaitJobID + `","status":"error","verification_status":"approved"}`
	approvedQueuedJob = `{"id":"` + logsWaitJobID + `","status":"queued","verification_status":"approved"}`
	finishedJob       = `{"id":"` + logsWaitJobID + `","status":"completed","success":true,"exit_code":0,"result":"hello"}`
	resumeProgress    = "Waiting for the approved command to start; an authorized person must also use Resume on the paused work session..."
	conditionalResume = "Waiting for the approved command to start; if the work session is still paused, an authorized person must also use Resume on it..."
)

func newJobServer(t *testing.T, reads ...jobRead) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	handler, count := jobReadHandler(reads...)
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return ts, count
}

func jobReadHandler(reads ...jobRead) (http.Handler, *atomic.Int64) {
	var count atomic.Int64
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/chunks/"):
			_, _ = w.Write([]byte(`{"count":0,"results":[]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/events/commands/"+logsWaitJobID+"/":
			read := reads[min(int(count.Add(1)), len(reads))-1]
			if read.code != 0 {
				w.WriteHeader(read.code)
			}
			_, _ = w.Write([]byte(read.body))
		default:
			http.NotFound(w, r)
		}
	})
	return handler, &count
}

func ok(body string) jobRead { return jobRead{body: body} }

func TestExecLogsWaitReportsTheResultOnceTheCommandIsOver(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "5s")
	pausedQueued := ok(strings.TrimSuffix(approvedQueuedJob, "}") + `,"work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"paused"}}`)
	activeHold := ok(strings.TrimSuffix(heldJob, "}") + `,"work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"active"}}`)
	legacyPausedHandoff := ok(strings.TrimSuffix(transientJob, "}") + `,"work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"paused"}}`)
	approvedDelivery := ok(`{"id":"` + logsWaitJobID + `","status":"delivered","verification_status":"approved","work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"active"}}`)
	legacyPausedRollback := ok(`{"id":"` + logsWaitJobID + `","status":"queued","work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"paused"}}`)
	for _, tc := range []struct {
		name        string
		reads       []jobRead
		wantWaiting string
		wantReads   int64
		wantResume  int
	}{
		{name: "approved_after_a_hold", reads: []jobRead{ok(heldJob), ok(heldJob), ok(finishedJob)}, wantWaiting: "Waiting for approval in the Alpacon web console...", wantReads: 3},
		{name: "approved_and_not_started", reads: []jobRead{ok(handoffJob), ok(runningJob), ok(finishedJob)}, wantWaiting: "Waiting for the approved command to start...", wantReads: 3},
		{name: "approved_queue_then_phaseless_error", reads: []jobRead{ok(approvedQueuedJob), ok(transientJob), ok(runningJob), ok(finishedJob)}, wantWaiting: "Waiting for the approved command to start...", wantReads: 4},
		{name: "approved_and_queued_in_a_paused_session", reads: []jobRead{pausedQueued, pausedQueued, ok(finishedJob)}, wantWaiting: resumeProgress, wantReads: 3, wantResume: 1},
		{name: "paused_approval_first_seen_while_waiting", reads: []jobRead{ok(`{"id":"` + logsWaitJobID + `","status":"verifying"}`), pausedQueued, pausedQueued, ok(finishedJob)}, wantWaiting: "Waiting for the command to be verified...", wantReads: 4, wantResume: 1},
		{name: "paused_legacy_handoff_after_a_hold", reads: []jobRead{activeHold, legacyPausedHandoff, legacyPausedHandoff, ok(finishedJob)}, wantWaiting: "Waiting for approval in the Alpacon web console...", wantReads: 4, wantResume: 1},
		{name: "approved_delivery_rolls_back_to_a_paused_queue", reads: []jobRead{approvedDelivery, legacyPausedRollback, legacyPausedRollback, ok(finishedJob)}, wantWaiting: "Waiting for the command to finish...", wantReads: 4, wantResume: 1},
		{name: "already_running", reads: []jobRead{ok(runningJob), ok(finishedJob)}, wantWaiting: "Waiting for the command to finish...", wantReads: 2},
		{name: "running_in_an_ended_session", reads: []jobRead{ok(`{"id":"` + logsWaitJobID + `","status":"running","work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"expired"}}`), ok(finishedJob)}, wantWaiting: "Waiting for the command to finish...", wantReads: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, reads := newJobServer(t, tc.reads...)

			stdout, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", logsWaitJobID)

			assert.Equal(t, 0, exitCode, "stderr: %s", stderr)
			assert.Equal(t, "hello\n", stdout)
			assert.Contains(t, stderr, tc.wantWaiting)
			assert.Equal(t, tc.wantResume, strings.Count(stderr, resumeProgress), "stderr: %s", stderr)
			assert.Equal(t, tc.wantReads, reads.Load(), "the wait stops reading once the command is over")
		})
	}
}

func TestExecLogsWaitInfersApprovalFromDeliveryAfterAHold(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "300ms")
	activeHold := ok(strings.TrimSuffix(heldJob, "}") + `,"work_session":{"status":"active"}}`)
	delivered := ok(`{"id":"` + logsWaitJobID + `","status":"delivered"}`)
	pausedQueue := ok(`{"id":"` + logsWaitJobID + `","status":"queued","work_session":{"status":"paused"}}`)
	for _, tc := range []struct {
		name        string
		reads       []jobRead
		wantExit    int
		wantOutput  string
		wantStderr  string
		wantResume  int
		wantElapsed time.Duration
	}{
		{name: "finishes_after_rollback", reads: []jobRead{activeHold, delivered, pausedQueue, pausedQueue, ok(finishedJob)}, wantOutput: "hello\n", wantResume: 1},
		{name: "rollback_outlasts_run_deadline", reads: []jobRead{activeHold, delivered, pausedQueue}, wantExit: utils.ExitCodeGeneralError, wantStderr: "[client_timeout]", wantResume: 1, wantElapsed: 310 * time.Millisecond},
		{name: "handoff_between_hold_and_delivery", reads: []jobRead{activeHold, ok(transientJob), delivered, pausedQueue, pausedQueue, ok(finishedJob)}, wantOutput: "hello\n", wantResume: 1},
		{name: "delivery_without_a_hold", reads: []jobRead{delivered, pausedQueue, delivered, pausedQueue, ok(finishedJob)}, wantOutput: "hello\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler, reads := jobReadHandler(tc.reads...)

			stdout, stderr, exitCode, elapsed := runExecCommandInBubble(t, handler, "logs", utils.OutputFormatTable, "--wait", "--timeout", "200ms", logsWaitJobID)

			assert.Equal(t, tc.wantExit, exitCode, "stderr: %s", stderr)
			assert.Equal(t, tc.wantOutput, stdout)
			if tc.wantStderr != "" {
				assert.Contains(t, stderr, tc.wantStderr)
			}
			assert.Equal(t, tc.wantResume, strings.Count(stderr, resumeProgress), "stderr: %s", stderr)
			if tc.wantResume == 0 {
				assert.NotContains(t, stderr, "approved command", "no hold was seen, so nothing says the command was approved")
			}
			if tc.wantElapsed != 0 {
				assert.Equal(t, tc.wantElapsed, elapsed)
			}
			assert.GreaterOrEqual(t, reads.Load(), int64(len(tc.reads)))
		})
	}
}

func TestExecLogsWaitReportsResumeWhenAnApprovedJobCarriesAPauseMarker(t *testing.T) {
	marked := ok(strings.TrimSuffix(approvedQueuedJob, "}") + `,"work_session_paused":true}`)
	active := ok(strings.TrimSuffix(marked.body, "}") + `,"work_session":{"status":"active"}}`)
	paused := ok(strings.TrimSuffix(marked.body, "}") + `,"work_session":{"status":"paused"}}`)
	approved := ok(approvedQueuedJob)
	finished := ok(finishedJob)
	for _, tc := range []struct {
		name            string
		reads           []jobRead
		wantConditional int
		wantDefinite    int
	}{
		{name: "marker_on_first_read", reads: []jobRead{marked, marked, finished}, wantConditional: 1},
		{name: "marker_first_seen_while_waiting", reads: []jobRead{approved, marked, marked, finished}, wantConditional: 1},
		{name: "active_state_suppresses_the_marker", reads: []jobRead{active, active, finished}},
		{name: "paused_after_conditional", reads: []jobRead{marked, paused, paused, finished}, wantConditional: 1, wantDefinite: 1},
		{name: "missing_state_after_definite", reads: []jobRead{approved, paused, marked, finished}, wantDefinite: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler, reads := jobReadHandler(tc.reads...)

			stdout, stderr, exitCode, _ := runExecCommandInBubble(t, handler, "logs", utils.OutputFormatTable, "--wait", "--timeout", "200ms", logsWaitJobID)

			assert.Equal(t, 0, exitCode, "stderr: %s", stderr)
			assert.Equal(t, "hello\n", stdout)
			assert.Equal(t, int64(len(tc.reads)), reads.Load())
			assert.Equal(t, tc.wantConditional, strings.Count(stderr, conditionalResume), "stderr: %s", stderr)
			assert.Equal(t, tc.wantDefinite, strings.Count(stderr, resumeProgress), "stderr: %s", stderr)
		})
	}
}

func TestExecLogsWaitReportsARunPastTheExecTimeoutAsStillRunning(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "300ms")
	ts, _ := newJobServer(t, ok(runningJob))

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", logsWaitJobID)

	assert.Equal(t, utils.ExitCodeCommandRunning, exitCode)
	assert.Contains(t, stderr, "still running")
	assert.NotContains(t, stderr, "could not be read", "every read succeeded; the run is still going")
}

func TestExecLogsWaitExits6WhenTheHeldJobIsRejected(t *testing.T) {
	ts, _ := newJobServer(t, ok(heldJob), ok(`{"id":"`+logsWaitJobID+`","status":"rejected","rejection_gate":"approval"}`))

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", logsWaitJobID)

	assert.Equal(t, utils.ExitCodeNotApproved, exitCode)
	assert.Contains(t, stderr, "was rejected")
}

func TestExecLogsWaitExits4WhenTheTimeoutEndsWithTheJobStillHeld(t *testing.T) {
	for _, tc := range []struct {
		name       string
		then       string
		wantAction string
	}{
		{name: "still_awaiting_approval", then: heldJob, wantAction: "alpacon exec logs --wait " + logsWaitJobID},
		// A fresh --wait would read the error status as the command's own failure.
		{name: "still_in_the_transient_error", then: transientJob, wantAction: "alpacon exec logs " + logsWaitJobID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, reads := newJobServer(t, ok(heldJob), ok(tc.then))

			stdout, _, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatJSON, "--wait", "--timeout", "100ms", logsWaitJobID)

			assert.Equal(t, utils.ExitCodePendingApproval, exitCode)
			assert.Greater(t, reads.Load(), int64(1), "the hold is read again before the wait gives up")
			var got pendingApprovalSignal
			require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %s", stdout)
			assert.Equal(t, utils.PendingApprovalStatus, got.Status)
			require.NotEmpty(t, got.NextActions)
			assert.Equal(t, tc.wantAction, got.NextActions[0].Command)
		})
	}
}

func TestExecLogsWaitReportsAnApprovedJobThatHasNotStartedWithoutAnApprovalPrompt(t *testing.T) {
	ts, _ := newJobServer(t, ok(heldJob), ok(transientJob))

	stdout, _, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatJSON, "--wait", "--timeout", "100ms", logsWaitJobID)

	assert.Equal(t, utils.ExitCodePendingApproval, exitCode)
	var got struct {
		Message     string             `json:"message"`
		NextActions []utils.NextAction `json:"next_actions"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %s", stdout)
	assert.NotContains(t, got.Message, "Approval required")
	require.Len(t, got.NextActions, 1)
	assert.Equal(t, "alpacon exec logs "+logsWaitJobID, got.NextActions[0].Command)
}

func TestExecLogsReportsAnApprovedJobThatHasNotStartedAsOpen(t *testing.T) {
	pausedSession := `,"work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"paused"}}`
	for _, tc := range []struct {
		name       string
		job        string
		wantResume bool
	}{
		{name: "handoff", job: handoffJob},
		{name: "queued", job: approvedQueuedJob},
		{name: "scheduled", job: `{"id":"` + logsWaitJobID + `","status":"scheduled","verification_status":"approved"}`},
		{name: "queued_in_a_paused_session", job: strings.TrimSuffix(approvedQueuedJob, "}") + pausedSession, wantResume: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := newJobServer(t, ok(tc.job))

			stdout, _, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatJSON, logsWaitJobID)

			assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stdout: %s", stdout)
			var got struct {
				Message     string             `json:"message"`
				NextActions []utils.NextAction `json:"next_actions"`
			}
			require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %s", stdout)
			assert.Contains(t, got.Message, "was approved and has not started yet")
			require.NotEmpty(t, got.NextActions)
			assert.Equal(t, "alpacon exec logs --wait "+logsWaitJobID, got.NextActions[0].Command, "the server confirmed the approval, so a fresh --wait follows it")
			if tc.wantResume {
				require.Len(t, got.NextActions, 2)
				assert.Contains(t, got.NextActions[1].Description, "must use Resume on the paused work session")
			}
		})
	}
}

func TestExecLogsWaitNamesTheResumeStepForAnApprovedJobInAPausedSession(t *testing.T) {
	ts, _ := newJobServer(t, ok(heldJob), ok(`{"id":"`+logsWaitJobID+`","status":"error","work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"paused"}}`))

	stdout, _, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatJSON, "--wait", "--timeout", "100ms", logsWaitJobID)

	assert.Equal(t, utils.ExitCodePendingApproval, exitCode)
	var got pendingApprovalSignal
	require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %s", stdout)
	require.Len(t, got.NextActions, 2)
	assert.Equal(t, "alpacon exec logs "+logsWaitJobID, got.NextActions[0].Command)
	assert.Contains(t, got.NextActions[1].Description, "must use Resume on the paused work session")
}

func TestExecLogsWaitNamesTheJobAfterAWorkSessionRefusal(t *testing.T) {
	ts, _ := newJobServer(t, ok(heldJob), jobRead{code: http.StatusForbidden, body: `{"code":"work_session_required","source":"command","detail":"WorkSession required"}`})

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatJSON, "--wait", logsWaitJobID)

	assert.Equal(t, utils.ExitCodeWorkSessionDenied, exitCode)
	var got struct {
		NextActions []utils.NextAction `json:"next_actions"`
	}
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	require.NoError(t, json.Unmarshal([]byte(lines[len(lines)-1]), &got), "stderr: %s", stderr)
	require.NotEmpty(t, got.NextActions)
	assert.Equal(t, "alpacon exec logs --wait "+logsWaitJobID, got.NextActions[len(got.NextActions)-1].Command)
	for _, action := range got.NextActions[:len(got.NextActions)-1] {
		assert.Empty(t, action.Command, "the read sends no session, so no session or rerun command can change its answer")
	}
	assert.Contains(t, got.NextActions[0].Description, "creating or selecting one does not change its answer")
}

func TestExecLogsWaitPointsAtAPlainReadWhenTheTimeoutEndsOnAnApprovedJob(t *testing.T) {
	ts, _ := newJobServer(t, ok(heldJob), ok(handoffJob))

	stdout, _, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatJSON, "--wait", "--timeout", "100ms", logsWaitJobID)

	assert.Equal(t, utils.ExitCodePendingApproval, exitCode)
	var got pendingApprovalSignal
	require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %s", stdout)
	require.NotEmpty(t, got.NextActions)
	assert.Equal(t, "alpacon exec logs "+logsWaitJobID, got.NextActions[0].Command)
}

func TestExecLogsWaitNamesTheJobWhenTheRunOutlastsTheExecTimeout(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "300ms")
	ts, _ := newJobServer(t, ok(runningJob))

	stdout, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatJSON, "--wait", logsWaitJobID)

	assert.Equal(t, utils.ExitCodeCommandRunning, exitCode, "stderr: %s", stderr)
	assert.NotContains(t, stderr, "client_timeout")
	var got struct {
		Status      string             `json:"status"`
		CommandID   string             `json:"command_id"`
		Message     string             `json:"message"`
		NextActions []utils.NextAction `json:"next_actions"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &got))
	assert.Equal(t, "running", got.Status)
	assert.Equal(t, logsWaitJobID, got.CommandID)
	assert.Contains(t, got.Message, "still running")
	require.NotEmpty(t, got.NextActions)
	assert.Equal(t, "alpacon exec logs --wait "+logsWaitJobID, got.NextActions[len(got.NextActions)-1].Command)
}

func TestExecLogsWaitFollowsAVerifyingCommandInAnEndedSessionToItsResult(t *testing.T) {
	verifying := ok(`{"id":"` + logsWaitJobID + `","status":"verifying","work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"expired"}}`)
	ts, reads := newJobServer(t, verifying, verifying, ok(finishedJob))

	stdout, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", logsWaitJobID)

	assert.Equal(t, 0, exitCode, "stderr: %s", stderr)
	assert.Equal(t, "hello\n", stdout)
	assert.Equal(t, int64(3), reads.Load())
}

func TestExecLogsWaitReportsAnErrorStatusAfterVerificationAsAFailure(t *testing.T) {
	ts, reads := newJobServer(t, ok(`{"id":"`+logsWaitJobID+`","status":"verifying"}`), ok(transientJob))

	_, _, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", "--timeout", "3s", logsWaitJobID)

	assert.Equal(t, 1, exitCode)
	assert.Equal(t, int64(2), reads.Load())
}

func TestExecLogsWaitReportsAnApprovedJobWhoseSessionEndedAsOpen(t *testing.T) {
	ts, _ := newJobServer(t, ok(heldJob), ok(`{"id":"`+logsWaitJobID+`","status":"error","work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"expired"}}`))

	stdout, _, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatJSON, "--wait", "--timeout", "3s", logsWaitJobID)

	assert.Equal(t, utils.ExitCodePendingApproval, exitCode)
	var got pendingApprovalSignal
	require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %s", stdout)
	require.Len(t, got.NextActions, 2)
	assert.Equal(t, "alpacon exec logs "+logsWaitJobID, got.NextActions[0].Command)
	assert.Contains(t, got.NextActions[1].Description, "cannot run in its ended work session")
}

func TestExecLogsWaitStopsWhenTheSessionEndsDuringTheHold(t *testing.T) {
	ts, reads := newJobServer(t, ok(heldJob), ok(`{"id":"`+logsWaitJobID+`","status":"awaiting_approval","work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"expired"}}`))

	stdout, _, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatJSON, "--wait", "--timeout", "3s", logsWaitJobID)

	assert.Equal(t, utils.ExitCodePendingApproval, exitCode)
	assert.Equal(t, int64(2), reads.Load())
	var got pendingApprovalSignal
	require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %s", stdout)
	require.NotEmpty(t, got.NextActions)
	assert.Equal(t, "alpacon exec logs "+logsWaitJobID, got.NextActions[0].Command)
}

func TestExecLogsWaitReportsAHeldJobInAnEndedSessionAtOnce(t *testing.T) {
	ts, reads := newJobServer(t, ok(`{"id":"`+logsWaitJobID+`","status":"awaiting_approval","work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"expired"}}`))

	stdout, _, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatJSON, "--wait", logsWaitJobID)

	assert.Equal(t, utils.ExitCodePendingApproval, exitCode)
	assert.Equal(t, int64(1), reads.Load())
	var got pendingApprovalSignal
	require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %s", stdout)
	require.NotEmpty(t, got.NextActions)
	assert.Equal(t, "alpacon exec logs "+logsWaitJobID, got.NextActions[0].Command)
}

// Without a hold seen first, an error status may be the command's own failure, not the step after approval.
func TestExecLogsWaitReportsAnErrorStatusReadFirstWithoutWaiting(t *testing.T) {
	ts, reads := newJobServer(t, ok(transientJob))

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", logsWaitJobID)

	assert.Equal(t, 1, exitCode)
	assert.NotContains(t, stderr, "Waiting for")
	assert.Equal(t, int64(1), reads.Load())
}

// A failed read is not the command's outcome, and the command may still run.
func TestExecLogsWaitNamesTheJobWhenAReadFailsWhileWaiting(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failure  jobRead
		wantExit int
		wantText string
	}{
		{name: "not_found", failure: jobRead{code: http.StatusNotFound, body: `{"detail":"Not found."}`}, wantExit: 1, wantText: "command " + logsWaitJobID + " was submitted and not cancelled"},
		{name: "work_session_refusal", failure: jobRead{code: http.StatusForbidden, body: `{"code":"work_session_required","source":"command","detail":"WorkSession required"}`}, wantExit: utils.ExitCodeWorkSessionDenied, wantText: "WorkSession"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := newJobServer(t, ok(heldJob), tc.failure)

			_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", logsWaitJobID)

			assert.Equal(t, tc.wantExit, exitCode)
			assert.Contains(t, stderr, tc.wantText)
		})
	}
}

// A purpose demand is the caller's to answer, so waiting on it would only run out the timeout.
func TestExecLogsWaitDoesNotWaitOnAPurposeDemand(t *testing.T) {
	ts, reads := newJobServer(t, ok(`{"id":"`+logsWaitJobID+`","status":"awaiting_purpose"}`))

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", logsWaitJobID)

	assert.Equal(t, utils.ExitCodePurposeRequired, exitCode)
	assert.Contains(t, stderr, "alpacon exec purpose "+logsWaitJobID)
	assert.NotContains(t, stderr, "Waiting for")
	assert.Equal(t, int64(1), reads.Load())
}

func TestExecLogsWaitReturnsAFinishedJobWithoutPolling(t *testing.T) {
	ts, reads := newJobServer(t, ok(finishedJob))

	stdout, _, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", logsWaitJobID)

	assert.Equal(t, 0, exitCode)
	assert.Equal(t, "hello\n", stdout)
	assert.Equal(t, int64(1), reads.Load())
}

func TestExecLogsWaitRejectsABadTimeout(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "timeout_without_wait", args: []string{"--timeout", "1m"}, wantErr: "--timeout applies only with --wait"},
		{name: "zero_timeout", args: []string{"--wait", "--timeout", "0s"}, wantErr: "--timeout must be a positive duration"},
		{name: "negative_timeout", args: []string{"--wait", "--timeout", "-1m"}, wantErr: "--timeout must be a positive duration"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, reads := newJobServer(t, ok(heldJob))

			_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, append(tc.args, logsWaitJobID)...)

			assert.Equal(t, utils.ExitCodeUsageError, exitCode)
			assert.Contains(t, stderr, tc.wantErr)
			assert.Equal(t, int64(0), reads.Load(), "a rejected command line sends nothing")
		})
	}
}

func TestLogsWaitMessageNamesWhatHoldsTheCommand(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		details event.EventDetails
		want    string
	}{
		{name: "running", details: event.EventDetails{Status: "running"}, want: "Waiting for the command to finish..."},
		{name: "verifying", details: event.EventDetails{Status: "verifying"}, want: "Waiting for the command to be verified..."},
		{name: "approver", details: event.EventDetails{Status: "awaiting_approval"}, want: "Waiting for approval in the Alpacon web console..."},
		{name: "assignee", details: event.EventDetails{Status: "awaiting_approval", ApprovalLane: event.ApprovalLaneAssignee}, want: "Waiting for your confirmation in the Alpacon web console..."},
		{name: "paused_session", details: event.EventDetails{Status: "awaiting_approval", WorkSession: &event.CommandWorkSession{Status: "paused"}}, want: "Waiting for approval in the Alpacon web console; an authorized person must also use Resume on the paused work session..."},
		{name: "approved_in_a_paused_session", details: event.EventDetails{Status: "error", VerificationStatus: "approved", WorkSession: &event.CommandWorkSession{Status: "paused"}}, want: "Waiting for the approved command to start; an authorized person must also use Resume on the paused work session..."},
		{name: "hold_paused_its_session_with_no_session_state", details: event.EventDetails{Status: "awaiting_approval", WorkSessionPaused: true}, want: "Waiting for approval in the Alpacon web console; if the work session is still paused, an authorized person must also use Resume on it..."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, logsWaitMessage(tc.details, false, false))
		})
	}
}

func TestExecLogsWaitPrintsNoProgressLineForAnAgent(t *testing.T) {
	ts, _ := newJobServer(t, ok(heldJob), ok(finishedJob))
	t.Setenv("HOME", t.TempDir())
	writeExecCommandTestConfig(t, os.Getenv("HOME"), ts.URL)
	origTick := event.CommandPollTick
	t.Cleanup(func() { event.CommandPollTick = origTick })
	event.CommandPollTick = 10 * time.Millisecond
	ios, stdout, stderr := utils.TestIOStreams()
	ios.SetOutputDefaults("", true)
	require.NoError(t, ios.ResolveOutput("", false))
	root := NewExecCmd(testClientFactory(ts.URL), ios)
	root.SetArgs([]string{"logs", "--wait", logsWaitJobID})

	err := root.Execute()

	require.NoError(t, err)
	assert.Equal(t, "hello", strings.TrimSpace(stdout.String()))
	assert.Empty(t, stderr.String())
}

func TestExecLogsWaitReportsATimeoutDuringVerificationAgainstTheApprovalWait(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "2s") // a run wait started by mistake ends here rather than in 30 minutes
	ts, _ := newJobServer(t, ok(`{"id":"`+logsWaitJobID+`","status":"verifying"}`))

	stdout, _, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatJSON, "--wait", "--timeout", "100ms", logsWaitJobID)

	assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stdout: %s", stdout)
	var got struct {
		Message     string             `json:"message"`
		NextActions []utils.NextAction `json:"next_actions"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %s", stdout)
	assert.Contains(t, got.Message, "still being verified when --timeout ended")
	require.NotEmpty(t, got.NextActions)
	assert.Equal(t, "alpacon exec logs --wait "+logsWaitJobID, got.NextActions[0].Command)
}

// A server that sends no verification_status shows the hold only mid-wait, before the step after approval.
func TestExecLogsWaitKeepsAHoldFirstSeenWhileWaitingOpen(t *testing.T) {
	handler, reads := jobReadHandler(ok(`{"id":"`+logsWaitJobID+`","status":"verifying"}`), ok(heldJob), ok(transientJob))

	stdout, _, exitCode, _ := runExecCommandInBubble(t, handler, "logs", utils.OutputFormatJSON, "--wait", "--timeout", "300ms", logsWaitJobID)

	assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stdout: %s", stdout)
	assert.GreaterOrEqual(t, reads.Load(), int64(3))
	var got struct {
		Message     string             `json:"message"`
		NextActions []utils.NextAction `json:"next_actions"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %s", stdout)
	assert.Contains(t, got.Message, "was approved and has not started yet")
}

func TestExecLogsWaitNamesTheJobWhenTheFirstReadCarriesNoStatus(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "empty_object", body: `{}`},
		{name: "success_without_status", body: `{"id":"` + logsWaitJobID + `","success":true,"result":"hello"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, reads := newJobServer(t, ok(tc.body))

			stdout, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", logsWaitJobID)

			assert.Equal(t, 1, exitCode)
			assert.Empty(t, stdout)
			assert.Contains(t, stderr, "command "+logsWaitJobID+" was submitted and not cancelled")
			assert.Equal(t, int64(1), reads.Load())
		})
	}
}

// The approval the server confirmed is the hold evidence, so the error after it is the step before the run.
func TestExecLogsWaitFollowsAConfirmedApprovalThroughAPlainErrorToTheResult(t *testing.T) {
	ts, reads := newJobServer(t, ok(`{"id":"`+logsWaitJobID+`","status":"verifying"}`), ok(handoffJob), ok(transientJob), ok(finishedJob))

	stdout, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", logsWaitJobID)

	assert.Equal(t, 0, exitCode, "stderr: %s", stderr)
	assert.Equal(t, "hello\n", stdout)
	assert.Equal(t, int64(4), reads.Load())
}

func TestExecLogsWaitNamesTheJobWhenTheFirstReadFailsTransiently(t *testing.T) {
	ts, _ := newJobServer(t, jobRead{code: http.StatusServiceUnavailable, body: `{"detail":"unavailable"}`})

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", logsWaitJobID)

	assert.Equal(t, 1, exitCode)
	assert.Contains(t, stderr, "command "+logsWaitJobID+" was submitted and not cancelled")
	assert.Contains(t, stderr, "alpacon exec logs "+logsWaitJobID)
}

func TestExecLogsWaitKeepsTheSessionFieldsALaterReadLeavesOut(t *testing.T) {
	paused := ok(`{"id":"` + logsWaitJobID + `","status":"awaiting_approval","work_session_paused":true,"console_url":"https://example.com/console","work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"paused"}}`)
	ts, _ := newJobServer(t, paused, ok(transientJob))

	stdout, _, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatJSON, "--wait", "--timeout", "100ms", logsWaitJobID)

	assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stdout: %s", stdout)
	var got struct {
		Server      map[string]any     `json:"server"`
		NextActions []utils.NextAction `json:"next_actions"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %s", stdout)
	assert.Equal(t, map[string]any{
		"work_session_paused": true,
		"work_session_id":     "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47",
		"console_url":         "https://example.com/console",
	}, got.Server)
	require.Len(t, got.NextActions, 2)
	assert.Contains(t, got.NextActions[1].Description, "If the work session is still paused", "the last read does not say the session is still paused")
}

func TestExecLogsWaitKeepsTheSessionFieldsOfAHoldSeenWhileWaiting(t *testing.T) {
	paused := ok(`{"id":"` + logsWaitJobID + `","status":"awaiting_approval","work_session_paused":true,"console_url":"https://example.com/console","work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"paused"}}`)
	handler, reads := jobReadHandler(ok(`{"id":"`+logsWaitJobID+`","status":"verifying"}`), paused, ok(transientJob))

	stdout, _, exitCode, _ := runExecCommandInBubble(t, handler, "logs", utils.OutputFormatJSON, "--wait", "--timeout", "300ms", logsWaitJobID)

	assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stdout: %s", stdout)
	assert.GreaterOrEqual(t, reads.Load(), int64(3))
	var got struct {
		Server      map[string]any     `json:"server"`
		NextActions []utils.NextAction `json:"next_actions"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %s", stdout)
	assert.Equal(t, map[string]any{
		"work_session_paused": true,
		"work_session_id":     "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47",
		"console_url":         "https://example.com/console",
	}, got.Server)
	require.Len(t, got.NextActions, 2)
	assert.Contains(t, got.NextActions[1].Description, "If the work session is still paused", "the last read does not say the session is still paused")
}

func TestExecLogsWaitKeepsATopLevelSessionIDALaterReadLeavesOut(t *testing.T) {
	held := ok(`{"id":"` + logsWaitJobID + `","status":"awaiting_approval","work_session_id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47"}`)
	ts, _ := newJobServer(t, held, ok(transientJob))

	stdout, _, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatJSON, "--wait", "--timeout", "100ms", logsWaitJobID)

	assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stdout: %s", stdout)
	var got struct {
		Server map[string]any `json:"server"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %s", stdout)
	assert.Equal(t, map[string]any{"work_session_id": "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47"}, got.Server)
}

func TestExecLogsWaitTakesTheSessionStateFromTheLatestHoldRead(t *testing.T) {
	paused := ok(`{"id":"` + logsWaitJobID + `","status":"awaiting_approval","work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"paused"}}`)
	resumed := ok(`{"id":"` + logsWaitJobID + `","status":"awaiting_approval","work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"active"}}`)
	handler, reads := jobReadHandler(paused, resumed, ok(transientJob))

	stdout, _, exitCode, _ := runExecCommandInBubble(t, handler, "logs", utils.OutputFormatJSON, "--wait", "--timeout", "300ms", logsWaitJobID)

	assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stdout: %s", stdout)
	assert.GreaterOrEqual(t, reads.Load(), int64(3))
	var got pendingApprovalSignal
	require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %s", stdout)
	require.Len(t, got.NextActions, 1, "the session was resumed, so no Resume step")
	assert.Equal(t, "alpacon exec logs "+logsWaitJobID, got.NextActions[0].Command)
}

func TestExecLogsWaitFollowsADeliveryThatReturnsToTheApprovedHandoff(t *testing.T) {
	delivered := ok(`{"id":"` + logsWaitJobID + `","status":"delivered"}`)
	ts, reads := newJobServer(t, ok(heldJob), delivered, ok(handoffJob), ok(finishedJob))

	stdout, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", logsWaitJobID)

	assert.Equal(t, 0, exitCode, "stderr: %s", stderr)
	assert.Equal(t, "hello\n", stdout)
	assert.Equal(t, int64(4), reads.Load())
}

func TestExecLogsWaitWordsAWorkSessionRefusalAsARefusedRead(t *testing.T) {
	ts, _ := newJobServer(t, ok(heldJob), jobRead{code: http.StatusForbidden, body: `{"code":"work_session_required","source":"command","detail":"WorkSession required"}`})

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", logsWaitJobID)

	assert.Equal(t, utils.ExitCodeWorkSessionDenied, exitCode)
	assert.Contains(t, stderr, "refused to read this command")
	assert.Contains(t, stderr, "alpacon exec logs --wait "+logsWaitJobID)
	for _, unreachable := range []string{"active work session", "no WorkSession selected", "require an active, approved WorkSession"} {
		assert.NotContains(t, stderr, unreachable, "a session cannot change a read that sends none")
	}
}

func TestExecLogsWaitReportsARolledBackDeliveryInAnEndedSessionAtOnce(t *testing.T) {
	ended := `{"id":"` + logsWaitJobID + `","status":"error","verification_status":"approved","work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"expired"}}`
	ts, reads := newJobServer(t, ok(heldJob), ok(`{"id":"`+logsWaitJobID+`","status":"delivered"}`), ok(ended))

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", logsWaitJobID)

	assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stderr: %s", stderr)
	assert.Equal(t, int64(3), reads.Load(), "the ended session ends the wait on the read that shows it")
}

func TestExecLogsWaitReportsADeliveryRolledBackAfterTheRunAsNotStarted(t *testing.T) {
	// The error status names a command neither delivered nor scheduled, so after a run it is a rollback.
	ended := `{"id":"` + logsWaitJobID + `","status":"error","work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"expired"}}`
	ts, _ := newJobServer(t, ok(heldJob), ok(runningJob), ok(ended))

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", logsWaitJobID)

	assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stderr: %s", stderr)
	assert.Contains(t, stderr, "has not started yet")
}

func TestExecLogsWaitKeepsTheLaneAndSessionOfTheFirstHoldWhenLaterReadsLeaveThemOut(t *testing.T) {
	first := ok(`{"id":"` + logsWaitJobID + `","status":"awaiting_approval","approval_lane":"assignee","work_session_paused":true,"console_url":"https://example.com/console","work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"paused"}}`)
	ts, _ := newJobServer(t, first, ok(heldJob))

	stdout, _, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatJSON, "--wait", "--timeout", "300ms", logsWaitJobID)

	assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stdout: %s", stdout)
	var got struct {
		Message     string             `json:"message"`
		Server      map[string]any     `json:"server"`
		NextActions []utils.NextAction `json:"next_actions"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %s", stdout)
	assert.Contains(t, got.Message, "your own confirmation")
	assert.Equal(t, map[string]any{
		"work_session_paused": true,
		"work_session_id":     "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47",
		"console_url":         "https://example.com/console",
	}, got.Server)
	require.NotEmpty(t, got.NextActions)
	assert.Contains(t, got.NextActions[len(got.NextActions)-1].Description, "If the work session is still paused")
}

func TestExecLogsWaitDoesNotClaimTheHoldPausedASessionItOnlySawPaused(t *testing.T) {
	paused := ok(`{"id":"` + logsWaitJobID + `","status":"awaiting_approval","work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"paused"}}`)
	ts, _ := newJobServer(t, paused, ok(transientJob))

	stdout, _, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatJSON, "--wait", "--timeout", "300ms", logsWaitJobID)

	assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stdout: %s", stdout)
	var got struct {
		Server      map[string]any     `json:"server"`
		NextActions []utils.NextAction `json:"next_actions"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %s", stdout)
	assert.Equal(t, map[string]any{"work_session_id": "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47"}, got.Server, "work_session_paused says the hold paused it")
	require.Len(t, got.NextActions, 2)
	assert.Contains(t, got.NextActions[1].Description, "If the work session is still paused")
}

func TestExecLogsWaitBoundsAFirstReadThatNeverAnswers(t *testing.T) {
	release := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() { close(release); ts.Close() })
	start := time.Now()

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", "--timeout", "200ms", logsWaitJobID)

	assert.Less(t, time.Since(start), 2*time.Second)
	assert.Equal(t, utils.ExitCodeGeneralError, exitCode)
	assert.Contains(t, stderr, "alpacon exec logs "+logsWaitJobID)
}

// Serial: it shortens approvalLookupTimeout.
func TestExecLogsWaitReportsTheHoldWhenTheApprovalLookupNeverAnswers(t *testing.T) {
	var lookups atomic.Int32
	saved := approvalLookupTimeout
	approvalLookupTimeout = 100 * time.Millisecond
	t.Cleanup(func() { approvalLookupTimeout = saved })
	release := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/events/commands/"+logsWaitJobID+"/" {
			_, _ = w.Write([]byte(heldJob))
			return
		}
		lookups.Add(1)
		select { // the approval request lookup
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() { close(release); ts.Close() })
	start := time.Now()

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", "--timeout", "200ms", logsWaitJobID)

	assert.Less(t, time.Since(start), 2*time.Second)
	assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stderr: %s", stderr)
	assert.Positive(t, lookups.Load(), "the lookup must start and be cut off, not be skipped")
}

func TestExecLogsWaitFollowsADeliveryAnOlderServerRolledBackToItsResult(t *testing.T) {
	delivered := ok(`{"id":"` + logsWaitJobID + `","status":"delivered"}`)
	ts, reads := newJobServer(t, delivered, ok(transientJob), ok(finishedJob))

	stdout, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", logsWaitJobID)

	assert.Equal(t, 0, exitCode, "stderr: %s", stderr)
	assert.Equal(t, "hello\n", stdout)
	assert.Equal(t, int64(3), reads.Load())
}

func TestExecLogsWaitReportsARunDeadlineSpentOnARolledBackDeliveryAsARunTimeout(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "300ms")
	for _, tc := range []struct {
		name     string
		rollback string
	}{
		{name: "handoff", rollback: handoffJob},
		{name: "queued", rollback: approvedQueuedJob},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := newJobServer(t, ok(heldJob), ok(`{"id":"`+logsWaitJobID+`","status":"delivered"}`), ok(tc.rollback))

			_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", logsWaitJobID)

			assert.Equal(t, utils.ExitCodeGeneralError, exitCode, "stderr: %s", stderr)
			assert.Contains(t, stderr, "client_timeout")
			assert.Contains(t, stderr, "alpacon exec logs "+logsWaitJobID)
		})
	}
}

func TestExecLogsWaitReportsADeliveryRolledBackToQueuedInAnEndedSessionAtOnce(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "3s")
	queuedEnded := `{"id":"` + logsWaitJobID + `","status":"queued","work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"expired"}}`
	ts, reads := newJobServer(t, ok(heldJob), ok(`{"id":"`+logsWaitJobID+`","status":"delivered"}`), ok(queuedEnded))
	start := time.Now()

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", logsWaitJobID)

	assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stderr: %s", stderr)
	assert.Less(t, time.Since(start), 2*time.Second, "the ended session ends the wait on the read that shows it")
	assert.Equal(t, int64(3), reads.Load())
	assert.Contains(t, stderr, "ended work session")
}

func TestExecLogsWaitReportsAnApprovedQueuedJobInAnEndedSessionAtOnce(t *testing.T) {
	queuedEnded := ok(strings.TrimSuffix(approvedQueuedJob, "}") + `,"work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"expired"}}`)
	queuedEndedWithoutVerification := ok(strings.Replace(queuedEnded.body, `,"verification_status":"approved"`, "", 1))
	for _, tc := range []struct {
		name  string
		reads []jobRead
	}{
		{name: "first_read", reads: []jobRead{queuedEnded}},
		{name: "read_while_waiting", reads: []jobRead{ok(heldJob), queuedEnded}},
		{name: "ended_read_omits_verification_status", reads: []jobRead{ok(approvedQueuedJob), queuedEndedWithoutVerification}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, reads := newJobServer(t, tc.reads...)
			start := time.Now()

			_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", "--timeout", "5s", logsWaitJobID)

			assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stderr: %s", stderr)
			assert.Less(t, time.Since(start), 2*time.Second, "an approval cannot let a command run in an ended session")
			assert.Equal(t, int64(len(tc.reads)), reads.Load())
			assert.Contains(t, stderr, "was approved and has not started yet")
			assert.Contains(t, stderr, "ended work session")
		})
	}
}

func TestExecLogsWaitNamesTheJobWhenTheFirstReadIsRefused(t *testing.T) {
	ts, _ := newJobServer(t, jobRead{code: http.StatusForbidden, body: `{"code":"permission_denied","detail":"Forbidden"}`})

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", logsWaitJobID)

	assert.Equal(t, utils.ExitCodeGeneralError, exitCode)
	assert.Contains(t, stderr, "alpacon exec logs "+logsWaitJobID)
}

func TestExecLogsWaitCountsTheFirstReadAgainstTheTimeout(t *testing.T) {
	var reads atomic.Int64
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if reads.Add(1) == 1 {
			time.Sleep(500 * time.Millisecond) // on the bubble's clock
		}
		_, _ = w.Write([]byte(heldJob))
	})

	_, stderr, exitCode, elapsed := runExecCommandInBubble(t, handler, "logs", utils.OutputFormatTable, "--wait", "--timeout", "600ms", logsWaitJobID)

	assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stderr: %s", stderr)
	assert.Equal(t, 600*time.Millisecond, elapsed, "the wait gets what the first read left of --timeout, not all of it")
}

func TestExecLogsWaitReportsAnEndedSessionWithoutTheApprovalLookup(t *testing.T) {
	release := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/events/commands/"+logsWaitJobID+"/" {
			_, _ = w.Write([]byte(`{"id":"` + logsWaitJobID + `","status":"awaiting_approval","work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"expired"}}`))
			return
		}
		select { // the approval request lookup
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() { close(release); ts.Close() })
	start := time.Now()

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", logsWaitJobID)

	assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stderr: %s", stderr)
	assert.Less(t, time.Since(start), 2*time.Second, "an ended session is reported at once")
	assert.NotContains(t, stderr, approverBannerTitle, "an approval cannot let a command run in an ended session")
}

func TestExecLogsWaitReportsADeliveryRolledBackInAnEndedSessionAsHeld(t *testing.T) {
	ended := `{"id":"` + logsWaitJobID + `","status":"error","work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"expired"}}`
	ts, _ := newJobServer(t, ok(`{"id":"`+logsWaitJobID+`","status":"delivered"}`), ok(ended))

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", logsWaitJobID)

	assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stderr: %s", stderr)
	assert.Contains(t, stderr, "alpacon exec logs "+logsWaitJobID)
}

func TestExecLogsWaitShowsTheApprovalBannerOnceWhenTheWaitStarts(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reads []jobRead
		code  int
	}{
		{name: "approved_while_waiting", reads: []jobRead{ok(heldJob), ok(finishedJob)}, code: 0},
		{name: "still_held_at_the_timeout", reads: []jobRead{ok(heldJob)}, code: utils.ExitCodePendingApproval},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := newJobServer(t, tc.reads...)

			_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", "--timeout", "300ms", logsWaitJobID)

			assert.Equal(t, tc.code, exitCode, "stderr: %s", stderr)
			assert.Equal(t, 1, strings.Count(stderr, approverBannerTitle), "stderr: %s", stderr)
		})
	}
}

func TestExecLogsWaitNamesTheJobWhenTheDeadlineReadFailsTransiently(t *testing.T) {
	ts, _ := newJobServer(t, ok(heldJob), jobRead{code: http.StatusServiceUnavailable, body: `{"detail":"unavailable"}`})

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", "--timeout", "100ms", logsWaitJobID)

	assert.Equal(t, utils.ExitCodeGeneralError, exitCode, "stderr: %s", stderr)
	assert.Contains(t, stderr, "command "+logsWaitJobID+" was submitted and not cancelled")
	assert.Contains(t, stderr, "alpacon exec logs "+logsWaitJobID)
}

func TestExecLogsWaitReportsARollbackAsHeldWhenAnEarlierReadNamedTheEndedSession(t *testing.T) {
	deliveredEnded := ok(`{"id":"` + logsWaitJobID + `","status":"delivered","work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"expired"}}`)
	for _, tc := range []struct {
		name  string
		reads []jobRead
	}{
		{name: "first_read", reads: []jobRead{deliveredEnded, ok(handoffJob)}},
		{name: "read_while_waiting", reads: []jobRead{ok(heldJob), deliveredEnded, ok(handoffJob)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ALPACON_EXEC_TIMEOUT", "3s")
			ts, reads := newJobServer(t, tc.reads...)

			_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", logsWaitJobID)

			assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stderr: %s", stderr)
			assert.Equal(t, int64(len(tc.reads)), reads.Load(), "the rollback in the ended session ends the wait on the read that shows it")
			assert.Contains(t, stderr, "alpacon exec logs "+logsWaitJobID)
		})
	}
}

func TestExecLogsWaitCountsTheFirstReadAgainstTheRunDeadline(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "800ms")
	var reads atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if reads.Add(1) == 1 {
			time.Sleep(600 * time.Millisecond)
		}
		_, _ = w.Write([]byte(runningJob))
	}))
	t.Cleanup(ts.Close)
	start := time.Now()

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", logsWaitJobID)

	assert.Equal(t, utils.ExitCodeCommandRunning, exitCode, "stderr: %s", stderr)
	assert.Contains(t, stderr, "still running")
	assert.Less(t, time.Since(start), 1200*time.Millisecond, "the run wait gets what the first read left of ALPACON_EXEC_TIMEOUT")
}

// The server reads a job queued or scheduled before dispatch starts its verification, so a hold can still follow.
func TestExecLogsWaitKeepsTheApprovalWaitOpenForAJobNotYetDispatched(t *testing.T) {
	verifying := ok(`{"id":"` + logsWaitJobID + `","status":"verifying"}`)
	for _, status := range []string{"queued", "scheduled"} {
		t.Run(status, func(t *testing.T) {
			ts, reads := newJobServer(t, ok(`{"id":"`+logsWaitJobID+`","status":"`+status+`"}`), verifying, ok(heldJob), ok(heldJob), ok(finishedJob))

			stdout, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", "--timeout", "10s", logsWaitJobID)

			assert.Equal(t, 0, exitCode, "stderr: %s", stderr)
			assert.Equal(t, "hello\n", stdout)
			assert.Equal(t, int64(5), reads.Load(), "the hold after dispatch is waited on, not reported")
		})
	}
}

func TestExecLogsWaitReportsATimeoutBeforeDispatchAgainstTheApprovalWait(t *testing.T) {
	for _, tc := range []struct {
		name         string
		reads        []jobRead
		wantMessage  string
		wantInOutput string // carried only by the last read, so the report must come from it
	}{
		{name: "queued_before_verification", reads: []jobRead{ok(`{"id":"` + logsWaitJobID + `","status":"queued","verification_status":"skipped"}`)}, wantMessage: "had not been dispatched when --timeout ended; it has not run."},
		{name: "queued_after_approval", reads: []jobRead{ok(heldJob), ok(approvedQueuedJob)}, wantMessage: "was approved and has not started yet"},
		{name: "queued_without_verification_status_after_approval", reads: []jobRead{ok(`{"id":"` + logsWaitJobID + `","status":"verifying"}`), ok(handoffJob), ok(`{"id":"` + logsWaitJobID + `","status":"queued","work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"active"}}`)}, wantMessage: "was approved and has not started yet", wantInOutput: "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ALPACON_EXEC_TIMEOUT", "3s") // a run wait started by mistake ends here, as a client timeout
			handler, reads := jobReadHandler(tc.reads...)

			stdout, _, exitCode, elapsed := runExecCommandInBubble(t, handler, "logs", utils.OutputFormatJSON, "--wait", "--timeout", "200ms", logsWaitJobID)

			assert.Equal(t, 200*time.Millisecond, elapsed, "--timeout ends a wait before dispatch")
			assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stdout: %s", stdout)
			var got struct {
				Message string `json:"message"`
			}
			require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %s", stdout)
			assert.Contains(t, got.Message, tc.wantMessage)
			assert.NotContains(t, stdout, `"verification_status"`)
			assert.GreaterOrEqual(t, reads.Load(), int64(len(tc.reads)), "the report comes from the last scripted read")
			assert.Contains(t, stdout, tc.wantInOutput)
		})
	}
}

func TestExecLogsWaitNamesTheJobWhenTheRunDeadlineReadFails(t *testing.T) {
	for _, tc := range []struct {
		name string
		then func(w http.ResponseWriter)
	}{
		{name: "transient_failure", then: func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"detail":"unavailable"}`))
		}},
		{name: "unanswered", then: func(w http.ResponseWriter) {
			time.Sleep(1500 * time.Millisecond) // past the one-second bound on the deadline read
			_, _ = w.Write([]byte(runningJob))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ALPACON_EXEC_TIMEOUT", "300ms")
			start := time.Now() // the CLI's deadline counts from a later instant, so it falls past the failures' start
			var reads atomic.Int64
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if reads.Add(1) == 1 || time.Since(start) < 200*time.Millisecond { // the first read, and any before the deadline, succeed
					_, _ = w.Write([]byte(runningJob))
					return
				}
				tc.then(w)
			}))
			t.Cleanup(ts.Close)

			_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", logsWaitJobID)

			assert.Equal(t, utils.ExitCodeGeneralError, exitCode, "stderr: %s", stderr)
			assert.Contains(t, stderr, "command "+logsWaitJobID+" was submitted and not cancelled")
			assert.NotContains(t, stderr, "client_timeout", "the read failed, so nothing says the run outlasted the wait")
		})
	}
}

func TestExecLogsWaitShowsTheApprovalBannerWhenAHoldFirstAppearsWhileWaiting(t *testing.T) {
	verifying := ok(`{"id":"` + logsWaitJobID + `","status":"verifying"}`)
	for _, tc := range []struct {
		name          string
		hold          string
		code          int
		wantApprover  int
		wantAssignees int
		wantPaused    int
		wantProgress  string // printed only while the wait goes on, so it shows the hold was announced then
	}{
		{name: "approved_after_the_hold", hold: heldJob, code: 0, wantApprover: 1, wantProgress: "Waiting for approval in the Alpacon web console..."},
		{name: "assignee_lane", hold: `{"id":"` + logsWaitJobID + `","status":"awaiting_approval","approval_lane":"assignee"}`, code: 0, wantAssignees: 1, wantProgress: "Waiting for your confirmation in the Alpacon web console..."},
		{name: "hold_pauses_the_session", hold: `{"id":"` + logsWaitJobID + `","status":"awaiting_approval","work_session_paused":true,"work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"paused"}}`, code: 0, wantApprover: 1, wantPaused: 1, wantProgress: "an authorized person must also use Resume on the paused work session"},
		{name: "paused_without_the_trigger", hold: `{"id":"` + logsWaitJobID + `","status":"awaiting_approval","work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"paused"}}`, code: 0, wantApprover: 1, wantProgress: "an authorized person must also use Resume on the paused work session"},
		{name: "earlier_pause_with_an_active_session", hold: `{"id":"` + logsWaitJobID + `","status":"awaiting_approval","work_session_paused":true,"work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"active"}}`, code: 0, wantApprover: 1, wantProgress: "Waiting for approval in the Alpacon web console..."},
		{name: "ended_session", hold: `{"id":"` + logsWaitJobID + `","status":"awaiting_approval","work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"expired"}}`, code: utils.ExitCodePendingApproval},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := newJobServer(t, verifying, ok(tc.hold), ok(tc.hold), ok(finishedJob))

			_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", "--timeout", "10s", logsWaitJobID)

			assert.Equal(t, tc.code, exitCode, "stderr: %s", stderr)
			assert.Equal(t, tc.wantApprover, strings.Count(stderr, approverBannerTitle), "stderr: %s", stderr)
			assert.Equal(t, tc.wantAssignees, strings.Count(stderr, assigneeBannerTitle), "stderr: %s", stderr)
			assert.Equal(t, tc.wantPaused, strings.Count(stderr, "==== ALPACON: SESSION PAUSED ===="), "stderr: %s", stderr)
			assert.NotContains(t, stderr, "critical denial") // the command is held, not denied
			if tc.wantProgress != "" {
				assert.Contains(t, stderr, tc.wantProgress)
			}
		})
	}
}

func TestExecLogsWaitKeepsTheRunDeadlineWhenAnApprovedDeliveryRollsBackToAPausedQueue(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "300ms")
	ts, _ := newJobServer(t,
		ok(`{"id":"`+logsWaitJobID+`","status":"delivered","verification_status":"approved","work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"active"}}`),
		ok(`{"id":"`+logsWaitJobID+`","status":"queued","work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"paused"}}`))
	start := time.Now()

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", "--timeout", "10s", logsWaitJobID)

	assert.Equal(t, utils.ExitCodeGeneralError, exitCode, "stderr: %s", stderr)
	assert.Contains(t, stderr, "[client_timeout]")
	assert.Equal(t, 1, strings.Count(stderr, "an authorized person must also use Resume on the paused work session"), "stderr: %s", stderr)
	assert.Less(t, time.Since(start), 3*time.Second, "the rollback keeps ALPACON_EXEC_TIMEOUT, not --timeout")
}

func TestExecLogsWaitNamesTheResumeStepOncePerKindOfPause(t *testing.T) {
	const pausedHold = "Waiting for approval in the Alpacon web console; an authorized person must also use Resume on the paused work session..."
	const conditionalHold = "Waiting for approval in the Alpacon web console; if the work session is still paused, an authorized person must also use Resume on it..."
	markedHold := ok(strings.TrimSuffix(heldJob, "}") + `,"work_session_paused":true}`)
	activeHold := ok(strings.TrimSuffix(heldJob, "}") + `,"work_session":{"status":"active"}}`)
	pausedHoldRead := ok(strings.TrimSuffix(heldJob, "}") + `,"work_session":{"status":"paused"}}`)
	pausedApproved := ok(strings.TrimSuffix(approvedQueuedJob, "}") + `,"work_session":{"status":"paused"}}`)
	for _, tc := range []struct {
		name  string
		reads []jobRead
		want  map[string]int
	}{
		{name: "pause_first_seen_during_the_hold", reads: []jobRead{activeHold, pausedHoldRead, pausedHoldRead, ok(finishedJob)}, want: map[string]int{pausedHold: 1}},
		{name: "definite_pause_after_a_conditional_hold", reads: []jobRead{markedHold, activeHold, pausedApproved, pausedApproved, ok(finishedJob)}, want: map[string]int{conditionalHold: 1, resumeProgress: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler, _ := jobReadHandler(tc.reads...)

			stdout, stderr, exitCode, _ := runExecCommandInBubble(t, handler, "logs", utils.OutputFormatTable, "--wait", "--timeout", "10s", logsWaitJobID)

			assert.Equal(t, 0, exitCode, "stderr: %s", stderr)
			assert.Equal(t, "hello\n", stdout)
			for line, n := range tc.want {
				assert.Equal(t, n, strings.Count(stderr, line), "stderr: %s", stderr)
			}
		})
	}
}

func TestExecLogsWaitDoesNotCallARolledBackDeliveryApprovedWithoutAHold(t *testing.T) {
	handler, _ := jobReadHandler(
		ok(`{"id":"`+logsWaitJobID+`","status":"delivered","work_session":{"status":"active"}}`),
		ok(`{"id":"`+logsWaitJobID+`","status":"queued","work_session":{"status":"expired"}}`))

	stdout, _, exitCode, _ := runExecCommandInBubble(t, handler, "logs", utils.OutputFormatJSON, "--wait", "--timeout", "10s", logsWaitJobID)

	assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stdout: %s", stdout)
	assert.Contains(t, stdout, "has not started yet")
	assert.NotContains(t, stdout, "was approved")
}

func TestExecLogsWaitNamesResumeOnceAcrossARolledBackDeliveryAndItsApproval(t *testing.T) {
	pausedQueue := ok(`{"id":"` + logsWaitJobID + `","status":"queued","work_session":{"status":"paused"}}`)
	pausedApproved := ok(strings.TrimSuffix(approvedQueuedJob, "}") + `,"work_session":{"status":"paused"}}`)
	handler, _ := jobReadHandler(ok(`{"id":"`+logsWaitJobID+`","status":"delivered"}`), pausedQueue, pausedApproved, pausedApproved, ok(finishedJob))

	stdout, stderr, exitCode, _ := runExecCommandInBubble(t, handler, "logs", utils.OutputFormatTable, "--wait", "--timeout", "10s", logsWaitJobID)

	assert.Equal(t, 0, exitCode, "stderr: %s", stderr)
	assert.Equal(t, "hello\n", stdout)
	assert.Equal(t, 1, strings.Count(stderr, "an authorized person must also use Resume on the paused work session"), "stderr: %s", stderr)
	assert.Contains(t, stderr, "Waiting for the command to be dispatched; an authorized person must also use Resume on the paused work session...")
}

func TestExecLogsWaitDoesNotCallAJobApprovedWhenTheLastReadSaysOtherwise(t *testing.T) {
	handler, _ := jobReadHandler(ok(heldJob), ok(`{"id":"`+logsWaitJobID+`","status":"delivered"}`),
		ok(`{"id":"`+logsWaitJobID+`","status":"queued","verification_status":"skipped","work_session":{"status":"expired"}}`))

	stdout, _, exitCode, _ := runExecCommandInBubble(t, handler, "logs", utils.OutputFormatJSON, "--wait", "--timeout", "10s", logsWaitJobID)

	assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stdout: %s", stdout)
	assert.Contains(t, stdout, "has not started yet")
	assert.NotContains(t, stdout, "was approved")
}

func TestExecLogsWaitTakesApprovalEvidenceOnlyFromAnUnqualifiedRead(t *testing.T) {
	skippedDelivery := ok(`{"id":"` + logsWaitJobID + `","status":"delivered","verification_status":"skipped"}`)
	pausedQueue := ok(`{"id":"` + logsWaitJobID + `","status":"queued","work_session":{"status":"paused"}}`)
	handler, _ := jobReadHandler(ok(heldJob), skippedDelivery, pausedQueue, pausedQueue, ok(finishedJob))

	stdout, stderr, exitCode, _ := runExecCommandInBubble(t, handler, "logs", utils.OutputFormatTable, "--wait", "--timeout", "10s", logsWaitJobID)

	assert.Equal(t, 0, exitCode, "stderr: %s", stderr)
	assert.Equal(t, "hello\n", stdout)
	assert.NotContains(t, stderr, "approved command")
}

func TestExecLogsWaitEndsAtOnceWhenAQueueAfterAHoldShowsAnEndedSession(t *testing.T) {
	handler, reads := jobReadHandler(ok(heldJob), ok(`{"id":"`+logsWaitJobID+`","status":"queued","work_session":{"status":"expired"}}`))

	stdout, _, exitCode, elapsed := runExecCommandInBubble(t, handler, "logs", utils.OutputFormatJSON, "--wait", "--timeout", "10s", logsWaitJobID)

	assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stdout: %s", stdout)
	assert.Less(t, elapsed, 10*time.Second, "the ended session ends the wait, not --timeout")
	assert.Equal(t, int64(2), reads.Load())
	assert.Contains(t, stdout, "ended work session")
}

func TestExecLogsWaitKeepsTheResumeStepInAnAgentsRunTimeout(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "300ms")
	origFormat := utils.OutputFormat
	utils.Stdio.SetOutputDefaults("", true)
	t.Cleanup(func() { utils.Stdio.SetOutputDefaults("", false); utils.OutputFormat = origFormat })
	handler, _ := jobReadHandler(ok(heldJob), ok(`{"id":"`+logsWaitJobID+`","status":"delivered"}`),
		ok(`{"id":"`+logsWaitJobID+`","status":"queued","work_session":{"status":"paused"}}`))

	_, stderr, exitCode, _ := runExecCommandInBubble(t, handler, "logs", utils.OutputFormatJSON, "--wait", "--timeout", "200ms", logsWaitJobID)

	assert.Equal(t, utils.ExitCodeGeneralError, exitCode, "stderr: %s", stderr)
	assert.Contains(t, stderr, "[client_timeout]")
	assert.Contains(t, stderr, "alpacon exec logs "+logsWaitJobID)
	assert.Contains(t, stderr, "An authorized person must use Resume on the paused work session")
}

func TestExecLogsWaitReportsAnEndedSessionWithoutApprovalEvidenceNeutrally(t *testing.T) {
	for _, final := range []string{"queued", "error"} {
		t.Run(final, func(t *testing.T) {
			handler, _ := jobReadHandler(ok(heldJob),
				ok(`{"id":"`+logsWaitJobID+`","status":"delivered","verification_status":"skipped"}`),
				ok(`{"id":"`+logsWaitJobID+`","status":"`+final+`","work_session":{"status":"expired"}}`))

			stdout, _, exitCode, _ := runExecCommandInBubble(t, handler, "logs", utils.OutputFormatJSON, "--wait", "--timeout", "10s", logsWaitJobID)

			assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stdout: %s", stdout)
			assert.Contains(t, stdout, "has not started yet")
			assert.Contains(t, stdout, "ended work session")
			assert.NotContains(t, stdout, "was approved")
		})
	}
}

func TestExecLogsWaitKeepsAPauseReportedOnlyDuringVerification(t *testing.T) {
	tests := []struct {
		name            string
		approvalRead    string
		wantConditional bool
	}{
		{name: "hold_omits_the_session", approvalRead: heldJob, wantConditional: true},
		{name: "hold_reports_an_active_session", approvalRead: `{"id":"` + logsWaitJobID + `","status":"awaiting_approval","work_session":{"status":"active"}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler, _ := jobReadHandler(ok(`{"id":"`+logsWaitJobID+`","status":"queued"}`),
				ok(`{"id":"`+logsWaitJobID+`","status":"verifying","work_session":{"status":"paused"}}`),
				ok(tt.approvalRead), ok(heldJob))

			stdout, _, exitCode, _ := runExecCommandInBubble(t, handler, "logs", utils.OutputFormatJSON, "--wait", "--timeout", "200ms", logsWaitJobID)

			assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stdout: %s", stdout)
			if tt.wantConditional {
				assert.Contains(t, stdout, "If the work session is still paused")
				assert.NotContains(t, stdout, `"work_session_paused": true`)
			} else {
				assert.NotContains(t, stdout, "Resume")
			}
		})
	}
}

func TestExecLogsWaitShowsAPauseReportedDuringVerificationWhileItWaits(t *testing.T) {
	tests := []struct {
		name            string
		approvalRead    string
		wantConditional int
	}{
		{name: "hold_omits_the_session", approvalRead: heldJob}, // the verifying read already named Resume for this pause
		{name: "hold_reports_an_active_session", approvalRead: `{"id":"` + logsWaitJobID + `","status":"awaiting_approval","work_session":{"status":"active"}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler, _ := jobReadHandler(ok(`{"id":"`+logsWaitJobID+`","status":"queued"}`),
				ok(`{"id":"`+logsWaitJobID+`","status":"verifying","work_session":{"status":"paused"}}`),
				ok(tt.approvalRead), ok(heldJob), ok(finishedJob))

			_, stderr, exitCode, _ := runExecCommandInBubble(t, handler, "logs", utils.OutputFormatTable, "--wait", "--timeout", "10s", logsWaitJobID)

			assert.Equal(t, 0, exitCode, "stderr: %s", stderr)
			assert.Equal(t, 1, strings.Count(stderr, "Waiting for the command to be verified; an authorized person must also use Resume on the paused work session"), "stderr: %s", stderr)
			assert.Equal(t, tt.wantConditional, strings.Count(stderr, "if the work session is still paused"), "stderr: %s", stderr)
		})
	}
}

func TestExecLogsSignalsTheSessionPauseOfAHeldCommandWithoutWait(t *testing.T) {
	ts, _ := newJobServer(t, ok(`{"id":"`+logsWaitJobID+`","status":"awaiting_approval","work_session_paused":true,"work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"paused"}}`))

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, logsWaitJobID)

	assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stderr: %s", stderr)
	assert.Equal(t, 1, strings.Count(stderr, approverBannerTitle), "stderr: %s", stderr)
	assert.Equal(t, 1, strings.Count(stderr, "==== ALPACON: SESSION PAUSED ===="), "stderr: %s", stderr)
}

func TestExecLogsSignalsTheSessionPauseOfAnApprovedCommandAwaitingDelivery(t *testing.T) {
	approvedPaused := ok(`{"id":"` + logsWaitJobID + `","status":"queued","verification_status":"approved","work_session_paused":true,"work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"paused"}}`)
	tests := []struct {
		name     string
		reads    []jobRead
		args     []string
		wantCode int
	}{
		{name: "without_wait", reads: []jobRead{approvedPaused}, args: []string{logsWaitJobID}, wantCode: utils.ExitCodePendingApproval},
		{name: "with_wait", reads: []jobRead{approvedPaused, approvedPaused, ok(finishedJob)}, args: []string{"--wait", "--timeout", "10s", logsWaitJobID}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts, _ := newJobServer(t, tt.reads...)

			_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, tt.args...)

			assert.Equal(t, tt.wantCode, exitCode, "stderr: %s", stderr)
			assert.Equal(t, 1, strings.Count(stderr, "==== ALPACON: SESSION PAUSED ===="), "stderr: %s", stderr)
			assert.Contains(t, stderr, "use Resume on it in the Alpacon web console")
			assert.NotContains(t, stderr, "critical denial")
		})
	}
}

func TestExecLogsWaitNamesResumeForADeliveryRolledBackIntoAPausedSession(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "300ms")
	origFormat := utils.OutputFormat
	utils.Stdio.SetOutputDefaults("", true)
	t.Cleanup(func() { utils.Stdio.SetOutputDefaults("", false); utils.OutputFormat = origFormat })
	handler, _ := jobReadHandler(ok(`{"id":"`+logsWaitJobID+`","status":"delivered"}`),
		ok(`{"id":"`+logsWaitJobID+`","status":"queued","work_session":{"status":"paused"}}`))

	_, stderr, exitCode, _ := runExecCommandInBubble(t, handler, "logs", utils.OutputFormatJSON, "--wait", "--timeout", "10s", logsWaitJobID)

	assert.Equal(t, utils.ExitCodeGeneralError, exitCode, "stderr: %s", stderr)
	assert.Contains(t, stderr, "[client_timeout]")
	assert.Contains(t, stderr, "An authorized person must use Resume on the paused work session")
	assert.NotContains(t, stderr, "was approved")
}

func TestExecLogsWaitShowsResumeWhileADeliveryRolledBackIntoAPausedSessionWaits(t *testing.T) {
	ts, _ := newJobServer(t, ok(`{"id":"`+logsWaitJobID+`","status":"delivered"}`),
		ok(`{"id":"`+logsWaitJobID+`","status":"queued","work_session":{"status":"paused"}}`),
		ok(`{"id":"`+logsWaitJobID+`","status":"queued","work_session":{"status":"paused"}}`), ok(finishedJob))

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", "--timeout", "10s", logsWaitJobID)

	assert.Equal(t, 0, exitCode, "stderr: %s", stderr)
	assert.Equal(t, 1, strings.Count(stderr, "an authorized person must also use Resume on the paused work session"), "stderr: %s", stderr)
}

func TestExecLogsWaitWarnsOnceAboutAnInvalidExecTimeout(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "not-a-duration")
	ts, _ := newJobServer(t, ok(`{"id":"`+logsWaitJobID+`","status":"running"}`), ok(finishedJob))

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", "--timeout", "10s", logsWaitJobID)

	assert.Equal(t, 0, exitCode, "stderr: %s", stderr)
	assert.Equal(t, 1, strings.Count(stderr, "ALPACON_EXEC_TIMEOUT="), "stderr: %s", stderr)
}

func TestExecLogsWaitDoesNotSignalAPauseWhoseSessionWasLastSeenActive(t *testing.T) {
	ts, _ := newJobServer(t,
		ok(`{"id":"`+logsWaitJobID+`","status":"awaiting_approval","work_session_paused":true,"work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"active"}}`),
		ok(approvedQueuedJob), ok(approvedQueuedJob), ok(finishedJob))

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", "--timeout", "10s", logsWaitJobID)

	assert.Equal(t, 0, exitCode, "stderr: %s", stderr)
	assert.Equal(t, 1, strings.Count(stderr, approverBannerTitle), "stderr: %s", stderr)
	assert.Equal(t, 0, strings.Count(stderr, "==== ALPACON: SESSION PAUSED ===="), "stderr: %s", stderr)
}

func TestExecLogsWaitNamesAConditionalResumeWhenARolledBackDeliveryLosesItsSessionState(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "300ms")
	origFormat := utils.OutputFormat
	utils.Stdio.SetOutputDefaults("", true)
	t.Cleanup(func() { utils.Stdio.SetOutputDefaults("", false); utils.OutputFormat = origFormat })
	handler, _ := jobReadHandler(ok(`{"id":"`+logsWaitJobID+`","status":"delivered"}`),
		ok(`{"id":"`+logsWaitJobID+`","status":"queued","work_session":{"status":"paused"}}`),
		ok(`{"id":"`+logsWaitJobID+`","status":"queued"}`))

	_, stderr, exitCode, _ := runExecCommandInBubble(t, handler, "logs", utils.OutputFormatJSON, "--wait", "--timeout", "10s", logsWaitJobID)

	assert.Equal(t, utils.ExitCodeGeneralError, exitCode, "stderr: %s", stderr)
	assert.Contains(t, stderr, "[client_timeout]")
	assert.Contains(t, stderr, "If the work session is still paused")
	assert.NotContains(t, stderr, "was approved")
}

func TestExecLogsWaitWarnsOnceAboutAnInvalidExecTimeoutWhenDeliveryComesAtTheApprovalDeadline(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "not-a-duration")
	handler, _ := jobReadHandler(ok(heldJob), ok(heldJob), ok(heldJob), ok(`{"id":"`+logsWaitJobID+`","status":"delivered"}`), ok(finishedJob))

	_, stderr, exitCode, _ := runExecCommandInBubble(t, handler, "logs", utils.OutputFormatTable, "--wait", "--timeout", "25ms", logsWaitJobID)

	assert.Equal(t, 0, exitCode, "stderr: %s", stderr)
	assert.Equal(t, 1, strings.Count(stderr, "ALPACON_EXEC_TIMEOUT="), "stderr: %s", stderr)
}

func TestExecLogsWaitSignalsAPauseOnceWhenThePausingHoldIsRejected(t *testing.T) {
	for _, format := range []string{utils.OutputFormatTable, utils.OutputFormatJSON} {
		t.Run(format, func(t *testing.T) {
			ts, _ := newJobServer(t,
				ok(`{"id":"`+logsWaitJobID+`","status":"awaiting_approval","work_session_paused":true,"work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"paused"}}`),
				ok(`{"id":"`+logsWaitJobID+`","status":"rejected","rejection_cause":"approval_rejected","rejection_gate":"approval"}`))

			stdout, stderr, exitCode := runExecLogsHelper(t, ts.URL, format, "--wait", "--timeout", "10s", logsWaitJobID)

			assert.Equal(t, utils.ExitCodeNotApproved, exitCode, "stderr: %s", stderr)
			if format == utils.OutputFormatJSON { // JSON carries no banners; the envelope keeps the marker
				assert.Contains(t, stdout+stderr, `"work_session_paused":true`)
			} else {
				assert.Equal(t, 1, strings.Count(stderr, "==== ALPACON: SESSION PAUSED ===="), "stderr: %s", stderr)
			}
		})
	}
}

func TestExecLogsWaitDoesNotSignalAPauseFromAMarkerALaterReadOnlyCarriedForward(t *testing.T) {
	ts, _ := newJobServer(t,
		ok(`{"id":"`+logsWaitJobID+`","status":"awaiting_approval","work_session_paused":true,"work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"active"}}`),
		ok(`{"id":"`+logsWaitJobID+`","status":"queued","verification_status":"approved","work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"paused"}}`),
		ok(finishedJob))

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", "--timeout", "10s", logsWaitJobID)

	assert.Equal(t, 0, exitCode, "stderr: %s", stderr)
	assert.Equal(t, 0, strings.Count(stderr, "==== ALPACON: SESSION PAUSED ===="), "stderr: %s", stderr)
	assert.Contains(t, stderr, "an authorized person must also use Resume on the paused work session")
}

func TestExecLogsWaitShowsResumeWhileADeliveryRolledBackToAnErrorHandoffWaits(t *testing.T) {
	pausedError := ok(`{"id":"` + logsWaitJobID + `","status":"error","work_session":{"status":"paused"}}`)
	ts, _ := newJobServer(t, ok(`{"id":"`+logsWaitJobID+`","status":"delivered"}`), pausedError, pausedError, ok(finishedJob))

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", "--timeout", "10s", logsWaitJobID)

	assert.Equal(t, 0, exitCode, "stderr: %s", stderr)
	assert.Equal(t, 1, strings.Count(stderr, "Waiting for the command to be dispatched; an authorized person must also use Resume on the paused work session..."), "stderr: %s", stderr)
	assert.NotContains(t, stderr, "Waiting for approval")
}

func TestExecLogsWaitNamesResumeForADeliveryRolledBackToAnErrorHandoffInAPausedSession(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "300ms")
	origFormat := utils.OutputFormat
	utils.Stdio.SetOutputDefaults("", true)
	t.Cleanup(func() { utils.Stdio.SetOutputDefaults("", false); utils.OutputFormat = origFormat })
	handler, _ := jobReadHandler(ok(`{"id":"`+logsWaitJobID+`","status":"delivered"}`),
		ok(`{"id":"`+logsWaitJobID+`","status":"error","work_session":{"status":"paused"}}`))

	_, stderr, exitCode, _ := runExecCommandInBubble(t, handler, "logs", utils.OutputFormatJSON, "--wait", "--timeout", "10s", logsWaitJobID)

	assert.Equal(t, utils.ExitCodeGeneralError, exitCode, "stderr: %s", stderr)
	assert.Contains(t, stderr, "[client_timeout]")
	assert.Contains(t, stderr, "An authorized person must use Resume on the paused work session")
}

func TestExecLogsWaitDoesNotSignalAPauseOnARejectionAfterTheSessionWasSeenActive(t *testing.T) {
	for _, format := range []string{utils.OutputFormatTable, utils.OutputFormatJSON} {
		t.Run(format, func(t *testing.T) {
			ts, _ := newJobServer(t,
				ok(`{"id":"`+logsWaitJobID+`","status":"awaiting_approval","work_session_paused":true,"work_session":{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","status":"active"}}`),
				ok(`{"id":"`+logsWaitJobID+`","status":"rejected","rejection_cause":"approval_rejected","rejection_gate":"approval"}`))

			stdout, stderr, exitCode := runExecLogsHelper(t, ts.URL, format, "--wait", "--timeout", "10s", logsWaitJobID)

			assert.Equal(t, utils.ExitCodeNotApproved, exitCode, "stderr: %s", stderr)
			if format == utils.OutputFormatJSON { // JSON carries no banners; the envelope keeps the historical marker
				assert.Contains(t, stdout+stderr, `"work_session_paused":true`)
			} else {
				assert.Equal(t, 0, strings.Count(stderr, "==== ALPACON: SESSION PAUSED ===="), "stderr: %s", stderr)
			}
		})
	}
}

func TestExecLogsWaitNamesAConditionalResumeForARolledBackDeliveryCarryingOnlyThePauseMarker(t *testing.T) {
	markerOnly := ok(`{"id":"` + logsWaitJobID + `","status":"error","work_session_paused":true}`)
	ts, _ := newJobServer(t, ok(`{"id":"`+logsWaitJobID+`","status":"delivered"}`), markerOnly, markerOnly, ok(finishedJob))

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", "--timeout", "10s", logsWaitJobID)

	assert.Equal(t, 0, exitCode, "stderr: %s", stderr)
	assert.Equal(t, 1, strings.Count(stderr, "if the work session is still paused, an authorized person must also use Resume on it"), "stderr: %s", stderr)
}
