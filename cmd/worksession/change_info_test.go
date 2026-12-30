package worksession

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	changeSessionID   = "550e8400-e29b-41d4-a716-446655440000"
	missingKindAdvice = `Tell the approver what this session does: add --kind read, or --kind change --recovery "what you will do if it goes wrong".`
	droppedWarning    = "This server doesn't store change information yet, so the approver didn't see the kind, ticket or recovery plan."
	recoveryMessage   = "A change needs a recovery plan. Add --recovery with what you will do if it goes wrong: undo it, or restore the service another way. No approver was asked."
)

func TestDescribeChangeInfo(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, body string
		rows       []string
	}{
		{"emergency", `{"requester_type":"agent","change_info":{"kind":"emergency_change","reference":"SEC-482","recovery":"Restore\nbackup\u001b\u200b"}}`,
			[]string{"Kind Emergency change", "Ticket SEC-482", `If something goes wrong Restore\nbackup\x1b\u200b`}},
		{"quoted path and backslashes", `{"change_info":{"kind":"change","reference":"OPS\\\"42\"","recovery":"copy \"C:\\backup  folder\\config\" 'config' \\n"}}`,
			[]string{"Kind Change", `Ticket OPS\"42"`, `If something goes wrong copy "C:\backup  folder\config" 'config' \n`}},
		{"invisible formatting", `{"change_info":{"kind":"change","reference":"","recovery":"복구\u034f\ufe0f"}}`,
			[]string{"Kind Change", `If something goes wrong 복구\u034f\ufe0f`}},
		{"emergency without recovery", `{"requester_type":"agent","change_info":{"kind":"emergency_change","reference":"","recovery":""}}`, []string{"Kind Emergency change", "If something goes wrong Not stated"}},
		{"read", `{"requester_type":"agent","change_info":{"kind":"read","reference":"","recovery":""}}`, []string{"Kind Read"}},
		{"ticket only", `{"requester_type":"user","change_info":{"kind":null,"reference":"OPS-14","recovery":""}}`, []string{"Ticket OPS-14"}},
		{"old response", `{"status":"pending"}`, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fake := cmdtest.Server(t, map[string]cmdtest.Reply{
				"GET /api/work-sessions/sessions/" + changeSessionID + "/": {Status: http.StatusOK, Body: tt.body},
			})
			build := func(ios *utils.IOStreams) *cobra.Command { return newWorkSessionDescribeCmd(fake.Factory(), ios) }
			out, stderr, code := cmdtest.RunJSON(build, changeSessionID)
			require.Zero(t, code, stderr)
			assert.JSONEq(t, tt.body, out)

			out, stderr, code = cmdtest.RunCaptured(build, changeSessionID)
			require.Zero(t, code, stderr)
			var rows []string
			for line := range strings.SplitSeq(out, "\n") {
				field, value, _ := strings.Cut(line, "   ")
				switch field {
				case "Kind", "Ticket", "If something goes wrong":
					rows = append(rows, field+" "+strings.TrimLeft(value, " "))
				}
			}
			assert.Equal(t, tt.rows, rows)
		})
	}
}

