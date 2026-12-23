package exec

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alpacax/alpacon-cli/api/event"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/cmd/worksession"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const blockedTermination = "Command terminated because this AI agent was blocked. Stop and tell the person you are working for; do not retry."

func forbiddenClient(t *testing.T, body string) (*client.AlpaconClient, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	return &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(*http.Request) (int, string) {
		requests.Add(1)
		return http.StatusForbidden, body
	})}, &requests
}

// Serial: the wait reads through the getCommandByID seam.
func TestApprovalWait_ABlockedAgentIsNotStillPending(t *testing.T) {
	bodies := map[string]string{utils.AgentBlocked: testutil.AgentBlockedBody, utils.WorkspaceAgentsBlocked: testutil.WorkspaceAgentsBlockedBody}
	maps.Copy(bodies, testutil.OtherForbiddenBodies)
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			denial := stubApprovalWaitSeams(t, time.Millisecond, "SUDO_APPROVAL_REQUIRED")
			runPresenceStepUp = func(*utils.IOStreams, *client.AlpaconClient, string, string, string, string, map[string]string, *worksession.Selection, string, io.Writer) error {
				return denial
			}
			ac, requests := forbiddenClient(t, body)
			ios, _, errOut := utils.TestIOStreams()

			err := RunExecWithApprovalWait(ios, ac, "srv", "sudo whoami", "", "", nil, worksession.Fixed(""), "", time.Minute, io.Discard)

			assert.Equal(t, int32(1), requests.Load())
			if name != utils.AgentBlocked && name != utils.WorkspaceAgentsBlocked {
				require.ErrorIs(t, err, error(denial))
				assert.Contains(t, errOut.String(), "the command is still pending")
				return
			}
			assert.True(t, utils.IsAgentBlocked(err), "%v", err)
			assert.NotContains(t, errOut.String(), "pending")
		})
	}
}

func TestApprovalWait_ReportsABlockAStepOnlyWarnedAbout(t *testing.T) {
	t.Parallel()
	pending := &event.PendingApprovalError{}
	ended := &event.RemoteCommandError{ErrorPhase: "terminated", DenialCode: utils.AgentBlocked, CommandID: "cmd-1"}
	failed := &event.RemoteCommandError{CommandID: "cmd-1"}
	needsMFA := &event.RemoteCommandError{CommandID: "cmd-1", Output: denialLine(sudoPresenceRequiredCode)}
	for name, tt := range map[string]struct {
		body   string
		result error
		want   func(error) bool
	}{
		"held":              {body: testutil.AgentBlockedBody, result: pending, want: utils.IsAgentBlocked},
		"sudo needs MFA":    {body: testutil.AgentBlockedBody, result: needsMFA, want: utils.IsAgentBlocked},
		"succeeded":         {body: testutil.AgentBlockedBody, want: func(err error) bool { return err == nil }},
		"failed":            {body: testutil.AgentBlockedBody, result: failed, want: func(err error) bool { return errors.Is(err, failed) }},
		"already said so":   {body: testutil.AgentBlockedBody, result: ended, want: func(err error) bool { return errors.Is(err, ended) }},
		"another refusal":   {body: testutil.OtherForbiddenBodies["role gate"], result: pending, want: func(err error) bool { return !utils.IsAgentBlocked(err) && err != nil }},
		"another, no error": {body: testutil.OtherForbiddenBodies["role gate"], want: func(err error) bool { return err == nil }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ac, _ := forbiddenClient(t, tt.body)
			ios, _, _ := utils.TestIOStreams()

			err := runWithApprovalWait(ios, ac, func() error {
				_, _ = ac.SendGetRequest("/api/dropped/")
				return tt.result
			}, 0, io.Discard)

			assert.True(t, tt.want(err), "%v", err)
		})
	}
}

