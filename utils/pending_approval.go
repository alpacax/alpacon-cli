package utils

import (
	"fmt"
)

// pendingApprovalCtx is the machine-readable context for a pending-approval signal. RequestID is
// omitted when the surface has none, as an exec sudo denial carries only its code.
type pendingApprovalCtx struct {
	RequestID string `json:"request_id,omitempty"`
}

// pendingApprovalJSON is the JSON envelope printed under --output json for a
// pending-approval signal. Status is always PendingApprovalStatus, so a machine
// consumer can match on a single stable field without parsing prose.
type pendingApprovalJSON struct {
	OK          bool               `json:"ok"`
	Status      string             `json:"status"`
	ExitCode    int                `json:"exit_code"`
	Message     string             `json:"message"`
	RequestID   string             `json:"request_id,omitempty"`
	Context     pendingApprovalCtx `json:"context"`
	Server      map[string]any     `json:"server,omitempty"`
	NextActions []NextAction       `json:"next_actions,omitempty"`
}

// pendingApprovalNextActions orders the follow-ups: wait, retry, the console pointer, then extra.
func pendingApprovalNextActions(wait, retry NextAction, sessionStatus string, triggeredPause bool, extra ...NextAction) []NextAction {
	actions := make([]NextAction, 0, 3+len(extra))
	for _, action := range []NextAction{wait, retry} {
		if !action.isZero() {
			actions = append(actions, action)
		}
	}
	guidance := "Approve it out of band in the Alpacon console (web/Slack)."
	if wait.isZero() {
		guidance += " Where supported, --wait (or --wait-approval DURATION for a longer timeout) blocks until approval only when passed on the first run."
	}
	if sessionStatus == "paused" {
		guidance = "Approve or confirm it in the Alpacon web console. An authorized person must also use Resume on the paused work session before the command can run."
	} else if sessionStatus == "" && triggeredPause {
		guidance = "Approve or confirm it in the Alpacon web console. If the work session is still paused, an authorized person must also use Resume before the command can run."
	} else if sessionStatus != "" && sessionStatus != "active" {
		guidance = "Check the command and work session in the Alpacon web console; the command cannot run unless its work session is active."
	}
	actions = append(actions, NextAction{Description: guidance})
	return append(actions, extra...)
}

func (a NextAction) isZero() bool {
	return a.Command == "" && a.Description == "" && len(a.Argv) == 0
}

// PrintPendingApproval reports an action that awaits out-of-band human approval and was not
// waited on: a {"status":"pending_approval", ...} envelope on stdout under --output json, else an
// actionable message on stderr. requestID may be empty. retry leads the next actions and keeps its
// Command a pure executable string, any hint in Description; extra follows the console pointer.
// It never exits, so the exit-code contract stays with the caller.
func PrintPendingApproval(message, requestID string, retry NextAction, extra ...NextAction) {
	Stdio.PrintPendingApproval(message, requestID, retry, extra...)
}

// PrintPendingApproval is the package-level PrintPendingApproval on s.
func (s *IOStreams) PrintPendingApproval(message, requestID string, retry NextAction, extra ...NextAction) {
	s.PrintPendingApprovalWithError(message, requestID, nil, retry, extra...)
}

// PrintPendingApprovalAwaiting is PrintPendingApproval with wait leading the next actions;
// a wait in hand drops the generic --wait sentence from the console pointer.
func (s *IOStreams) PrintPendingApprovalAwaiting(message, requestID string, wait, retry NextAction, extra ...NextAction) {
	s.printPendingApproval(message, requestID, nil, wait, retry, extra...)
}

// PrintPendingApprovalAwaitingWithError is PrintPendingApprovalAwaiting that keeps the cause's server fields.
func (s *IOStreams) PrintPendingApprovalAwaitingWithError(message, requestID string, cause error, wait, retry NextAction, extra ...NextAction) {
	s.printPendingApproval(message, requestID, cause, wait, retry, extra...)
}

// PrintPendingApprovalWithError preserves the cause's server fields in the pending envelope.
func (s *IOStreams) PrintPendingApprovalWithError(message, requestID string, cause error, retry NextAction, extra ...NextAction) {
	s.printPendingApproval(message, requestID, cause, NextAction{}, retry, extra...)
}

func (s *IOStreams) printPendingApproval(message, requestID string, cause error, wait, retry NextAction, extra ...NextAction) {
	fields := serverErrorFields(cause)
	sessionStatus, mayBePaused := "", fields["work_session_paused"] == true
	for err := range errorChain(cause) {
		if state, ok := err.(interface{ CurrentWorkSessionStatus() string }); ok {
			sessionStatus = state.CurrentWorkSessionStatus()
			if paused, ok := err.(interface{ SessionMayBePaused() bool }); ok {
				mayBePaused = mayBePaused || paused.SessionMayBePaused()
			}
			break
		}
	}
	s.printPending(message, requestID, fields, pendingApprovalNextActions(wait, retry, sessionStatus, mayBePaused, extra...))
}

// PrintPendingOutcome is the pending envelope with the caller's actions alone, for an open outcome
// that may wait on no approval at all, so no console pointer is added.
func (s *IOStreams) PrintPendingOutcome(message string, actions ...NextAction) {
	s.printPending(message, "", nil, actions)
}

// PrintPendingOutcomeWithError is PrintPendingOutcome that keeps the cause's server fields.
func (s *IOStreams) PrintPendingOutcomeWithError(message string, cause error, actions ...NextAction) {
	s.printPending(message, "", serverErrorFields(cause), actions)
}

func (s *IOStreams) printPending(message, requestID string, fields map[string]any, actions []NextAction) {
	if s.IsJSON() {
		envelope := pendingApprovalJSON{
			OK:          false,
			Status:      PendingApprovalStatus,
			ExitCode:    ExitCodePendingApproval,
			Message:     message,
			RequestID:   requestID,
			Context:     pendingApprovalCtx{RequestID: requestID},
			Server:      fields,
			NextActions: actions,
		}
		if err := PrintJSONValue(s.Out, envelope); err != nil {
			// Fall back to a minimal, still-parseable object so a machine consumer
			// always sees the status field.
			_, _ = fmt.Fprintf(s.Out, `{"ok":false,"status":%q}`+"\n", PendingApprovalStatus)
		}
		return
	}

	s.Warning("%s", message)
	for _, action := range actions {
		fmt.Fprintf(s.ErrOut, "  %s\n", action.PlainText())
	}
}
