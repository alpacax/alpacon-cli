package exec

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"

	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type rejectionEnvelope struct {
	cliErrorEnvelope
	Server map[string]any `json:"server"`
}

func lastEnvelope(t *testing.T, stderr string) rejectionEnvelope {
	t.Helper()
	start := strings.LastIndex("\n"+stderr, "\n{")
	require.GreaterOrEqual(t, start, 0, "stderr: %s", stderr)
	var envelope rejectionEnvelope
	require.NoError(t, json.Unmarshal([]byte(stderr[start:]), &envelope), "stderr: %s", stderr)
	return envelope
}

func TestRejectedCommandReportsCauseGateAndNextStep(t *testing.T) {
	cases := []struct {
		name        string
		extra       map[string]any
		wantMessage string
		wantCode    string
		wantServer  map[string]any
		wantNext    utils.NextAction
		wantExit    int
	}{
		{
			name:        "gated cause",
			extra:       map[string]any{"rejection_cause": "risk_denied", "rejection_gate": "risk"},
			wantMessage: "was rejected: Alpacon's risk review refused it (rejection_cause: risk_denied, rejection_gate: risk)",
			wantCode:    "risk_denied",
			wantServer:  map[string]any{"rejection_cause": "risk_denied", "rejection_gate": "risk"},
			wantNext:    utils.NextAction{Description: "The workspace risk policy refuses this command; the same command is refused the same way."},
		},
		{
			name:        "signature cause has a null gate",
			extra:       map[string]any{"rejection_cause": "unsigned_file", "rejection_gate": nil},
			wantMessage: "was rejected: the file command reached the agent without a signature (rejection_cause: unsigned_file)",
			wantCode:    "unsigned_file",
			wantServer:  map[string]any{"rejection_cause": "unsigned_file", "rejection_gate": nil},
			wantNext:    utils.NextAction{Description: "The file needs a signature; the agent runs only signed files."},
		},
		{
			name:        "null cause",
			extra:       map[string]any{"rejection_cause": nil, "rejection_gate": nil},
			wantMessage: "was rejected; the server did not record why",
			wantCode:    utils.ErrorCodeNotApproved,
			wantServer:  map[string]any{"rejection_cause": nil, "rejection_gate": nil},
			wantNext:    utils.NextAction{Description: "Check the command in the Alpacon console (web); the cause was not recorded."},
		},
		{
			name:        "agent refused the signature after delivery",
			extra:       map[string]any{"status": "completed", "success": false, "rejection_cause": "signature_invalid", "rejection_gate": nil},
			wantMessage: "was rejected: the agent could not verify the file's signature (rejection_cause: signature_invalid)",
			wantCode:    "signature_invalid",
			wantServer:  map[string]any{"rejection_cause": "signature_invalid", "rejection_gate": nil},
			wantNext:    utils.NextAction{Description: "The agent refuses to run the file unless it can verify the signature."},
			wantExit:    utils.ExitCodeGeneralError,
		},
		{
			name:        "a credential the server can't hide",
			extra:       map[string]any{"rejection_cause": "risk_denied", "rejection_gate": "risk", "denial_code": "command_credential_unmaskable"},
			wantMessage: "was rejected: it has a credential that Alpacon can't safely hide (denial_code: command_credential_unmaskable, rejection_cause: risk_denied, rejection_gate: risk)",
			wantCode:    "command_credential_unmaskable",
			wantServer:  map[string]any{"rejection_cause": "risk_denied", "rejection_gate": "risk", "denial_code": "command_credential_unmaskable"},
			wantNext:    utils.NextAction{Description: "No approval can allow it as written; the server's message says what to change."},
		},
		{
			name: "syntax the command ACL could not read",
			extra: map[string]any{
				"rejection_cause": "command_acl_denied", "rejection_gate": "command_acl", "denial_code": "command_rejected_by_parser",
				"result": "The command ACL could not read the unquoted `$!`. Write `\"$!\"`.",
			},
			wantMessage: "was rejected: the Command ACL couldn't read this command's shell syntax (denial_code: command_rejected_by_parser, rejection_cause: command_acl_denied, rejection_gate: command_acl). The command ACL could not read the unquoted `$!`. Write `\"$!\"`",
			wantCode:    "command_rejected_by_parser",
			wantServer: map[string]any{
				"rejection_cause": "command_acl_denied", "rejection_gate": "command_acl", "denial_code": "command_rejected_by_parser",
				"result": "The command ACL could not read the unquoted `$!`. Write `\"$!\"`.",
			},
			wantNext: utils.NextAction{Description: "Rewrite the command as the reason suggests, or run it as a script a rule allows by name."},
		},
		{
			name:        "unknown cause falls back to its gate",
			extra:       map[string]any{"rejection_cause": "brand_new_cause", "rejection_gate": "work_session"},
			wantMessage: "was rejected: its work session refused it (rejection_cause: brand_new_cause, rejection_gate: work_session)",
			wantCode:    "brand_new_cause",
			wantServer:  map[string]any{"rejection_cause": "brand_new_cause", "rejection_gate": "work_session"},
			wantNext:    utils.NextAction{Command: "alpacon work-session current", Description: "shows the work session in use now"},
		},
	}
	surfaces := []struct {
		name, subject string
		run           func(t *testing.T, url, format string) (string, int)
	}{
		{"exec", "command " + rejectedCommandID, func(t *testing.T, url, format string) (string, int) {
			t.Helper()
			args := []string{"prod", "--", "uptime"}
			if format == utils.OutputFormatJSON {
				args = append([]string{"--output", "json"}, args...)
			}
			_, stderr, exitCode := runExecHelper(t, url, args...)
			return stderr, exitCode
		}},
		{"exec logs", "command", func(t *testing.T, url, format string) (string, int) {
			t.Helper()
			_, stderr, exitCode := runExecLogsHelper(t, url, format, rejectedCommandID)
			return stderr, exitCode
		}},
	}
	for _, surface := range surfaces {
		for _, tc := range cases {
			for _, format := range []string{utils.OutputFormatTable, utils.OutputFormatJSON} {
				t.Run(surface.name+"/"+tc.name+"/"+format, func(t *testing.T) {
					wantExit := tc.wantExit
					if wantExit == 0 {
						wantExit = utils.ExitCodeNotApproved
					}
					extra := maps.Clone(tc.extra)
					extra["work_session"] = nil
					ts := newRejectedCommandServerWith("root", "wheel", extra)
					defer ts.Close()

					stderr, exitCode := surface.run(t, ts.URL, format)

					assert.Equal(t, wantExit, exitCode, "stderr: %s", stderr)
					if format == utils.OutputFormatTable {
						assert.Contains(t, stderr, "Error: "+surface.subject+" "+tc.wantMessage+".\n")
						assert.Contains(t, stderr, "Hint: "+tc.wantNext.PlainText()+"\n")
						return
					}
					envelope := lastEnvelope(t, stderr)
					assert.False(t, envelope.OK)
					assert.Equal(t, wantExit, envelope.ExitCode)
					assert.Equal(t, tc.wantCode, envelope.ErrorCode)
					assert.Equal(t, surface.subject+" "+tc.wantMessage+".", envelope.Message)
					assert.Equal(t, tc.wantServer, envelope.Server)
					assert.Equal(t, []utils.NextAction{tc.wantNext}, envelope.NextActions)
				})
			}
		}
	}
}