func TestATerminatedCommandNamesTheBlock(t *testing.T) {
	t.Parallel()
	const id = "550e8400-e29b-41d4-a716-446655440000"
	const kept, inChunks = `"result":"kept output",`, ""
	for _, tt := range []struct {
		name, status, result, fields, want string
		notWant, wantOut                   string
	}{
		{name: "blocked", status: "completed", result: kept, fields: `"error_phase":"terminated","denial_code":"agent_blocked"`, want: blockedTermination, notWant: "[terminated]", wantOut: "kept output\n"},
		{name: "blocked, cancelled", status: "cancelled", result: kept, fields: `"error_phase":"terminated","denial_code":"agent_blocked"`, want: blockedTermination, notWant: "[terminated]", wantOut: "kept output\n"},
		{name: "blocked, cancelled, output in chunks", status: "cancelled", result: inChunks, fields: `"error_phase":"terminated","denial_code":"agent_blocked"`, want: blockedTermination, notWant: "[terminated]", wantOut: "stored output\n"},
		{name: "another phase", status: "completed", result: kept, fields: `"error_phase":"terminated"`, want: "[terminated] terminated", notWant: blockedTermination, wantOut: "kept output\n"},
		{name: "another code", status: "completed", result: kept, fields: `"error_phase":"terminated","denial_code":"work_session_revoked"`, want: "[terminated] terminated", notWant: blockedTermination, wantOut: "kept output\n"},
		{name: "another code, cancelled", status: "cancelled", result: kept, fields: `"error_phase":"terminated","denial_code":"work_session_revoked"`, want: "[terminated] terminated", notWant: blockedTermination},
	} {
		for _, format := range []string{utils.OutputFormatTable, utils.OutputFormatJSON} {
			t.Run(tt.name+"/"+format, func(t *testing.T) {
				t.Parallel()
				ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					if !strings.HasSuffix(r.URL.Path, id+"/") {
						_, _ = w.Write([]byte(`{"count":1,"results":[{"seq":0,"content":"stored output"}]}`))
						return
					}
					_, _ = fmt.Fprintf(w, `{"id":"%s","status":"%s","success":false,%s%s}`, id, tt.status, tt.result, tt.fields)
				}))
				defer ts.Close()

				// exec logs reads the job; a run reports the same detail through its error.
				stdout, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command {
					_ = ios.SetOutputFormat(format)
					return NewExecCmd(cmdtest.ClientFactory(ts), ios)
				}, "logs", id)

				assert.Equal(t, utils.ExitCodeGeneralError, code)
				assert.Equal(t, tt.wantOut, stdout)
				assert.Contains(t, stderr, tt.want)
				assert.NotContains(t, stderr, tt.notWant)
				assert.NotContains(t, stderr, "next_actions")
			})
		}
	}
}

func TestARunTerminatedByABlockReportsOnlyTheBlock(t *testing.T) {
	t.Parallel()
	for _, failed := range []error{
		&event.RemoteCommandError{ErrorPhase: "terminated", DenialCode: utils.AgentBlocked, Output: denialLine("SUDO_NO_WORKSESSION_POLICY")},
		&event.CommandStatusError{Status: "cancelled", ErrorPhase: "terminated", DenialCode: utils.AgentBlocked},
	} {
		for _, format := range []string{utils.OutputFormatTable, utils.OutputFormatJSON} {
			ios, _, errOut := utils.TestIOStreams()
			require.NoError(t, ios.SetOutputFormat(format))

			err := commandResultFailure(ios, errOut, failed, ExecInvocation)

			var exitErr *utils.ExitError
			require.ErrorAs(t, err, &exitErr)
			assert.Equal(t, utils.ExitCodeGeneralError, exitErr.Code)
			ios.FprintExitError(errOut, exitErr)
			assert.Contains(t, errOut.String(), blockedTermination)
			assert.NotContains(t, errOut.String(), "work-session update")
		}
	}
}

func TestCommandPollFailure_ABlockedAgentGetsNoNextStep(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{"blocked": testutil.AgentBlockedBody, "refused": testutil.OtherForbiddenBodies["detail only"]} {
		ac, _ := forbiddenClient(t, body)
		_, refusal := ac.SendGetRequest("/api/events/commands/")
		for _, format := range []string{utils.OutputFormatTable, utils.OutputFormatJSON} {
			ios, _, _ := utils.TestIOStreams()
			require.NoError(t, ios.SetOutputFormat(format))
			var stderr bytes.Buffer
			failure := &event.CommandPollError{CommandID: "550e8400-e29b-41d4-a716-446655440000", Err: refusal}

			err := commandPollFailure(ios, &stderr, failure, failure)

			require.Error(t, err)
			assert.Equal(t, name == "refused", strings.Contains(stderr.String(), "exec logs"), "%s: %s", name, stderr.String())
			assert.Equal(t, name == "blocked", strings.Contains(stderr.String(), testutil.AgentBlockedHint))
		}
	}
}

