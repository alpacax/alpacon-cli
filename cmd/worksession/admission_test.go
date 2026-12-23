package worksession

import (
	"bytes"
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
	admissionID = testutil.RecordedWorkSessionID
	// approvePointer sends a person to the console to approve now.
	approvePointer = "Approve it in the Alpacon web console"
)

type sessionEdit = func(map[string]any)

// recorded is a session body the server returned, or edits of one.
type recorded struct {
	scenario string
	edits    []sessionEdit
}

func (r recorded) body(t *testing.T) string {
	t.Helper()
	return testutil.RecordedWorkSession(t, r.scenario, r.edits...)
}

var (
	createdForRating   = recorded{scenario: "created_waiting_for_rating"}
	createdForApprover = recorded{scenario: "created_waiting_for_approver"}
	openedByRule       = recorded{scenario: "opened_by_rule_after_rating"}
	approvedByPerson   = recorded{scenario: "approved_by_person"}
	rejectedByRule     = recorded{scenario: "rejected_by_rule"}
	rejectedByPerson   = recorded{scenario: "rejected_by_person"}
	expiredAfterRule   = recorded{scenario: "opened_by_rule_after_rating", edits: []sessionEdit{testutil.WithStatus(wsapi.StatusExpired)}}
	olderPending       = recorded{scenario: "waiting_for_rating", edits: []sessionEdit{testutil.FromOlderServer}}
	olderActive        = recorded{scenario: "opened_by_rule_after_rating", edits: []sessionEdit{testutil.FromOlderServer}}
)

// admissionRows are the describe rows the admission fields add, as "Field=Value".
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
		session   recorded
		wantRows  []string
		wantState any
	}{
		{name: "waiting for the rating", session: recorded{scenario: "waiting_for_rating"}, wantState: "risk_band_pending", wantRows: []string{"Admission=waiting for the AI risk rating"}},
		{name: "waiting for an approver", session: recorded{scenario: "rated_waiting_for_approver"}, wantState: "approval_pending", wantRows: []string{"Admission=waiting for an approver"}},
		{name: "opened by a rule", session: openedByRule, wantState: "opened_by_rule", wantRows: []string{"Admission=opened by a rule without an approver", "Risk rating=low"}},
		{name: "approved by a person", session: approvedByPerson, wantState: "approved_by_person", wantRows: []string{"Admission=approved by a person", "Risk rating=low"}},
		{name: "rejected by a rule", session: rejectedByRule, wantState: "rejected_by_rule", wantRows: []string{"Admission=rejected by a rule", "Rejection gate=approval", "Next step=stop"}},
		{name: "rejected by a person", session: rejectedByPerson, wantRows: []string{"Risk rating=low"}},
		{name: "an older server, pending", session: olderPending, wantRows: []string{}},
		{name: "an older server, active", session: olderActive, wantRows: []string{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := tc.session.body(t)
			ts := cmdtest.Server(t, map[string]cmdtest.Reply{
				"GET /api/work-sessions/sessions/" + admissionID + "/": {Status: http.StatusOK, Body: body},
			})
			build := func(ios *utils.IOStreams) *cobra.Command { return newWorkSessionDescribeCmd(ts.Factory(), ios) }

			table, _, code := cmdtest.RunCaptured(build, admissionID)
			require.Equal(t, 0, code)
			assert.Equal(t, tc.wantRows, admissionRows(table), "table: %s", table)

			stdout, _, code := cmdtest.RunJSON(build, admissionID)
			require.Equal(t, 0, code)
			var got, want map[string]any
			require.NoError(t, json.Unmarshal([]byte(stdout), &got))
			require.NoError(t, json.Unmarshal([]byte(body), &want))
			if tc.wantState != nil {
				want["admission_state"] = tc.wantState
			}
			assert.Equal(t, want, got)
		})
	}
}

// admissionFields are the keys of a JSON object that tell the admission state or the rating, compacted.
func admissionFields(t *testing.T, object map[string]json.RawMessage) map[string]string {
	t.Helper()
	fields := map[string]string{}
	for _, key := range []string{"admission_state", "ai_suggestion", "admission_decision"} {
		if raw, ok := object[key]; ok {
			var compact bytes.Buffer
			require.NoError(t, json.Compact(&compact, raw))
			fields[key] = compact.String()
		}
	}
	return fields
}

