package worksession

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// decidedBy replaces the decision record of a recorded session.
func decidedBy(decision string) func(map[string]any) {
	return func(session map[string]any) { session["admission_decision"] = json.RawMessage(decision) }
}

func TestAdmissionStateFromServerResponse(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		scenario   string
		edits      []func(map[string]any)
		wantState  string
		wantRating string
	}{
		{name: "created and waiting for the rating", scenario: "created_waiting_for_rating", wantState: AdmissionRiskBandPending},
		{name: "waiting for the rating", scenario: "waiting_for_rating", wantState: AdmissionRiskBandPending},
		{name: "created and waiting for an approver", scenario: "created_waiting_for_approver", wantState: AdmissionApprovalPending},
		{name: "waiting for an approver after the rating", scenario: "rated_waiting_for_approver", wantState: AdmissionApprovalPending},
		{
			name: "waiting for an approver with a rating the server already shows", scenario: "rated_waiting_for_approver",
			edits: []func(map[string]any){testutil.WithRatingShown}, wantState: AdmissionApprovalPending,
		},
		{name: "opened by a rule on the rating", scenario: "opened_by_rule_after_rating", wantState: AdmissionOpenedByRule, wantRating: "low"},
		{name: "opened by a rule at creation", scenario: "opened_by_rule_at_create", wantState: AdmissionOpenedByRule},
		{
			name: "opened by a rule and since expired", scenario: "opened_by_rule_after_rating",
			edits: []func(map[string]any){testutil.WithStatus(StatusExpired)}, wantState: AdmissionOpenedByRule, wantRating: "low",
		},
		{name: "approved by a person", scenario: "approved_by_person", wantState: AdmissionApprovedByPerson, wantRating: "low"},
		{
			name: "approved by a person and since extended by a rule", scenario: "approved_by_person_then_extended_by_rule",
			wantState: AdmissionApprovedByPerson, wantRating: "low",
		},
		{
			name: "opened by a rule and since extended by a person", scenario: "opened_by_rule_after_rating",
			edits:      []func(map[string]any){decidedBy(`{"layer":"built-in","lane":"single_approver","band":null,"clamps":[]}`)},
			wantRating: "low",
		},
		{
			name: "a clamp moved the lane away from the rule that allows", scenario: "opened_by_rule_at_create",
			edits: []func(map[string]any){decidedBy(`{"layer":"custom","lane":"auto_approve","band":null,
				"clamps":[{"kind":"account_floor","from":"auto_approve","to":"single_approver"}]}`)},
		},
		{name: "let in by advisory mode against the rule", scenario: "opened_under_advisory"},
		{name: "rejected by a rule", scenario: "rejected_by_rule", wantState: AdmissionRejectedByRule},
		{
			name: "rejected by a rule with a rating the server already shows", scenario: "rejected_by_rule",
			edits: []func(map[string]any){testutil.WithRatingShown}, wantState: AdmissionRejectedByRule,
		},
		{name: "rejected by a person", scenario: "rejected_by_person", wantRating: "low"},
		{
			name: "cancelled before a decision", scenario: "rated_waiting_for_approver",
			edits: []func(map[string]any){testutil.WithRatingShown, testutil.WithStatus(StatusCancelled)},
		},
		{name: "an older server on a pending session", scenario: "waiting_for_rating", edits: []func(map[string]any){testutil.FromOlderServer}},
		{
			name: "an older server that already records the rule and a level", scenario: "opened_by_rule_after_rating",
			edits: []func(map[string]any){testutil.FromOlderServer},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var session WorkSession
			require.NoError(t, json.Unmarshal([]byte(testutil.RecordedWorkSession(t, tc.scenario, tc.edits...)), &session))

			assert.Equal(t, tc.wantState, session.AdmissionState)
			assert.Equal(t, tc.wantRating, session.RiskRating())
		})
	}
}

