package exec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alpacax/alpacon-cli/api/event"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/cmd/worksession"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExecCommandParsing(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name              string
		args              []string
		expectedUsername  string
		expectedGroupname string
		expectedServer    string
		expectedCommand   string
	}{
		{
			name:            "Simple command execution",
			args:            []string{"prod-docker", "docker", "ps"},
			expectedServer:  "prod-docker",
			expectedCommand: "docker ps",
		},
		{
			name:             "User@host syntax",
			args:             []string{"root@prod-docker", "docker", "ps"},
			expectedUsername: "root",
			expectedServer:   "prod-docker",
			expectedCommand:  "docker ps",
		},
		{
			name:             "Complex command with user",
			args:             []string{"admin@web-server", "ls", "-la", "/var/log"},
			expectedUsername: "admin",
			expectedServer:   "web-server",
			expectedCommand:  "ls -la /var/log",
		},
		{
			name:            "Single word command",
			args:            []string{"server", "uptime"},
			expectedServer:  "server",
			expectedCommand: "uptime",
		},
		{
			name:             "Complex hostname with user",
			args:             []string{"deploy@web-server-01.example.com", "systemctl", "status", "nginx"},
			expectedUsername: "deploy",
			expectedServer:   "web-server-01.example.com",
			expectedCommand:  "systemctl status nginx",
		},
		{
			name:             "Command with pipes and special characters",
			args:             []string{"root@server", "ps", "aux", "|", "grep", "nginx"},
			expectedUsername: "root",
			expectedServer:   "server",
			expectedCommand:  "ps aux | grep nginx",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ParseRemoteExecArgs(utils.Stdio, tt.args)

			assert.Equal(t, tt.expectedUsername, result.Username, "Username should match")
			assert.Equal(t, tt.expectedGroupname, result.Groupname, "Groupname should match")
			assert.Equal(t, tt.expectedServer, result.Server, "Server name should match")
			assert.Equal(t, tt.expectedCommand, result.Command, "Command should match")
		})
	}
}

func TestExecCommandParsingWithFlags(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name              string
		args              []string
		expectedUsername  string
		expectedGroupname string
		expectedServer    string
		expectedCommand   string
	}{
		{
			name:             "Username flag overrides user@host",
			args:             []string{"-u", "override", "root@prod-docker", "docker", "ps"},
			expectedUsername: "override",
			expectedServer:   "prod-docker",
			expectedCommand:  "docker ps",
		},
		{
			name:              "Groupname flag with user@host",
			args:              []string{"-g", "docker", "admin@server", "ls"},
			expectedUsername:  "admin",
			expectedGroupname: "docker",
			expectedServer:    "server",
			expectedCommand:   "ls",
		},
		{
			name:              "Both flags with user@host",
			args:              []string{"-u", "flag-user", "-g", "flag-group", "user@server", "uptime"},
			expectedUsername:  "flag-user",
			expectedGroupname: "flag-group",
			expectedServer:    "server",
			expectedCommand:   "uptime",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ParseRemoteExecArgs(utils.Stdio, tt.args)

			assert.Equal(t, tt.expectedUsername, result.Username, "Username should match")
			assert.Equal(t, tt.expectedGroupname, result.Groupname, "Groupname should match")
			assert.Equal(t, tt.expectedServer, result.Server, "Server name should match")
			assert.Equal(t, tt.expectedCommand, result.Command, "Command should match")
		})
	}
}

func TestRequiredExecPattern(t *testing.T) {
	t.Parallel()
	args := []string{"root@prod-docker", "docker", "ps"}
	result := ParseRemoteExecArgs(utils.Stdio, args)

	assert.Equal(t, "root", result.Username, "Username should be extracted from user@host")
	assert.Equal(t, "prod-docker", result.Server, "Server name should be extracted correctly")
	assert.Equal(t, "docker ps", result.Command, "Command should be preserved")
}

const (
	submittedCommandID = "550e8400-e29b-41d4-a716-446655440000"
	rerunCommandID     = "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47"
)

type submittingStream struct {
	runs []submittedRun
}

type submittedRun struct {
	id      string
	output  string
	err     error
	settled *event.EventDetails
}