// createWith runs 'work-session create' against a server that answers the create with created and
// every later read with read.
func createWith(t *testing.T, run func(cmdtest.Build, ...string) (string, string, int), created, read recorded, extra ...string) (stdout, stderr string, code int) {
	t.Helper()
	replies := map[string]cmdtest.Reply{
		"GET /api/servers/servers/":         {Status: http.StatusOK, Body: `{"count":1,"results":[{"id":"550e8400-e29b-41d4-a716-446655440001","name":"web-1"}]}`},
		"POST /api/work-sessions/sessions/": {Status: http.StatusCreated, Body: created.body(t)},
	}
	if read.scenario != "" {
		replies["GET /api/work-sessions/sessions/"+admissionID+"/"] = cmdtest.Reply{Status: http.StatusOK, Body: read.body(t)}
	}
	ts := cmdtest.Server(t, replies)
	build := func(ios *utils.IOStreams) *cobra.Command { return newWorkSessionCreateCmd(ts.Factory(), ios) }
	args := []string{"--scope", "command", "--server", "web-1", "--expires-in", "1h", "--purpose", "restart nginx"}
	return run(build, append(args, extra...)...)
}

func TestWorkSessionCreateNamesTheAdmissionState(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		created     recorded
		read        recorded
		args        []string
		wantCode    int
		wantStderr  []string
		wantState   string
		wantRating  string
		wantPointer bool
	}{
		{
			name: "waiting for the rating", created: createdForRating, wantCode: utils.ExitCodePendingApproval,
			wantStderr: []string{"Work session " + admissionID + " is waiting for the AI risk rating."},
			wantState:  "risk_band_pending",
		},
		{
			name: "waiting for an approver", created: createdForApprover, wantCode: utils.ExitCodePendingApproval,
			wantStderr: []string{"Approval required—work session " + admissionID + " is waiting for an approver."},
			wantState:  "approval_pending", wantPointer: true,
		},
		{
			name: "waiting for an approver with a rating the server already shows", created: recorded{scenario: "created_waiting_for_approver", edits: []sessionEdit{testutil.WithRatingShown}},
			wantCode:   utils.ExitCodePendingApproval,
			wantStderr: []string{"Approval required—work session " + admissionID + " is waiting for an approver."},
			wantState:  "approval_pending", wantPointer: true,
		},
		{
			name: "opened by a rule at once", created: recorded{scenario: "opened_by_rule_at_create"},
			wantStderr: []string{"(status: active, opened by a rule without an approver)"},
			wantState:  "opened_by_rule",
		},
		{
			name: "opened by a rule after the wait", created: createdForRating, read: openedByRule, args: []string{"--wait"},
			wantStderr: []string{"Work session " + admissionID + " opened by a rule without an approver.", "Risk rating: low"},
			wantState:  "opened_by_rule", wantRating: "low",
		},
		{
			name: "approved by a person after the wait", created: createdForApprover, read: approvedByPerson, args: []string{"--wait"},
			wantStderr: []string{"Work session " + admissionID + " approved by a person.", "Risk rating: low"},
			wantState:  "approved_by_person", wantRating: "low",
		},
		{
			name: "let in after the wait without saying who decided", created: createdForApprover, read: recorded{scenario: "opened_under_advisory"}, args: []string{"--wait"},
			wantStderr: []string{"Work session " + admissionID + " opened.\n"},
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
			assert.Equal(t, tc.wantPointer, strings.Contains(stderr, approvePointer), "stderr: %s", stderr)

			stdout, _, code := createWith(t, cmdtest.RunJSON, tc.created, tc.read, tc.args...)
			assert.Equal(t, tc.wantCode, code)
			assert.Equal(t, tc.wantPointer, strings.Contains(stdout, approvePointer), "stdout: %s", stdout)
			var got struct {
				Context     map[string]json.RawMessage `json:"context"`
				WorkSession map[string]json.RawMessage `json:"work_session"`
				NextActions []utils.NextAction         `json:"next_actions"`
			}
			require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %s", stdout)
			carrier, other := got.WorkSession, got.Context
			if tc.wantCode == utils.ExitCodePendingApproval {
				carrier, other = got.Context, got.WorkSession
				require.NotEmpty(t, got.NextActions)
				assert.Equal(t, eventWaitAction(admissionID), got.NextActions[0])
			}
			require.NotEmpty(t, carrier, "stdout: %s", stdout)
			assert.Empty(t, other)
			want := map[string]string{}
			if tc.wantState != "" {
				want["admission_state"] = `"` + tc.wantState + `"`
			}
			if tc.wantRating != "" {
				want["ai_suggestion"] = `{"risk_level":"` + tc.wantRating + `"}`
			}
			assert.Equal(t, want, admissionFields(t, carrier))
		})
	}
}