// A session printed from the decoded struct carries the server's fields by the server's names.
func TestAdmissionFieldsSurviveTheDecodedSession(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		scenario string
		edits    []func(map[string]any)
		want     map[string]string
	}{
		{
			name: "opened by a rule", scenario: "opened_by_rule_after_rating",
			want: map[string]string{"admission_state": `"opened_by_rule"`, "risk_band_pending": `false`, "ai_suggestion": `{"risk_level":"low"}`},
		},
		{
			name: "rejected by a rule", scenario: "rejected_by_rule",
			want: map[string]string{"admission_state": `"rejected_by_rule"`, "risk_band_pending": `false`, "rejection_gate": `"approval"`, "next_step": `{"kind":"stop"}`},
		},
		{name: "an older server", scenario: "opened_by_rule_after_rating", edits: []func(map[string]any){testutil.FromOlderServer}, want: map[string]string{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var session WorkSession
			require.NoError(t, json.Unmarshal([]byte(testutil.RecordedWorkSession(t, tc.scenario, tc.edits...)), &session))
			out, err := json.Marshal(&session)
			require.NoError(t, err)
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(out, &fields))

			got := map[string]string{}
			for _, key := range []string{"admission_state", "risk_band_pending", "rejection_gate", "next_step", "ai_suggestion"} {
				if raw, ok := fields[key]; ok {
					got[key] = string(raw)
				}
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func rawSession(t *testing.T, body string) string {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(ts.Close)
	raw, err := GetWorkSessionRaw(newTestClient(ts), testutil.RecordedWorkSessionID)
	require.NoError(t, err)
	return string(raw)
}

func TestGetWorkSessionRawAddsTheAdmissionState(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "a server that sends the state fields",
			body: `{"status":"pending","risk_band_pending":true,"later_field":12345678901234567890}` + "\n",
			want: `{"status":"pending","risk_band_pending":true,"later_field":12345678901234567890,"admission_state":"risk_band_pending"}`,
		},
		{
			name: "a rating to hide between fields to keep",
			body: `{"z":1.50, "status":"pending","risk_band_pending":false,"ai_suggestion": {"risk_level":"low","score":12345678901234567890,"note":"a<b"} ,"a":12345678901234567890}`,
			want: `{"z":1.50, "status":"pending","risk_band_pending":false,"ai_suggestion": {"note":"a<b","score":12345678901234567890} ,"a":12345678901234567890,"admission_state":"approval_pending"}`,
		},
		{
			name: "no policy to assess",
			body: `{"status":"pending","risk_band_pending":false,"ai_suggestion":{"risk_level":"low","sudo_policy_assessments":null}}`,
			want: `{"status":"pending","risk_band_pending":false,"ai_suggestion":{"sudo_policy_assessments":null},"admission_state":"approval_pending"}`,
		},
		{
			name: "an older server",
			body: `{"status":"pending","ai_suggestion":{"risk_level":"low"}}`,
			want: `{"status":"pending","ai_suggestion":{"risk_level":"low"}}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, rawSession(t, tc.body))
		})
	}
}

// Where the rating does not show, neither does what else tells it: the explanation, a policy's own
// rating and concerns, and the band a rule matched.
func TestGetWorkSessionRawShowsTheRatingOnlyAfterTheDecision(t *testing.T) {
	t.Parallel()
	const hidden = `{"suggested_scopes":["command"],"risk_level_judged":true,"reasoning":"","sudo_policy_assessments":[{"index":0}]}`
	tests := []struct {
		name       string
		scenario   string
		edits      []func(map[string]any)
		wantState  string
		wantHidden bool
	}{
		{name: "waiting for an approver", scenario: "rated_waiting_for_approver", edits: []func(map[string]any){testutil.WithRatingShown}, wantState: AdmissionApprovalPending, wantHidden: true},
		{name: "rejected by a rule", scenario: "rejected_by_rule", edits: []func(map[string]any){testutil.WithRatingShown}, wantState: AdmissionRejectedByRule, wantHidden: true},
		{name: "cancelled before a decision", scenario: "rated_waiting_for_approver", edits: []func(map[string]any){testutil.WithRatingShown, testutil.WithStatus(StatusCancelled)}, wantHidden: true},
		{name: "approved by a person", scenario: "approved_by_person", edits: []func(map[string]any){testutil.WithRatingShown}, wantState: AdmissionApprovedByPerson},
		{name: "rejected by a person", scenario: "rejected_by_person", edits: []func(map[string]any){testutil.WithRatingShown}},
		{name: "an older server", scenario: "rated_waiting_for_approver", edits: []func(map[string]any){testutil.WithRatingShown, testutil.FromOlderServer}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := testutil.RecordedWorkSession(t, tc.scenario, tc.edits...)
			var want map[string]any
			require.NoError(t, json.Unmarshal([]byte(body), &want))
			if tc.wantState != "" {
				want["admission_state"] = tc.wantState
			}
			if tc.wantHidden {
				want["admission_decision"] = nil
				want["ai_suggestion"] = json.RawMessage(hidden)
			}
			wantBody, err := json.Marshal(want)
			require.NoError(t, err)

			assert.JSONEq(t, string(wantBody), rawSession(t, body))
		})
	}
}

func TestGetWorkSessionRawWithUnreadableFields(t *testing.T) {
	t.Parallel()
	set := func(field string, value any) func(map[string]any) {
		return func(session map[string]any) { session[field] = value }
	}
	tests := []struct {
		name       string
		scenario   string
		edits      []func(map[string]any)
		wantState  any
		wantRating bool
	}{
		{name: "another field, waiting for an approver", scenario: "rated_waiting_for_approver", edits: []func(map[string]any){set("expires_at", "")}, wantState: AdmissionApprovalPending},
		{name: "another field, rejected by a rule", scenario: "rejected_by_rule", edits: []func(map[string]any){set("expires_at", "")}, wantState: AdmissionRejectedByRule},
		{name: "another field, approved by a person", scenario: "approved_by_person", edits: []func(map[string]any){set("expires_at", "")}, wantState: AdmissionApprovedByPerson, wantRating: true},
		{name: "another field on an older server", scenario: "rated_waiting_for_approver", edits: []func(map[string]any){set("expires_at", ""), testutil.FromOlderServer}, wantRating: true},
		{name: "the status", scenario: "rated_waiting_for_approver", edits: []func(map[string]any){set("status", 1)}},
		{name: "what the session waits for", scenario: "rated_waiting_for_approver", edits: []func(map[string]any){set("risk_band_pending", "no")}},
		{name: "the decision", scenario: "rated_waiting_for_approver", edits: []func(map[string]any){set("admission_decision", "matched band LOW")}},
		{name: "the decision on an older server", scenario: "rated_waiting_for_approver", edits: []func(map[string]any){set("admission_decision", "matched band LOW"), testutil.FromOlderServer}, wantRating: true},
		{name: "the assessment", scenario: "rated_waiting_for_approver", edits: []func(map[string]any){set("ai_suggestion", "low risk")}},
		{name: "the next step", scenario: "rejected_by_rule", edits: []func(map[string]any){set("next_step", "stop")}},
		{name: "the gate", scenario: "rejected_by_rule", edits: []func(map[string]any){set("rejection_gate", 1)}},
		{name: "the approval request", scenario: "approved_by_person", edits: []func(map[string]any){set("approval_request_id", 1)}},
		{name: "a policy's assessment", scenario: "rated_waiting_for_approver", edits: []func(map[string]any){set("ai_suggestion", map[string]any{"sudo_policy_assessments": "low risk"})}, wantState: AdmissionApprovalPending},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw := rawSession(t, testutil.RecordedWorkSession(t, tc.scenario, append([]func(map[string]any){testutil.WithRatingShown}, tc.edits...)...))

			var got map[string]any
			require.NoError(t, json.Unmarshal([]byte(raw), &got))
			assert.Equal(t, tc.wantState, got["admission_state"])
			told := strings.Contains(strings.ToLower(raw), `"low"`) || strings.Contains(raw, "low risk") || strings.Contains(raw, "band LOW")
			assert.Equal(t, tc.wantRating, told, "body: %s", raw)
		})
	}
}

func TestGetWorkSessionRawReturnsWhatIsNoSessionAsSent(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{
		"an empty list": `[]`, "a list of no sessions": `[1, {"a": "<b>"}]` + "\n", "a string": `"ok"`, "a number": `5`, "null": `null`, "not JSON": `<html>`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, body, rawSession(t, body))
		})
	}
}

// A list is no session either, but the sessions in it show the rating by the same rule.
func TestGetWorkSessionRawHidesTheRatingInAList(t *testing.T) {
	t.Parallel()
	pending := testutil.RecordedWorkSession(t, "rated_waiting_for_approver", testutil.WithRatingShown)
	approved := testutil.RecordedWorkSession(t, "approved_by_person", testutil.WithRatingShown)

	assert.JSONEq(t, `[`+rawSession(t, pending)+`,[`+rawSession(t, approved)+`],"a<b"]`, rawSession(t, `[`+pending+`,[`+approved+`],"a<b"]`))
}

// The server cancels a pending session whose time runs out and expires only one that was let in, so
// its approval request never reads as a person's approval. The bodies are edits of recorded ones.
func TestAPendingSessionThatRanOutOfTimeWasNotLetIn(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"waiting_for_rating", "created_waiting_for_approver", "rated_waiting_for_approver"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			body := testutil.RecordedWorkSession(t, scenario, testutil.WithRatingShown, testutil.WithStatus(StatusCancelled))
			var session WorkSession
			require.NoError(t, json.Unmarshal([]byte(body), &session))

			assert.Equal(t, testutil.RecordedApprovalID, session.ApprovalRequestID)
			assert.Empty(t, session.AdmissionState)
			assert.Empty(t, session.RiskRating())
			raw := rawSession(t, body)
			assert.NotContains(t, raw, "admission_state")
			assert.NotContains(t, strings.ToLower(raw), `"low"`)
		})
	}
}

func TestSessionDecodesWithAnAdmissionFieldItCannotRead(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		field string
		value string
	}{
		{name: "the decision is no object", field: "admission_decision", value: `"auto_approve"`},
		{name: "a decision with odd clamps", field: "admission_decision", value: `{"layer":"custom","lane":"auto_approve","clamps":"none"}`},
		{name: "the assessment is no object", field: "ai_suggestion", value: `"low risk"`},
		{name: "an assessment with an odd level", field: "ai_suggestion", value: `{"risk_level":1}`},
		{name: "the next step is no object", field: "next_step", value: `"stop"`},
		{name: "a next step with an odd kind", field: "next_step", value: `{"kind":1}`},
		{name: "what it waits for", field: "risk_band_pending", value: `"no"`},
		{name: "the gate", field: "rejection_gate", value: `1`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, scenario := range []string{"rated_waiting_for_approver", "opened_by_rule_after_rating", "rejected_by_rule"} {
				var session WorkSession
				require.NoError(t, json.Unmarshal([]byte(testutil.RecordedWorkSession(t, scenario, testutil.WithRatingShown,
					func(session map[string]any) { session[tc.field] = json.RawMessage(tc.value) })), &session))

				assert.Equal(t, testutil.RecordedWorkSessionID, session.ID)
				assert.NotEmpty(t, session.Status)
				assert.Empty(t, session.AdmissionState, scenario)
				assert.Nil(t, session.AISuggestion, scenario)
				if tc.field == "next_step" {
					assert.Nil(t, session.NextStep, scenario)
				}
				if tc.field == "risk_band_pending" {
					assert.Nil(t, session.RiskBandPending, scenario)
				}
			}
		})
	}
}

func TestProjectAttributesCarriesTheAdmissionState(t *testing.T) {
	t.Parallel()
	var session WorkSession
	require.NoError(t, json.Unmarshal([]byte(testutil.RecordedWorkSession(t, "waiting_for_rating")), &session))

	assert.Equal(t, AdmissionRiskBandPending, ProjectAttributes(&session).AdmissionState)
}
