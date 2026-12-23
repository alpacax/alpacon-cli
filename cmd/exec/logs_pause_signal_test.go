package exec

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/alpacax/alpacon-cli/utils"
)

const (
	pausedBannerTitle    = "==== ALPACON: SESSION PAUSED ===="
	definiteHoldPause    = "is paused by a held command. An authorized person must select Resume"
	conditionalHoldPause = "may be paused by a held command. If it is, an authorized person must select Resume"
)

// TestHeldCommandPauseBannerFollowsTheCurrentSessionState pins when a hold's pause marker raises the banner.
func TestHeldCommandPauseBannerFollowsTheCurrentSessionState(t *testing.T) {
	const session = `"work_session":{"id":"550e8400-e29b-41d4-a716-446655440000","status":`
	tests := []struct {
		name       string
		fields     string
		wantBanner int
		wantBody   string
	}{
		{name: "marker_and_paused", fields: `,"work_session_paused":true,` + session + `"paused"}`, wantBanner: 1, wantBody: definiteHoldPause},
		{name: "marker_without_a_session_state", fields: `,"work_session_paused":true`, wantBanner: 1, wantBody: conditionalHoldPause},
		{name: "marker_and_active", fields: `,"work_session_paused":true,` + session + `"active"}`},
		{name: "marker_and_expired", fields: `,"work_session_paused":true,` + session + `"expired"}`},
		{name: "paused_without_a_marker", fields: `,` + session + `"paused"}`},
	}
	paths := []struct {
		name string
		run  func(t *testing.T, url string) (string, int)
	}{
		{name: "exec", run: func(t *testing.T, url string) (string, int) {
			t.Helper()
			_, stderr, code := runExecHelper(t, url, "prod", "--", "sudo", "reboot")
			return stderr, code
		}},
		{name: "logs", run: func(t *testing.T, url string) (string, int) {
			t.Helper()
			_, stderr, code := runExecLogsHelper(t, url, utils.OutputFormatTable, assigneeJobID)
			return stderr, code
		}},
		{name: "logs_wait", run: func(t *testing.T, url string) (string, int) {
			t.Helper()
			_, stderr, code := runExecLogsHelper(t, url, utils.OutputFormatTable, "--wait", "--timeout", "50ms", assigneeJobID)
			return stderr, code
		}},
	}
	for _, tt := range tests {
		for _, path := range paths {
			t.Run(tt.name+"/"+path.name, func(t *testing.T) {
				ts := newHeldCommandServer(t, tt.fields)

				stderr, exitCode := path.run(t, ts.URL)

				assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stderr: %s", stderr)
				assert.Equal(t, tt.wantBanner, strings.Count(stderr, pausedBannerTitle), "stderr: %s", stderr)
				assert.NotContains(t, stderr, "critical denial")
				if tt.wantBody != "" {
					assert.Contains(t, stderr, tt.wantBody)
				}
			})
		}
	}
}

// TestRefusedCommandPauseBannerFollowsThePauseCodeAndTheCurrentSessionState pins a refusal's pause banner in exec logs.
func TestRefusedCommandPauseBannerFollowsThePauseCodeAndTheCurrentSessionState(t *testing.T) {
	const session = `,"work_session":{"id":"550e8400-e29b-41d4-a716-446655440000","status":`
	tests := []struct {
		name       string
		read       string
		wantBanner int
	}{
		{name: "denied_by_a_pause_another_command_raised", read: `"status":"denied","denial_code":"session_paused"` + session + `"paused"}`, wantBanner: 1},
		{name: "superseded_by_a_pause", read: `"status":"denied","denial_code":"superseded_by_pause"` + session + `"paused"}`, wantBanner: 1},
		{name: "rejected_hold_that_paused_the_session", read: `"status":"rejected","rejection_cause":"approval_rejected","rejection_gate":"approval","work_session_paused":true` + session + `"paused"}`, wantBanner: 1},
		{name: "rejected_hold_whose_session_resumed", read: `"status":"rejected","rejection_cause":"approval_rejected","rejection_gate":"approval","work_session_paused":true` + session + `"active"}`},
		{name: "superseded_by_a_pause_since_resumed", read: `"status":"denied","denial_code":"superseded_by_pause"` + session + `"active"}`},
		{name: "superseded_by_a_pause_since_ended", read: `"status":"denied","denial_code":"superseded_by_pause"` + session + `"expired"}`},
		{name: "denied_by_a_pause_since_resumed", read: `"status":"denied","denial_code":"session_paused"` + session + `"active"}`},
	}
	for _, tt := range tests {
		for _, wait := range []bool{false, true} {
			name := tt.name + "/logs"
			args := []string{logsWaitJobID}
			if wait {
				name, args = tt.name+"/logs_wait", []string{"--wait", "--timeout", "10s", logsWaitJobID}
			}
			t.Run(name, func(t *testing.T) {
				ts, _ := newJobServer(t, ok(`{"id":"`+logsWaitJobID+`",`+tt.read+`}`))

				_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, args...)

				assert.Equal(t, utils.ExitCodeNotApproved, exitCode, "stderr: %s", stderr)
				assert.Equal(t, tt.wantBanner, strings.Count(stderr, pausedBannerTitle), "stderr: %s", stderr)
			})
		}
	}
}

