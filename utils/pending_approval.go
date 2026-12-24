package utils

import (
	"fmt"
	"slices"

	"github.com/alpacax/alpacon-cli/pkg/localsignal"
)

// pendingApprovalCtx is the machine-readable context for a pending-approval signal. A field is
// omitted when the surface has none.
type pendingApprovalCtx struct {
	RequestID     string `json:"request_id,omitempty"`
	WorkSessionID string `json:"work_session_id,omitempty"`
	// AdmissionState is what the work session waits for, empty when the server does not say.
	AdmissionState string `json:"admission_state,omitempty"`
	// AISuggestion carries the work session's risk rating once admission is decided.
	AISuggestion *pendingSuggestion `json:"ai_suggestion,omitempty"`
}

type pendingSuggestion struct {
	RiskLevel string `json:"risk_level"`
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
	sudoGrantFields
}

// pendingApprovalNextActions returns the follow-ups with the lane-neutral or approver console pointer.
func pendingApprovalNextActions(wait, retry NextAction, sessionStatus string, triggeredPause bool, extra ...NextAction) []NextAction {
	return orderPendingActions(wait, retry, consoleGuidance(sessionStatus, triggeredPause, wait.isZero(), false, ""), extra)
}

// consoleGuidance returns the console pointer for the session's state; consoleURL is carried only where
// the assignee has something to confirm.
func consoleGuidance(sessionStatus string, mayBePaused, noWait, assignee bool, consoleURL string) NextAction {
	if sessionStatus != "" && sessionStatus != "active" && sessionStatus != "paused" {
		return NextAction{Description: "Check the command and work session in the Alpacon web console; the command cannot run unless its work session is active."}
	}
	lead, url := "Approve or confirm it in the Alpacon web console.", ""
	if assignee {
		lead, url = "The work session's assignee must confirm or reject it in the Alpacon web console; an agent cannot decide it.", consoleURL
	}
	switch {
	case sessionStatus == "paused":
		return NextAction{URL: url, Description: lead + " An authorized person must also use Resume on the paused work session before the command can run."}
	case sessionStatus == "" && mayBePaused:
		return NextAction{URL: url, Description: lead + " If the work session is still paused, an authorized person must also use Resume before the command can run."}
	case assignee:
		return NextAction{URL: url, Description: lead}
	}
	guidance := "Approve it out of band in the Alpacon console (web/Slack)."
	if noWait {
		guidance += " Where supported, --wait (or --wait-approval DURATION for a longer timeout) blocks until approval only when passed on the first run."
	}
	return NextAction{Description: guidance}
}

