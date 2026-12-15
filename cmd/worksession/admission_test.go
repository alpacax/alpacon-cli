package worksession

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	wsapi "github.com/alpacax/alpacon-cli/api/worksession"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	admissionID  = "550e8400-e29b-41d4-a716-446655440000"
	admissionAsk = "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47"
)

// The session as the server renders it to a CLI credential in each state.
const (
	ratingPendingBody = `{"id":"` + admissionID + `","status":"pending","approval_request_id":"` + admissionAsk + `",
		"risk_band_pending":true,"rejection_gate":null,"next_step":null,"ai_suggestion":null,
		"admission_decision":{"layer":"built-in","lane":null,"reason":"","clamps":[]}}`
	approvalPendingBody = `{"id":"` + admissionID + `","status":"pending","approval_request_id":"` + admissionAsk + `",
		"risk_band_pending":false,"rejection_gate":null,"next_step":null,
		"ai_suggestion":{"suggested_scopes":["command"],"reasoning":""},"admission_decision":null}`
	openedByRuleBody = `{"id":"` + admissionID + `","status":"active","approval_request_id":null,
		"risk_band_pending":false,"rejection_gate":null,"next_step":null,
		"ai_suggestion":{"suggested_scopes":["command"],"risk_level":"low","reasoning":"Reads disk usage."},
		"admission_decision":{"reevaluated":true,"layer":"custom","lane":"auto_approve","band":"LOW","reason":"","clamps":[]}}`
	approvedByPersonBody = `{"id":"` + admissionID + `","status":"active","approval_request_id":"` + admissionAsk + `",
		"risk_band_pending":false,"rejection_gate":null,"next_step":null,
		"ai_suggestion":{"suggested_scopes":["command"],"risk_level":"medium","reasoning":"Restarts a service."},
		"admission_decision":{"layer":"built-in","lane":"single_approver","band":null,"reason":"","clamps":[]}}`
	rejectedByRuleBody = `{"id":"` + admissionID + `","status":"rejected","approval_request_id":"` + admissionAsk + `",
		"risk_band_pending":false,"rejection_gate":"approval","next_step":{"kind":"stop"},
		"ai_suggestion":{"suggested_scopes":["command"],"reasoning":""},"admission_decision":null}`
	olderPendingBody = `{"id":"` + admissionID + `","status":"pending","approval_request_id":"` + admissionAsk + `"}`
	olderActiveBody  = `{"id":"` + admissionID + `","status":"active","approval_request_id":null,
		"ai_suggestion":{"risk_level":"high"},
		"admission_decision":{"layer":"built-in","lane":"auto_approve","band":null,"reason":"","clamps":[]}}`
)

// admissionRows are the describe rows this ticket's fields add, as "Field=Value".
func admissionRows(table string) []string {
	rows := []string{}
	for line := range strings.Lines(table) {
		for _, field := range []string{"Admission", "Risk rating", "Rejection gate", "Next step"} {
			if rest, ok := strings.CutPrefix(line, field+" "); ok {
				rows = append(rows, field+"="+strings.TrimSpace(rest))
			}
		}
	}
	return rows
}