// TestExecLogsWaitPauseBannerFollowsEachReadOfTheWait pins the banner across a wait's reads.
func TestExecLogsWaitPauseBannerFollowsEachReadOfTheWait(t *testing.T) {
	const (
		session = `,"work_session":{"id":"550e8400-e29b-41d4-a716-446655440000","status":`
		held    = `"status":"awaiting_approval"`
		marker  = `,"work_session_paused":true`
	)
	read := func(fields string) jobRead { return ok(`{"id":"` + logsWaitJobID + `",` + fields + `}`) }
	tests := []struct {
		name         string
		reads        []jobRead
		wantCode     int
		wantBanners  int
		wantBody     string
		wantNotInErr string
	}{
		{
			name:        "new_marker_with_no_state_after_an_active_read",
			reads:       []jobRead{read(held + session + `"active"}`), read(held + marker), ok(finishedJob)},
			wantBanners: 1, wantBody: conditionalHoldPause,
		},
		{
			name:        "new_marker_with_no_state_after_a_paused_read",
			reads:       []jobRead{read(held + session + `"paused"}`), read(held + marker), ok(finishedJob)},
			wantBanners: 1, wantBody: conditionalHoldPause,
		},
		{
			name: "a_second_pause_after_the_session_resumed",
			reads: []jobRead{read(held + marker + session + `"paused"}`), read(held + session + `"active"}`),
				read(`"status":"denied","denial_code":"session_paused"` + session + `"paused"}`)},
			wantCode: utils.ExitCodeNotApproved, wantBanners: 2,
		},
		{
			name: "one_pause_whose_marker_repeats_after_the_session_resumed",
			reads: []jobRead{read(held + marker + session + `"paused"}`), read(held + marker + session + `"active"}`),
				read(held + marker), ok(finishedJob)},
			wantBanners: 1,
		},
		{
			name: "a_rejection_repeating_the_marker_of_a_pause_that_ended",
			reads: []jobRead{read(held + marker + session + `"paused"}`), read(held + marker + session + `"active"}`),
				read(`"status":"rejected","rejection_cause":"approval_rejected","rejection_gate":"approval"` + marker)},
			wantCode: utils.ExitCodeNotApproved, wantBanners: 1,
		},
		{
			name: "a_rejection_repeating_the_marker_after_an_active_read_omitted_it",
			reads: []jobRead{read(held + marker + session + `"paused"}`), read(held + session + `"active"}`),
				read(`"status":"rejected","rejection_cause":"approval_rejected","rejection_gate":"approval"` + marker)},
			wantCode: utils.ExitCodeNotApproved, wantBanners: 1,
		},
		{
			name: "a_hold_repeating_the_marker_after_an_active_read_omitted_it",
			reads: []jobRead{read(held + marker + session + `"paused"}`), read(held + session + `"active"}`),
				read(held + marker), ok(finishedJob)},
			wantBanners: 1,
		},
		{
			name:        "a_marker_first_read_after_an_active_read_without_one",
			reads:       []jobRead{read(held + session + `"active"}`), read(held + session + `"active"}`), read(held + marker), ok(finishedJob)},
			wantBanners: 1, wantBody: conditionalHoldPause,
		},
		{
			name: "a_later_pause_the_repeated_marker_does_not_attribute",
			reads: []jobRead{read(held + marker + session + `"paused"}`), read(held + marker + session + `"active"}`),
				read(held + marker + session + `"paused"}`), ok(finishedJob)},
			wantBanners: 1,
		},
		{
			name:  "a_marker_first_read_beside_an_active_session_then_repeated",
			reads: []jobRead{read(held + marker + session + `"active"}`), read(held + marker), read(held + marker), ok(finishedJob)},
		},
		{
			name: "a_hold_marker_repeated_on_its_rejection",
			reads: []jobRead{read(held + marker + session + `"paused"}`),
				read(`"status":"rejected","rejection_cause":"approval_rejected","rejection_gate":"approval"` + marker + session + `"paused"}`)},
			wantCode: utils.ExitCodeNotApproved, wantBanners: 1,
		},
		{
			name:        "a_delivery_rolled_back_by_its_pausing_hold",
			reads:       []jobRead{read(`"status":"delivered"`), read(`"status":"error"` + marker + session + `"paused"}`), ok(finishedJob)},
			wantBanners: 1,
		},
		{
			name: "a_file_execution_refusal_after_the_pause_was_announced",
			reads: []jobRead{read(held + marker + session + `"paused"}`),
				read(`"status":"rejected","rejection_cause":"use_file_execution","rejection_gate":"approval"`)},
			wantCode: utils.ExitCodeNotApproved, wantBanners: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts, _ := newJobServer(t, append(tt.reads, tt.reads[len(tt.reads)-1])...)

			_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", "--timeout", "10s", logsWaitJobID)

			assert.Equal(t, tt.wantCode, exitCode, "stderr: %s", stderr)
			assert.Equal(t, tt.wantBanners, strings.Count(stderr, pausedBannerTitle), "stderr: %s", stderr)
			if tt.wantBody != "" {
				assert.Contains(t, stderr, tt.wantBody)
			}
		})
	}
}