func TestCreateChangeInfo(t *testing.T) {
	const emergency = `{"kind":"emergency_change","reference":"SEC-482","recovery":"Restore the backup"}`
	const undeclared = `{"kind":null,"reference":"","recovery":""}`
	for _, tt := range []struct {
		name                    string
		agent                   bool
		flags                   []string
		sent, returned          string
		pending                 bool
		wantAdvice, wantWarning bool
	}{
		{name: "emergency", agent: true, flags: []string{"--kind", " emergency-change ", "--reference", " SEC-482 ", "--recovery", "Restore the backup"}, sent: emergency, returned: emergency},
		{name: "older response", agent: true, flags: []string{"--kind", "read"}, sent: `{"kind":"read"}`, wantWarning: true},
		{name: "pending without kind", agent: true, pending: true, returned: undeclared, wantAdvice: true},
		{name: "active without kind", agent: true, returned: undeclared, wantAdvice: true},
		{name: "older pending without flags", agent: true, pending: true},
		{name: "older active without flags", agent: true},
		{name: "older response with ticket", agent: true, flags: []string{"--reference", "SEC-482"}, sent: `{"reference":"SEC-482"}`, wantWarning: true},
		{name: "agent with ticket", agent: true, flags: []string{"--reference", "SEC-482"}, sent: `{"reference":"SEC-482"}`, returned: `{"kind":null,"reference":"SEC-482","recovery":""}`, wantAdvice: true},
		{name: "person without flags"},
		{name: "person with undeclared response", returned: undeclared},
		{name: "person without recovery", flags: []string{"--kind", "change"}, sent: `{"kind":"change"}`, returned: `{"kind":"change","reference":"","recovery":""}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			clearWorkSessionAgentEnvironment(t)
			if tt.agent {
				t.Setenv("AI_AGENT", "test")
			}
			status := "active"
			if tt.pending {
				status = "pending"
			}
			body := `{"id":"` + changeSessionID + `","status":"` + status + `"`
			if tt.returned != "" {
				body += `,"change_info":` + tt.returned
			}
			fake := cmdtest.Server(t, map[string]cmdtest.Reply{
				"GET /api/servers/servers/": {Status: http.StatusOK, Body: `{"count":1,"results":[{"id":"srv-1","name":"prod"}]}`},
				"POST /api/work-sessions/sessions/": {Status: http.StatusCreated, Body: body + "}", Inspect: func(r *http.Request) {
					var request map[string]json.RawMessage
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
						t.Errorf("decode create request: %v", err)
						return
					}
					assert.JSONEq(t, `"incident"`, string(request["description"]))
					if tt.sent == "" {
						assert.NotContains(t, request, "change_info")
					} else {
						assert.JSONEq(t, tt.sent, string(request["change_info"]))
					}
				}},
			})
			out, stderr, code := cmdtest.RunJSON(func(ios *utils.IOStreams) *cobra.Command { return NewWorkSessionCmd(fake.Factory(), ios) }, createArgs(tt.flags...)...)
			wantCode := 0
			if tt.pending {
				wantCode = utils.ExitCodePendingApproval
			}
			require.Equal(t, wantCode, code, stderr)
			var result struct {
				Session map[string]json.RawMessage `json:"work_session"`
				Context map[string]json.RawMessage `json:"context"`
			}
			require.NoError(t, json.Unmarshal([]byte(out), &result))
			fields := result.Session
			if tt.pending {
				fields = result.Context
			}
			require.NotNil(t, fields)
			if tt.returned != "" {
				assert.JSONEq(t, tt.returned, string(fields["change_info"]))
			} else {
				assert.NotContains(t, fields, "change_info")
			}
			assert.Equal(t, tt.wantAdvice, strings.Contains(stderr, missingKindAdvice), stderr)
			assert.LessOrEqual(t, strings.Count(stderr, missingKindAdvice), 1)
			assert.Equal(t, tt.wantWarning, strings.Contains(stderr, droppedWarning), stderr)
		})
	}
}

func TestUpdateChangeInfo(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		flags []string
		want  string
	}{
		{"only the ticket", []string{"--reference", "OPS-42"}, `{"change_info":{"reference":"OPS-42"}}`},
		{"clear text", []string{"--reference=", "--recovery", " "}, `{"change_info":{"reference":"","recovery":""}}`},
		{"change with description", []string{"--kind", "change", "--description", "Deploy", "--recovery", "Restore"}, `{"description":"Deploy","change_info":{"kind":"change","recovery":"Restore"}}`},
		{"description alone", []string{"--description", "Deploy"}, `{"description":"Deploy"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fake := cmdtest.Server(t, map[string]cmdtest.Reply{
				"PATCH /api/work-sessions/sessions/" + changeSessionID + "/": {Status: http.StatusOK, Body: `{"status":"pending"}`, Inspect: func(r *http.Request) {
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Errorf("read request: %v", err)
						return
					}
					assert.JSONEq(t, tt.want, string(body))
				}},
			})
			out, stderr, code := cmdtest.RunJSON(func(ios *utils.IOStreams) *cobra.Command { return newWorkSessionUpdateCmd(fake.Factory(), ios) }, append([]string{changeSessionID}, tt.flags...)...)
			require.Zero(t, code, stderr)
			assert.True(t, json.Valid([]byte(out)), out)
			assert.Equal(t, strings.Contains(tt.want, "change_info"), strings.Contains(stderr, droppedWarning), stderr)
			assert.NotContains(t, stderr, missingKindAdvice)
		})
	}
}

