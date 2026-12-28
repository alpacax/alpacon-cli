package exec

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/alpacax/alpacon-cli/pkg/localsignal"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const assigneeJobID = "550e8400-e29b-41d4-a716-446655440000"

// newHeldCommandServer answers exec and exec logs with a command held at
// awaiting_approval. laneField is the raw approval_lane member, empty for an
// older server that sends none.
func newHeldCommandServer(t *testing.T, laneField string) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(heldCommandHandler(laneField))
	t.Cleanup(ts.Close)
	return ts
}

func heldCommandHandler(laneField string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		detail := func(id string) {
			_, _ = fmt.Fprintf(w, `{"id":%q,"status":"awaiting_approval","console_url":%q%s}`,
				id, "http://"+r.Host+"/commands/"+id, laneField)
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/servers/servers/":
			_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"srv-1","name":"prod"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/events/commands/":
			_, _ = w.Write([]byte(`[{"id":"8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f"}]`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/events/commands/8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f/":
			detail("8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f")
		case r.Method == http.MethodGet && r.URL.Path == "/api/events/commands/"+assigneeJobID+"/":
			detail(assigneeJobID)
		default:
			http.NotFound(w, r)
		}
	})
}

const (
	assigneeBannerTitle = "==== ALPACON: CONFIRMATION PENDING ===="
	approverBannerTitle = "==== ALPACON: APPROVAL PENDING ===="
)

func TestExecHeldCommandNamesWhoConfirms(t *testing.T) {
	for _, tc := range []struct {
		name         string
		laneField    string
		wantAssignee bool
	}{
		{"assignee", `,"approval_lane":"assignee"`, true},
		{"approver lane", `,"approval_lane":"single_approver"`, false},
		{"older server", ``, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := newHeldCommandServer(t, tc.laneField)

			_, stderr, exitCode := runExecHelper(t, ts.URL, "prod", "--", "sudo", "reboot")
			assert.Equal(t, utils.ExitCodePendingApproval, exitCode)
			if tc.wantAssignee {
				assert.Contains(t, stderr, assigneeBannerTitle+"\nsudo on prod needs your own confirmation. Confirm or reject it in the Alpacon web console.\n"+ts.URL+"/commands/8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f\n")
				assert.Contains(t, stderr, "Confirmation required—this command is held for the work session assignee's own confirmation, not for an approver.")
				assert.NotContains(t, stderr, "Approval required")
				assert.NotContains(t, stderr, approverBannerTitle)
				return
			}
			assert.Contains(t, stderr, approverBannerTitle)
			assert.Contains(t, stderr, "Approval required—this command is held for human approval in the Alpacon web console.")
			assert.NotContains(t, stderr, "assignee's own confirmation")
		})
	}
}

func TestExecLogsHeldCommandNamesWhoConfirms(t *testing.T) {
	for _, tc := range []struct {
		name         string
		laneField    string
		wantAssignee bool
	}{
		{"assignee", `,"approval_lane":"assignee"`, true},
		{"approver lane", `,"approval_lane":"single_approver"`, false},
		{"older server", ``, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := newHeldCommandServer(t, tc.laneField)

			_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, assigneeJobID)
			assert.Equal(t, utils.ExitCodePendingApproval, exitCode)
			if tc.wantAssignee {
				assert.Contains(t, stderr, assigneeBannerTitle)
				assert.Contains(t, stderr, "Confirmation required—this command is awaiting the work session assignee's own confirmation, not an approver's, in the Alpacon web console; status awaiting_approval. It runs automatically once confirmed.")
				assert.NotContains(t, stderr, "Approval required")
				return
			}
			assert.Contains(t, stderr, approverBannerTitle)
			assert.Contains(t, stderr, "Approval required—this command is awaiting human approval in the Alpacon web console; status awaiting_approval.")
			assert.NotContains(t, stderr, "assignee's own confirmation")
		})
	}
}