func TestExecLogsWaitNamesResumeForACommandVerifiedInAPausedSession(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "300ms")
	verifying := ok(`{"id":"` + logsWaitJobID + `","status":"verifying","work_session":{"id":"550e8400-e29b-41d4-a716-446655440000","status":"paused"}}`)
	handler, _ := jobReadHandler(verifying, verifying)

	_, stderr, exitCode, _ := runExecCommandInBubble(t, handler, "logs", utils.OutputFormatTable, "--wait", "--timeout", "10s", logsWaitJobID)

	assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stderr: %s", stderr)
	assert.Contains(t, stderr, "Waiting for the command to be verified; an authorized person must also select Resume for the paused Work Session")
	assert.Contains(t, stderr, "An authorized person must select Resume for the paused Work Session")
}

func TestExecLogsWaitNamesResumeForEachPauseItReads(t *testing.T) {
	const (
		session = `,"work_session":{"id":"550e8400-e29b-41d4-a716-446655440000","status":`
		resume  = "an authorized person must also select Resume for the paused Work Session"
	)
	read := func(fields string) jobRead { return ok(`{"id":"` + logsWaitJobID + `",` + fields + `}`) }
	tests := []struct {
		name       string
		reads      []jobRead
		wantResume int
	}{
		{
			name:       "a_pause_first_read_during_verification",
			reads:      []jobRead{read(`"status":"queued"` + session + `"active"}`), read(`"status":"verifying"` + session + `"paused"}`), read(`"status":"verifying"` + session + `"paused"}`), ok(finishedJob)},
			wantResume: 1,
		},
		{
			name: "a_second_pause_after_the_session_resumed",
			reads: []jobRead{read(`"status":"awaiting_approval"` + session + `"paused"}`), read(`"status":"awaiting_approval"` + session + `"active"}`),
				read(`"status":"awaiting_approval"` + session + `"paused"}`), ok(finishedJob)},
			wantResume: 2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts, _ := newJobServer(t, append(tt.reads, ok(finishedJob))...)

			_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", "--timeout", "10s", logsWaitJobID)

			assert.Equal(t, 0, exitCode, "stderr: %s", stderr)
			assert.Equal(t, tt.wantResume, strings.Count(stderr, resume), "stderr: %s", stderr)
		})
	}
}

func TestExecLogsWaitTimeoutDoesNotNameResumeForAPauseThatEnded(t *testing.T) {
	const session = `,"work_session":{"id":"550e8400-e29b-41d4-a716-446655440000","status":`
	read := func(fields string) jobRead {
		return ok(`{"id":"` + logsWaitJobID + `","status":"awaiting_approval","work_session_paused":true` + fields + `}`)
	}
	for _, format := range []string{utils.OutputFormatTable, utils.OutputFormatJSON} {
		t.Run(format, func(t *testing.T) {
			handler, _ := jobReadHandler(read(session+`"paused"}`), read(session+`"active"}`), read(""), read(""))

			stdout, stderr, exitCode, _ := runExecCommandInBubble(t, handler, "logs", format, "--wait", "--timeout", "30s", logsWaitJobID)

			assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stderr: %s", stderr)
			assert.NotContains(t, strings.ToLower(stdout+stderr), "if the work session is still paused")
			if format == utils.OutputFormatJSON { // the envelope keeps the historical marker
				assert.Contains(t, stdout, `"work_session_paused": true`)
			}
		})
	}
}