// blockLaterServer runs one command and then answers its later requests with refusal: the output
// read when detail is a finished row, or the status read itself when detail is empty.
func blockLaterServer(t *testing.T, detail, refusal string) *cmdtest.Fake {
	t.Helper()
	const command = "/api/events/commands/" + logsWaitJobID + "/"
	refused := cmdtest.Reply{Status: http.StatusForbidden, Body: refusal}
	routes := map[string]cmdtest.Reply{
		"GET /api/servers/servers/":       {Status: http.StatusOK, Body: `{"count":1,"results":[{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","name":"web"}]}`},
		"POST /api/events/sessions/":      {Status: http.StatusNotFound, Body: `{}`},
		"POST /api/events/commands/":      {Status: http.StatusCreated, Body: `[{"id":"` + logsWaitJobID + `"}]`},
		"GET " + command:                  {Status: http.StatusOK, Body: detail},
		"GET " + command + "chunks/":      refused,
		"GET /api/approvals/approvals/-/": refused,
	}
	if detail == "" {
		routes["GET "+command] = refused
	}
	return cmdtest.Server(t, routes)
}

// Serial: the poll tick is package state.
func TestABlockAfterTheCommandFinishedKeepsItsOutcome(t *testing.T) {
	origTick := event.CommandPollTick
	t.Cleanup(func() { event.CommandPollTick = origTick })
	event.CommandPollTick = 10 * time.Millisecond
	finished := func(fields string) string {
		return `{"id":"` + logsWaitJobID + `","status":"completed",` + fields + `}`
	}
	const warning = "The command finished, but a later request was refused"
	for name, tt := range map[string]struct {
		detail, refusal string
		code            int
		warned          bool
	}{
		"success":                  {detail: finished(`"success":true,"exit_code":0`), refusal: testutil.AgentBlockedBody, warned: true},
		"remote exit 3":            {detail: finished(`"success":false,"exit_code":3`), refusal: testutil.AgentBlockedBody, code: 3, warned: true},
		"not finished":             {refusal: testutil.AgentBlockedBody, code: utils.ExitCodeGeneralError},
		"success, another refusal": {detail: finished(`"success":true,"exit_code":0`), refusal: testutil.OtherForbiddenBodies["role gate"], code: utils.ExitCodeGeneralError},
	} {
		for command, args := range map[string][]string{"exec": {"web", "--", "id"}, "logs": {"logs", logsWaitJobID}} {
			for _, format := range []string{utils.OutputFormatTable, utils.OutputFormatJSON} {
				t.Run(name+"/"+command+"/"+format, func(t *testing.T) {
					fake := blockLaterServer(t, tt.detail, tt.refusal)

					stdout, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command {
						_ = ios.SetOutputFormat(format)
						root := &cobra.Command{Use: "alpacon"} // exec takes a server name only below a root
						root.AddCommand(NewExecCmd(fake.Factory(), ios))
						return root
					}, append([]string{"exec"}, args...)...)

					assert.Equal(t, tt.code, code, "stderr: %s", stderr)
					assert.Empty(t, stdout)
					assert.Equal(t, tt.warned, strings.Contains(stderr, warning), "stderr: %s", stderr)
					if tt.refusal != testutil.AgentBlockedBody {
						return
					}
					want := testutil.AgentBlockedHint
					if format == utils.OutputFormatJSON && !tt.warned {
						want = `"hint":"` + want + `"`
					}
					assert.Equal(t, 1, strings.Count(stderr, want), "stderr: %s", stderr)
					if !tt.warned || code == 0 {
						return
					}
					lines := strings.Split(strings.TrimSpace(stderr), "\n") // the command's own failure comes last
					report := lines[len(lines)-1]
					assert.NotContains(t, report, testutil.AgentBlockedHint)
					assert.NotContains(t, report, utils.AgentBlocked)
					if format == utils.OutputFormatJSON {
						var envelope struct {
							RemoteExitCode int `json:"remote_exit_code"`
						}
						require.NoError(t, json.Unmarshal([]byte(report), &envelope), "last line: %s", report)
						assert.Equal(t, 3, envelope.RemoteExitCode, report)
					}
				})
			}
		}
	}
}

