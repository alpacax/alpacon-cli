package utils

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPrintPendingApproval_JSONOutput(t *testing.T) {
	var out string
	withFormat(OutputFormatJSON, func() {
		out = testutil.CaptureStdout(t, func() {
			PrintPendingApproval("needs approval", "apr-123", NextAction{Command: "alpacon exec srv -- sudo reboot"})
		})
	})

	var got struct {
		OK        bool   `json:"ok"`
		Status    string `json:"status"`
		ExitCode  int    `json:"exit_code"`
		Message   string `json:"message"`
		RequestID string `json:"request_id"`
		Context   struct {
			RequestID string `json:"request_id"`
		} `json:"context"`
		NextActions []NextAction `json:"next_actions"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &got), "output: %s", out)

	assert.False(t, got.OK)
	assert.Equal(t, PendingApprovalStatus, got.Status, "status must be the stable machine-readable string")
	assert.Equal(t, ExitCodePendingApproval, got.ExitCode)
	assert.Equal(t, "apr-123", got.RequestID)
	assert.Equal(t, "apr-123", got.Context.RequestID)
	assert.Equal(t, "needs approval", got.Message)
	require.NotEmpty(t, got.NextActions)
	assert.Equal(t, "alpacon exec srv -- sudo reboot", got.NextActions[0].Command)
	last := got.NextActions[len(got.NextActions)-1]
	assert.Empty(t, last.Command, "the console-approval pointer carries no command")
	assert.Contains(t, last.Description, "Alpacon console")
}

func TestPrintPendingApproval_JSONOutput_OmitsEmptyCommand(t *testing.T) {
	var out string
	withFormat(OutputFormatJSON, func() {
		out = testutil.CaptureStdout(t, func() {
			PrintPendingApproval("needs approval", "apr-123", NextAction{Command: "alpacon exec srv -- sudo reboot"})
		})
	})

	assert.Equal(t, 1, strings.Count(out, `"command"`), "empty command must be omitted, not serialized as \"\"\noutput: %s", out)
}

func TestPrintPendingApproval_JSONOutput_OmitsEmptyRequestID(t *testing.T) {
	var out string
	withFormat(OutputFormatJSON, func() {
		out = testutil.CaptureStdout(t, func() {
			PrintPendingApproval("needs approval", "", NextAction{})
		})
	})

	assert.NotContains(t, out, `"request_id"`, "empty request_id must be omitted, not serialized as \"\"")
	assert.Contains(t, out, `"status": "`+PendingApprovalStatus+`"`)
}

func TestPrintPendingApproval_JSONOutput_OmitsEmptyRetry(t *testing.T) {
	var out string
	withFormat(OutputFormatJSON, func() {
		out = testutil.CaptureStdout(t, func() {
			PrintPendingApproval("needs approval", "", NextAction{})
		})
	})

	var got struct {
		NextActions []NextAction `json:"next_actions"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &got), "output: %s", out)
	require.Len(t, got.NextActions, 1)
	assert.Empty(t, got.NextActions[0].Command)
	assert.Contains(t, got.NextActions[0].Description, "Alpacon console")
}