func TestExecLogsWaitTimeoutNamesResumeForAPauseOnlyItsStateReported(t *testing.T) {
	const session = `,"work_session":{"id":"550e8400-e29b-41d4-a716-446655440000","status":`
	read := func(fields string) jobRead {
		return ok(`{"id":"` + logsWaitJobID + `","status":"awaiting_approval","work_session_paused":true` + fields + `}`)
	}
	tests := []struct {
		name            string
		reads           []jobRead
		wantConditional bool
	}{
		{name: "marker_first_read_beside_an_active_session", reads: []jobRead{read(session + `"active"}`), read(""), read("")}},
		{name: "a_later_pause_reported_by_its_state", reads: []jobRead{read(session + `"paused"}`), read(session + `"active"}`), read(session + `"paused"}`), read(""), read("")}, wantConditional: true},
	}
	for _, tt := range tests {
		for _, format := range []string{utils.OutputFormatTable, utils.OutputFormatJSON} {
			t.Run(tt.name+"/"+format, func(t *testing.T) {
				handler, _ := jobReadHandler(tt.reads...)

				stdout, stderr, exitCode, _ := runExecCommandInBubble(t, handler, "logs", format, "--wait", "--timeout", "30s", logsWaitJobID)

				assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stderr: %s", stderr)
				outcome := stdout
				if format == utils.OutputFormatTable {
					outcome = stderr[strings.LastIndex(stderr, "Approval required"):] // the outcome, not the progress lines
				}
				assert.Equal(t, tt.wantConditional, strings.Contains(strings.ToLower(outcome), "if the work session is still paused"), "outcome: %s", outcome)
			})
		}
	}
}

func TestExecLogsWaitDoesNotRepeatAnAnnouncedPauseOnAFailedRead(t *testing.T) {
	const session = `"work_session":{"id":"550e8400-e29b-41d4-a716-446655440000","status":"paused"}`
	ts, _ := newJobServer(t, ok(`{"id":"`+logsWaitJobID+`","status":"awaiting_approval","work_session_paused":true,`+session+`}`),
		jobRead{code: http.StatusForbidden, body: `{"code":"session_paused","gate":"work_session","work_session_id":"550e8400-e29b-41d4-a716-446655440000"}`})

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", "--timeout", "10s", logsWaitJobID)

	assert.Equal(t, utils.ExitCodeGeneralError, exitCode, "stderr: %s", stderr) // session_paused is not a gate code, so the read failed
	assert.Equal(t, 1, strings.Count(stderr, pausedBannerTitle), "stderr: %s", stderr)
}

func TestExecLogsWaitSaysWhenAHeldCommandIsApproved(t *testing.T) {
	const active = `,"work_session":{"id":"550e8400-e29b-41d4-a716-446655440000","status":"active"}`
	ts, _ := newJobServer(t, ok(`{"id":"`+logsWaitJobID+`","status":"awaiting_approval"`+active+`}`),
		ok(`{"id":"`+logsWaitJobID+`","status":"queued","verification_status":"approved"`+active+`}`),
		ok(`{"id":"`+logsWaitJobID+`","status":"queued","verification_status":"approved"`+active+`}`), ok(finishedJob))

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", "--timeout", "10s", logsWaitJobID)

	assert.Equal(t, 0, exitCode, "stderr: %s", stderr)
	assert.Equal(t, 1, strings.Count(stderr, "Waiting for the approved command to start..."), "stderr: %s", stderr)
}

func TestExecLogsWaitDoesNotSayAnApprovedCommandWillStartInAnEndedSession(t *testing.T) {
	const session = `,"work_session":{"id":"550e8400-e29b-41d4-a716-446655440000","status":`
	ts, _ := newJobServer(t, ok(`{"id":"`+logsWaitJobID+`","status":"awaiting_approval"`+session+`"active"}}`),
		ok(`{"id":"`+logsWaitJobID+`","status":"queued","verification_status":"approved"`+session+`"expired"}}`))

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", "--timeout", "10s", logsWaitJobID)

	assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stderr: %s", stderr)
	assert.NotContains(t, stderr, "Waiting for the approved command to start")
}

