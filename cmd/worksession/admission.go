package worksession

import (
	"fmt"
	"strings"

	wsapi "github.com/alpacax/alpacon-cli/api/worksession"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/localsignal"
	"github.com/alpacax/alpacon-cli/utils"
)

// admissionText words an admission state for a person; empty when the server named none.
func admissionText(state string) string {
	switch state {
	case wsapi.AdmissionRiskBandPending:
		return "waiting for the AI risk rating"
	case wsapi.AdmissionApprovalPending:
		return "waiting for an approver"
	case wsapi.AdmissionOpenedByRule:
		return "opened by a rule without an approver"
	case wsapi.AdmissionApprovedByPerson:
		return "approved by a person"
	case wsapi.AdmissionRejectedByRule:
		return "rejected by a rule"
	}
	return ""
}

// describeAdmission returns the describe rows for the admission state and what came with it; none for a
// server that sends no state.
func describeAdmission(session *wsapi.WorkSession) []describeRow {
	var rows []describeRow
	for _, row := range []describeRow{
		{"Admission", admissionText(session.AdmissionState)},
		{"Risk rating", session.RiskRating()},
		{"Rejection gate", session.RejectionGate},
		{"Next step", nextStepKind(session)},
	} {
		if row.Value != "" {
			rows = append(rows, row)
		}
	}
	return rows
}

func nextStepKind(session *wsapi.WorkSession) string {
	if session.NextStep == nil {
		return ""
	}
	return session.NextStep.Kind
}

// pendingReason completes "work session ID ..." for a session that is not open yet.
func pendingReason(session *wsapi.WorkSession) string {
	const human = "A human must approve it in the Alpacon console (web)."
	switch session.AdmissionState {
	case wsapi.AdmissionRiskBandPending:
		return "is waiting for the AI risk rating. A rule may then open or reject it; otherwise it goes to an approver in the Alpacon console (web)."
	case wsapi.AdmissionApprovalPending:
		return "is waiting for an approver. " + human
	}
	return "is pending. " + human
}

func pendingCreateMessage(session *wsapi.WorkSession) string {
	lead := "Approval required—work session"
	if session.AdmissionState == wsapi.AdmissionRiskBandPending {
		lead = "Work session" // no approver has been asked yet
	}
	return fmt.Sprintf("%s %s %s", lead, session.ID, pendingReason(session))
}

// signalPending raises the local signal for what a pending session waits for, unless signaled already
// names it, and returns what was last signaled.
func signalPending(ac *client.AlpaconClient, session *wsapi.WorkSession, signaled localsignal.Kind) localsignal.Kind {
	if session.Status != wsapi.StatusPending {
		return signaled
	}
	kind := localsignal.ApprovalPending
	if session.AdmissionState == wsapi.AdmissionRiskBandPending {
		kind = localsignal.RatingPending // no approver has been asked yet
	}
	if kind != signaled {
		utils.EmitLocalSignal(kind, localsignal.Fields{Session: session.ID, ConsoleURL: session.ConsoleURL}, ac)
	}
	return kind
}

// admittedOutcome words who let the session in. When that is open it says only that the session was
// opened, except on an older server, which keeps the wording it had.
func admittedOutcome(session *wsapi.WorkSession) string {
	switch session.AdmissionState {
	case wsapi.AdmissionOpenedByRule, wsapi.AdmissionApprovedByPerson:
		return admissionText(session.AdmissionState)
	}
	if session.ReportsAdmission() {
		return "opened"
	}
	return "approved"
}

// admittedMessage is the line a finished wait prints.
func admittedMessage(session *wsapi.WorkSession, id string) string {
	return fmt.Sprintf("Work session %s %s.", id, admittedOutcome(session))
}

// inactiveReason completes "the work session ..." for one that was let in but cannot be used now, and
// is empty for any other. An older server's session does not count, so its wait keeps the approval
// wording.
func inactiveReason(session *wsapi.WorkSession) string {
	if session == nil || !session.ReportsAdmission() {
		return ""
	}
	switch session.Status {
	case wsapi.StatusApproved:
		return fmt.Sprintf("was %s but is not active yet", admittedOutcome(session))
	case wsapi.StatusPaused:
		return fmt.Sprintf("was %s but is paused; a person must resume or end it in the Alpacon web console", admittedOutcome(session))
	}
	return ""
}

// waitGoal names what session, as last read, still waits for; nil when no read succeeded.
func waitGoal(session *wsapi.WorkSession) string {
	switch {
	case inactiveReason(session) != "":
		return "activation"
	case session != nil && session.AdmissionState == wsapi.AdmissionRiskBandPending:
		return "the AI risk rating"
	}
	return "approval"
}

// openWaitMessage says how a wait on session ended with the outcome still open.
func openWaitMessage(session *wsapi.WorkSession, err error) string {
	message := fmt.Sprintf("Work session %s: %s.", session.ID, err)
	if reason := inactiveReason(session); reason != "" {
		message += " It " + reason + "."
		if rating := session.RiskRating(); rating != "" {
			message += " Risk rating: " + rating + "."
		}
		return message
	}
	if state := admissionText(session.AdmissionState); state != "" {
		return fmt.Sprintf("%s The outcome is still unknown. At the last check, the session was %s.", message, state)
	}
	return message + " The outcome is still unknown."
}

// settledSession is settledNegatively for a session in hand, adding how admission was decided: the
// gate and the next step when a rule rejected it, else who let it in and its rating.
func settledSession(session *wsapi.WorkSession) *terminalWaitError {
	terminal := settledNegatively(session.Status, session.ID)
	if terminal == nil {
		return nil
	}
	terminal.session = session
	var details []string
	add := func(label, value string) {
		if value != "" {
			details = append(details, label+value)
		}
	}
	if session.AdmissionState == wsapi.AdmissionRejectedByRule {
		terminal.message = "work session was rejected by a rule"
		add("gate: ", session.RejectionGate)
		add("next step: ", nextStepKind(session))
	} else {
		if session.Status == wsapi.StatusExpired && session.ReportsAdmission() {
			terminal.message = "work session expired" // such a server expires only a session that was let in
		}
		add("", admissionText(session.AdmissionState))
		add("risk rating: ", session.RiskRating())
	}
	if len(details) > 0 {
		terminal.message += " (" + utils.SanitizeTerminalText(strings.Join(details, ", ")) + ")"
	}
	return terminal
}
