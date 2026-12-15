package worksession

import (
	"fmt"

	wsapi "github.com/alpacax/alpacon-cli/api/worksession"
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

// admittedMessage is the line a finished wait prints.
func admittedMessage(session *wsapi.WorkSession, id string) string {
	outcome := "approved"
	switch session.AdmissionState {
	case wsapi.AdmissionOpenedByRule, wsapi.AdmissionApprovedByPerson:
		outcome = admissionText(session.AdmissionState)
	}
	return fmt.Sprintf("Work session %s %s.", id, outcome)
}

// settledSession is settledNegatively for a session in hand, naming the gate and the next step when
// a rule rejected it.
func settledSession(session *wsapi.WorkSession) *terminalWaitError {
	terminal := settledNegatively(session.Status, session.ID)
	if terminal == nil || session.AdmissionState != wsapi.AdmissionRejectedByRule {
		return terminal
	}
	terminal.session = session
	detail := "gate: " + utils.SanitizeTerminalText(session.RejectionGate)
	if kind := nextStepKind(session); kind != "" {
		detail += ", next step: " + utils.SanitizeTerminalText(kind)
	}
	terminal.message = fmt.Sprintf("work session was rejected by a rule (%s)", detail)
	return terminal
}