func TestWorkSessionCreateSaysHowASettledSessionWasDecided(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		read        recorded
		wantMessage string
		wantContext string
	}{
		{
			name: "rejected by a rule", read: rejectedByRule,
			wantMessage: "work session was rejected by a rule (gate: approval, next step: stop)",
			wantContext: `,"admission_state":"rejected_by_rule","rejection_gate":"approval","next_step":{"kind":"stop"}`,
		},
		{
			name: "rejected by a rule with a rating the server already shows", read: recorded{scenario: "rejected_by_rule", edits: []sessionEdit{testutil.WithRatingShown}},
			wantMessage: "work session was rejected by a rule (gate: approval, next step: stop)",
			wantContext: `,"admission_state":"rejected_by_rule","rejection_gate":"approval","next_step":{"kind":"stop"}`,
		},
		{
			name: "rejected by a person", read: rejectedByPerson,
			wantMessage: "work session was rejected (risk rating: low)",
			wantContext: `,"ai_suggestion":{"risk_level":"low"}`,
		},
		{
			name: "opened by a rule and expired", read: expiredAfterRule,
			wantMessage: "work session expired (opened by a rule without an approver, risk rating: low)",
			wantContext: `,"admission_state":"opened_by_rule","ai_suggestion":{"risk_level":"low"}`,
		},
		{
			name: "cancelled before a decision", read: recorded{scenario: "rated_waiting_for_approver", edits: []sessionEdit{testutil.WithRatingShown, testutil.WithStatus(wsapi.StatusCancelled)}},
			wantMessage: "work session was cancelled",
		},
		{
			name: "rejected on an older server", read: recorded{scenario: "rejected_by_person", edits: []sessionEdit{testutil.FromOlderServer}},
			wantMessage: "work session was rejected",
		},
		{
			name: "expired on an older server", read: recorded{scenario: "opened_by_rule_after_rating", edits: []sessionEdit{testutil.FromOlderServer, testutil.WithStatus(wsapi.StatusExpired)}},
			wantMessage: "work session expired before it was approved",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			message := tc.wantMessage + " (work session " + admissionID + ")"

			_, stderr, code := createWith(t, cmdtest.RunCaptured, createdForRating, tc.read, "--wait")
			assert.Equal(t, utils.ExitCodeNotApproved, code)
			assert.Contains(t, stderr, "Error: "+message+"\n")

			_, stderr, code = createWith(t, cmdtest.RunJSON, createdForRating, tc.read, "--wait")
			assert.Equal(t, utils.ExitCodeNotApproved, code)
			assert.JSONEq(t, `{
				"ok": false,
				"exit_code": 6,
				"error_code": "not_approved",
				"message": "`+message+`",
				"context": {"operation": "create", "work_session_id": "`+admissionID+`"`+tc.wantContext+`},
				"next_actions": [
					{"command": "alpacon work-session describe `+admissionID+`", "description": "why it settled"},
					{"command": "alpacon work-session complete `+admissionID+`"}
				]
			}`, stderr)
		})
	}
}