func TestRejectedCommandFromOlderServerSaysTheCauseWasNotRecorded(t *testing.T) {
	const wantMessage = "was rejected; the server did not record why."
	wantNext := utils.NextAction{Description: "Check the command in the Alpacon console (web); the cause was not recorded."}
	surfaces := []struct {
		name, subject string
		run           func(t *testing.T, url, format string) (string, int)
	}{
		{"exec", "command " + rejectedCommandID, func(t *testing.T, url, format string) (string, int) {
			t.Helper()
			args := []string{"prod", "--", "uptime"}
			if format == utils.OutputFormatJSON {
				args = append([]string{"--output", "json"}, args...)
			}
			_, stderr, exitCode := runExecHelper(t, url, args...)
			return stderr, exitCode
		}},
		{"exec logs", "command", func(t *testing.T, url, format string) (string, int) {
			t.Helper()
			_, stderr, exitCode := runExecLogsHelper(t, url, format, rejectedCommandID)
			return stderr, exitCode
		}},
	}
	for _, surface := range surfaces {
		for _, format := range []string{utils.OutputFormatTable, utils.OutputFormatJSON} {
			t.Run(surface.name+"/"+format, func(t *testing.T) {
				ts := newRejectedCommandServerWith("root", "wheel", map[string]any{"work_session": nil})
				defer ts.Close()

				stderr, exitCode := surface.run(t, ts.URL, format)

				assert.Equal(t, utils.ExitCodeNotApproved, exitCode, "stderr: %s", stderr)
				assert.NotContains(t, stderr, "reviewer")
				if format == utils.OutputFormatTable {
					assert.Contains(t, stderr, "Error: "+surface.subject+" "+wantMessage+"\nHint: "+wantNext.PlainText()+"\n")
					return
				}
				envelope := lastEnvelope(t, stderr)
				assert.Equal(t, utils.ExitCodeNotApproved, envelope.ExitCode)
				assert.Equal(t, utils.ErrorCodeNotApproved, envelope.ErrorCode)
				assert.Equal(t, surface.subject+" "+wantMessage, envelope.Message)
				assert.Nil(t, envelope.Server)
				assert.Equal(t, []utils.NextAction{wantNext}, envelope.NextActions)
			})
		}
	}
}

