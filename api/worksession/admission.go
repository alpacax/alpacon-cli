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

// admittedStatuses are the statuses only a session that was let in reaches. That includes expired: the
// server cancels a pending session whose time runs out.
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

// admissionFields are the server's fields that tell how a session was admitted. Each is read apart, so
// that one the CLI cannot read does not fail the session, which a caller may have just created.
type admissionFields struct {
	RiskBandPending   json.RawMessage `json:"risk_band_pending"`
	RejectionGate     json.RawMessage `json:"rejection_gate"`
	NextStep          json.RawMessage `json:"next_step"`
	AISuggestion      json.RawMessage `json:"ai_suggestion"`
	AdmissionDecision json.RawMessage `json:"admission_decision"`
}

// settle sets the fields on session, derives AdmissionState and reports whether the rating may show.
// A field it cannot read leaves the state empty and the rating out.
func (f *admissionFields) settle(session *WorkSession) bool {
	var decision *admissionDecision
	unreadable := slices.Contains([]bool{
		readField(f.RiskBandPending, &session.RiskBandPending),
		readField(f.RejectionGate, &session.RejectionGate),
		readField(f.NextStep, &session.NextStep),
		readField(f.AISuggestion, &session.AISuggestion),
		readField(f.AdmissionDecision, &decision),
	}, false)
	session.AdmissionState = ""
	if !unreadable {
		session.AdmissionState = session.admissionState(decision)
	}
	showsRating := !unreadable && session.admissionDecided()
	if !showsRating || session.RiskRating() == "" {
		session.AISuggestion = nil
	}
	return showsRating
}

// readField sets to from a field the server sent, and reports false when it cannot read it.
func readField[T any](sent json.RawMessage, to *T) bool {
	if len(sent) == 0 {
		return true
	}
	var value T
	if json.Unmarshal(sent, &value) != nil {
		return false
	}
	*to = value
	return true
}

// UnmarshalJSON reads the session and derives AdmissionState. It keeps the rating only once admission
// is decided, whoever the server already shows it to, and never on a session a rule rejected.
func (ws *WorkSession) UnmarshalJSON(data []byte) error {
	type plain WorkSession
	type session struct{ *plain } // a level below admissionFields, whose keys then win
	sent := struct {
		session
		admissionFields
	}{session: session{(*plain)(ws)}}
	if err := json.Unmarshal(data, &sent); err != nil {
		return err
	}
	sent.settle(ws)
	return nil
}

// ReportsAdmission reports whether the server sends how the session was admitted; an older one does not.
func (ws *WorkSession) ReportsAdmission() bool {
	return ws.RiskBandPending != nil
}

// admissionState is empty when the server is too old to send RiskBandPending, and when its fields
// do not settle the question. ApprovalRequestID tells a person's approval from a rule's, since the
// server clears it when a rule lets the session in and decision may describe a later extension.
func (ws *WorkSession) admissionState(decision *admissionDecision) string {
	if !ws.ReportsAdmission() {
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

// admissionDecided reports whether the session was let in or turned down by a person. A rule's
// rejection does not count, since it names its gate instead of the rating.
func (ws *WorkSession) admissionDecided() bool {
	return ws.ReportsAdmission() &&
		(slices.Contains(admittedStatuses, ws.Status) || ws.Status == StatusRejected && ws.RejectionGate == "")
}

// RiskRating is the session's AI risk rating, empty until admission is decided.
func (ws *WorkSession) RiskRating() string {
	if ws.AISuggestion == nil {
		return ""
	}
	return ws.AISuggestion.RiskLevel
}

// withAdmissionState adds admission_state to a session body and takes the rating out until admission
// is decided. It leaves every other field as the server sent it, and the whole body when that comes
// from an older server or is no session.
func withAdmissionState(body []byte) []byte {
	// Only the fields admission turns on, so that the answer does not depend on any other.
	var sent struct {
		Status            json.RawMessage `json:"status"`
		ApprovalRequestID json.RawMessage `json:"approval_request_id"`
		admissionFields
	}
	if json.Unmarshal(body, &sent) != nil {
		return listWithAdmissionStates(body)
	}
	if len(sent.RiskBandPending) == 0 {
		return body
	}
	var session WorkSession
	if !readField(sent.Status, &session.Status) || !readField(sent.ApprovalRequestID, &session.ApprovalRequestID) {
		return sent.withoutRating(body)
	}
	if !sent.settle(&session) {
		body = sent.withoutRating(body)
	}
	if session.AdmissionState == "" {
		return body
	}
	object := bytes.TrimSuffix(bytes.TrimSpace(body), []byte("}"))
	return fmt.Appendf(nil, `%s,"admission_state":%q}`, object, session.AdmissionState)
}

// listWithAdmissionStates is withAdmissionState for each session in a list, the only other JSON that
// can hold one. It leaves any other body as sent.
func listWithAdmissionStates(body []byte) []byte {
	var list []json.RawMessage
	if json.Unmarshal(body, &list) != nil {
		return body
	}
	holdsSession := false
	for i, item := range list {
		list[i] = withAdmissionState(item)
		holdsSession = holdsSession || !bytes.Equal(list[i], item)
	}
	if !holdsSession {
		return body
	}
	return encodeJSON(list)
}

// withoutRating takes out of a session body what the server itself leaves out for a credential it
// withholds the rating from: the level, its explanation, each sudo policy's own level and concerns,
// and the decision of a rule that matched on it. A part in a form it does not know goes whole.
func (f *admissionFields) withoutRating(body []byte) []byte {
	var decision map[string]any
	if json.Unmarshal(f.AdmissionDecision, &decision) != nil || decision["band"] != nil {
		body = replaceMember(body, "admission_decision", nil)
	}
	return replaceMember(body, "ai_suggestion", unratedSuggestion(f.AISuggestion))
}

// unratedSuggestion is the server's assessment without its rating, nil when it is no object.
func unratedSuggestion(sent json.RawMessage) any {
	var suggestion map[string]any
	decoder := json.NewDecoder(bytes.NewReader(sent))
	decoder.UseNumber()
	if decoder.Decode(&suggestion) != nil {
		return nil
	}
	delete(suggestion, "risk_level")
	if _, ok := suggestion["reasoning"]; ok {
		suggestion["reasoning"] = ""
	}
	if sent := suggestion["sudo_policy_assessments"]; sent != nil {
		policies, _ := sent.([]any)
		unrated := []any{}
		for _, sent := range policies {
			if policy, ok := sent.(map[string]any); ok {
				delete(policy, "risk_level")
				delete(policy, "concerns")
				unrated = append(unrated, policy)
			}
		}
		suggestion["sudo_policy_assessments"] = unrated
	}
	return suggestion
}

// encodeJSON encodes a value decoded from JSON, which cannot fail, with no HTML escapes.
func encodeJSON(value any) []byte {
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
	return bytes.TrimSpace(encoded.Bytes())
}

// replaceMember sets a top-level member of object, a valid JSON object, if it has one by that name,
// and leaves every other byte.
func replaceMember(object []byte, name string, value any) []byte {
	decoder := json.NewDecoder(bytes.NewReader(object))
	_, _ = decoder.Token() // the opening brace
	for decoder.More() {
		key, err := decoder.Token()
		var old json.RawMessage
		if err != nil || decoder.Decode(&old) != nil {
			break
		}
		if key == name {
			end := int(decoder.InputOffset())
			return slices.Concat(object[:end-len(old)], encodeJSON(value), object[end:])
		}
	}
	return object
}