// A server that sends none of the state fields keeps the wording and the JSON it had.
func TestWorkSessionCreateOnAnOlderServer(t *testing.T) {
	t.Parallel()

	t.Run("pending", func(t *testing.T) {
		t.Parallel()
		_, stderr, code := createWith(t, cmdtest.RunCaptured, olderPending, recorded{})
		assert.Equal(t, utils.ExitCodePendingApproval, code)
		assert.Contains(t, stderr, "Approval required—work session "+admissionID+" is pending. A human must approve it in the Alpacon console (web).\n")
		assert.Contains(t, stderr, approvePointer)
		stdout, _, code := createWith(t, cmdtest.RunJSON, olderPending, recorded{})
		assert.Equal(t, utils.ExitCodePendingApproval, code)
		assert.Contains(t, stdout, approvePointer)
		assert.NotContains(t, stdout, "admission_state")
	})
	t.Run("active at once", func(t *testing.T) {
		t.Parallel()
		_, stderr, code := createWith(t, cmdtest.RunCaptured, olderActive, recorded{})
		assert.Equal(t, 0, code)
		assert.Contains(t, stderr, "Work session created: "+admissionID+" (status: active)\n")
		assert.NotContains(t, stderr, "Risk rating")
		stdout, _, code := createWith(t, cmdtest.RunJSON, olderActive, recorded{})
		assert.Equal(t, 0, code)
		for _, key := range []string{"admission_state", "risk_band_pending", "ai_suggestion"} {
			assert.NotContains(t, stdout, key)
		}
	})
	t.Run("approved after the wait", func(t *testing.T) {
		t.Parallel()
		_, stderr, code := createWith(t, cmdtest.RunCaptured, olderPending, olderActive, "--wait")
		assert.Equal(t, 0, code)
		assert.Contains(t, stderr, "Work session "+admissionID+" approved.\n")
	})
}

// A wait that runs out says what the session last waited for, which the create answer predates.
func TestTimedOutWaitNamesWhatTheSessionWaitsFor(t *testing.T) {
	t.Parallel()
	const stillOpen = "timed out waiting for approval after 3s. The outcome is still unknown"
	const notActive = "timed out waiting for activation after 3s. "
	paused := func(scenario string, edits ...sessionEdit) recorded {
		return recorded{scenario: scenario, edits: append(edits, testutil.WithStatus(wsapi.StatusPaused))}
	}
	notStarted := func(scenario string, edits ...sessionEdit) recorded {
		return recorded{scenario: scenario, edits: append(edits, testutil.WithStatus(wsapi.StatusApproved))}
	}
	tests := []struct {
		name         string
		created      recorded
		read         recorded
		wantProgress string
		wantMessage  string
		wantState    string
		wantRating   string
		wantPointer  bool
	}{
		{name: "the rating", created: createdForRating, read: recorded{scenario: "waiting_for_rating"}, wantProgress: "Waiting for the AI risk rating... (", wantMessage: "timed out waiting for the AI risk rating after 3s. The outcome is still unknown. At the last check, the session was waiting for the AI risk rating.", wantState: "risk_band_pending"},
		{name: "an approver", created: createdForRating, read: recorded{scenario: "rated_waiting_for_approver"}, wantProgress: "Waiting for approval... (", wantMessage: stillOpen + ". At the last check, the session was waiting for an approver.", wantState: "approval_pending", wantPointer: true},
		{
			name: "the start of a session a rule opened", created: createdForRating, read: notStarted("opened_by_rule_after_rating"), wantProgress: "Waiting for activation... (",
			wantMessage: notActive + "It was opened by a rule without an approver but is not active yet. Risk rating: low.", wantState: "opened_by_rule", wantRating: "low",
		},
		{
			name: "the start of a session a person approved", created: createdForRating, read: notStarted("approved_by_person"), wantProgress: "Waiting for activation... (",
			wantMessage: notActive + "It was approved by a person but is not active yet. Risk rating: low.", wantState: "approved_by_person", wantRating: "low",
		},
		{
			name: "the start of a session advisory mode let in", created: createdForRating, read: notStarted("opened_under_advisory"), wantProgress: "Waiting for activation... (",
			wantMessage: notActive + "It was opened but is not active yet.",
		},
		{
			name: "a person to resume a paused session", created: createdForApprover, read: paused("approved_by_person"), wantProgress: "Waiting for activation... (",
			wantMessage: notActive + "It was approved by a person but is paused; a person must resume or end it in the Alpacon web console. Risk rating: low.",
			wantState:   "approved_by_person", wantRating: "low",
		},
		{name: "an older server, pending", created: olderPending, read: olderPending, wantProgress: "Waiting for approval... (", wantMessage: stillOpen + ".", wantPointer: true},
		{name: "an older server, approved", created: olderPending, read: notStarted("approved_by_person", testutil.FromOlderServer), wantProgress: "Waiting for activation... (", wantMessage: stillOpen + ".", wantPointer: true},
		{name: "an older server, paused", created: olderPending, read: paused("approved_by_person", testutil.FromOlderServer), wantProgress: "Waiting for approval... (", wantMessage: stillOpen + ".", wantPointer: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			read := tc.read.body(t)
			ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(*http.Request) (int, string) {
				return http.StatusOK, read
			})}
			var created wsapi.WorkSession
			require.NoError(t, json.Unmarshal([]byte(tc.created.body(t)), &created))
			ios, out, errOut := utils.TestIOStreams()
			var waitErr error
			synctest.Test(t, func(*testing.T) {
				_, waitErr = WaitForApproval(ios, ac, admissionID, true, time.Second, 3*time.Second)
			})
			require.Error(t, waitErr)
			assert.Contains(t, errOut.String(), tc.wantProgress)

			require.NoError(t, ios.SetOutputFormat(utils.OutputFormatJSON))
			err := WaitExitError(ios, opCreate, &created, eventWaitAction(admissionID), utils.NextAction{}, waitErr)

			var exitErr *utils.ExitError
			require.ErrorAs(t, err, &exitErr)
			assert.Equal(t, utils.ExitCodePendingApproval, exitErr.Code)
			var got struct {
				Message string `json:"message"`
				Context struct {
					AdmissionState string `json:"admission_state"`
					AISuggestion   struct {
						RiskLevel string `json:"risk_level"`
					} `json:"ai_suggestion"`
				} `json:"context"`
			}
			require.NoError(t, json.Unmarshal(out.Bytes(), &got), "stdout: %s", out.String())
			assert.Equal(t, tc.wantRating, got.Context.AISuggestion.RiskLevel)
			assert.Equal(t, tc.wantRating != "", strings.Contains(out.String(), "ai_suggestion"), "stdout: %s", out.String())
			assert.Equal(t, "Work session "+admissionID+": "+tc.wantMessage, got.Message)
			assert.Equal(t, tc.wantState, got.Context.AdmissionState)
			assert.Equal(t, tc.wantPointer, strings.Contains(out.String(), approvePointer), "stdout: %s", out.String())
		})
	}
}