func (s *submittingStream) RunCommand(_, _, _, _ string, _ map[string]string, _, _ string, out io.Writer) error {
	return s.next(out)
}

func (s *submittingStream) RunFileCommand(_ string, _ event.FileExecution, _, _, _, _ string, out io.Writer) error {
	return s.next(out)
}

func (*submittingStream) Close() {}

func (s *submittingStream) next(out io.Writer) error {
	if len(s.runs) == 0 {
		return errors.New("submittingStream: unexpected submission")
	}
	run := s.runs[0]
	s.runs = s.runs[1:]
	if observer, ok := out.(event.SubmissionObserver); ok {
		observer.CommandSubmitted(run.id)
	}
	_, _ = io.WriteString(out, run.output)
	if observer, ok := out.(event.SettlementObserver); ok && run.settled != nil {
		observer.CommandSettled(*run.settled)
	}
	return run.err
}

func installSubmittingStream(t *testing.T, runs ...submittedRun) {
	t.Helper()
	original := newCommandStream
	t.Cleanup(func() { newCommandStream = original })
	stream := &submittingStream{runs: runs}
	newCommandStream = func(*client.AlpaconClient) commandStream { return stream }
}

// Serial: these swap the newCommandStream and selectWorkSession seams.
func TestExecNamesTheSubmittedCommandOnStderrInEitherFormat(t *testing.T) {
	failed := &event.RemoteCommandError{ReportedExitCode: new(3)}
	tests := []struct {
		name     string
		format   string
		file     bool
		runErr   error
		wantCode int
	}{
		{name: "table", format: utils.OutputFormatTable},
		{name: "table file lane", format: utils.OutputFormatTable, file: true},
		{name: "table failed command", format: utils.OutputFormatTable, runErr: failed, wantCode: 3},
		{name: "json", format: utils.OutputFormatJSON},
		{name: "json file lane", format: utils.OutputFormatJSON, file: true},
		{name: "json failed command", format: utils.OutputFormatJSON, runErr: failed, wantCode: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			writeExecCommandTestConfig(t, home, "https://workspace.example")
			t.Setenv("HOME", home)
			installSubmittingStream(t, submittedRun{id: submittedCommandID, output: "prod-web-1\n", err: tt.runErr})
			installExecOfferSelection(t, worksession.Command)
			args := []string{"prod", "cat", "/etc/hostname"}
			if tt.file {
				script := filepath.Join(home, "run.sh")
				require.NoError(t, os.WriteFile(script, []byte("hostname\n"), 0o600))
				args = []string{"--file", "/opt/run.sh", "--file-from", script, "prod"}
			}
			ios, stdout, stderr := utils.TestIOStreams()
			require.NoError(t, ios.SetOutputFormat(tt.format))
			parsed := ParseRemoteExecArgs(ios, args)
			require.Empty(t, parsed.Err)

			err := RemoteExec(ios, testClientFactory("https://workspace.example"), stdout, stderr, parsed)

			assert.Equal(t, "prod-web-1\n", stdout.String())
			assert.Equal(t, "Command ID: "+submittedCommandID+"\n", stderr.String())
			if tt.wantCode == 0 {
				require.NoError(t, err)
				return
			}
			var exitErr *utils.ExitError
			require.ErrorAs(t, err, &exitErr)
			assert.Equal(t, tt.wantCode, exitErr.Code)
		})
	}
}

