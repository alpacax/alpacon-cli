package worksession

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	admissionSessionID  = "550e8400-e29b-41d4-a716-446655440000"
	admissionApprovalID = "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47"
)

// The bodies carry the fields as the server renders them to a CLI or API token credential.
func TestAdmissionStateFromServerResponse(t *testing.T) {
	t.Parallel()
	const asked = `"approval_request_id":"` + admissionApprovalID + `"`
	const notAsked = `"approval_request_id":null`
	const noRefusal = `"risk_band_pending":false,"rejection_gate":null,"next_step":null`
	const rated = `"ai_suggestion":{"suggested_scopes":["command"],"risk_level":"low","reasoning":"Reads disk usage."}`

	tests := []struct {
		name       string
		body       string
		wantState  string
		wantRating string
	}{
		{
			name: "waiting for the rating",
			body: `{"status":"pending",` + asked + `,"risk_band_pending":true,"rejection_gate":null,"next_step":null,
				"admission_decision":{"layer":"built-in","lane":null,"reason":"","clamps":[]},"ai_suggestion":null}`,
			wantState: AdmissionRiskBandPending,
		},
		{
			name: "waiting for an approver after the rating",
			body: `{"status":"pending",` + asked + `,` + noRefusal + `,"admission_decision":null,
				"ai_suggestion":{"suggested_scopes":["command"],"reasoning":""}}`,
			wantState: AdmissionApprovalPending,
		},
		{
			name: "waiting for an approver with a rating the server already shows",
			body: `{"status":"pending",` + asked + `,` + noRefusal + `,` + rated + `,
				"admission_decision":{"layer":"built-in","lane":"single_approver","band":"LOW","reason":"","clamps":[]}}`,
			wantState: AdmissionApprovalPending,
		},
		{
			name: "opened by a rule on the rating",
			body: `{"status":"active",` + notAsked + `,` + noRefusal + `,` + rated + `,
				"admission_decision":{"reevaluated":true,"layer":"custom","lane":"auto_approve","band":"LOW","reason":"","clamps":[]}}`,
			wantState: AdmissionOpenedByRule, wantRating: "low",
		},
		{
			name: "opened by a rule at creation",
			body: `{"status":"active",` + notAsked + `,` + noRefusal + `,"ai_suggestion":null,
				"admission_decision":{"layer":"built-in","lane":"auto_approve","band":null,"reason":"","clamps":[]}}`,
			wantState: AdmissionOpenedByRule,
		},
		{
			name: "opened by a rule and since expired",
			body: `{"status":"expired",` + notAsked + `,` + noRefusal + `,` + rated + `,
				"admission_decision":{"reevaluated":true,"layer":"custom","lane":"auto_approve","band":"LOW","reason":"","clamps":[]}}`,
			wantState: AdmissionOpenedByRule, wantRating: "low",
		},
		{
			name: "approved by a person",
			body: `{"status":"approved",` + asked + `,` + noRefusal + `,` + rated + `,
				"admission_decision":{"reevaluated":true,"layer":"custom","lane":"single_approver","band":"LOW","reason":"","clamps":[]}}`,
			wantState: AdmissionApprovedByPerson, wantRating: "low",
		},
		{
			name: "approved by a person and since extended by a rule",
			body: `{"status":"active",` + asked + `,` + noRefusal + `,` + rated + `,
				"admission_decision":{"layer":"custom","lane":"auto_approve","band":null,"reason":"","clamps":[]}}`,
			wantState: AdmissionApprovedByPerson, wantRating: "low",
		},
		{
			name: "opened by a rule and since extended by a person",
			body: `{"status":"active",` + notAsked + `,` + noRefusal + `,` + rated + `,
				"admission_decision":{"layer":"built-in","lane":"single_approver","band":null,"reason":"","clamps":[]}}`,
			wantRating: "low",
		},
		{
			name: "a clamp moved the lane away from the rule that allows",
			body: `{"status":"active",` + notAsked + `,` + noRefusal + `,"ai_suggestion":null,
				"admission_decision":{"layer":"custom","lane":"auto_approve","band":null,"reason":"",
					"clamps":[{"kind":"account_floor","from":"auto_approve","to":"single_approver"}]}}`,
		},
		{
			name: "let in by advisory mode against the rule",
			body: `{"status":"active",` + notAsked + `,` + noRefusal + `,"ai_suggestion":null,
				"admission_decision":{"layer":"built-in","lane":"single_approver","band":null,"reason":"",
					"clamps":[{"kind":"advisory","from":"single_approver","to":"auto_approve"}]}}`,
		},
		{
			name: "rejected by a rule",
			body: `{"status":"rejected",` + asked + `,"risk_band_pending":false,"rejection_gate":"approval","next_step":{"kind":"stop"},
				"admission_decision":null,"ai_suggestion":{"suggested_scopes":["command"],"reasoning":""}}`,
			wantState: AdmissionRejectedByRule,
		},
		{
			name: "rejected by a rule with a rating the server already shows",
			body: `{"status":"rejected",` + asked + `,"risk_band_pending":false,"rejection_gate":"approval","next_step":{"kind":"stop"},
				` + rated + `,"admission_decision":{"reevaluated":true,"layer":"custom","lane":"deny","band":"LOW","reason":"","clamps":[]}}`,
			wantState: AdmissionRejectedByRule,
		},
		{
			name: "rejected by a person",
			body: `{"status":"rejected",` + asked + `,` + noRefusal + `,` + rated + `,
				"admission_decision":{"layer":"built-in","lane":"single_approver","band":"LOW","reason":"","clamps":[]}}`,
			wantRating: "low",
		},
		{
			name: "cancelled before a decision",
			body: `{"status":"cancelled",` + asked + `,` + noRefusal + `,` + rated + `,"admission_decision":null}`,
		},
		{
			name: "an older server on a pending session",
			body: `{"status":"pending",` + asked + `}`,
		},
		{
			name: "an older server that already records the rule and a level",
			body: `{"status":"active",` + notAsked + `,` + rated + `,
				"admission_decision":{"layer":"built-in","lane":"auto_approve","band":null,"reason":"","clamps":[]}}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var session WorkSession
			require.NoError(t, json.Unmarshal([]byte(tc.body), &session))

			assert.Equal(t, tc.wantState, session.AdmissionState)
			assert.Equal(t, tc.wantRating, session.RiskRating())
		})
	}
}

// A session printed from the decoded struct carries the server's fields by the server's names.
func TestAdmissionFieldsSurviveTheDecodedSession(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		body string
		want map[string]string
	}{
		{
			name: "opened by a rule",
			body: `{"status":"active","approval_request_id":null,"risk_band_pending":false,"rejection_gate":null,"next_step":null,
				"admission_decision":{"reevaluated":true,"layer":"custom","lane":"auto_approve","band":"LOW","reason":"","clamps":[]},
				"ai_suggestion":{"risk_level":"low","reasoning":"Reads disk usage."}}`,
			want: map[string]string{"admission_state": `"opened_by_rule"`, "risk_band_pending": `false`, "ai_suggestion": `{"risk_level":"low"}`},
		},
		{
			name: "rejected by a rule",
			body: `{"status":"rejected","risk_band_pending":false,"rejection_gate":"approval","next_step":{"kind":"stop"}}`,
			want: map[string]string{"admission_state": `"rejected_by_rule"`, "risk_band_pending": `false`, "rejection_gate": `"approval"`, "next_step": `{"kind":"stop"}`},
		},
		{
			name: "an older server",
			body: `{"status":"active","admission_decision":{"layer":"built-in","lane":"auto_approve","clamps":[]},"ai_suggestion":{"risk_level":"low"}}`,
			want: map[string]string{},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var session WorkSession
			require.NoError(t, json.Unmarshal([]byte(tc.body), &session))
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

func TestGetWorkSessionRawAddsTheAdmissionState(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "a server that sends the state fields",
			body: `{"id":"` + admissionSessionID + `","status":"pending","risk_band_pending":true,"later_field":12345678901234567890}` + "\n",
			want: `{"id":"` + admissionSessionID + `","status":"pending","risk_band_pending":true,"later_field":12345678901234567890,"admission_state":"risk_band_pending"}`,
		},
		{
			name: "an older server",
			body: `{"id":"` + admissionSessionID + `","status":"pending"}`,
			want: `{"id":"` + admissionSessionID + `","status":"pending"}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(ts.Close)

			body, err := GetWorkSessionRaw(newTestClient(ts), admissionSessionID)

			require.NoError(t, err)
			assert.Equal(t, tc.want, string(body))
		})
	}
}

func TestProjectAttributesCarriesTheAdmissionState(t *testing.T) {
	t.Parallel()
	var session WorkSession
	require.NoError(t, json.Unmarshal([]byte(`{"status":"pending","risk_band_pending":true}`), &session))

	assert.Equal(t, AdmissionRiskBandPending, ProjectAttributes(&session).AdmissionState)
}