const (
	ratingBanner   = "==== ALPACON: RISK RATING PENDING ===="
	approvalBanner = "==== ALPACON: APPROVAL PENDING ===="
)

// The local signal names what the session waits for, once per wait. It reaches the process's stderr.
func TestWorkSessionCreateSignalsWhatTheSessionWaitsFor(t *testing.T) {
	tests := []struct {
		name         string
		created      recorded
		read         recorded
		args         []string
		wantRating   int
		wantApproval int
	}{
		{name: "the rating", created: createdForRating, wantRating: 1},
		{name: "the rating, read again by the wait", created: createdForRating, read: recorded{scenario: "waiting_for_rating"}, args: []string{"--wait-approval", "200ms"}, wantRating: 1},
		{name: "an approver", created: createdForApprover, wantApproval: 1},
		{name: "an older server", created: olderPending, wantApproval: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, stderr := testutil.CaptureOutput(t, func() { createWith(t, cmdtest.RunCaptured, tc.created, tc.read, tc.args...) })

			assert.Equal(t, tc.wantRating, strings.Count(stderr, ratingBanner), "stderr: %s", stderr)
			assert.Equal(t, tc.wantApproval, strings.Count(stderr, approvalBanner), "stderr: %s", stderr)
		})
	}
}

func TestAbandonedWaitSaysWhetherTheSessionIsStillPending(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		read recorded
		want string
	}{
		{name: "pending", read: recorded{scenario: "waiting_for_rating"}, want: "; the work session is still pending."},
		{name: "let in", read: recorded{scenario: "approved_by_person", edits: []sessionEdit{testutil.WithStatus(wsapi.StatusApproved)}}, want: "; the work session was approved by a person but is not active yet."},
		{name: "let in on an older server", read: recorded{scenario: "approved_by_person", edits: []sessionEdit{testutil.WithStatus(wsapi.StatusApproved), testutil.FromOlderServer}}, want: "; the work session is still pending."},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			read, answered := tc.read.body(t), false
			ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(*http.Request) (int, string) {
				if answered {
					return http.StatusBadGateway, `{}`
				}
				answered = true
				return http.StatusOK, read
			})}
			ios, _, errOut := utils.TestIOStreams()
			var err error

			synctest.Test(t, func(*testing.T) {
				_, err = WaitForApproval(ios, ac, admissionID, true, time.Second, time.Hour)
			})

			var pending *pendingWaitError
			require.ErrorAs(t, err, &pending)
			assert.Contains(t, errOut.String(), "Stopped waiting after")
			assert.Contains(t, errOut.String(), tc.want)
		})
	}
}