func TestExecLogsWaitNamesTheSessionAnEarlierReadGaveInTheFileExecutionSteps(t *testing.T) {
	ts, _ := newJobServer(t,
		ok(`{"id":"`+logsWaitJobID+`","status":"awaiting_approval","work_session":{"id":"550e8400-e29b-41d4-a716-446655440000","status":"active"}}`),
		ok(`{"id":"`+logsWaitJobID+`","status":"rejected","rejection_cause":"use_file_execution","rejection_gate":"approval","server":{"name":"my-server"},"username":"alice"}`))

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", "--timeout", "10s", logsWaitJobID)

	assert.Equal(t, utils.ExitCodeNotApproved, exitCode, "stderr: %s", stderr)
	assert.Contains(t, stderr, "--work-session 550e8400-e29b-41d4-a716-446655440000")
}

func TestExecLogsWaitDoesNotCallACommandApprovedAfterItsVerificationWasSkipped(t *testing.T) {
	const session = `,"work_session":{"id":"550e8400-e29b-41d4-a716-446655440000","status":`
	ts, _ := newJobServer(t, ok(`{"id":"`+logsWaitJobID+`","status":"awaiting_approval"`+session+`"active"}}`),
		ok(`{"id":"`+logsWaitJobID+`","status":"delivered"`+session+`"active"}}`),
		ok(`{"id":"`+logsWaitJobID+`","status":"queued","verification_status":"skipped"`+session+`"active"}}`),
		ok(`{"id":"`+logsWaitJobID+`","status":"queued"`+session+`"expired"}}`))

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", "--timeout", "10s", logsWaitJobID)

	assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stderr: %s", stderr)
	assert.NotContains(t, stderr, "was approved")
}

func TestExecLogsWaitSaysWhenAHeldCommandStartsRunning(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "300ms")
	const active = `,"work_session":{"id":"550e8400-e29b-41d4-a716-446655440000","status":"active"}`
	running := ok(`{"id":"` + logsWaitJobID + `","status":"running","verification_status":"approved"` + active + `}`)
	handler, _ := jobReadHandler(ok(`{"id":"`+logsWaitJobID+`","status":"awaiting_approval"`+active+`}`), running, running)

	_, stderr, exitCode, _ := runExecCommandInBubble(t, handler, "logs", utils.OutputFormatTable, "--wait", "--timeout", "10s", logsWaitJobID)

	assert.Equal(t, utils.ExitCodeCommandRunning, exitCode, "stderr: %s", stderr)
	assert.Contains(t, stderr, "Waiting for the command to finish...")
}

func TestExecLogsWaitSaysOnceThatADeliveredCommandIsRunningAcrossARedelivery(t *testing.T) {
	const active = `,"work_session":{"id":"550e8400-e29b-41d4-a716-446655440000","status":"active"}`
	ts, _ := newJobServer(t, ok(`{"id":"`+logsWaitJobID+`","status":"delivered"`+active+`}`),
		ok(`{"id":"`+logsWaitJobID+`","status":"queued"`+active+`}`),
		ok(`{"id":"`+logsWaitJobID+`","status":"running"`+active+`}`), ok(finishedJob))

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", "--timeout", "10s", logsWaitJobID)

	assert.Equal(t, 0, exitCode, "stderr: %s", stderr)
	assert.Equal(t, 1, strings.Count(stderr, "Waiting for the command to finish..."), "stderr: %s", stderr)
}

func TestExecLogsWaitSaysWhenADispatchedCommandStartsRunning(t *testing.T) {
	const active = `,"work_session":{"id":"550e8400-e29b-41d4-a716-446655440000","status":"active"}`
	ts, _ := newJobServer(t, ok(`{"id":"`+logsWaitJobID+`","status":"queued","verification_status":"skipped"`+active+`}`),
		ok(`{"id":"`+logsWaitJobID+`","status":"delivered"`+active+`}`),
		ok(`{"id":"`+logsWaitJobID+`","status":"running"`+active+`}`), ok(finishedJob))

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, "--wait", "--timeout", "10s", logsWaitJobID)

	assert.Equal(t, 0, exitCode, "stderr: %s", stderr)
	assert.Equal(t, 1, strings.Count(stderr, "Waiting for the command to finish..."), "stderr: %s", stderr)
}

func TestExecLogsWaitTimeoutDoesNotCallANeverHeldCommandHeld(t *testing.T) {
	queued := ok(`{"id":"` + logsWaitJobID + `","status":"queued","verification_status":"skipped","work_session":{"id":"550e8400-e29b-41d4-a716-446655440000","status":"active"}}`)
	ts, _ := newJobServer(t, queued)

	stdout, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatJSON, "--wait", "--timeout", "1s", logsWaitJobID)

	assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stderr: %s", stderr)
	assert.Contains(t, stdout, "had not been dispatched")
	assert.NotContains(t, stdout, "held command")
}