func TestWorkSessionDescribeNamesTheAdmissionState(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		body      string
		wantRows  []string
		wantState any
	}{
		{name: "waiting for the rating", body: ratingPendingBody, wantState: "risk_band_pending", wantRows: []string{"Admission=waiting for the AI risk rating"}},
		{name: "waiting for an approver", body: approvalPendingBody, wantState: "approval_pending", wantRows: []string{"Admission=waiting for an approver"}},
		{name: "opened by a rule", body: openedByRuleBody, wantState: "opened_by_rule", wantRows: []string{"Admission=opened by a rule without an approver", "Risk rating=low"}},
		{name: "approved by a person", body: approvedByPersonBody, wantState: "approved_by_person", wantRows: []string{"Admission=approved by a person", "Risk rating=medium"}},
		{name: "rejected by a rule", body: rejectedByRuleBody, wantState: "rejected_by_rule", wantRows: []string{"Admission=rejected by a rule", "Rejection gate=approval", "Next step=stop"}},
		{name: "an older server, pending", body: olderPendingBody, wantRows: []string{}},
		{name: "an older server, active", body: olderActiveBody, wantRows: []string{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts := cmdtest.Server(t, map[string]cmdtest.Reply{
				"GET /api/work-sessions/sessions/" + admissionID + "/": {Status: http.StatusOK, Body: tc.body},
			})
			build := func(ios *utils.IOStreams) *cobra.Command { return newWorkSessionDescribeCmd(ts.Factory(), ios) }

			table, _, code := cmdtest.RunCaptured(build, admissionID)
			require.Equal(t, 0, code)
			assert.Equal(t, tc.wantRows, admissionRows(table), "table: %s", table)

			stdout, _, code := cmdtest.RunJSON(build, admissionID)
			require.Equal(t, 0, code)
			var got, want map[string]any
			require.NoError(t, json.Unmarshal([]byte(stdout), &got))
			require.NoError(t, json.Unmarshal([]byte(tc.body), &want))
			if tc.wantState != nil {
				want["admission_state"] = tc.wantState
			}
			assert.Equal(t, want, got)
		})
	}
}

// createWith runs 'work-session create' against a server that answers the create with created and
// every later read with read.
func createWith(t *testing.T, run func(cmdtest.Build, ...string) (string, string, int), created, read string, extra ...string) (stdout, stderr string, code int) {
	t.Helper()
	ts := cmdtest.Server(t, map[string]cmdtest.Reply{
		"GET /api/servers/servers/":                            {Status: http.StatusOK, Body: `{"count":1,"results":[{"id":"` + admissionAsk + `","name":"web-01"}]}`},
		"POST /api/work-sessions/sessions/":                    {Status: http.StatusCreated, Body: created},
		"GET /api/work-sessions/sessions/" + admissionID + "/": {Status: http.StatusOK, Body: read},
	})
	build := func(ios *utils.IOStreams) *cobra.Command { return newWorkSessionCreateCmd(ts.Factory(), ios) }
	args := []string{"--scope", "command", "--server", "web-01", "--expires-in", "1h", "--purpose", "read disk usage"}
	return run(build, append(args, extra...)...)
}

func TestWorkSessionCreateNamesTheAdmissionState(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		created    string
		read       string
		args       []string
		wantCode   int
		wantStderr []string
		wantState  string
		wantRating string
	}{
		{
			name: "waiting for the rating", created: ratingPendingBody, wantCode: utils.ExitCodePendingApproval,
			wantStderr: []string{"Work session " + admissionID + " is waiting for the AI risk rating."},
			wantState:  "risk_band_pending",
		},
		{
			name: "waiting for an approver", created: approvalPendingBody, wantCode: utils.ExitCodePendingApproval,
			wantStderr: []string{"Approval required—work session " + admissionID + " is waiting for an approver."},
			wantState:  "approval_pending",
		},
		{
			name: "opened by a rule at once", created: openedByRuleBody,
			wantStderr: []string{"(status: active, opened by a rule without an approver)", "Risk rating: low"},
			wantState:  "opened_by_rule", wantRating: "low",
		},
		{
			name: "opened by a rule after the wait", created: ratingPendingBody, read: openedByRuleBody, args: []string{"--wait"},
			wantStderr: []string{"Work session " + admissionID + " opened by a rule without an approver.", "Risk rating: low"},
			wantState:  "opened_by_rule", wantRating: "low",
		},
		{
			name: "approved by a person after the wait", created: approvalPendingBody, read: approvedByPersonBody, args: []string{"--wait"},
			wantStderr: []string{"Work session " + admissionID + " approved by a person.", "Risk rating: medium"},
			wantState:  "approved_by_person", wantRating: "medium",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, stderr, code := createWith(t, cmdtest.RunCaptured, tc.created, tc.read, tc.args...)
			assert.Equal(t, tc.wantCode, code)
			for _, want := range tc.wantStderr {
				assert.Contains(t, stderr, want)
			}
			if tc.wantRating == "" {
				assert.NotContains(t, stderr, "Risk rating")
			}

			stdout, _, code := createWith(t, cmdtest.RunJSON, tc.created, tc.read, tc.args...)
			assert.Equal(t, tc.wantCode, code)
			var got struct {
				Context struct {
					AdmissionState string `json:"admission_state"`
				} `json:"context"`
				WorkSession struct {
					AdmissionState string `json:"admission_state"`
					AISuggestion   struct {
						RiskLevel string `json:"risk_level"`
					} `json:"ai_suggestion"`
				} `json:"work_session"`
			}
			require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %s", stdout)
			// A pending create prints the pending envelope, whose context names the session.
			assert.Equal(t, tc.wantState, got.Context.AdmissionState+got.WorkSession.AdmissionState)
			assert.Equal(t, tc.wantRating, got.WorkSession.AISuggestion.RiskLevel)
		})
	}
}