func TestChangeInfoRefusals(t *testing.T) {
	const createRoute = "POST /api/work-sessions/sessions/"
	const updateRoute = "PATCH /api/work-sessions/sessions/" + changeSessionID + "/"
	for _, tt := range []struct {
		name, route              string
		args                     []string
		body, errorCode, message string
	}{
		{"invisible recovery", createRoute, createArgs("--kind", "change", "--recovery", "\u200b"), `{"code":"work_session_recovery_required"}`, "work_session_recovery_required", recoveryMessage},
		{"recovery on edit", updateRoute, []string{"update", changeSessionID, "--recovery="}, `{"code":"work_session_recovery_required"}`, "work_session_recovery_required", recoveryMessage},
		{"locked", updateRoute, []string{"update", changeSessionID, "--reference", "OPS-42"}, `{"code":"work_session_change_info_locked"}`, "work_session_change_info_locked", "The approved session's change information can't be edited. Open a new session for different work."},
		{"field error on edit", updateRoute, []string{"update", changeSessionID, "--recovery", strings.Repeat("가", 501)}, `{"code":"max_length","field_errors":{"change_info.recovery":[{"code":"max_length","message":"Ensure this field has no more than 500 characters."}]}}`, "max_length", "change_info.recovery: Ensure this field has no more than 500 characters."},
		{"field error", createRoute, createArgs("--reference", "one\ntwo"), `{"code":"invalid_input","field_errors":{"change_info.reference":[{"code":"invalid_input","message":"Invalid input."}]}}`, "invalid_input", "change_info.reference: Invalid input."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AI_AGENT", "test")
			fake := cmdtest.Server(t, map[string]cmdtest.Reply{
				"GET /api/servers/servers/": {Status: http.StatusOK, Body: `{"count":1,"results":[{"id":"srv-1","name":"prod"}]}`},
				tt.route:                    {Status: http.StatusBadRequest, Body: tt.body},
			})
			out, stderr, code := cmdtest.RunJSON(func(ios *utils.IOStreams) *cobra.Command { return NewWorkSessionCmd(fake.Factory(), ios) }, tt.args...)
			require.Equal(t, 1, fake.Hits(tt.route), stderr)
			require.Equal(t, utils.ExitCodeGeneralError, code, stderr)
			assert.Empty(t, out)
			var problem struct {
				Code    string `json:"error_code"`
				Message string `json:"message"`
			}
			require.NoError(t, json.Unmarshal([]byte(stderr), &problem), stderr)
			assert.Equal(t, tt.errorCode, problem.Code)
			assert.Contains(t, problem.Message, tt.message)
		})
	}
}

func TestChangeInfoUnknownKind(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		args []string
	}{
		{"create", createArgs("--kind", "deploy")},
		{"update", []string{"update", changeSessionID, "--kind", "deploy"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			out, stderr, code := cmdtest.RunJSON(func(ios *utils.IOStreams) *cobra.Command {
				return NewWorkSessionCmd(cmdtest.NoClient, ios)
			}, tt.args...)
			assert.Empty(t, out)
			assert.Equal(t, utils.ExitCodeUsageError, code, stderr)
			assert.Contains(t, stderr, "invalid --kind")
			assert.Contains(t, stderr, "read, change or emergency-change")
		})
	}
}

