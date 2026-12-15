package worksession

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
)

// The values of WorkSession.AdmissionState.
const (
	// AdmissionRiskBandPending is a session whose approvers wait for its AI risk rating.
	AdmissionRiskBandPending = "risk_band_pending"
	// AdmissionApprovalPending is a session waiting for an approver.
	AdmissionApprovalPending = "approval_pending"
	// AdmissionOpenedByRule is a session a rule let in without an approver.
	AdmissionOpenedByRule = "opened_by_rule"
	// AdmissionApprovedByPerson is a session an approver let in.
	AdmissionApprovedByPerson = "approved_by_person"
	// AdmissionRejectedByRule is a session a rule rejected once it was rated.
	AdmissionRejectedByRule = "rejected_by_rule"
)

const laneAutoApprove = "auto_approve"

// admittedStatuses are the statuses only a session that was let in reaches.
var admittedStatuses = []string{StatusApproved, StatusActive, StatusPaused, StatusCompleted, StatusExpired, StatusRevoked}

// NextStep is the one thing the server says to do after a rejection.
type NextStep struct {
	Kind string `json:"kind"`
}

// AISuggestion is the part of the server's assessment of the session that the CLI shows.
type AISuggestion struct {
	RiskLevel string `json:"risk_level"`
}

// admissionDecision is the server's record of the rule behind the latest admission, which an
// extension or a change of targets replaces.
type admissionDecision struct {
	Layer  string `json:"layer"`
	Lane   string `json:"lane"`
	Clamps []struct {
		Kind string `json:"kind"`
		To   string `json:"to"`
	} `json:"clamps"`
}

// allowedByRule reports whether the rule's answer, after every clamp on it, let the session in.
// Advisory mode lets a session in against its rule, so it does not count.
func (d *admissionDecision) allowedByRule() bool {
	if d == nil || d.Layer == "" {
		return false
	}
	lane := d.Lane
	for _, clamp := range d.Clamps {
		if clamp.Kind == "advisory" {
			return false
		}
		lane = clamp.To
	}
	return lane == laneAutoApprove
}

// UnmarshalJSON reads the session and derives AdmissionState. It keeps the rating only once admission
// is decided, whoever the server already shows it to, and never on a session a rule rejected.
func (ws *WorkSession) UnmarshalJSON(data []byte) error {
	type plain WorkSession
	sent := struct {
		*plain
		AdmissionDecision *admissionDecision `json:"admission_decision"`
	}{plain: (*plain)(ws)}
	if err := json.Unmarshal(data, &sent); err != nil {
		return err
	}
	ws.AdmissionState = ws.admissionState(sent.AdmissionDecision)
	if !ws.showsRating() {
		ws.AISuggestion = nil
	}
	return nil
}

// admissionState is empty when the server is too old to send RiskBandPending, and when its fields
// do not settle the question. ApprovalRequestID tells a person's approval from a rule's, since the
// server clears it when a rule lets the session in and decision may describe a later extension.
func (ws *WorkSession) admissionState(decision *admissionDecision) string {
	if ws.RiskBandPending == nil {
		return ""
	}
	switch {
	case ws.Status == StatusPending && *ws.RiskBandPending:
		return AdmissionRiskBandPending
	case ws.Status == StatusPending:
		return AdmissionApprovalPending
	case ws.Status == StatusRejected && ws.RejectionGate != "":
		return AdmissionRejectedByRule
	case !slices.Contains(admittedStatuses, ws.Status):
		return ""
	case ws.ApprovalRequestID != "":
		return AdmissionApprovedByPerson
	case decision.allowedByRule():
		return AdmissionOpenedByRule
	}
	return ""
}

func (ws *WorkSession) showsRating() bool {
	if ws.RiskBandPending == nil || ws.AISuggestion == nil || ws.AISuggestion.RiskLevel == "" {
		return false
	}
	return slices.Contains(admittedStatuses, ws.Status) || ws.Status == StatusRejected && ws.RejectionGate == ""
}

// RiskRating is the session's AI risk rating, empty until admission is decided.
func (ws *WorkSession) RiskRating() string {
	if ws.AISuggestion == nil {
		return ""
	}
	return ws.AISuggestion.RiskLevel
}

// withAdmissionState adds admission_state to a session body and leaves every byte the server sent.
func withAdmissionState(body []byte) []byte {
	var session WorkSession
	if json.Unmarshal(body, &session) != nil || session.AdmissionState == "" {
		return body
	}
	object := bytes.TrimSuffix(bytes.TrimSpace(body), []byte("}"))
	return fmt.Appendf(nil, `%s,"admission_state":%q}`, object, session.AdmissionState)
}