func TestWorkSessionCreateShowsTheGateOfARuleRejection(t *testing.T) {
	t.Parallel()
	const message = "work session was rejected by a rule (gate: approval, next step: stop) (work session " + admissionID + ")"

	_, stderr, code := createWith(t, cmdtest.RunCaptured, ratingPendingBody, rejectedByRuleBody, "--wait")
	assert.Equal(t, utils.ExitCodeNotApproved, code)
	assert.Contains(t, stderr, "Error: "+message+"\n")
	assert.NotContains(t, stderr, "Risk rating")

	_, stderr, code = createWith(t, cmdtest.RunJSON, ratingPendingBody, rejectedByRuleBody, "--wait")
	assert.Equal(t, utils.ExitCodeNotApproved, code)
	assert.JSONEq(t, `{
		"ok": false,
		"exit_code": 6,
		"error_code": "not_approved",
		"message": "`+message+`",
		"context": {
			"operation": "create",
			"work_session_id": "`+admissionID+`",
			"admission_state": "rejected_by_rule",
			"rejection_gate": "approval",
			"next_step": {"kind": "stop"}
		},
		"next_actions": [
			{"command": "alpacon work-session describe `+admissionID+`", "description": "why it settled"},
			{"command": "alpacon work-session complete `+admissionID+`"}
		]
	}`, stderr)
}

// A server that sends none of the state fields keeps the wording and the JSON it had.
func TestWorkSessionCreateOnAnOlderServer(t *testing.T) {
	t.Parallel()
	const rejected = `{"id":"` + admissionID + `","status":"rejected","approval_request_id":"` + admissionAsk + `"}`

	t.Run("pending", func(t *testing.T) {
		t.Parallel()
		_, stderr, code := createWith(t, cmdtest.RunCaptured, olderPendingBody, "")
		assert.Equal(t, utils.ExitCodePendingApproval, code)
		assert.Contains(t, stderr, "Approval required—work session "+admissionID+" is pending. A human must approve it in the Alpacon console (web).\n")
		stdout, _, _ := createWith(t, cmdtest.RunJSON, olderPendingBody, "")
		assert.NotContains(t, stdout, "admission_state")
	})
	t.Run("active at once", func(t *testing.T) {
		t.Parallel()
		_, stderr, code := createWith(t, cmdtest.RunCaptured, olderActiveBody, "")
		assert.Equal(t, 0, code)
		assert.Contains(t, stderr, "Work session created: "+admissionID+" (status: active)\n")
		assert.NotContains(t, stderr, "Risk rating")
		stdout, _, _ := createWith(t, cmdtest.RunJSON, olderActiveBody, "")
		for _, key := range []string{"admission_state", "risk_band_pending", "ai_suggestion"} {
			assert.NotContains(t, stdout, key)
		}
	})
	t.Run("approved after the wait", func(t *testing.T) {
		t.Parallel()
		_, stderr, code := createWith(t, cmdtest.RunCaptured, olderPendingBody, olderActiveBody, "--wait")
		assert.Equal(t, 0, code)
		assert.Contains(t, stderr, "Work session "+admissionID+" approved.\n")
	})
	t.Run("rejected after the wait", func(t *testing.T) {
		t.Parallel()
		_, stderr, code := createWith(t, cmdtest.RunCaptured, olderPendingBody, rejected, "--wait")
		assert.Equal(t, utils.ExitCodeNotApproved, code)
		assert.Contains(t, stderr, "Error: work session was rejected (work session "+admissionID+")\n")
	})
}