func TestWaitSignalsTheApprovalOnceTheSessionIsRated(t *testing.T) {
	var reads []string
	for _, scenario := range []string{"waiting_for_rating", "waiting_for_rating", "rated_waiting_for_approver", "rated_waiting_for_approver", "approved_by_person"} {
		reads = append(reads, recorded{scenario: scenario}.body(t))
	}
	ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(*http.Request) (int, string) {
		read := reads[0]
		reads = reads[1:]
		return http.StatusOK, read
	})}
	ios, _, _ := utils.TestIOStreams()
	var err error

	_, stderr := testutil.CaptureOutput(t, func() {
		synctest.Test(t, func(*testing.T) {
			_, err = WaitForApproval(ios, ac, admissionID, false, time.Second, time.Minute)
		})
	})

	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(stderr, ratingBanner), "stderr: %s", stderr)
	assert.Equal(t, 1, strings.Count(stderr, approvalBanner), "stderr: %s", stderr)
	assert.Less(t, strings.Index(stderr, ratingBanner), strings.Index(stderr, approvalBanner))
}

func TestWorkSessionListJSONCarriesTheAdmissionState(t *testing.T) {
	t.Parallel()
	ts := cmdtest.Server(t, map[string]cmdtest.Reply{
		"GET /api/work-sessions/sessions/": {Status: http.StatusOK, Body: `{"count":2,"results":[` + createdForRating.body(t) + `,` + olderPending.body(t) + `]}`},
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

// A session exists once the server created it, so a field the CLI cannot read must not fail the
// create, which invites a second one, or hide the rest of the list.
func TestUnreadableAdmissionFieldFailsNeitherCreateNorList(t *testing.T) {
	t.Parallel()
	for field, value := range map[string]string{
		"admission_decision": `{"layer":"custom","lane":"auto_approve","clamps":"none"}`,
		"ai_suggestion":      `"low risk"`,
		"next_step":          `"stop"`,
		"risk_band_pending":  `"no"`,
		"rejection_gate":     `1`,
	} {
		t.Run(field, func(t *testing.T) {
			t.Parallel()
			odd := recorded{scenario: "created_waiting_for_approver", edits: []sessionEdit{func(session map[string]any) { session[field] = json.RawMessage(value) }}}

			stdout, stderr, code := createWith(t, cmdtest.RunJSON, odd, recorded{})
			assert.Equal(t, utils.ExitCodePendingApproval, code, "stderr: %s", stderr)
			var created struct {
				Context json.RawMessage `json:"context"`
			}
			require.NoError(t, json.Unmarshal([]byte(stdout), &created), "stdout: %s", stdout)
			assert.JSONEq(t, `{"request_id":"`+testutil.RecordedApprovalID+`","work_session_id":"`+admissionID+`"}`, string(created.Context))

			ts := cmdtest.Server(t, map[string]cmdtest.Reply{
				"GET /api/work-sessions/sessions/": {Status: http.StatusOK, Body: `{"count":2,"results":[` + odd.body(t) + `,` + createdForApprover.body(t) + `]}`},
			})
			build := func(ios *utils.IOStreams) *cobra.Command { return newWorkSessionListCmd(ts.Factory(), ios) }
			stdout, stderr, code = cmdtest.RunJSON(build, "--user", "all", "--status", "pending")
			require.Equal(t, 0, code, "stderr: %s", stderr)
			var rows []map[string]any
			require.NoError(t, json.Unmarshal([]byte(stdout), &rows))
			require.Len(t, rows, 2)
			assert.NotContains(t, rows[0], "admission_state")
			assert.Equal(t, "approval_pending", rows[1]["admission_state"])
		})
	}
}

func TestCurrentJSONPrintsAnAnswerThatIsNoSession(t *testing.T) {
	t.Parallel()
	ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(*http.Request) (int, string) {
		return http.StatusOK, `[1]`
	})}
	ios, out, _ := utils.TestIOStreams()
	require.NoError(t, ios.SetOutputFormat(utils.OutputFormatJSON))

	require.NoError(t, WriteCurrentRaw(ios, ac, admissionID))
	assert.JSONEq(t, `[1]`, out.String())
}