func TestExecLogs_ABlockedApprovalLookupIsNotStillPending(t *testing.T) {
	t.Parallel()
	for name, refusal := range map[string]string{"blocked": testutil.AgentBlockedBody, "another": testutil.OtherForbiddenBodies["role gate"]} {
		fake := blockLaterServer(t, heldJob, refusal)

		_, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command {
			return NewExecCmd(fake.Factory(), ios)
		}, "logs", logsWaitJobID)

		if name == "another" {
			assert.Equal(t, utils.ExitCodePendingApproval, code, stderr)
			continue
		}
		assert.Equal(t, utils.ExitCodeGeneralError, code, stderr)
		assert.Equal(t, 1, strings.Count(stderr, testutil.AgentBlockedHint), stderr)
	}
}

// The stream's last read, for output that arrived late, comes after the command's own result.
func TestExec_ABlockAfterTheOutputArrivedLeavesStdoutAlone(t *testing.T) {
	for _, format := range []string{utils.OutputFormatTable, utils.OutputFormatJSON} {
		for name, refusal := range map[string]string{"blocked": testutil.AgentBlockedBody, "another": testutil.OtherForbiddenBodies["role gate"]} {
			next := waitPathHandler(t, waitPathEarlyFin, ok(finishedJob))
			var finished atomic.Bool
			stdout, stderr, code, _ := runExecCommandInBubble(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if finished.Load() && strings.HasSuffix(r.URL.Path, "/chunks/") {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(refusal))
					return
				}
				next.ServeHTTP(w, r)
				if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, logsWaitJobID+"/") {
					finished.Store(true)
				}
			}), "", format, "my-server", "--", "uptime")

			assert.Zero(t, code, "stderr: %s", stderr)
			assert.Equal(t, "hello", strings.TrimSpace(stdout), "%s/%s", name, format)
			assert.Equal(t, name == "another", strings.Contains(stderr, "failed to fetch trailing chunks"), "stderr: %s", stderr)
			if name == "blocked" {
				assert.Equal(t, 1, strings.Count(stderr, testutil.AgentBlockedHint), "stderr: %s", stderr)
			}
		}
	}
}

// Serial: the MFA recovery reads the process's output state.
func TestExecDetach_ABlockMetDuringTheMFARecoveryIsReported(t *testing.T) {
	for name, probe := range map[string]cmdtest.Reply{
		"blocked":   {Status: http.StatusForbidden, Body: testutil.AgentBlockedBody},
		"another":   {Status: http.StatusForbidden, Body: testutil.OtherForbiddenBodies["role gate"]},
		"not fresh": {Status: http.StatusOK, Body: `{"completed":false}`},
	} {
		t.Run(name, func(t *testing.T) {
			utils.Stdio.SetOutputDefaults("", true)
			t.Cleanup(func() { utils.Stdio.SetOutputDefaults("", false) })
			fake := cmdtest.Server(t, map[string]cmdtest.Reply{
				"GET /api/servers/servers/":      {Status: http.StatusOK, Body: `{"count":1,"results":[{"id":"srv-1","name":"prod"}]}`},
				"POST /api/events/commands/":     {Status: http.StatusForbidden, Body: `{"code":"auth_mfa_required","source":"command"}`},
				"GET /api/auth0/mfa/":            {Status: http.StatusOK, Body: `{}`},
				"GET /api/auth0/mfa/completion/": probe,
			})

			stdout, stderr, code := runInProcess(t, fake.URL, "", utils.OutputFormatJSON, []string{"--detach", "--output", "json", "prod", "id"})

			assert.Empty(t, stdout)
			assert.Equal(t, utils.ExitCodeGeneralError, code, stderr)
			assert.Equal(t, 1, fake.Hits("POST /api/events/commands/"))
			var envelope struct {
				ErrorCode string `json:"error_code"`
				Server    struct {
					Hint string `json:"hint"`
				} `json:"server"`
			}
			lines := strings.Split(strings.TrimSpace(stderr), "\n")
			require.NoError(t, json.Unmarshal([]byte(lines[len(lines)-1]), &envelope), stderr)
			if name != "blocked" {
				assert.Equal(t, utils.AuthMFARequired, envelope.ErrorCode)
				return
			}
			assert.Equal(t, utils.AgentBlocked, envelope.ErrorCode)
			assert.Equal(t, testutil.AgentBlockedHint, envelope.Server.Hint)
			assert.NotContains(t, stderr, "complete MFA")
		})
	}
}
