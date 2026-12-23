package testutil

import (
	_ "embed"
	"encoding/json"
	"testing"
)

// Session bodies the server returned to an execution credential, by scenario, cut to the fields that
// identify the session and say how it was admitted; IDs are replaced.
//
//go:embed testdata/work_session_admission.json
var recordedWorkSessions []byte

// The IDs every recorded work session carries.
const (
	RecordedWorkSessionID = "550e8400-e29b-41d4-a716-446655440020"
	RecordedApprovalID    = "550e8400-e29b-41d4-a716-446655440040"
)

// RecordedWorkSession returns the session body recorded for scenario, with edits applied to its
// decoded fields.
func RecordedWorkSession(tb testing.TB, scenario string, edits ...func(session map[string]any)) string {
	tb.Helper()
	var recorded map[string]map[string]any
	if err := json.Unmarshal(recordedWorkSessions, &recorded); err != nil {
		tb.Fatalf("decode the recorded work sessions: %v", err)
	}
	session, ok := recorded[scenario]
	if !ok {
		tb.Fatalf("no work session recorded for %q", scenario)
	}
	for _, edit := range edits {
		edit(session)
	}
	body, err := json.Marshal(session)
	if err != nil {
		tb.Fatalf("encode the recorded work session: %v", err)
	}
	return string(body)
}

// WithStatus moves a recorded work session to status.
func WithStatus(status string) func(map[string]any) {
	return func(session map[string]any) { session["status"] = status }
}

// WithRatingShown is the view of a credential the server does not withhold the rating from.
func WithRatingShown(session map[string]any) {
	session["ai_suggestion"] = map[string]any{
		"suggested_scopes": []string{"command"}, "risk_level": "low", "risk_level_judged": true,
		"reasoning":               "Restarting one service is low risk.",
		"sudo_policy_assessments": []map[string]any{{"index": 0, "risk_level": "low", "concerns": "None."}},
	}
	session["admission_decision"] = map[string]any{
		"layer": "custom", "lane": "single_approver", "band": "LOW", "clamps": []any{}, "reevaluated": true,
	}
}

// FromOlderServer drops what a server that predates the admission state leaves out.
func FromOlderServer(session map[string]any) {
	for _, field := range []string{"risk_band_pending", "rejection_gate", "next_step"} {
		delete(session, field)
	}
}