// The extra follow-ups a caller passes, such as a refusal's hint, ride in the
// pending envelope's next_actions after the retry.
func TestPrintPendingApproval_CarriesARefusalHint(t *testing.T) {
	const hint = "Too many requests were made in a short time; wait, then retry."
	var out string
	withFormat(OutputFormatJSON, func() {
		out = testutil.CaptureStdout(t, func() {
			PrintPendingApproval("Work session ws-1: timed out. The outcome is still open.", "",
				NextAction{Command: "alpacon work-session use ws-1"},
				RefusalNextActions(&hintedError{hint: hint})...)
		})
	})
	var got struct {
		NextActions []NextAction `json:"next_actions"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &got), "stdout: %s", out)
	assert.Contains(t, got.NextActions, NextAction{Description: hint})
}

func TestPrintPendingApprovalAwaiting_LeadsWithTheWaitAndDropsTheRerunAdvice(t *testing.T) {
	t.Parallel()
	wait := NextAction{Command: "alpacon event wait --type work_session --target s-1 --timeout 10m"}
	retry := NextAction{Command: "alpacon work-session use s-1", Description: "after approval"}
	extra := NextAction{Command: "alpacon work-session update s-1 --server <server,...>"}
	for _, format := range []string{OutputFormatJSON, OutputFormatTable} {
		t.Run(format, func(t *testing.T) {
			t.Parallel()
			ios, out, errOut := TestIOStreams()
			require.NoError(t, ios.SetOutputFormat(format))

			ios.PrintPendingApprovalAwaiting("needs approval", "apr-1", "", wait, retry, extra)

			want := []NextAction{wait, retry, {Description: "Approve it out of band in the Alpacon console (web/Slack)."}, extra}
			if format == OutputFormatJSON {
				var got struct {
					NextActions []NextAction `json:"next_actions"`
				}
				require.NoError(t, json.Unmarshal(out.Bytes(), &got), "output: %s", out)
				assert.Equal(t, want, got.NextActions)
				return
			}
			var lines strings.Builder
			for _, action := range want {
				lines.WriteString("  " + action.PlainText() + "\n")
			}
			assert.Contains(t, errOut.String(), lines.String())
			assert.NotContains(t, errOut.String(), "only when passed on the first run")
		})
	}
}

func TestPrintPendingApprovalAwaitingNamesTheSessionInContext(t *testing.T) {
	t.Parallel()
	wait := NextAction{Command: "alpacon event wait --type work_session --target 550e8400-e29b-41d4-a716-446655440000 --timeout 10m"}
	cases := []struct {
		name      string
		sessionID string
		want      string
	}{
		{name: "session", sessionID: "550e8400-e29b-41d4-a716-446655440000",
			want: `{"request_id": "apr-1", "work_session_id": "550e8400-e29b-41d4-a716-446655440000"}`},
		{name: "no_session", want: `{"request_id": "apr-1"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ios, out, _ := TestIOStreams()
			require.NoError(t, ios.SetOutputFormat(OutputFormatJSON))

			ios.PrintPendingApprovalAwaiting("needs approval", "apr-1", tc.sessionID, wait, NextAction{})

			var got struct {
				RequestID   string          `json:"request_id"`
				Context     json.RawMessage `json:"context"`
				NextActions []NextAction    `json:"next_actions"`
			}
			require.NoError(t, json.Unmarshal(out.Bytes(), &got), "output: %s", out)
			assert.JSONEq(t, tc.want, string(got.Context))
			assert.Equal(t, "apr-1", got.RequestID)
			assert.Equal(t, []NextAction{wait, {Description: "Approve it out of band in the Alpacon console (web/Slack)."}}, got.NextActions)
		})
	}
}