// The lane changes only the message and the console next action; envelope keys,
// status and exit code stay.
func TestHeldCommandJSONShapeIsTheSameForBothLanes(t *testing.T) {
	const execJobID = "8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f"
	for _, tc := range []struct {
		name  string
		logs  bool
		jobID string
		args  []string
	}{
		{"exec", false, execJobID, []string{"--output", "json", "prod", "--", "sudo", "reboot"}},
		{"exec wait timeout", false, execJobID, []string{"--output", "json", "--wait-approval", "1ms", "prod", "--", "sudo", "reboot"}},
		{"exec logs", true, assigneeJobID, []string{assigneeJobID}},
		{"exec logs wait timeout", true, assigneeJobID, []string{"--wait", "--timeout", "500ms", assigneeJobID}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			envelope := func(laneField string) (map[string]any, []utils.NextAction, string) {
				ts := newHeldCommandServer(t, laneField)
				useConsoleOrigin(t, "https://other.example") // the link is judged by the client's origin
				var stdout string
				var exitCode int
				if tc.logs {
					stdout, _, exitCode = runExecLogsHelper(t, ts.URL, utils.OutputFormatJSON, tc.args...)
				} else {
					stdout, _, exitCode = runExecHelper(t, ts.URL, tc.args...)
				}
				assert.Equal(t, utils.ExitCodePendingApproval, exitCode)
				var got map[string]any
				require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %s", stdout)
				var signal pendingApprovalSignal
				require.NoError(t, json.Unmarshal([]byte(stdout), &signal), "stdout: %s", stdout)
				return got, signal.NextActions, ts.URL + "/commands/" + tc.jobID
			}
			assignee, assigneeActions, link := envelope(`,"approval_lane":"assignee"`)
			approver, approverActions, _ := envelope(``)

			keys := func(m map[string]any) []string { return slices.Sorted(maps.Keys(m)) }
			assert.Equal(t, keys(approver), keys(assignee))
			assert.Equal(t, approver["status"], assignee["status"])
			assert.Equal(t, approver["exit_code"], assignee["exit_code"])
			require.Len(t, assigneeActions, 2)
			require.Len(t, approverActions, 2)
			assert.Equal(t, approverActions[0], assigneeActions[0])
			assert.Equal(t, utils.NextAction{Description: "Approve it in the Alpacon web console or Slack."}, approverActions[1])
			assert.Equal(t, utils.NextAction{URL: link, Description: "The work session's assignee must confirm or reject it in the Alpacon web console; an agent cannot decide it."}, assigneeActions[1])
			assert.Contains(t, assignee["message"], "assignee's own confirmation")
			assert.NotContains(t, approver["message"], "assignee's own confirmation")
		})
	}
}

func useConsoleOrigin(t *testing.T, workspaceURL string) {
	t.Helper()
	origin := utils.LocalSignalConsoleOrigin
	t.Cleanup(func() { utils.LocalSignalConsoleOrigin = origin })
	utils.LocalSignalConsoleOrigin = func() (string, string) { return workspaceURL, "" }
}

func TestExecLogsRuleChangedRejection(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/api/events/commands/"+assigneeJobID+"/" {
			_, _ = fmt.Fprintf(w, `{"id":%q,"status":"rejected","rejection_cause":"approval_rule_changed","rejection_gate":"approval","approval_lane":null}`, assigneeJobID)
			return
		}
		http.NotFound(w, r)
	}))
	defer ts.Close()

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, assigneeJobID)
	assert.Equal(t, utils.ExitCodeNotApproved, exitCode)
	assert.Contains(t, stderr, "the approval rule changed while it waited")
	assert.Contains(t, stderr, "Sending the command again applies the current rule.")
	for _, judgment := range []string{"score", "reasoning", "confidence"} {
		assert.NotContains(t, stderr, judgment)
	}
}

// TestExecLogsRuleChangedRejectionSendsNoDeniedSignal pins approval_rule_changed
// as a lapse: nobody refused the command, so no command-denied banner or
// desktop notification goes out.
func TestExecLogsRuleChangedRejectionSendsNoDeniedSignal(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/api/events/commands/"+assigneeJobID+"/" {
			_, _ = fmt.Fprintf(w, `{"id":%q,"status":"rejected","rejection_cause":"approval_rule_changed","rejection_gate":"approval","approval_lane":null}`, assigneeJobID)
			return
		}
		http.NotFound(w, r)
	}))
	defer ts.Close()
	logPath := filepath.Join(t.TempDir(), "notifications")
	require.NoError(t, os.WriteFile(logPath, nil, 0600))
	origNotifier := localsignal.NewNotifier
	t.Cleanup(func() { localsignal.NewNotifier = origNotifier })
	localsignal.NewNotifier = func() localsignal.Notifier { return approvalWaitNotifier{path: logPath} }

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, assigneeJobID)
	assert.Equal(t, utils.ExitCodeNotApproved, exitCode)
	assert.Contains(t, stderr, "the approval rule changed while it waited")
	assert.NotContains(t, stderr, "==== ALPACON: COMMAND DENIED ====")
	notifications, err := os.ReadFile(logPath)
	require.NoError(t, err)
	assert.NotContains(t, string(notifications), "Alpacon: command denied")
}