// A wait that runs out says what the session last waited for, which the create answer may predate.
func TestTimedOutWaitNamesWhatTheSessionWaitsFor(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		read         string
		wantProgress string
		wantMessage  string
		wantState    string
	}{
		{name: "the rating", read: ratingPendingBody, wantProgress: "Waiting for the AI risk rating...", wantMessage: "The outcome is still open: it is waiting for the AI risk rating.", wantState: "risk_band_pending"},
		{name: "an approver", read: approvalPendingBody, wantProgress: "Waiting for approval...", wantMessage: "The outcome is still open: it is waiting for an approver.", wantState: "approval_pending"},
		{name: "an older server", read: olderPendingBody, wantProgress: "Waiting for approval...", wantMessage: "The outcome is still open."},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(*http.Request) (int, string) {
				return http.StatusOK, tc.read
			})}
			created := &wsapi.WorkSession{ID: admissionID, Status: wsapi.StatusPending}
			ios, out, errOut := utils.TestIOStreams()
			var waitErr error
			synctest.Test(t, func(*testing.T) {
				_, waitErr = WaitForApproval(ios, ac, admissionID, false, time.Second, 3*time.Second)
			})
			require.Error(t, waitErr)
			assert.Contains(t, errOut.String(), tc.wantProgress)

			require.NoError(t, ios.SetOutputFormat(utils.OutputFormatJSON))
			err := WaitExitError(ios, opCreate, created, eventWaitAction(admissionID), utils.NextAction{}, waitErr)

			var exitErr *utils.ExitError
			require.ErrorAs(t, err, &exitErr)
			assert.Equal(t, utils.ExitCodePendingApproval, exitErr.Code)
			var got struct {
				Message string `json:"message"`
				Context struct {
					AdmissionState string `json:"admission_state"`
				} `json:"context"`
			}
			require.NoError(t, json.Unmarshal(out.Bytes(), &got), "stdout: %s", out.String())
			assert.True(t, strings.HasSuffix(got.Message, tc.wantMessage), "message: %s", got.Message)
			assert.Equal(t, tc.wantState, got.Context.AdmissionState)
		})
	}
}

func TestWorkSessionListJSONCarriesTheAdmissionState(t *testing.T) {
	t.Parallel()
	ts := cmdtest.Server(t, map[string]cmdtest.Reply{
		"GET /api/work-sessions/sessions/": {Status: http.StatusOK, Body: `{"count":2,"results":[` + ratingPendingBody + `,` + olderPendingBody + `]}`},
	})
	build := func(ios *utils.IOStreams) *cobra.Command { return newWorkSessionListCmd(ts.Factory(), ios) }

	stdout, stderr, code := cmdtest.RunJSON(build, "--user", "all", "--status", "pending")

	require.Equal(t, 0, code, "stderr: %s", stderr)
	var rows []map[string]any
	require.NoError(t, json.Unmarshal([]byte(stdout), &rows))
	require.Len(t, rows, 2)
	assert.Equal(t, "risk_band_pending", rows[0]["admission_state"])
	assert.NotContains(t, rows[1], "admission_state")
}