func TestCommandACLRefusalResult(t *testing.T) {
	const aclHint = "The command needs a pre-approved command entry in this workspace; without one it is refused the same way."
	const parserHint = "Run the command as a script a rule allows by name."
	const noRule = "This command is not in the token's pre-approved list; ask a Command ACL admin to add it."
	const rejected = "command was rejected: the Command ACL did not allow it (rejection_cause: command_acl_denied, rejection_gate: command_acl)"
	const denied = "command was denied; the command did not run"
	const parserRejection = "command was rejected: the Command ACL couldn't read this command's shell syntax (denial_code: command_rejected_by_parser, rejection_cause: command_acl_denied, rejection_gate: command_acl)."
	const parserDenial = denied + " (denial_code: command_rejected_by_parser)."
	const banner = "==== ALPACON: COMMAND DENIED ====\nCommand on prod was refused by the command_acl gate and did not run.\n================================\n"
	clean := strings.Repeat("x", 255)
	cases := []struct {
		name, status, code, result        string
		wantMessage, wantHint, wantResult string
	}{
		{"rejected without a rule", "rejected", "command_acl_no_match", noRule, rejected + ". " + noRule, aclHint, noRule},
		{"denied without a rule", "denied", "command_acl_no_match", noRule, denied + " (denial_code: command_acl_no_match). the Command ACL did not allow it. " + noRule, aclHint, noRule},
		{"parser rejection with an empty result", "rejected", "command_rejected_by_parser", "", parserRejection, parserHint, ""},
		{"parser rejection cuts off the rewrite", "rejected", "command_rejected_by_parser", clean + "é. Rewrite the command as a script.", parserRejection + " " + clean + ".", parserHint, clean},
		{"parser denial cuts off the rewrite", "denied", "command_rejected_by_parser", clean + "é. Rewrite the command as a script.", parserDenial + " " + clean + ".", parserHint, clean},
		{"rejection sanitizes and bounds the result", "rejected", "command_acl_no_match", "\x1b[31m\n" + clean + "é\a", rejected + ". " + clean + ".", aclHint, clean},
		{"denial sanitizes and bounds the result", "denied", "command_acl_no_match", "\x1b[31m\n" + clean + "é\a", denied + " (denial_code: command_acl_no_match). the Command ACL did not allow it. " + clean + ".", aclHint, clean},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			extra := map[string]any{
				"status": tc.status, "rejection_cause": "command_acl_denied", "rejection_gate": "command_acl",
				"result": tc.result, "work_session": nil, "denial_code": tc.code,
			}
			ts := newRejectedCommandServerWith("", "", extra)
			t.Cleanup(ts.Close)
			stdout, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, rejectedCommandID)
			assert.Equal(t, utils.ExitCodeNotApproved, exitCode)
			assert.Empty(t, stdout)
			wantStderr := banner + "Error: " + tc.wantMessage + "\n"
			if tc.wantHint != "" {
				wantStderr += "Hint: " + tc.wantHint + "\n"
			}
			assert.Equal(t, wantStderr, stderr)

			stdout, stderr, exitCode = runExecLogsHelper(t, ts.URL, utils.OutputFormatJSON, rejectedCommandID)
			assert.Equal(t, utils.ExitCodeNotApproved, exitCode)
			assert.Empty(t, stdout)
			envelope := lastEnvelope(t, stderr)
			assert.Equal(t, utils.ExitCodeNotApproved, envelope.ExitCode)
			assert.Equal(t, tc.wantMessage, envelope.Message)
			if tc.wantHint != "" {
				assert.Equal(t, []utils.NextAction{{Description: tc.wantHint}}, envelope.NextActions)
			} else {
				assert.Empty(t, envelope.NextActions)
			}
			if tc.wantResult == "" {
				assert.NotContains(t, envelope.Server, "result")
			} else {
				assert.Equal(t, tc.wantResult, envelope.Server["result"])
			}
			assert.Equal(t, tc.code, envelope.ErrorCode)
		})
	}
}