func TestChangeInfoApprovalRestart(t *testing.T) {
	t.Parallel()
	const (
		requestID = "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47"
		notice    = "Approvers are asked again. Votes start over."
		message   = "Work session " + changeSessionID + " updated (status: pending)."
	)
	for _, tt := range []struct {
		name, restarted string
		flags           []string
	}{
		{"restarted", "true", []string{"--title", "Review logs"}},
		{"unchanged", "false", []string{"--reference", "OPS-43"}},
		{"omitted", "", []string{"--reference", "OPS-43"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			body := `{"id":"` + changeSessionID + `","status":"pending","approval_request_id":"` + requestID + `","change_info":{"kind":null,"reference":"OPS-43","recovery":""}`
			if tt.restarted != "" {
				body += `,"approval_restarted":` + tt.restarted
			}
			fake := cmdtest.Server(t, map[string]cmdtest.Reply{
				"PATCH /api/work-sessions/sessions/" + changeSessionID + "/": {Status: http.StatusOK, Body: body + "}"},
			})
			build := func(ios *utils.IOStreams) *cobra.Command { return newWorkSessionUpdateCmd(fake.Factory(), ios) }
			args := append([]string{changeSessionID}, tt.flags...)
			wantText := "Success: " + message + "\n"
			if tt.restarted == "true" {
				wantText += "Info: " + notice + " New approval request: " + requestID + "\n"
			}
			out, stderr, code := cmdtest.RunCaptured(build, args...)
			require.Zero(t, code, stderr)
			assert.Empty(t, out)
			assert.Equal(t, wantText, stderr)

			out, stderr, code = cmdtest.RunJSON(build, args...)
			require.Zero(t, code, stderr)
			assert.Empty(t, stderr)
			var result map[string]json.RawMessage
			require.NoError(t, json.Unmarshal([]byte(out), &result))
			assert.Equal(t, tt.restarted, string(result["approval_restarted"]))
			assert.JSONEq(t, `"`+requestID+`"`, string(result["approval_request_id"]))
			assert.JSONEq(t, `"`+message+`"`, string(result["message"]))
		})
	}
}

func TestUpdateAdmissionRefusals(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		code   string
		status int
	}{
		{"work_session_admission_denied", http.StatusForbidden},
		{"work_session_agent_not_allowed", http.StatusForbidden},
		{"approval_no_other_approver", http.StatusBadRequest},
		{"user_not_found", http.StatusNotFound},
		{"work_session_assignee_not_allowed", http.StatusForbidden},
	} {
		t.Run(tt.code, func(t *testing.T) {
			t.Parallel()
			refusal := cmdtest.Reply{Status: tt.status, Body: `{"code":"` + tt.code + `","hint":"Ask a workspace admin."}`}
			fake := cmdtest.Server(t, map[string]cmdtest.Reply{
				"GET /api/servers/servers/":                                  {Status: http.StatusOK, Body: `{"count":1,"results":[{"id":"srv-1","name":"prod"}]}`},
				"POST /api/work-sessions/sessions/":                          refusal,
				"PATCH /api/work-sessions/sessions/" + changeSessionID + "/": refusal,
			})
			build := func(ios *utils.IOStreams) *cobra.Command { return NewWorkSessionCmd(fake.Factory(), ios) }
			for _, args := range [][]string{createArgs("--kind", "read"), {"update", changeSessionID, "--title", "Review logs"}} {
				out, stderr, code := cmdtest.RunJSON(build, args...)
				require.Equal(t, utils.ExitCodeGeneralError, code, stderr)
				assert.Empty(t, out)
				var result map[string]json.RawMessage
				require.NoError(t, json.Unmarshal([]byte(stderr), &result))
				assert.JSONEq(t, `"`+tt.code+`"`, string(result["error_code"]))
				assert.Contains(t, stderr, "Ask a workspace admin.")
				assert.NotContains(t, result, "approval_restarted")
			}
		})
	}
}