func TestPrintPendingSessionSaysWhatTheSessionWaitsFor(t *testing.T) {
	t.Parallel()
	const id = "550e8400-e29b-41d4-a716-446655440000"
	wait := NextAction{Command: "alpacon event wait --type work_session --target " + id + " --timeout 10m"}
	extra := NextAction{Description: "ask the approver"}
	console := NextAction{Description: "Approve it out of band in the Alpacon console (web/Slack)."}
	cases := []struct {
		name        string
		session     PendingSession
		wantContext string
		wantActions []NextAction
	}{
		{
			name: "an approver", session: PendingSession{ID: id, ApprovalRequestID: "apr-1", AdmissionState: "approval_pending"},
			wantContext: `{"request_id": "apr-1", "work_session_id": "` + id + `", "admission_state": "approval_pending"}`,
			wantActions: []NextAction{wait, console, extra},
		},
		{
			name: "no approver", session: PendingSession{ID: id, AdmissionState: "opened_by_rule", RiskRating: "low", NoApprover: true},
			wantContext: `{"work_session_id": "` + id + `", "admission_state": "opened_by_rule", "ai_suggestion": {"risk_level": "low"}}`,
			wantActions: []NextAction{wait, extra},
		},
		{
			name: "no state", session: PendingSession{ID: id},
			wantContext: `{"work_session_id": "` + id + `"}`,
			wantActions: []NextAction{wait, console, extra},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ios, out, errOut := TestIOStreams()
			ios.PrintPendingSession("not open yet", tc.session, wait, NextAction{}, extra)
			var want strings.Builder
			want.WriteString("not open yet\n")
			for _, action := range tc.wantActions {
				want.WriteString("  " + action.PlainText() + "\n")
			}
			assert.Contains(t, errOut.String(), want.String())
			assert.Empty(t, out.String())

			require.NoError(t, ios.SetOutputFormat(OutputFormatJSON))
			ios.PrintPendingSession("not open yet", tc.session, wait, NextAction{}, extra)
			var got struct {
				Status      string          `json:"status"`
				ExitCode    int             `json:"exit_code"`
				RequestID   string          `json:"request_id"`
				Context     json.RawMessage `json:"context"`
				NextActions []NextAction    `json:"next_actions"`
			}
			require.NoError(t, json.Unmarshal(out.Bytes(), &got), "output: %s", out)
			assert.Equal(t, PendingApprovalStatus, got.Status)
			assert.Equal(t, ExitCodePendingApproval, got.ExitCode)
			assert.Equal(t, tc.session.ApprovalRequestID, got.RequestID)
			assert.JSONEq(t, tc.wantContext, string(got.Context))
			assert.Equal(t, tc.wantActions, got.NextActions)
		})
	}
}

func TestPrintPendingOutcomeCarriesOnlyTheCallersActions(t *testing.T) {
	t.Parallel()
	action := NextAction{Description: "run the same command again to keep waiting, or raise --timeout"}
	t.Run("json", func(t *testing.T) {
		t.Parallel()
		ios, out, errOut := TestIOStreams()
		format := OutputFormatJSON
		ios.format = &format

		ios.PrintPendingOutcome("Timed out.", action)

		assert.Empty(t, errOut.String())
		assert.JSONEq(t, `{"ok":false,"status":"pending_approval","exit_code":4,"message":"Timed out.","context":{},"next_actions":[{"description":"run the same command again to keep waiting, or raise --timeout"}]}`, out.String())
	})
	t.Run("table", func(t *testing.T) {
		t.Parallel()
		ios, out, errOut := TestIOStreams()

		ios.PrintPendingOutcome("Timed out.", action)

		assert.Empty(t, out.String())
		assert.Contains(t, errOut.String(), "Timed out.")
		assert.Contains(t, errOut.String(), "  run the same command again to keep waiting, or raise --timeout\n")
		assert.NotContains(t, errOut.String(), "Alpacon console")
	})
}

type heldPendingCause struct {
	assignee, mayBePaused bool
	status, consoleURL    string
}

func (heldPendingCause) Error() string                      { return "held" }
func (c heldPendingCause) LocalSignalAssignee() bool        { return c.assignee }
func (c heldPendingCause) CurrentWorkSessionStatus() string { return c.status }
func (c heldPendingCause) SessionMayBePaused() bool         { return c.mayBePaused }
func (c heldPendingCause) ErrorFields() map[string]any {
	return map[string]any{"console_url": c.consoleURL}
}