func TestDeniedCommandReportsARefusalOnEveryExecSurface(t *testing.T) {
	tests := []struct {
		name       string
		extra      map[string]any
		wantCode   string
		wantReason string
		wantServer map[string]any
	}{
		{
			name:       "command_invalid_env",
			extra:      map[string]any{"status": "denied", "denial_code": "command_invalid_env", "result": "The command environment policy refuses `PATH`: remove it."},
			wantCode:   "command_invalid_env",
			wantReason: "(denial_code: command_invalid_env). The command environment policy refuses `PATH`: remove it.",
			wantServer: map[string]any{"denial_code": "command_invalid_env", "result": "The command environment policy refuses `PATH`: remove it."},
		},
		{
			name:       "command_dangerous_env",
			extra:      map[string]any{"status": "denied", "denial_code": "command_dangerous_env", "result": "The command environment policy refuses `PATH`: remove it."},
			wantCode:   "command_dangerous_env",
			wantReason: "(denial_code: command_dangerous_env). The command environment policy refuses `PATH`: remove it.",
			wantServer: map[string]any{"denial_code": "command_dangerous_env", "result": "The command environment policy refuses `PATH`: remove it."},
		},
		{
			name: "known denial code",
			extra: map[string]any{
				"status":      "denied",
				"denial_code": "account_not_resolved",
				"result":      "The execution account could not be resolved.",
			},
			wantCode:   "account_not_resolved",
			wantReason: "The execution account could not be resolved.",
			wantServer: map[string]any{"denial_code": "account_not_resolved", "result": "The execution account could not be resolved."},
		},
		{
			name: "unknown denial code",
			extra: map[string]any{
				"status":      "denied",
				"denial_code": "new_denial_code",
				"result":      "A newer server refused this command.",
			},
			wantCode:   "new_denial_code",
			wantReason: "A newer server refused this command.",
			wantServer: map[string]any{"denial_code": "new_denial_code", "result": "A newer server refused this command."},
		},
		{
			name: "rejection cause fallback",
			extra: map[string]any{
				"status":          "denied",
				"rejection_cause": "risk_denied",
				"rejection_gate":  "risk",
			},
			wantCode:   "risk_denied",
			wantReason: "(rejection_cause: risk_denied)",
			wantServer: map[string]any{"rejection_cause": "risk_denied", "rejection_gate": "risk"},
		},
		{
			name: "file execution cause stays a terminal denial",
			extra: map[string]any{
				"status":          "denied",
				"rejection_cause": "use_file_execution",
				"rejection_gate":  "approval",
				"result":          "The command did not run.",
			},
			wantCode:   "use_file_execution",
			wantReason: "The command did not run.",
			wantServer: map[string]any{"rejection_cause": "use_file_execution", "rejection_gate": "approval", "result": "The command did not run."},
		},
		{
			name: "signature cause stays a terminal denial",
			extra: map[string]any{
				"status":          "denied",
				"rejection_cause": "signature_invalid",
				"rejection_gate":  nil,
				"result":          "The command did not run.",
			},
			wantCode:   "signature_invalid",
			wantReason: "The command did not run.",
			wantServer: map[string]any{"rejection_cause": "signature_invalid", "rejection_gate": nil, "result": "The command did not run."},
		},
		{
			name:       "syntax the command ACL could not read",
			extra:      map[string]any{"status": "denied", "denial_code": "command_rejected_by_parser", "result": "The command ACL could not read the here-document. Run the command as a script a rule allows by name."},
			wantCode:   "command_rejected_by_parser",
			wantReason: "(denial_code: command_rejected_by_parser). The command ACL could not read the here-document. Run the command as a script a rule allows by name.",
			wantServer: map[string]any{"denial_code": "command_rejected_by_parser", "result": "The command ACL could not read the here-document. Run the command as a script a rule allows by name."},
		},
		{
			name:       "denial code named like a WorkSession gate code",
			extra:      map[string]any{"status": "denied", "denial_code": "work_session_expired", "result": ""},
			wantCode:   "work_session_expired",
			wantReason: "(denial_code: work_session_expired)",
			wantServer: map[string]any{"denial_code": "work_session_expired"},
		},
		{
			name:       "missing reason",
			extra:      map[string]any{"status": "denied", "result": ""},
			wantCode:   utils.ErrorCodeNotApproved,
			wantReason: "was denied; the command did not run",
		},
	}
	surfaces := []struct {
		name string
		run  func(t *testing.T, url, format string) (string, string, int)
	}{
		{"exec", func(t *testing.T, url, format string) (string, string, int) {
			t.Helper()
			args := []string{"prod", "--", "uptime"}
			if format == utils.OutputFormatJSON {
				args = append([]string{"--output", "json"}, args...)
			}
			return runExecHelper(t, url, args...)
		}},
		{"exec logs", func(t *testing.T, url, format string) (string, string, int) {
			t.Helper()
			return runExecLogsHelper(t, url, format, rejectedCommandID)
		}},
	}
	for _, surface := range surfaces {
		for _, tc := range tests {
			for _, format := range []string{utils.OutputFormatTable, utils.OutputFormatJSON} {
				t.Run(surface.name+"/"+tc.name+"/"+format, func(t *testing.T) {
					ts := newRejectedCommandServerWith("root", "wheel", tc.extra)
					defer ts.Close()

					stdout, stderr, exitCode := surface.run(t, ts.URL, format)

					assert.Equal(t, utils.ExitCodeNotApproved, exitCode, "stderr: %s", stderr)
					assert.Empty(t, strings.TrimSuffix(stdout, "PASS\n"))
					assert.Contains(t, stderr, "denied")
					assert.Contains(t, stderr, "command did not run")
					assert.NotContains(t, stderr, "may still be running")
					assert.Contains(t, stderr, tc.wantReason)
					if format == utils.OutputFormatTable {
						return
					}
					envelope := lastEnvelope(t, stderr)
					assert.False(t, envelope.OK)
					assert.Equal(t, utils.ExitCodeNotApproved, envelope.ExitCode)
					assert.Equal(t, tc.wantCode, envelope.ErrorCode)
					for key, value := range tc.wantServer {
						assert.Equal(t, value, envelope.Server[key], "server field %s", key)
					}
				})
			}
		}
	}
}

func TestDeniedCommandSanitizesTheDisplayedResult(t *testing.T) {
	ts := newRejectedCommandServerWith("root", "wheel", map[string]any{
		"status":      "denied",
		"denial_code": "account_not_resolved",
		"result":      "account \x1b[31mroot\x1b[0m\u202e",
	})
	defer ts.Close()

	_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, rejectedCommandID)

	assert.Equal(t, utils.ExitCodeNotApproved, exitCode, "stderr: %s", stderr)
	assert.Contains(t, stderr, "account root")
	assert.NotContains(t, stderr, "\x1b")
	assert.NotContains(t, stderr, "\u202e")
}