// Serial: these swap the newCommandStream and selectWorkSession seams.
func TestExecReportsTheSudoGrantOfACommandThatExitedZero(t *testing.T) {
	const held = `{"approval_request":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","expires_at":null,"status_path":"/api/events/commands/550e8400-e29b-41d4-a716-446655440000/"}`
	filed := event.SudoGrantWire{Status: json.RawMessage(`"pending_approval"`), Held: json.RawMessage(held)}
	unbound := event.SudoGrantWire{Status: json.RawMessage(`null`), Held: json.RawMessage(`null`)}
	denied := denialLine("SUDO_APPROVAL_REQUIRED") + "done\n"
	tests := []struct {
		name, format, output, wantNotice string
		grant                            event.SudoGrantWire
	}{
		{name: "json with a filed approval", format: utils.OutputFormatJSON, output: denied, grant: filed, wantNotice: `{"ok":true,"exit_code":0,"context":{"operation":"command"},"sudo_grant_status":"pending_approval","held":` + held + `,"sudo_denial":{"category":"SUDO_APPROVAL_REQUIRED"}}` + "\n"},
		{name: "json without a sudo denial", format: utils.OutputFormatJSON, output: "done\n", grant: unbound},
		{name: "table", format: utils.OutputFormatTable, output: denied, grant: filed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			writeExecCommandTestConfig(t, home, "https://workspace.example")
			t.Setenv("HOME", home)
			installSubmittingStream(t, submittedRun{id: submittedCommandID, output: tt.output, settled: &event.EventDetails{Result: tt.output, SudoGrant: tt.grant}})
			installExecOfferSelection(t, worksession.Command)
			ios, stdout, stderr := utils.TestIOStreams()
			require.NoError(t, ios.SetOutputFormat(tt.format))
			parsed := ParseRemoteExecArgs(ios, []string{"prod", "sudo", "true"})
			require.Empty(t, parsed.Err)

			err := RemoteExec(ios, testClientFactory("https://workspace.example"), stdout, stderr, parsed)

			require.NoError(t, err)
			assert.Equal(t, tt.output, stdout.String())
			assert.Equal(t, "Command ID: "+submittedCommandID+"\n"+tt.wantNotice, stderr.String())
		})
	}
}

func TestExecSudoGrantNoticeTakesTheNewestDenialInTheServersOrder(t *testing.T) {
	t.Parallel()
	older, newer := denialLine("SUDO_APPROVAL_REQUIRED"), denialLine("SUDO_INTENT_DEVIATION")
	w := &commandIDWriter{Writer: &bytes.Buffer{}, stderr: io.Discard}
	w.CommandSubmitted(submittedCommandID)
	streamed := newer + older // a chunk recovered at the end lands after the ones that followed it
	_, _ = io.WriteString(w, streamed)
	w.CommandSettled(event.EventDetails{Result: older + newer, SudoGrant: event.SudoGrantWire{Status: json.RawMessage(`"pending_approval"`)}})

	grant := w.settledGrant()

	require.NotNil(t, grant)
	assert.Equal(t, "SUDO_INTENT_DEVIATION", grant.Category)
}

func TestExecSudoGrantNoticeNamesNoCategoryWhenTheServersResultIsEmpty(t *testing.T) {
	t.Parallel()
	w := &commandIDWriter{Writer: &bytes.Buffer{}, stderr: io.Discard}
	w.CommandSubmitted(submittedCommandID)
	streamed := denialLine("SUDO_INTENT_DEVIATION") + denialLine("SUDO_APPROVAL_REQUIRED")
	_, _ = io.WriteString(w, streamed)
	w.CommandSettled(event.EventDetails{SudoGrant: event.SudoGrantWire{Status: json.RawMessage(`"pending_approval"`)}})

	grant := w.settledGrant()

	require.NotNil(t, grant)
	assert.JSONEq(t, `"pending_approval"`, string(grant.Status))
	assert.Empty(t, grant.Category, "streamed chunks can be out of order, so they cannot say which denial is newest")
}

func TestExecReportsNoSudoGrantForARunAfterApprovalThatExitedZero(t *testing.T) {
	home := t.TempDir()
	writeExecCommandTestConfig(t, home, "https://workspace.example")
	t.Setenv("HOME", home)
	synctest.Test(t, func(t *testing.T) {
		denial := stubApprovalWaitSeams(t, time.Millisecond, "SUDO_APPROVAL_REQUIRED")
		denial.CommandID = submittedCommandID
		installSubmittingStream(t,
			submittedRun{id: submittedCommandID, output: denialLine("SUDO_APPROVAL_REQUIRED"), err: denial},
			submittedRun{id: rerunCommandID, output: "rebooted\n", settled: &event.EventDetails{
				Result:    "rebooted\n",
				SudoGrant: event.SudoGrantWire{Status: json.RawMessage(`null`), Held: json.RawMessage(`null`)},
			}},
		)
		installExecOfferSelection(t, worksession.Command)
		getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
			return event.EventDetails{SudoGrantStatus: new("authorized")}, nil
		}
		ios, _, stderr := utils.TestIOStreams()
		require.NoError(t, ios.SetOutputFormat(utils.OutputFormatJSON))
		parsed := ParseRemoteExecArgs(ios, []string{"--wait-approval", "1m", "prod", "sudo", "reboot"})
		require.Empty(t, parsed.Err)

		err := RemoteExec(ios, testClientFactory("https://workspace.example"), io.Discard, stderr, parsed)

		require.NoError(t, err)
		assert.Equal(t, "Command ID: "+submittedCommandID+"\nCommand ID: "+rerunCommandID+"\n", stderr.String(), "the re-run's output carries no denial")
	})
}