func orderPendingActions(wait, retry, guidance NextAction, extra []NextAction) []NextAction {
	actions := slices.DeleteFunc([]NextAction{wait, retry}, NextAction.isZero)
	return append(append(actions, guidance), extra...)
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

// PrintPendingApprovalAwaiting is PrintPendingApproval with wait leading the next actions and sessionID
// in the context; a wait in hand drops the generic --wait sentence from the console pointer.
func (s *IOStreams) PrintPendingApprovalAwaiting(message, requestID, sessionID string, wait, retry NextAction, extra ...NextAction) {
	s.PrintPendingSession(message, PendingSession{ID: sessionID, ApprovalRequestID: requestID}, wait, retry, extra...)
}

// PendingSession is a work session that cannot be used yet.
type PendingSession struct {
	ID                string
	ApprovalRequestID string
	AdmissionState    string
	RiskRating        string
	// NoApprover drops the pointer to approve it in the console, since no approver is being asked.
	NoApprover bool
}

// PrintPendingSession is PrintPendingApprovalAwaiting for a work session, with what it waits for in
// the context.
func (s *IOStreams) PrintPendingSession(message string, session PendingSession, wait, retry NextAction, extra ...NextAction) {
	ctx := pendingApprovalCtx{RequestID: session.ApprovalRequestID, WorkSessionID: session.ID, AdmissionState: session.AdmissionState}
	if session.RiskRating != "" {
		ctx.AISuggestion = &pendingSuggestion{RiskLevel: session.RiskRating}
	}
	if session.NoApprover {
		actions := append([]NextAction{wait, retry}, extra...)
		s.printPending(message, ctx, nil, nil, slices.DeleteFunc(actions, NextAction.isZero))
		return
	}
	s.printPendingApproval(message, ctx, nil, wait, retry, extra...)
}

// PrintPendingApprovalAwaitingWithError is PrintPendingApprovalAwaiting that keeps the cause's server fields.
func (s *IOStreams) PrintPendingApprovalAwaitingWithError(message, requestID string, cause error, wait, retry NextAction, extra ...NextAction) {
	s.printPendingApproval(message, pendingApprovalCtx{RequestID: requestID}, cause, wait, retry, extra...)
}

// PrintPendingApprovalWithError preserves the cause's server fields in the pending envelope.
func (s *IOStreams) PrintPendingApprovalWithError(message, requestID string, cause error, retry NextAction, extra ...NextAction) {
	s.printPendingApproval(message, pendingApprovalCtx{RequestID: requestID}, cause, NextAction{}, retry, extra...)
}

// PrintSudoPendingApproval is PrintPendingApproval for a sudo denial that left an approval in
// flight; the JSON envelope also carries grant.
func (s *IOStreams) PrintSudoPendingApproval(message, requestID string, grant *SudoGrant, retry NextAction, extra ...NextAction) {
	s.printPending(message, pendingApprovalCtx{RequestID: requestID}, nil, grant, pendingApprovalNextActions(NextAction{}, retry, "", false, extra...))
}

func (s *IOStreams) printPendingApproval(message string, ctx pendingApprovalCtx, cause error, wait, retry NextAction, extra ...NextAction) {
	fields := serverErrorFields(cause)
	sessionStatus, mayBePaused := "", fields["work_session_paused"] == true
	for err := range errorChain(cause) {
		if state, ok := err.(interface{ CurrentWorkSessionStatus() string }); ok {
			sessionStatus = state.CurrentWorkSessionStatus()
			if paused, ok := err.(interface{ SessionMayBePaused() bool }); ok {
				mayBePaused = paused.SessionMayBePaused() // it reads the marker, and knows when its pause ended
			}
			break
		}
	}
	actions := pendingApprovalNextActions(wait, retry, sessionStatus, mayBePaused, extra...)
	if held := responseSignalFields(cause, localsignal.Fields{}); held.Assignee {
		workspaceURL, baseDomain := signalOrigin(held.Origin)
		url := localsignal.ConsoleLink(held.ConsoleURL, workspaceURL, baseDomain)
		actions = orderPendingActions(wait, retry, consoleGuidance(sessionStatus, mayBePaused, wait.isZero(), true, url), extra)
	}
	s.printPending(message, ctx, fields, nil, actions)
}

// PrintPendingOutcome is the pending envelope with the caller's actions alone, for an open outcome
// that may wait on no approval at all, so no console pointer is added.
func (s *IOStreams) PrintPendingOutcome(message string, actions ...NextAction) {
	s.printPending(message, pendingApprovalCtx{}, nil, nil, actions)
}

// PrintPendingOutcomeWithError is PrintPendingOutcome that keeps the cause's server fields.
func (s *IOStreams) PrintPendingOutcomeWithError(message string, cause error, actions ...NextAction) {
	s.printPending(message, pendingApprovalCtx{}, serverErrorFields(cause), nil, actions)
}

func (s *IOStreams) printPending(message string, ctx pendingApprovalCtx, fields map[string]any, grant *SudoGrant, actions []NextAction) {
	if s.IsJSON() {
		envelope := pendingApprovalJSON{
			OK:          false,
			Status:      PendingApprovalStatus,
			ExitCode:    ExitCodePendingApproval,
			Message:     message,
			RequestID:   ctx.RequestID,
			Context:     ctx,
			Server:      fields,
			NextActions: actions,
		}
		envelope.sudoGrantFields = grant.fields()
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