func TestHeldCommandNextActionFollowsTheApprovalLane(t *testing.T) {
	origin := LocalSignalConsoleOrigin
	t.Cleanup(func() { LocalSignalConsoleOrigin = origin })
	LocalSignalConsoleOrigin = func() (string, string) { return "https://console.example", "" }

	const (
		link     = "https://console.example/commands/1"
		confirm  = "The work session's assignee must confirm or reject it in the Alpacon web console; an agent cannot decide it."
		approve  = "Approve it out of band in the Alpacon console (web/Slack)."
		inactive = "Check the command and work session in the Alpacon web console; the command cannot run unless its work session is active."
	)
	wait := NextAction{Command: "alpacon exec logs --wait 550e8400-e29b-41d4-a716-446655440000"}
	extra := NextAction{Command: "alpacon exec my-server --file /opt/deploy.sh"}

	for _, tc := range []struct {
		name  string
		cause heldPendingCause
		want  NextAction
		line  string // the table line, spelled out so a PlainText regression cannot hide
	}{
		{"assignee with link", heldPendingCause{assignee: true, consoleURL: link}, NextAction{URL: link, Description: confirm}, "https://console.example/commands/1  # The work session's assignee must confirm or reject it in the Alpacon web console; an agent cannot decide it."},
		{"assignee in active session", heldPendingCause{assignee: true, status: "active", consoleURL: link}, NextAction{URL: link, Description: confirm}, "https://console.example/commands/1  # The work session's assignee must confirm or reject it in the Alpacon web console; an agent cannot decide it."},
		{"assignee without link", heldPendingCause{assignee: true}, NextAction{Description: confirm}, "The work session's assignee must confirm or reject it in the Alpacon web console; an agent cannot decide it."},
		{"assignee with untrusted link", heldPendingCause{assignee: true, consoleURL: "https://evil.example/commands/1"}, NextAction{Description: confirm}, "The work session's assignee must confirm or reject it in the Alpacon web console; an agent cannot decide it."},
		{"assignee with control characters in link", heldPendingCause{assignee: true, consoleURL: link + "\x1b[2K"}, NextAction{Description: confirm}, "The work session's assignee must confirm or reject it in the Alpacon web console; an agent cannot decide it."},
		{"assignee paused", heldPendingCause{assignee: true, status: "paused", consoleURL: link},
			NextAction{URL: link, Description: confirm + " An authorized person must also use Resume on the paused work session before the command can run."}, "https://console.example/commands/1  # The work session's assignee must confirm or reject it in the Alpacon web console; an agent cannot decide it. An authorized person must also use Resume on the paused work session before the command can run."},
		{"assignee maybe paused", heldPendingCause{assignee: true, mayBePaused: true},
			NextAction{Description: confirm + " If the work session is still paused, an authorized person must also use Resume before the command can run."}, "The work session's assignee must confirm or reject it in the Alpacon web console; an agent cannot decide it. If the work session is still paused, an authorized person must also use Resume before the command can run."},
		{"assignee in ended session", heldPendingCause{assignee: true, status: "expired", consoleURL: link}, NextAction{Description: inactive}, "Check the command and work session in the Alpacon web console; the command cannot run unless its work session is active."},
		{"approver with link", heldPendingCause{consoleURL: link}, NextAction{Description: approve}, "Approve it out of band in the Alpacon console (web/Slack)."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ios, out, errOut := TestIOStreams()
			require.NoError(t, ios.SetExplicitOutputFormat(OutputFormatJSON))
			ios.PrintPendingApprovalAwaitingWithError("held", "", tc.cause, wait, NextAction{}, extra)
			var got struct {
				NextActions []NextAction `json:"next_actions"`
			}
			require.NoError(t, json.Unmarshal(out.Bytes(), &got), "output: %s", out)
			assert.Equal(t, []NextAction{wait, tc.want, extra}, got.NextActions)

			require.NoError(t, ios.SetExplicitOutputFormat(OutputFormatTable))
			ios.PrintPendingApprovalAwaitingWithError("held", "", tc.cause, wait, NextAction{}, extra)
			assert.Contains(t, errOut.String(), "  "+tc.line+"\n")
			assert.NotContains(t, errOut.String(), "\x1b[2K")
		})
	}
}