func TestExecNamesTheCommandReRunAfterApproval(t *testing.T) {
	home := t.TempDir()
	writeExecCommandTestConfig(t, home, "https://workspace.example")
	t.Setenv("HOME", home)
	synctest.Test(t, func(t *testing.T) {
		denial := stubApprovalWaitSeams(t, time.Millisecond, "SUDO_APPROVAL_REQUIRED")
		denial.CommandID = submittedCommandID
		installSubmittingStream(t,
			submittedRun{id: submittedCommandID, err: denial},
			submittedRun{id: rerunCommandID, output: "rebooted\n"},
		)
		installExecOfferSelection(t, worksession.Command)
		getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
			return event.EventDetails{SudoGrantStatus: new("authorized")}, nil
		}
		ios, stdout, stderr := utils.TestIOStreams()
		parsed := ParseRemoteExecArgs(ios, []string{"--wait-approval", "1m", "prod", "sudo", "reboot"})
		require.Empty(t, parsed.Err)

		err := RemoteExec(ios, testClientFactory("https://workspace.example"), stdout, stderr, parsed)

		require.NoError(t, err)
		assert.Equal(t, "rebooted\n", stdout.String())
		assert.Equal(t, 1, bytes.Count(stderr.Bytes(), []byte("Command ID: "+submittedCommandID+"\n")), stderr.String())
		assert.Equal(t, 1, bytes.Count(stderr.Bytes(), []byte("Command ID: "+rerunCommandID+"\n")), stderr.String())
	})
}

func TestCommandIDWriterStripsControlCharactersFromTheID(t *testing.T) {
	t.Parallel()
	stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
	writer := &commandIDWriter{Writer: stdout, stderr: stderr}

	writer.CommandSubmitted("abc\x1b[2Jdef")

	assert.Equal(t, "Command ID: abcdef\n", stderr.String())
	assert.Empty(t, stdout.String())
}

func TestExecJSONKeepsTheOutputOfARunWhoseOutcomeIsUnknown(t *testing.T) {
	home := t.TempDir()
	writeExecCommandTestConfig(t, home, "https://workspace.example")
	t.Setenv("HOME", home)
	lost := utils.MarkOutcomeUnknown(errors.New("unexpected EOF"))
	installSubmittingStream(t, submittedRun{id: submittedCommandID, output: "before\n", err: lost})
	installExecOfferSelection(t, worksession.Command)
	ios, stdout, stderr := utils.TestIOStreams()
	require.NoError(t, ios.SetOutputFormat(utils.OutputFormatJSON))
	parsed := ParseRemoteExecArgs(ios, []string{"prod", "sudo", "whoami"})
	require.Empty(t, parsed.Err)

	err := RemoteExec(ios, testClientFactory("https://workspace.example"), stdout, stderr, parsed)

	var exitErr *utils.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, utils.ExitCodeGeneralError, exitErr.Code)
	assert.True(t, utils.IsOutcomeUnknown(exitErr), "error: %v", exitErr)
	assert.Equal(t, "before\n", stdout.String())
}

func TestExecJSONKeepsTheOutputOfADenialWhoseGrantIsAlreadySettled(t *testing.T) {
	home := t.TempDir()
	writeExecCommandTestConfig(t, home, "https://workspace.example")
	t.Setenv("HOME", home)
	for _, status := range []string{"used", "rejected"} {
		t.Run(status, func(t *testing.T) {
			denial := stubApprovalWaitSeams(t, time.Second, "SUDO_APPROVAL_REQUIRED")
			denial.CommandID = submittedCommandID
			denial.SudoGrant = event.SudoGrantWire{Status: json.RawMessage(`"` + status + `"`), Held: json.RawMessage(`null`)}
			output := "before\n" + denialLine("SUDO_APPROVAL_REQUIRED")
			installSubmittingStream(t, submittedRun{id: submittedCommandID, output: output, err: denial})
			installExecOfferSelection(t, worksession.Command)
			ios, stdout, stderr := utils.TestIOStreams()
			require.NoError(t, ios.SetOutputFormat(utils.OutputFormatJSON))
			parsed := ParseRemoteExecArgs(ios, []string{"prod", "sudo", "whoami"})
			require.Empty(t, parsed.Err)

			err := RemoteExec(ios, testClientFactory("https://workspace.example"), stdout, stderr, parsed)

			var exitErr *utils.ExitError
			require.ErrorAs(t, err, &exitErr)
			assert.Equal(t, utils.ExitCodeNotApproved, exitErr.Code)
			assert.Equal(t, output, stdout.String())
		})
	}
}

func TestRemoteExecOutputFailure(t *testing.T) {
	home := t.TempDir()
	writeExecCommandTestConfig(t, home, "https://workspace.example")
	t.Setenv("HOME", home)
	installExecOfferSelection(t, worksession.Command)
	for _, tc := range []struct {
		name, format       string
		result             error
		code               int
		errorCode, message string
	}{
		{"completed", "json", nil, 1, "cli_error", "ran on the server"},
		{"streamed", "table", nil, 1, "", "ran on the server"},
		{"remote failure", "json", &event.RemoteCommandError{ReportedExitCode: new(17)}, 17, "remote_command_failed", "exited with status 17"},
		{"timeout", "json", &event.ClientTimeoutError{CommandID: submittedCommandID, CommandStatus: "running"}, 10, "command_still_running", "still running"},
		{"refusal", "json", &event.CommandRejectedError{CommandID: submittedCommandID}, 6, "not_approved", "rejected"},
		{"held", "json", &event.PendingApprovalError{CommandID: submittedCommandID}, 4, "", "Approval required"},
		{"purpose", "json", &event.AwaitingPurposeError{CommandID: submittedCommandID}, 7, "", "Purpose required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installSubmittingStream(t, submittedRun{id: submittedCommandID, output: "private result", err: tc.result})
			ios, _, stderr := utils.TestIOStreams()
			require.NoError(t, ios.SetOutputFormat(tc.format))
			ios.Out = &testutil.LimitedOutput{Remaining: 3, Err: errors.New("disk full")}
			parsed := ParseRemoteExecArgs(ios, []string{"prod", "hostname"})
			require.Empty(t, parsed.Err)
			err := RemoteExec(ios, testClientFactory("https://workspace.example"), ios.Out, stderr, parsed)
			var exit *utils.ExitError
			require.ErrorAs(t, err, &exit)
			assert.Equal(t, tc.code, exit.Code)
			ios.PrintExitError(exit)
			report := stderr.String()
			assert.NotContains(t, report, "private result")
			assert.Equal(t, 1, strings.Count(report, "disk full"), report)
			if tc.result == nil {
				assert.Contains(t, report, "alpacon exec logs "+submittedCommandID)
				assert.NotContains(t, report, "run the command again")
			}
			if ios.IsJSON() {
				var envelope utils.JSONErrorEnvelope[map[string]any]
				require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(report, "Command ID: "+submittedCommandID+"\n")), &envelope), report)
				assert.Equal(t, tc.code, envelope.ExitCode)
				if tc.errorCode != "" {
					assert.Equal(t, tc.errorCode, envelope.ErrorCode)
				}
				if tc.code == 17 {
					assert.Equal(t, new(17), envelope.RemoteExitCode)
				}
				if tc.result == nil || tc.code == 10 {
					require.NotEmpty(t, envelope.NextActions)
					assert.Contains(t, envelope.NextActions[0].Command, submittedCommandID)
				}
				report = envelope.Message
			}
			assert.Contains(t, report, tc.message)
			assert.Contains(t, report, "disk full")
		})
	}
}
