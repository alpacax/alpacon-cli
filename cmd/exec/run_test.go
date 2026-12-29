package exec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alpacax/alpacon-cli/api/event"
	"github.com/alpacax/alpacon-cli/api/mfa"
	"github.com/alpacax/alpacon-cli/api/types"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/cmd/worksession"
	"github.com/alpacax/alpacon-cli/pkg/localsignal"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClientTimeoutLine(t *testing.T) {
	t.Parallel()
	line := clientTimeoutLine(utils.Stdio)
	assert.Contains(t, line, "[client_timeout]", "stderr should carry the phase id in brackets")
	assert.Contains(t, line, event.DescribePhase("client_timeout"),
		"stderr should include the human-readable description")
	assert.True(t, strings.HasSuffix(line, "\n"), "line must end with a newline: %q", line)
}

func TestAsPhasedError(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		err     error
		wantOk  bool
		wantNil bool
	}{
		{name: "nil_returns_false", err: nil, wantOk: false, wantNil: true},
		{name: "remote_command_error", err: &event.RemoteCommandError{ReportedExitCode: new(23)}, wantOk: true},
		{name: "client_timeout", err: &event.ClientTimeoutError{}, wantOk: true},
		{name: "wrapped_remote_command_error", err: fmt.Errorf("wrap: %w", &event.RemoteCommandError{ReportedExitCode: new(1)}), wantOk: true},
		{name: "wrapped_client_timeout", err: fmt.Errorf("wrap: %w", &event.ClientTimeoutError{}), wantOk: true},
		{name: "plain_error", err: errors.New("nope"), wantOk: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := asPhasedError(tt.err)
			assert.Equal(t, tt.wantOk, ok)
			if tt.wantNil {
				assert.NoError(t, got)
			}
		})
	}
}

func TestRemoteCommandOutcome(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name             string
		remoteErr        *event.RemoteCommandError
		wantStderrEmpty  bool
		wantStderrPhrase string
	}{
		{
			name: "phase_propagates_exit_124",
			remoteErr: &event.RemoteCommandError{
				Output:           "command timed out",
				ReportedExitCode: new(124),
				ErrorPhase:       "remote_command_exceeded_timeout",
			},
			wantStderrPhrase: "remote_command_exceeded_timeout",
		},
		{
			name: "non_zero_exit_without_phase_skips_stderr_line",
			remoteErr: &event.RemoteCommandError{
				Output:           "rsync: some files vanished",
				ReportedExitCode: new(23),
				ErrorPhase:       "",
			},
			wantStderrEmpty: true,
		},
		{
			name: "phase_still_emits_stderr",
			remoteErr: &event.RemoteCommandError{
				ReportedExitCode: new(1),
				ErrorPhase:       "agent_timeout",
			},
			wantStderrPhrase: "agent_timeout",
		},
		{
			name: "exit_1_no_phase",
			remoteErr: &event.RemoteCommandError{
				ReportedExitCode: new(1),
				ErrorPhase:       "",
			},
			wantStderrEmpty: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stderrLine := remoteCommandOutcome(utils.Stdio, tt.remoteErr)

			if tt.wantStderrEmpty {
				assert.Empty(t, stderrLine, "stderr line should be empty when no phase")
				return
			}
			assert.Contains(t, stderrLine, fmt.Sprintf("[%s]", tt.wantStderrPhrase),
				"stderr should carry the phase identifier in brackets for CI/grep")
			assert.Contains(t, stderrLine, event.DescribePhase(tt.wantStderrPhrase),
				"stderr should include the human-readable phase description")
			assert.True(t, strings.HasSuffix(stderrLine, "\n"),
				"stderr line must end with a newline: %q", stderrLine)
		})
	}
}

// The phase line bypasses the Cli* helpers and DescribePhase echoes an unknown phase verbatim, so
// an attacker-chosen error_phase must be sanitized where the line is built. The second case pins
// the order: the lookup runs on the raw phase, so a payload that only sanitizes into a known phase
// cannot borrow that phase's description.
func TestRemoteCommandOutcomeSanitizesPhase(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		phase      string
		wantStderr string
	}{
		{
			name:       "unknown phase keeps its safe characters",
			phase:      "boom\x1b[2K\u202e_phase",
			wantStderr: utils.Red("Error") + ": [boom_phase] boom_phase\n",
		},
		{
			name:       "payload sanitizing into a known phase does not borrow its description",
			phase:      "agent_\x1b[2K\u202etimeout",
			wantStderr: utils.Red("Error") + ": [agent_timeout] agent_timeout\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stderrLine := remoteCommandOutcome(utils.Stdio, &event.RemoteCommandError{
				ReportedExitCode: new(1),
				ErrorPhase:       tt.phase,
			})

			assert.Equal(t, tt.wantStderr, stderrLine)
		})
	}
}

func TestDetachResultLines(t *testing.T) {
	t.Parallel()
	line1, line2 := detachResultLines("a1b2c3d4-1234-5678-abcd-000000000000")
	assert.Equal(t, "Job submitted: a1b2c3d4-1234-5678-abcd-000000000000", line1)
	assert.Equal(t, "Run `alpacon exec logs a1b2c3d4-1234-5678-abcd-000000000000` to check the result.", line2)
}

func TestDetachResultLines_NameTheLogsCommandOnlyForAUUID(t *testing.T) {
	t.Parallel()
	const fallback = "alpacon exec logs refuses the ID the server returned, so check the result in the Alpacon web console."
	tests := []struct {
		name      string
		jobID     string
		wantLine1 string
		wantLine2 string
	}{
		{name: "not a uuid", jobID: "job-1\x1b[2K\u202e", wantLine1: "Job submitted: job-1", wantLine2: fallback},
		{name: "shell syntax", jobID: "a b$(x)", wantLine1: "Job submitted: a b$(x)", wantLine2: fallback},
		{
			name:      "uuid with control text",
			jobID:     "550e8400-e29b-41d4-a716-446655440000\x1b[2K",
			wantLine1: "Job submitted: 550e8400-e29b-41d4-a716-446655440000",
			wantLine2: fallback,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			line1, line2 := detachResultLines(tt.jobID)

			assert.Equal(t, tt.wantLine1, line1)
			assert.Equal(t, tt.wantLine2, line2)
		})
	}
}

// stubApprovalWaitSeams swaps the wait loop's seams and poll interval until cleanup, and returns a
// denial with a CommandID (one without never enters the loop) carrying the plugin line for code.
func stubApprovalWaitSeams(t *testing.T, interval time.Duration, code string) *event.RemoteCommandError {
	t.Helper()
	origStepUp, origStream, origInterval, origGetCommand := runPresenceStepUp, streamApprovedCommand, approvalWaitPollInterval, getCommandByID
	t.Cleanup(func() {
		runPresenceStepUp, streamApprovedCommand, approvalWaitPollInterval, getCommandByID = origStepUp, origStream, origInterval, origGetCommand
	})
	approvalWaitPollInterval = interval
	return &event.RemoteCommandError{Output: denialLine(code), ReportedExitCode: new(1), CommandID: "8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f"}
}

// Serial: the wait reads through the getCommandByID seam.
func TestApprovalWaitSettlesOnARefusalReadPastTheDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		denial := stubApprovalWaitSeams(t, 10*time.Millisecond, "SUDO_APPROVAL_REQUIRED")
		runPresenceStepUp = func(*utils.IOStreams, *client.AlpaconClient, string, string, string, string, map[string]string, *worksession.Selection, string, io.Writer) error {
			return denial
		}
		getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
			time.Sleep(2 * time.Second) // answers after the wait's one-second deadline
			return event.EventDetails{Status: "completed", SudoGrantStatus: new("rejected")}, nil
		}

		err := RunExecWithApprovalWait(utils.Stdio, nil, "srv", "sudo whoami", "", "", nil, worksession.Fixed(""), "", time.Second, io.Discard)

		_, rejected := errors.AsType[*event.CommandRejectedError](err)
		assert.True(t, rejected, "a refusal read at the deadline is the answer, not a timeout: %v", err)
	})
}

// Serial: the wait reads through the getCommandByID seam.
func TestApprovalWaitStopsWhenAnotherSubmissionUsedTheGrant(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		denial := stubApprovalWaitSeams(t, 10*time.Millisecond, "SUDO_APPROVAL_REQUIRED")
		submits := 0
		runPresenceStepUp = func(*utils.IOStreams, *client.AlpaconClient, string, string, string, string, map[string]string, *worksession.Selection, string, io.Writer) error {
			submits++
			return denial
		}
		getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
			return event.EventDetails{
				Status:          "completed",
				SudoGrantStatus: new("used"),
				SudoGrant:       event.SudoGrantWire{Status: json.RawMessage(`"used"`), Held: json.RawMessage(`null`)},
			}, nil
		}
		started := time.Now()

		err := RunExecWithApprovalWait(utils.Stdio, nil, "srv", "sudo whoami", "", "", nil, worksession.Fixed(""), "", time.Minute, io.Discard)

		var exitErr *utils.ExitError
		require.ErrorAs(t, err, &exitErr)
		assert.Equal(t, utils.ExitCodeNotApproved, exitErr.Code)
		assert.Less(t, time.Since(started), time.Second, "used is an answer, so the wait must not run out its timeout")
		assert.Equal(t, 1, submits, "the grant is gone, so the command is not run again")
		ios, _, errOut := utils.TestIOStreams()
		require.NoError(t, ios.SetOutputFormat(utils.OutputFormatJSON))
		ios.FprintExitError(errOut, exitErr)
		assert.JSONEq(t, `{"sudo_grant_status":"used","held":null,"sudo_denial":{"category":"SUDO_APPROVAL_REQUIRED"}}`, sudoKeys(t, errOut.String()))
		assert.NotContains(t, errOut.String(), `"command":"alpacon exec`, "a re-run would file a new approval without asking the user")
	})
}

// Serial: the wait reads through the getCommandByID seam.
func TestACancelledRequestEndsTheWaitAndSaysSo(t *testing.T) {
	cancelled := event.SudoGrantWire{Status: json.RawMessage(`"expired"`), Reason: json.RawMessage(`"approval_cancelled"`), Held: json.RawMessage(`null`)}
	for name, settledAtOnce := range map[string]bool{"during the wait": false, "before the first read": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				denial := stubApprovalWaitSeams(t, 10*time.Millisecond, "SUDO_APPROVAL_REQUIRED")
				if settledAtOnce {
					denial.SudoGrant = cancelled
				}
				getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
					return event.EventDetails{Status: "completed", SudoGrantStatus: new("expired"), SudoGrant: cancelled}, nil
				}
				ios, _, errOut := utils.TestIOStreams()
				require.NoError(t, ios.SetOutputFormat(utils.OutputFormatJSON))
				started := time.Now()

				err := runWithApprovalWait(ios, nil, func() error { return denial }, time.Minute, io.Discard)

				assert.Less(t, time.Since(started), time.Second)
				rejected, ok := errors.AsType[*event.CommandRejectedError](err)
				require.True(t, ok, "%v", err)
				assert.Contains(t, rejected.Error(), "its approval request was cancelled or replaced by a newer one")
				assert.Equal(t, "approval_cancelled", rejected.ErrorCode())
				var exitErr *utils.ExitError
				require.ErrorAs(t, commandResultFailure(ios, errOut, err, ExecInvocation), &exitErr)
				assert.Equal(t, utils.ExitCodeNotApproved, exitErr.Code)
				ios.FprintExitError(errOut, exitErr)
				assert.JSONEq(t, `{"sudo_grant_status":"expired","held":null,"sudo_denial":{"category":"SUDO_APPROVAL_REQUIRED"}}`, sudoKeys(t, errOut.String()))
				assert.Contains(t, errOut.String(), `"sudo_grant_reason":"approval_cancelled"`)
			})
		})
	}
}

// Serial: the wait reads through the getCommandByID seam.
func TestApprovalDenialAlreadySettledExitsNotApproved(t *testing.T) {
	for _, status := range []string{"used", "rejected", "expired"} {
		for name, wait := range map[string]time.Duration{"without a wait": 0, "with a wait shorter than the first poll": time.Second} {
			t.Run(status+" "+name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					denial := stubApprovalWaitSeams(t, 5*time.Second, "SUDO_APPROVAL_REQUIRED")
					denial.SudoGrant = event.SudoGrantWire{Status: json.RawMessage(`"` + status + `"`), Held: json.RawMessage(`null`)}
					submits := 0
					run := func() error {
						submits++
						return denial
					}
					ios, _, errOut := utils.TestIOStreams()
					require.NoError(t, ios.SetOutputFormat(utils.OutputFormatJSON))
					started := time.Now()

					err := runWithApprovalWait(ios, nil, run, wait, io.Discard)

					require.NoError(t, pendingApprovalFailure(ios, errOut, err, RemoteExecArgs{}), "a settled grant is not pending")
					var exitErr *utils.ExitError
					require.ErrorAs(t, commandResultFailure(ios, errOut, err, ExecInvocation), &exitErr)
					assert.Equal(t, utils.ExitCodeNotApproved, exitErr.Code)
					assert.Zero(t, time.Since(started), "the answer is already known, so nothing is waited for")
					assert.Equal(t, 1, submits)
					ios.FprintExitError(errOut, exitErr)
					assert.JSONEq(t, `{"sudo_grant_status":"`+status+`","held":null,"sudo_denial":{"category":"SUDO_APPROVAL_REQUIRED"}}`, sudoKeys(t, errOut.String()))
					assert.NotContains(t, errOut.String(), "next_actions")
				})
			})
		}
	}
}

// Serial: the wait reads through the getCommandByID and streamApprovedCommand seams.
func TestHeldCommandDeniedWithASettledGrantExitsNotApproved(t *testing.T) {
	for _, status := range []string{"used", "rejected", "expired"} {
		for name, grantsBeforeHold := range map[string]int{"on the first run": 0, "on the re-run after a grant": 1} {
			t.Run(status+" "+name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					denial := stubApprovalWaitSeams(t, time.Second, "SUDO_APPROVAL_REQUIRED")
					settled := *denial
					settled.SudoGrant = event.SudoGrantWire{Status: json.RawMessage(`"` + status + `"`), Held: json.RawMessage(`null`)}
					submits := 0
					run := func() error {
						submits++
						if submits <= grantsBeforeHold {
							return denial
						}
						return &event.PendingApprovalError{CommandID: "held"}
					}
					polls := 0
					getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
						polls++
						return event.EventDetails{SudoGrantStatus: new("authorized")}, nil
					}
					streamApprovedCommand = func(*client.AlpaconClient, *event.PendingApprovalError, io.Writer, time.Duration) error {
						return &settled
					}
					ios, _, errOut := utils.TestIOStreams()
					require.NoError(t, ios.SetOutputFormat(utils.OutputFormatJSON))
					wait := time.Duration(grantsBeforeHold)*time.Second + 500*time.Millisecond // ends before a poll after the hold

					err := runWithApprovalWait(ios, nil, run, wait, io.Discard)
					errOut.Reset() // a held re-run warns before the envelope

					require.NoError(t, pendingApprovalFailure(ios, errOut, err, RemoteExecArgs{}), "a settled grant is not pending")
					var exitErr *utils.ExitError
					require.ErrorAs(t, commandResultFailure(ios, errOut, err, ExecInvocation), &exitErr)
					assert.Equal(t, utils.ExitCodeNotApproved, exitErr.Code)
					assert.Equal(t, grantsBeforeHold, polls, "the settled grant needs no read")
					ios.FprintExitError(errOut, exitErr)
					assert.JSONEq(t, `{"sudo_grant_status":"`+status+`","held":null,"sudo_denial":{"category":"SUDO_APPROVAL_REQUIRED"}}`, sudoKeys(t, errOut.String()))
					assert.NotContains(t, errOut.String(), "next_actions")
				})
			})
		}
	}
}

// Serial: the wait reads through the getCommandByID seam.
func TestApprovalWaitReportsAReRunWhoseGrantIsAlreadyUsed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		denial := stubApprovalWaitSeams(t, 10*time.Millisecond, "SUDO_APPROVAL_REQUIRED")
		spent := *denial
		spent.SudoGrant = event.SudoGrantWire{Status: json.RawMessage(`"used"`), Held: json.RawMessage(`null`)}
		submits := 0
		run := func() error {
			submits++
			if submits == 1 {
				return denial
			}
			return &spent
		}
		getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
			return event.EventDetails{Status: "completed", SudoGrantStatus: new("authorized")}, nil
		}
		ios, _, errOut := utils.TestIOStreams()

		err := runWithApprovalWait(ios, nil, run, time.Minute, io.Discard)

		require.ErrorIs(t, err, errSudoGrantUsed)
		assert.Equal(t, 2, submits)
		assert.NotContains(t, errOut.String(), "Re-run the command", "the error says to ask the user first")
	})
}

// Serial: the wait reads through the getCommandByID seam.
func TestApprovalWaitTimeoutKeepsTheReadThatCrossedTheDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		denial := stubApprovalWaitSeams(t, 10*time.Millisecond, "SUDO_APPROVAL_REQUIRED")
		denial.Held = &utils.HeldRequest{ApprovalRequest: heldRequestUUID, StatusPath: heldStatusPath}
		denial.SudoGrant = event.SudoGrantWire{Status: json.RawMessage(`"pending_approval"`), Held: json.RawMessage(`{}`)}
		runPresenceStepUp = func(*utils.IOStreams, *client.AlpaconClient, string, string, string, string, map[string]string, *worksession.Selection, string, io.Writer) error {
			return denial
		}
		getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
			time.Sleep(2 * time.Second) // answers after the wait's one-second deadline
			return event.EventDetails{
				SudoGrantStatus: new("pending_approval"),
				SudoGrant:       event.SudoGrantWire{Status: json.RawMessage(`"pending_approval"`), Held: json.RawMessage(`null`)},
			}, nil
		}

		err := RunExecWithApprovalWait(utils.Stdio, nil, "srv", "sudo whoami", "", "", nil, worksession.Fixed(""), "", time.Second, io.Discard)

		remoteErr, ok := errors.AsType[*event.RemoteCommandError](err)
		require.True(t, ok, "the timeout must still return the denial: %v", err)
		assert.Nil(t, remoteErr.Held, "the last read withdrew the hold")
		assert.JSONEq(t, `null`, string(remoteErr.SudoGrant.Held))
	})
}

func TestRunExecWithApprovalWait_NullHeldAfterCancelDoesNotEndTheWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		denial := stubApprovalWaitSeams(t, 10*time.Millisecond, "SUDO_APPROVAL_REQUIRED")
		denial.Held = &utils.HeldRequest{ApprovalRequest: heldRequestUUID, StatusPath: heldStatusPath}
		submits := 0
		runPresenceStepUp = func(*utils.IOStreams, *client.AlpaconClient, string, string, string, string, map[string]string, *worksession.Selection, string, io.Writer) error {
			submits++
			return denial
		}
		polls := 0
		getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
			polls++
			status, requestID := "pending_approval", heldRequestUUID
			return event.EventDetails{SudoGrantStatus: &status, SudoApprovalRequestID: &requestID}, nil
		}

		err := RunExecWithApprovalWait(utils.Stdio, nil, "srv", "sudo reboot", "", "", nil, worksession.Fixed(""), "", 80*time.Millisecond, io.Discard)

		var remoteErr *event.RemoteCommandError
		require.ErrorAs(t, err, &remoteErr)
		assert.Equal(t, 1, submits)
		assert.Greater(t, polls, 1)
		assert.Equal(t, heldRequestUUID, remoteErr.ApprovalRequestID)
		assert.Nil(t, remoteErr.Held)
		assert.NotNil(t, denial.Held, "the caller's denial is copied, not changed")
	})
}

func TestRunExecWithApprovalWait_TimeoutCarriesTheLatestHeld(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		denial := stubApprovalWaitSeams(t, 10*time.Millisecond, "SUDO_APPROVAL_REQUIRED")
		runPresenceStepUp = func(*utils.IOStreams, *client.AlpaconClient, string, string, string, string, map[string]string, *worksession.Selection, string, io.Writer) error {
			return denial
		}
		held := &utils.HeldRequest{ApprovalRequest: heldRequestUUID, StatusPath: heldStatusPath}
		getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
			status := "pending_approval"
			return event.EventDetails{SudoGrantStatus: &status, Held: held}, nil
		}

		err := RunExecWithApprovalWait(utils.Stdio, nil, "srv", "sudo reboot", "", "", nil, worksession.Fixed(""), "", 80*time.Millisecond, io.Discard)

		var remoteErr *event.RemoteCommandError
		require.ErrorAs(t, err, &remoteErr)
		assert.Same(t, held, remoteErr.Held)
	})
}

func TestRunExecWithApprovalWait_ExpiredDeadlineDoesNotClaimApprovalWasLate(t *testing.T) {
	denial := stubApprovalWaitSeams(t, time.Millisecond, "SUDO_APPROVAL_REQUIRED")
	runPresenceStepUp = func(*utils.IOStreams, *client.AlpaconClient, string, string, string, string, map[string]string, *worksession.Selection, string, io.Writer) error {
		return denial
	}
	past := time.Date(2001, 11, 6, 17, 20, 0, 0, time.UTC)
	polls := 0
	getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
		polls++
		if polls == 1 {
			status := "pending_approval"
			return event.EventDetails{SudoGrantStatus: &status, Held: &utils.HeldRequest{ApprovalRequest: heldRequestUUID, ExpiresAt: &past, StatusPath: heldStatusPath}}, nil
		}
		status := "authorized"
		return event.EventDetails{SudoGrantStatus: &status}, nil
	}

	stderr := captureStderr(t, func() {
		_ = RunExecWithApprovalWait(utils.Stdio, nil, "srv", "sudo reboot", "", "", nil, worksession.Fixed(""), "", time.Minute, io.Discard)
	})

	assert.Contains(t, stderr, "The approval deadline (2001-11-06T17:20:00Z) has passed and the command was denied again.")
	assert.Contains(t, stderr, "Re-run the command to request a new approval.")
	assert.NotContains(t, stderr, "granted after")
}

func TestRunExecWithApprovalWait_DeadlineCanPassDuringTheRerun(t *testing.T) {
	stderr := captureStderr(t, func() {
		synctest.Test(t, func(t *testing.T) {
			denial := stubApprovalWaitSeams(t, 10*time.Millisecond, "SUDO_APPROVAL_REQUIRED")
			expiresAt := time.Now().Add(15 * time.Millisecond)
			denial.Held = &utils.HeldRequest{ApprovalRequest: heldRequestUUID, ExpiresAt: &expiresAt}
			submits := 0
			var rerunStarted time.Time
			runPresenceStepUp = func(*utils.IOStreams, *client.AlpaconClient, string, string, string, string, map[string]string, *worksession.Selection, string, io.Writer) error {
				submits++
				if submits == 2 {
					rerunStarted = time.Now()
					time.Sleep(20 * time.Millisecond)
				}
				return denial
			}
			getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
				status := "authorized"
				return event.EventDetails{SudoGrantStatus: &status}, nil
			}

			_ = RunExecWithApprovalWait(utils.Stdio, nil, "srv", "sudo reboot", "", "", nil, worksession.Fixed(""), "", time.Minute, io.Discard)

			assert.Equal(t, 2, submits)
			assert.True(t, rerunStarted.Before(expiresAt), "re-run started at %s, deadline %s", rerunStarted, expiresAt)
		})
	})
	assert.Contains(t, stderr, "has passed and the command was denied again.")
	assert.NotContains(t, stderr, "granted after")
	assert.NotContains(t, stderr, "passed before the re-run")
}

func TestRunExecWithApprovalWait_ApprovalWithNoDeadlineKeepsTheReusedGrantWarning(t *testing.T) {
	denial := stubApprovalWaitSeams(t, time.Millisecond, "SUDO_APPROVAL_REQUIRED")
	denial.Held = &utils.HeldRequest{ApprovalRequest: heldRequestUUID, StatusPath: heldStatusPath}
	runPresenceStepUp = func(*utils.IOStreams, *client.AlpaconClient, string, string, string, string, map[string]string, *worksession.Selection, string, io.Writer) error {
		return denial
	}
	getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
		status := "authorized"
		return event.EventDetails{SudoGrantStatus: &status}, nil
	}

	stderr := captureStderr(t, func() {
		_ = RunExecWithApprovalWait(utils.Stdio, nil, "srv", "sudo reboot", "", "", nil, worksession.Fixed(""), "", time.Minute, io.Discard)
	})

	assert.Contains(t, stderr, "the grant appears already used or expired")
	assert.NotContains(t, stderr, "deadline")
}

func TestRunExecWithApprovalWait_PollsTheCommandDetailInsteadOfResubmitting(t *testing.T) {
	denial := stubApprovalWaitSeams(t, time.Millisecond, "SUDO_APPROVAL_REQUIRED")

	submits := 0
	runPresenceStepUp = func(*utils.IOStreams, *client.AlpaconClient, string, string, string, string, map[string]string, *worksession.Selection, string, io.Writer) error {
		submits++
		if submits == 1 {
			return denial
		}
		return nil
	}

	polls := 0
	getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
		polls++
		status := "pending_approval"
		if polls >= 3 {
			status = "authorized"
		}
		return event.EventDetails{SudoGrantStatus: &status}, nil
	}

	err := RunExecWithApprovalWait(utils.Stdio, nil, "srv", "cmd", "", "", nil, worksession.Fixed(""), "", time.Second, io.Discard)

	require.NoError(t, err)
	assert.Equal(t, 2, submits, "one first attempt and one run after approval")
	assert.Equal(t, 3, polls)
}

func TestRunExecWithApprovalWait_RejectionEndsTheWaitWithoutAGrant(t *testing.T) {
	tests := []struct {
		name    string
		status  string
		message string
	}{
		{"rejected", "rejected", "was rejected by a reviewer"},
		{"expired", "expired", "was not approved before the approval request expired"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			denial := stubApprovalWaitSeams(t, time.Millisecond, "SUDO_APPROVAL_REQUIRED")

			runPresenceStepUp = func(*utils.IOStreams, *client.AlpaconClient, string, string, string, string, map[string]string, *worksession.Selection, string, io.Writer) error {
				return denial
			}
			status := tt.status
			getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
				return event.EventDetails{SudoGrantStatus: &status}, nil
			}

			err := RunExecWithApprovalWait(utils.Stdio, nil, "srv", "cmd", "", "", nil, worksession.Fixed(""), "", time.Minute, io.Discard)

			var rejected *event.CommandRejectedError
			require.ErrorAs(t, err, &rejected)
			// A lapsed window told as a reviewer's refusal points the user at the
			// wrong next move, so the sentence is asserted, not only the type.
			assert.Contains(t, rejected.Error(), tt.message)
		})
	}
}

func TestRunExecWithApprovalWait_SecondDenialDoesNotOpenAnotherWait(t *testing.T) {
	denial := stubApprovalWaitSeams(t, time.Millisecond, "SUDO_APPROVAL_REQUIRED")

	submits := 0
	runPresenceStepUp = func(*utils.IOStreams, *client.AlpaconClient, string, string, string, string, map[string]string, *worksession.Selection, string, io.Writer) error {
		submits++
		return denial
	}
	polls := 0
	getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
		polls++
		status := "authorized"
		return event.EventDetails{SudoGrantStatus: &status}, nil
	}

	stderr := captureStderr(t, func() {
		err := RunExecWithApprovalWait(utils.Stdio, nil, "srv", "cmd", "", "", nil, worksession.Fixed(""), "", time.Minute, io.Discard)
		assert.ErrorIs(t, err, denial)
	})

	assert.Equal(t, 2, submits, "the wait must not re-enter after the post-approval run")
	assert.Equal(t, 1, polls)
	assert.Contains(t, stderr, "already used")
}

func TestRunExecWithApprovalWait_TimeoutCarriesTheApprovalRequestID(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		denial := stubApprovalWaitSeams(t, time.Millisecond, "SUDO_APPROVAL_REQUIRED")

		runPresenceStepUp = func(*utils.IOStreams, *client.AlpaconClient, string, string, string, string, map[string]string, *worksession.Selection, string, io.Writer) error {
			return denial
		}
		getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
			status := "pending_approval"
			requestID := "req-9"
			return event.EventDetails{SudoGrantStatus: &status, SudoApprovalRequestID: &requestID}, nil
		}

		err := RunExecWithApprovalWait(utils.Stdio, nil, "srv", "cmd", "", "", nil, worksession.Fixed(""), "", 20*time.Millisecond, io.Discard)

		var remoteErr *event.RemoteCommandError
		require.ErrorAs(t, err, &remoteErr)
		assert.Equal(t, "req-9", remoteErr.ApprovalRequestID)
	})
}

// TestRunExecWithApprovalWait_EntersLoopOnIntentDeviation pins that an intent-deviation denial
// (the same approval branch as SUDO_APPROVAL_REQUIRED, with only the code swapped) enters the poll
// loop, and that a grant on the polled command detail runs the command once more.
func TestRunExecWithApprovalWait_EntersLoopOnIntentDeviation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		denial := stubApprovalWaitSeams(t, time.Millisecond, "SUDO_INTENT_DEVIATION")

		submits := 0
		runPresenceStepUp = func(*utils.IOStreams, *client.AlpaconClient, string, string, string, string, map[string]string, *worksession.Selection, string, io.Writer) error {
			submits++
			if submits == 1 {
				return denial
			}
			return nil // a reviewer approved it; the post-approval run succeeds
		}
		polls := 0
		getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
			polls++
			status := "pending_approval"
			if polls >= 2 {
				status = "authorized"
			}
			return event.EventDetails{SudoGrantStatus: &status}, nil
		}
		streamApprovedCommand = func(*client.AlpaconClient, *event.PendingApprovalError, io.Writer, time.Duration) error {
			t.Fatal("a denial-code wait polls the command detail; it never resumes a held job")
			return nil
		}

		err := RunExecWithApprovalWait(utils.Stdio, nil, "srv", "whoami", "", "", nil, worksession.Fixed(""), "", time.Second, io.Discard)

		require.NoError(t, err)
		assert.Equal(t, 2, submits, "one first attempt and one run after approval")
		assert.Greater(t, polls, 1, "the wait loop must poll, not return the first denial")
	})
}

func TestRunExecWithApprovalWait_TimesOutAfterWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const waitTimeout = 60 * time.Millisecond
		denial := stubApprovalWaitSeams(t, 10*time.Millisecond, "SUDO_APPROVAL_REQUIRED")
		runPresenceStepUp = func(*utils.IOStreams, *client.AlpaconClient, string, string, string, string, map[string]string, *worksession.Selection, string, io.Writer) error {
			return denial
		}
		getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
			status := "pending_approval"
			return event.EventDetails{SudoGrantStatus: &status}, nil
		}
		streamApprovedCommand = func(*client.AlpaconClient, *event.PendingApprovalError, io.Writer, time.Duration) error {
			t.Fatal("stream must not run when approval never lands")
			return nil
		}

		start := time.Now()
		err := RunExecWithApprovalWait(utils.Stdio, nil, "srv", "whoami", "", "", nil, worksession.Fixed(""), "", waitTimeout, io.Discard)
		elapsed := time.Since(start)

		require.ErrorIs(t, err, denial, "timeout returns the last pending denial for the caller's handler")
		assert.Equal(t, waitTimeout, elapsed, "loop must wait exactly the anchored window before timing out")
	})
}

// statusError carries a status the way the API client's errors do.
type statusError struct {
	status int
}

func (e *statusError) Error() string       { return fmt.Sprintf("server said %d", e.status) }
func (e *statusError) HTTPStatusCode() int { return e.status }

func TestIsPollFailure(t *testing.T) {
	t.Parallel()
	// What a proxy error page under a JSON content type leaves the caller with.
	unparseableBody := json.Unmarshal([]byte(`<html>502 Bad Gateway</html>`), &struct{}{})
	// A body that is JSON but not the response shape: parses, answers nothing.
	driftedField := json.Unmarshal([]byte(`{"status":7}`), &struct {
		Status string `json:"status"`
	}{})

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "no error is not a failure", err: nil},
		{name: "the command ran and was denied", err: &event.RemoteCommandError{ReportedExitCode: new(1)}},
		{name: "a tick that spent a whole command timeout", err: &event.ClientTimeoutError{}},
		{name: "a reviewer rejected the command", err: &event.CommandRejectedError{}},
		{name: "a wrapped rejection stays an answer", err: fmt.Errorf("failed to execute command on 'srv' server: %w", &event.CommandRejectedError{})},
		// errorFromDetails reports these four as a plain error with no HTTP
		// status. Re-submitting them re-runs a command the server already
		// finished, so a status-less error must not read as a failed poll.
		{name: "a cancelled command already ran", err: errors.New("command failed with status: cancelled")},
		{name: "a stuck command already ran", err: errors.New("command failed with status: stuck")},
		{name: "a phased error status already ran", err: errors.New("command failed: [delivery] desc (status=error)")},
		{name: "an unrecognised status is still an answer", err: errors.New("unexpected command status: weird (command may still be running)")},
		{name: "a wrapped terminal status stays an answer", err: fmt.Errorf("failed to execute command on 'srv' server: %w", errors.New("command failed with status: cancelled"))},
		{name: "a dial failure never reached the server", err: &url.Error{Op: "Post", URL: "https://alpacon", Err: errors.New("connection reset")}, want: true},
		{name: "a wrapped dial failure never reached the server", err: fmt.Errorf("wrap: %w", &url.Error{Op: "Post", URL: "https://alpacon", Err: errors.New("connection reset")}), want: true},
		{name: "an unparseable body answered nothing", err: unparseableBody, want: true},
		{name: "a wrapped unparseable body answered nothing", err: fmt.Errorf("failed to execute command on 'srv' server: %w", unparseableBody), want: true},
		{name: "a drifted field type answered nothing", err: driftedField, want: true},
		{name: "a wrapped drifted field type answered nothing", err: fmt.Errorf("failed to execute command on 'srv' server: %w", driftedField), want: true},
		// readJSONResponse tags a read cut short with the status the headers gave,
		// so it arrives here as a 2xx rather than as a status-less error.
		{name: "a body cut short kept its status", err: &statusError{status: http.StatusOK}, want: true},
		{name: "throttled", err: &statusError{status: http.StatusTooManyRequests}, want: true},
		{name: "proxy error", err: &statusError{status: http.StatusBadGateway}, want: true},
		{name: "unauthorized repeats on every tick", err: &statusError{status: http.StatusUnauthorized}},
		{name: "not found repeats on every tick", err: &statusError{status: http.StatusNotFound}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isPollFailure(tt.err))
		})
	}
}

func TestRunWithApprovalWait_DeniedCommandDoesNotResubmit(t *testing.T) {
	t.Parallel()
	var details event.EventDetails
	require.NoError(t, json.Unmarshal([]byte(`{
		"id":"8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f",
		"status":"denied",
		"denial_code":"account_not_resolved",
		"result":"Alpacon denied this sudo command (SUDO_APPROVAL_REQUIRED)."
	}`), &details))
	runs := 0

	err := runWithApprovalWait(utils.Stdio, nil, func() error {
		runs++
		return details.Rejection()
	}, time.Minute, io.Discard)

	var denied *event.CommandRejectedError
	require.ErrorAs(t, err, &denied)
	assert.Equal(t, 1, runs, "a terminal denial must not wait or submit the command again")
}

func TestRunExecWithApprovalWait_TransientPollFailureKeepsWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		denial := stubApprovalWaitSeams(t, time.Millisecond, "SUDO_APPROVAL_REQUIRED")

		submits := 0
		runPresenceStepUp = func(*utils.IOStreams, *client.AlpaconClient, string, string, string, string, map[string]string, *worksession.Selection, string, io.Writer) error {
			submits++
			if submits == 1 {
				return denial
			}
			return nil // a reviewer approved it; the post-approval run succeeds
		}
		polls := 0
		getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
			polls++
			if polls == 1 {
				return event.EventDetails{}, &statusError{status: http.StatusBadGateway}
			}
			status := "authorized"
			return event.EventDetails{SudoGrantStatus: &status}, nil
		}
		streamApprovedCommand = func(*client.AlpaconClient, *event.PendingApprovalError, io.Writer, time.Duration) error {
			t.Fatal("a denial-code wait polls the command detail; it never resumes a held job")
			return nil
		}

		err := RunExecWithApprovalWait(utils.Stdio, nil, "srv", "whoami", "", "", nil, worksession.Fixed(""), "", time.Second, io.Discard)

		require.NoError(t, err)
		assert.Equal(t, 2, polls, "the failed poll must not end the wait")
	})
}

// Reporting the last poll failure instead would exit 1 on a request still open.
func TestRunExecWithApprovalWait_TimeoutReportsThePendingDenial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const waitTimeout = 80 * time.Millisecond
		denial := stubApprovalWaitSeams(t, 10*time.Millisecond, "SUDO_APPROVAL_REQUIRED")
		runPresenceStepUp = func(*utils.IOStreams, *client.AlpaconClient, string, string, string, string, map[string]string, *worksession.Selection, string, io.Writer) error {
			return denial
		}

		polls := 0
		getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
			polls++
			// Alternate so the failure count never reaches the give-up bound.
			if polls%2 == 0 {
				return event.EventDetails{}, &statusError{status: http.StatusBadGateway}
			}
			status := "pending_approval"
			return event.EventDetails{SudoGrantStatus: &status}, nil
		}
		streamApprovedCommand = func(*client.AlpaconClient, *event.PendingApprovalError, io.Writer, time.Duration) error {
			t.Fatal("stream must not run when approval never lands")
			return nil
		}

		err := RunExecWithApprovalWait(utils.Stdio, nil, "srv", "whoami", "", "", nil, worksession.Fixed(""), "", waitTimeout, io.Discard)

		require.ErrorIs(t, err, denial, "a timed-out wait reports the pending denial, not the last poll failure")
	})
}

func TestRunExecWithApprovalWait_GivesUpAfterConsecutivePollFailures(t *testing.T) {
	denial := stubApprovalWaitSeams(t, time.Millisecond, "SUDO_APPROVAL_REQUIRED")
	runPresenceStepUp = func(*utils.IOStreams, *client.AlpaconClient, string, string, string, string, map[string]string, *worksession.Selection, string, io.Writer) error {
		return denial
	}
	polls := 0
	getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
		polls++
		return event.EventDetails{}, &statusError{status: http.StatusBadGateway}
	}
	streamApprovedCommand = func(*client.AlpaconClient, *event.PendingApprovalError, io.Writer, time.Duration) error {
		t.Fatal("stream must not run when approval never lands")
		return nil
	}

	var err error
	stderr := captureStderr(t, func() {
		err = RunExecWithApprovalWait(utils.Stdio, nil, "srv", "whoami", "", "", nil, worksession.Fixed(""), "", time.Minute, io.Discard)
	})

	// The request is still open, so giving up must exit on the pending contract
	// like the timeout does; the transport detail rides on the warning line.
	require.ErrorIs(t, err, denial, "an unreachable server leaves the approval request open")
	assert.Contains(t, stderr, "server said 502")
	assert.Equal(t, utils.MaxConsecutivePollFailures, polls, "the bounded run of failed polls")
}

// The give-up warning carries a server-controlled string: for a non-JSON body
// the client puts the body itself into the message, so escape sequences would
// otherwise reach the terminal.
func TestRunExecWithApprovalWait_GiveUpWarningSanitizesServerText(t *testing.T) {
	denial := stubApprovalWaitSeams(t, time.Millisecond, "SUDO_APPROVAL_REQUIRED")
	runPresenceStepUp = func(*utils.IOStreams, *client.AlpaconClient, string, string, string, string, map[string]string, *worksession.Selection, string, io.Writer) error {
		return denial
	}
	getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
		return event.EventDetails{}, fmt.Errorf("\x1b[2Kbad gateway page: %w", &statusError{status: http.StatusBadGateway})
	}
	streamApprovedCommand = func(*client.AlpaconClient, *event.PendingApprovalError, io.Writer, time.Duration) error {
		t.Fatal("stream must not run when approval never lands")
		return nil
	}

	stderr := captureStderr(t, func() {
		_ = RunExecWithApprovalWait(utils.Stdio, nil, "srv", "whoami", "", "", nil, worksession.Fixed(""), "", time.Minute, io.Discard)
	})

	assert.NotContains(t, stderr, "\x1b[2K")
	assert.Contains(t, stderr, "bad gateway page: server said 502")
}

func TestRunExecWithApprovalWait_FatalClientErrorEndsTheWaitOnThePendingContract(t *testing.T) {
	denial := stubApprovalWaitSeams(t, 10*time.Millisecond, "SUDO_APPROVAL_REQUIRED")
	runPresenceStepUp = func(*utils.IOStreams, *client.AlpaconClient, string, string, string, string, map[string]string, *worksession.Selection, string, io.Writer) error {
		return denial
	}
	polls := 0
	getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
		polls++
		return event.EventDetails{}, &statusError{status: http.StatusUnauthorized}
	}
	streamApprovedCommand = func(*client.AlpaconClient, *event.PendingApprovalError, io.Writer, time.Duration) error {
		t.Fatal("stream must not run when approval never lands")
		return nil
	}

	var err error
	stderr := captureStderr(t, func() {
		err = RunExecWithApprovalWait(utils.Stdio, nil, "srv", "whoami", "", "", nil, worksession.Fixed(""), "", time.Minute, io.Discard)
	})

	// The status read says nothing about the approval request, which is still open,
	// so the wait ends on the pending denial the way the timeout does—not on an
	// exit 1 an agent answers with a re-run, which never sees the open request's status.
	var remoteErr *event.RemoteCommandError
	require.ErrorAs(t, err, &remoteErr)
	assert.Contains(t, stderr, "server said 401")
	assert.Equal(t, 1, polls, "a fatal 4xx must not be retried until the deadline")
}

// A 429 must not starve the wait: the approval may still be pending, only the
// status GET refused. Without the deadline extension the wait would time out
// before the third poll (t=80ms) ever fires.
func TestRunExecWithApprovalWait_ThrottleExtendsTheDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const waitTimeout = 60 * time.Millisecond
		const pollInterval = 20 * time.Millisecond
		denial := stubApprovalWaitSeams(t, pollInterval, "SUDO_APPROVAL_REQUIRED")

		submits := 0
		runPresenceStepUp = func(*utils.IOStreams, *client.AlpaconClient, string, string, string, string, map[string]string, *worksession.Selection, string, io.Writer) error {
			submits++
			if submits == 1 {
				return denial
			}
			return nil // a reviewer approved it; the post-approval run succeeds
		}
		polls := 0
		getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
			polls++
			if polls < 3 {
				return event.EventDetails{}, &statusError{status: http.StatusTooManyRequests}
			}
			status := "authorized"
			return event.EventDetails{SudoGrantStatus: &status}, nil
		}
		streamApprovedCommand = func(*client.AlpaconClient, *event.PendingApprovalError, io.Writer, time.Duration) error {
			t.Fatal("a denial-code wait polls the command detail; it never resumes a held job")
			return nil
		}

		start := time.Now()
		err := RunExecWithApprovalWait(utils.Stdio, nil, "srv", "whoami", "", "", nil, worksession.Fixed(""), "", waitTimeout, io.Discard)
		elapsed := time.Since(start)

		require.NoError(t, err)
		assert.Equal(t, 2, submits, "one first attempt and one run after approval")
		assert.Equal(t, 3, polls)
		assert.GreaterOrEqual(t, elapsed, waitTimeout, "the throttle extension must carry the wait past the original deadline")
	})
}

// A run of 429s must not end the wait through the failed-poll cap. That cap is
// for a server the CLI cannot reach; a 429 is the server answering, and the
// throttle budget plus the deadline are what bound it.
func TestRunExecWithApprovalWait_SustainedThrottleDoesNotTripTheFailureCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const waitTimeout = 150 * time.Millisecond
		const pollInterval = 2 * time.Millisecond
		throttled := utils.MaxConsecutivePollFailures + 1
		denial := stubApprovalWaitSeams(t, pollInterval, "SUDO_APPROVAL_REQUIRED")

		submits := 0
		runPresenceStepUp = func(*utils.IOStreams, *client.AlpaconClient, string, string, string, string, map[string]string, *worksession.Selection, string, io.Writer) error {
			submits++
			if submits == 1 {
				return denial
			}
			return nil
		}
		polls := 0
		getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
			polls++
			if polls <= throttled {
				return event.EventDetails{}, &statusError{status: http.StatusTooManyRequests}
			}
			status := "authorized"
			return event.EventDetails{SudoGrantStatus: &status}, nil
		}
		streamApprovedCommand = func(*client.AlpaconClient, *event.PendingApprovalError, io.Writer, time.Duration) error {
			t.Fatal("a denial-code wait polls the command detail; it never resumes a held job")
			return nil
		}

		err := RunExecWithApprovalWait(utils.Stdio, nil, "srv", "whoami", "", "", nil, worksession.Fixed(""), "", waitTimeout, io.Discard)

		require.NoError(t, err)
		assert.Equal(t, throttled+1, polls)
		assert.Equal(t, 2, submits, "one first attempt and one run after approval")
	})
}

// A wait that stays throttled shows only a spinner, so a user cannot tell a slow approver from a
// rate-limited CLI. The budget caps the notice at one per throttled stretch, matching
// TestPollForApproval_ThrottleWarnsOnce.
func TestRunExecWithApprovalWait_ThrottleWarnsOnce(t *testing.T) {
	stderr := captureStderr(t, func() { // outside the bubble: its pipe reader never blocks durably
		synctest.Test(t, func(t *testing.T) {
			const waitTimeout = 150 * time.Millisecond
			const pollInterval = 2 * time.Millisecond
			throttled := utils.MaxConsecutivePollFailures + 1
			denial := stubApprovalWaitSeams(t, pollInterval, "SUDO_APPROVAL_REQUIRED")

			submits := 0
			runPresenceStepUp = func(*utils.IOStreams, *client.AlpaconClient, string, string, string, string, map[string]string, *worksession.Selection, string, io.Writer) error {
				submits++
				if submits == 1 {
					return denial
				}
				return nil
			}
			polls := 0
			getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
				polls++
				if polls <= throttled {
					return event.EventDetails{}, &statusError{status: http.StatusTooManyRequests}
				}
				status := "authorized"
				return event.EventDetails{SudoGrantStatus: &status}, nil
			}
			streamApprovedCommand = func(*client.AlpaconClient, *event.PendingApprovalError, io.Writer, time.Duration) error {
				t.Fatal("a denial-code wait polls the command detail; it never resumes a held job")
				return nil
			}

			err := RunExecWithApprovalWait(utils.Stdio, nil, "srv", "whoami", "", "", nil, worksession.Fixed(""), "", waitTimeout, io.Discard)

			require.NoError(t, err)
		})
	})

	assert.Equal(t, 1, strings.Count(stderr, "rate limited by the server"))
	assert.NotContains(t, stderr, "gave up after", "a 429 is the server answering, not a failed poll")
}

// A rejection landing mid-wait must end the loop at once: the poll reads the
// command's own grant status, so a reviewer's rejection is visible on the very
// next tick.
func TestRunExecWithApprovalWait_RejectionMidWaitEndsTheWait(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	origin := utils.LocalSignalConsoleOrigin
	t.Cleanup(func() { utils.LocalSignalConsoleOrigin = origin })
	utils.LocalSignalConsoleOrigin = func() (string, string) { return "https://console.example", "" }
	denial := stubApprovalWaitSeams(t, 10*time.Millisecond, "SUDO_APPROVAL_REQUIRED")
	runPresenceStepUp = func(*utils.IOStreams, *client.AlpaconClient, string, string, string, string, map[string]string, *worksession.Selection, string, io.Writer) error {
		return denial
	}
	getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
		status := "rejected"
		return event.EventDetails{SudoGrantStatus: &status, CommandRejection: event.CommandRejection{RejectionGate: types.SentString{Value: "approval", Sent: true}}, ConsoleURL: "https://console.example/commands/1"}, nil
	}
	streamApprovedCommand = func(*client.AlpaconClient, *event.PendingApprovalError, io.Writer, time.Duration) error {
		t.Fatal("stream must not run for a rejected command")
		return nil
	}

	var err error
	stderr := captureStderr(t, func() {
		err = RunExecWithApprovalWait(utils.Stdio, &client.AlpaconClient{BaseURL: "https://console.example"}, "srv", "whoami", "", "", nil, worksession.Fixed(""), "", time.Minute, io.Discard)
	})
	assert.Contains(t, stderr, "==== ALPACON: COMMAND DENIED ====\n")
	assert.Contains(t, stderr, "\nhttps://console.example/commands/1\n")

	var rejected *event.CommandRejectedError
	require.ErrorAs(t, err, &rejected)
}

func TestApprovalOutcomeOf(t *testing.T) {
	t.Parallel()
	str := func(s string) *string { return &s }

	tests := []struct {
		name   string
		status *string
		want   approvalOutcome
	}{
		{"authorized approves", str("authorized"), outcomeApproved},
		{"rejected settles as a refusal", str("rejected"), outcomeRejected},
		{"expired settles as a lapsed window", str("expired"), outcomeExpired},
		{"pending_approval keeps waiting", str("pending_approval"), outcomePending},
		{"pending_mfa keeps waiting", str("pending_mfa"), outcomePending},
		{"used settles as a spent grant", str("used"), outcomeUsed},
		{"empty keeps waiting", str(""), outcomePending},
		{"absent keeps waiting", nil, outcomePending},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, approvalOutcomeOf(tt.status))
		})
	}
}

func TestPollApprovalOnceLegacyExpiry(t *testing.T) {
	original := getCommandByID
	t.Cleanup(func() { getCommandByID = original })
	cases := []struct {
		name, status, cause string
		want                approvalOutcome
	}{
		{"legacy rejected command", "rejected", "", outcomeExpired},
		{"legacy completed command", "completed", "", outcomeExpired},
		{"explicit reviewer rejection", "rejected", event.RejectionCauseApprovalRejected, outcomeRejected},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
				grantStatus := "expired"
				requestID := "apr-1"
				return event.EventDetails{
					Status:                tc.status,
					CommandRejection:      event.CommandRejection{RejectionCause: types.SentString{Value: tc.cause, Sent: true}},
					SudoGrantStatus:       &grantStatus,
					SudoApprovalRequestID: &requestID,
				}, nil
			}

			read, err := pollApprovalOnce(context.Background(), nil, "8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f")
			require.NoError(t, err)
			assert.Equal(t, tc.want, read.outcome)
			assert.Equal(t, "apr-1", read.requestID)
			assert.Equal(t, tc.cause, read.rejected.Cause)
			assert.Equal(t, "8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f", read.rejected.CommandID)
			assert.True(t, read.rejected.SudoGrant)
			assert.True(t, read.rejected.Expired)
		})
	}
}

func TestPollApprovalOnceSettlesACompletedSignatureRefusal(t *testing.T) {
	original := getCommandByID
	t.Cleanup(func() { getCommandByID = original })
	cases := []struct {
		name, cause string
		want        approvalOutcome
	}{
		{"signature refusal settles as rejected", event.RejectionCauseSignatureInvalid, outcomeRejected},
		{"another cause on a completed command keeps waiting", "unsigned_file", outcomePending},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
				grantStatus := "pending_approval"
				return event.EventDetails{
					Status:           "completed",
					CommandRejection: event.CommandRejection{RejectionCause: types.SentString{Value: tc.cause, Sent: true}},
					SudoGrantStatus:  &grantStatus,
				}, nil
			}

			read, err := pollApprovalOnce(context.Background(), nil, "8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f")

			require.NoError(t, err)
			assert.Equal(t, tc.want, read.outcome)
			assert.Equal(t, tc.cause, read.rejected.Cause)
		})
	}
}

// The throttle budget is spent, not re-earned. A successful read of a grant that
// has not moved is no more progress than the 429 before it, so a wait that keeps
// being throttled must still end within one timeout of extensions—not gain a
// fresh allowance from every non-429 response.
func TestRunExecWithApprovalWait_APendingReadDoesNotRefillTheThrottleBudget(t *testing.T) {
	const waitTimeout = 100 * time.Millisecond
	const pollInterval = time.Millisecond
	denial := stubApprovalWaitSeams(t, pollInterval, "SUDO_APPROVAL_REQUIRED")

	runPresenceStepUp = func(*utils.IOStreams, *client.AlpaconClient, string, string, string, string, map[string]string, *worksession.Selection, string, io.Writer) error {
		return denial
	}
	polls := 0
	getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
		polls++
		// A throttled stretch long enough to spend the whole allowance, then one
		// clean read of a grant sitting exactly where it was.
		if polls%8 != 0 {
			return event.EventDetails{}, &statusError{status: http.StatusTooManyRequests}
		}
		status := "pending_approval"
		return event.EventDetails{SudoGrantStatus: &status}, nil
	}
	streamApprovedCommand = func(*client.AlpaconClient, *event.PendingApprovalError, io.Writer, time.Duration) error {
		t.Fatal("stream must not run when approval never lands")
		return nil
	}

	var elapsed time.Duration
	var err error
	_ = captureStderr(t, func() {
		synctest.Test(t, func(*testing.T) {
			start := time.Now()
			err = RunExecWithApprovalWait(utils.Stdio, nil, "srv", "whoami", "", "", nil, worksession.Fixed(""), "", waitTimeout, io.Discard)
			elapsed = time.Since(start)
		})
	})

	var remoteErr *event.RemoteCommandError
	require.ErrorAs(t, err, &remoteErr)
	assert.Less(t, elapsed, utils.ThrottleCeiling(waitTimeout, pollInterval), "the wait outran one timeout of extensions, so the budget was refilled rather than spent")
}

// captureStderr returns everything fn writes to stderr.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	_, stderr := testutil.CaptureOutput(t, fn)
	return stderr
}

func TestPrintPresenceStepUpLink(t *testing.T) {
	original := mfaLinkByServerName
	t.Cleanup(func() { mfaLinkByServerName = original })

	// The link is printed unconditionally: GetMFALinkByServerNameWithContext never returns an
	// empty URL with a nil error, so there is nothing left for this caller to filter.
	t.Run("prints the link", func(t *testing.T) {
		mfaLinkByServerName = func(context.Context, *client.AlpaconClient, string) (string, error) {
			return "https://example.com/mfa", nil
		}

		stderr := captureStderr(t, func() { printPresenceStepUpLink(utils.Stdio, nil, "my-server") })

		assert.Contains(t, stderr, "https://example.com/mfa")
		assert.Contains(t, stderr, "MFA verification link")
	})

	t.Run("stays silent when the link cannot be fetched", func(t *testing.T) {
		mfaLinkByServerName = func(context.Context, *client.AlpaconClient, string) (string, error) {
			return "", errors.New("failed to parse MFA URL response")
		}

		stderr := captureStderr(t, func() { printPresenceStepUpLink(utils.Stdio, nil, "my-server") })

		assert.Empty(t, stderr)
	})
}

func TestAgentSudoPresenceDenialReportsOneEnvelope(t *testing.T) {
	original := mfaLinkByServerName
	t.Cleanup(func() { mfaLinkByServerName = original })
	for _, tc := range []struct {
		name      string
		link      string
		linkErr   error
		wantLink  bool
		wantFresh bool
		uploaded  bool
	}{
		{name: "link available", link: "https://example.com/mfa", wantLink: true},
		{name: "lookup fails", linkErr: errors.New("MFA link unavailable")},
		{name: "non-https link is withheld", link: "javascript:alert(1)"},
		{name: "MFA already fresh says to run again", linkErr: mfa.ErrNoMFALink, wantFresh: true},
		{name: "MFA already fresh after an upload says to run again without it", linkErr: mfa.ErrNoMFALink, wantFresh: true, uploaded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lookups := 0
			mfaLinkByServerName = func(_ context.Context, _ *client.AlpaconClient, server string) (string, error) {
				lookups++
				assert.Equal(t, "my-server", server)
				return tc.link, tc.linkErr
			}
			ios, stdout, stderr := utils.TestIOStreams()
			ios.SetOutputDefaults("", true)
			denial := &event.RemoteCommandError{Output: "Alpacon denied this sudo command (SUDO_PRESENCE_REQUIRED)."}
			runs := 0
			ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(*http.Request) (int, string) {
				return http.StatusOK, `{"completed": true}`
			})}
			err := runWithPresenceStepUp(ios, ac, "my-server", func() error {
				runs++
				return denial
			})
			require.ErrorIs(t, err, denial)
			assert.Equal(t, 1, runs)
			assert.Equal(t, 1, lookups)
			assert.Empty(t, stdout.String())
			assert.Empty(t, stderr.String())

			var uploaded []utils.CreatedStep
			if tc.uploaded {
				uploaded = []utils.CreatedStep{{Step: "upload", ID: "upload-1"}}
			}
			failure := commandResultFailure(ios, stderr, uploadedBefore(err, uploaded), ExecInvocation)
			exitErr := ios.CommandExitError(nil, nil, keepUploadedScript(failure, uploaded))
			ios.PrintExitError(exitErr)
			assert.Equal(t, utils.ExitCodeGeneralError, exitErr.Code)
			assert.Contains(t, stderr.String(), `"next_actions":[`)
			switch {
			case tc.uploaded:
				assert.Contains(t, stderr.String(), `{"description":"MFA is already complete: `+uploadedRerun+`"}`)
				assert.Contains(t, stderr.String(), `"created":[{"step":"upload","id":"upload-1"}]`)
				assert.NotContains(t, stderr.String(), "complete a step-up")
			case tc.wantFresh:
				assert.Contains(t, stderr.String(), `{"description":"`+utils.MFAFreshDescription+`"}`)
				assert.NotContains(t, stderr.String(), "complete a step-up")
			default:
				assert.Contains(t, stderr.String(), "complete a step-up")
			}
			if tc.wantLink {
				assert.Contains(t, stderr.String(), `{"url":"`+tc.link+`","description":"Ask a person to complete MFA at this link"}`)
			} else {
				assert.NotContains(t, stderr.String(), `"url"`)
				assert.NotContains(t, stderr.String(), utils.MFALinkDescription)
				if tc.link != "" {
					assert.NotContains(t, stderr.String(), tc.link)
				}
			}
			assert.Equal(t, 1, strings.Count(stderr.String(), "\n"))
		})
	}
}

func TestRunWithApprovalWait_HeldThenSudoThenHeld(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		denial := stubApprovalWaitSeams(t, time.Second, "SUDO_APPROVAL_REQUIRED")
		sent := 0
		run := func() error {
			sent++
			return &event.PendingApprovalError{CommandID: fmt.Sprintf("held-%d", sent)}
		}
		polls := 0
		getCommandByID = func(_ context.Context, _ *client.AlpaconClient, id string) (event.EventDetails, error) {
			assert.Equal(t, denial.CommandID, id)
			polls++
			return event.EventDetails{SudoGrantStatus: new("authorized")}, nil
		}
		var streamed []string
		streamApprovedCommand = func(_ *client.AlpaconClient, held *event.PendingApprovalError, _ io.Writer, remaining time.Duration) error {
			streamed = append(streamed, held.CommandID)
			if held.CommandID == "held-1" {
				assert.Equal(t, 10*time.Second, remaining)
				time.Sleep(4 * time.Second)
				return denial
			}
			assert.Equal(t, 5*time.Second, remaining)
			return nil
		}

		require.NoError(t, runWithApprovalWait(utils.Stdio, nil, run, 10*time.Second, io.Discard))
		assert.Equal(t, 2, sent)
		assert.Equal(t, 1, polls)
		assert.Equal(t, []string{"held-1", "held-2"}, streamed)
	})
}

func TestRunWithApprovalWait_HeldRerunDenialEndsTheWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		denial := stubApprovalWaitSeams(t, time.Second, "SUDO_APPROVAL_REQUIRED")
		submits := 0
		run := func() error {
			submits++
			if submits == 1 {
				return denial
			}
			return &event.PendingApprovalError{CommandID: "held-rerun"}
		}
		getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
			return event.EventDetails{SudoGrantStatus: new("authorized")}, nil
		}
		streamApprovedCommand = func(_ *client.AlpaconClient, held *event.PendingApprovalError, _ io.Writer, remaining time.Duration) error {
			assert.Equal(t, "held-rerun", held.CommandID)
			assert.Equal(t, 4*time.Second, remaining)
			return denial
		}
		err := runWithApprovalWait(utils.Stdio, nil, run, 5*time.Second, io.Discard)
		require.ErrorIs(t, err, denial)
		assert.Equal(t, 2, submits)
	})
}

func TestRunWithApprovalWait_AnnouncesNewHeldRetryOnce(t *testing.T) {
	for _, tc := range []struct {
		name       string
		retryDelay time.Duration
		stream     bool
	}{
		{name: "retry uses remaining time", retryDelay: 4 * time.Second},
		{name: "retry has time to stream", stream: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			banners := captureStderr(t, func() {
				synctest.Test(t, func(t *testing.T) {
					denial := stubApprovalWaitSeams(t, time.Second, "SUDO_APPROVAL_REQUIRED")
					pending := &event.PendingApprovalError{CommandID: "held-rerun", WorkSessionPaused: true}
					submits := 0
					run := func() error {
						submits++
						if submits == 1 {
							return utils.WithSignalFields(denial, localsignal.Fields{Session: "original-session"})
						}
						time.Sleep(tc.retryDelay)
						return utils.WithSignalFields(pending, localsignal.Fields{Session: "retry-session"})
					}
					getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
						return event.EventDetails{SudoGrantStatus: new("authorized")}, nil
					}
					streamCalls := 0
					streamApprovedCommand = func(_ *client.AlpaconClient, held *event.PendingApprovalError, _ io.Writer, _ time.Duration) error {
						streamCalls++
						return held
					}

					ios, _, stderr := utils.TestIOStreams()
					err := runWithApprovalWait(ios, nil, run, 5*time.Second, io.Discard)
					require.ErrorIs(t, err, pending)
					assert.Equal(t, 2, submits)
					if tc.stream {
						assert.Equal(t, 1, streamCalls)
					} else {
						assert.Zero(t, streamCalls)
					}
					assert.Contains(t, stderr.String(), "holding the command for a new approval")
					assert.NotContains(t, stderr.String(), "Re-run the command")
					var exitErr *utils.ExitError
					require.ErrorAs(t, pendingApprovalFailure(ios, stderr, err, RemoteExecArgs{}), &exitErr)
					assert.Equal(t, utils.ExitCodePendingApproval, exitErr.Code)
				})
			})
			assert.Equal(t, 2, strings.Count(banners, "==== ALPACON: APPROVAL PENDING ===="))
			assert.Equal(t, 1, strings.Count(banners, "==== ALPACON: SESSION PAUSED ===="))
			assert.Contains(t, banners, "retry-session")
		})
	}
}

func TestRunWithApprovalWait_PreservesDetailsWhenStreamTimesOutBeforeReading(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_ = stubApprovalWaitSeams(t, time.Second, "SUDO_APPROVAL_REQUIRED")
		pending := &event.PendingApprovalError{CommandID: "held", Username: "alice", FileSuggestion: &event.FileExecutionSuggestion{Path: "/example"}}
		calls := 0
		streamApprovedCommand = func(_ *client.AlpaconClient, held *event.PendingApprovalError, _ io.Writer, remaining time.Duration) error {
			calls++
			assert.Same(t, pending, held)
			assert.Equal(t, time.Second, remaining)
			time.Sleep(remaining)
			return held
		}
		err := runWithApprovalWait(utils.Stdio, nil, func() error { return pending }, time.Second, io.Discard)
		require.ErrorIs(t, err, pending)
		assert.Equal(t, 1, calls)
	})
}

func TestRunWithApprovalWait_Result(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		denial := stubApprovalWaitSeams(t, time.Second, "SUDO_APPROVAL_REQUIRED")
		submits := 0
		run := func() error {
			submits++
			if submits == 1 {
				return denial
			}
			return nil
		}
		getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
			time.Sleep(time.Second + time.Millisecond)
			return event.EventDetails{SudoGrantStatus: new("authorized")}, nil
		}
		ios, _, stderr := utils.TestIOStreams()
		err := runWithApprovalWait(ios, nil, run, 2*time.Second, io.Discard)

		assert.Equal(t, 1, submits)
		var exitErr *utils.ExitError
		require.ErrorAs(t, err, &exitErr)
		assert.Equal(t, utils.ExitCodeGeneralError, exitErr.Code)
		ios.PrintExitError(exitErr)
		assert.Contains(t, stderr.String(), "Approval was granted.")
		assert.Contains(t, stderr.String(), "Alpacon did not re-run the command.")
		assert.Contains(t, stderr.String(), "Re-run the command manually.")
		assert.NotContains(t, stderr.String(), "still pending")
	})
}

func TestRunWithApprovalWait_StalledGrantReadDoesNotResubmit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		denial := stubApprovalWaitSeams(t, time.Second, "SUDO_APPROVAL_REQUIRED")
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/api/events/commands/8b2e4f60-1c3a-4d5e-9f70-2a6b8c0d1e3f/", r.URL.Path)
			time.Sleep(time.Minute)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"sudo_grant_status":"authorized"}`)
		}))
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
		submits := 0
		run := func() error {
			submits++
			if submits == 1 {
				return denial
			}
			return nil
		}
		start := time.Now()
		ios, _, stderr := utils.TestIOStreams()
		err := runWithApprovalWait(ios, ac, run, 2*time.Second, io.Discard)
		elapsed := time.Since(start)
		time.Sleep(time.Minute) // let the server's stalled handler finish
		require.ErrorIs(t, err, denial)
		assert.Equal(t, 2*time.Second, elapsed)
		assert.Equal(t, 1, submits)
		assert.Contains(t, stderr.String(), "Approval wait timed out")
	})
}

func TestRunWithApprovalWait_ReportsRoundedElapsedWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		denial := stubApprovalWaitSeams(t, time.Second, "SUDO_APPROVAL_REQUIRED")
		run := func() error {
			time.Sleep(45 * time.Second)
			return &event.PendingApprovalError{CommandID: "held"}
		}
		streamApprovedCommand = func(*client.AlpaconClient, *event.PendingApprovalError, io.Writer, time.Duration) error {
			time.Sleep(3 * time.Second)
			return denial
		}
		getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
			return event.EventDetails{SudoGrantStatus: new("pending_approval")}, nil
		}
		ios, _, stderr := utils.TestIOStreams()
		err := runWithApprovalWait(ios, nil, run, 4900*time.Millisecond, io.Discard)
		require.ErrorIs(t, err, denial)
		assert.Contains(t, stderr.String(), "Approval wait timed out after 5s")
	})
}

func TestRemoteCommandOutcomeHomeDirectoryConflict(t *testing.T) {
	t.Parallel()

	ios, _, _ := utils.TestIOStreams()
	stderrLine := remoteCommandOutcome(ios, &event.RemoteCommandError{
		ReportedExitCode: new(1),
		ErrorPhase:       "system_home_conflict",
	})
	assert.Equal(t, "Error: [system_home_conflict] the account could not be created because its home directory already belongs to another account\n"+
		"Hint: Ask a server administrator to archive or clean up that directory.\n", stderrLine)
}

func TestRemoteCommandOutcomeFilePhaseHint(t *testing.T) {
	t.Parallel()

	stderrLine := remoteCommandOutcome(utils.Stdio, &event.RemoteCommandError{
		ReportedExitCode: new(1),
		ErrorPhase:       "file_hash_mismatch",
	})
	assert.Equal(t, 1, strings.Count(stderrLine, "file_hash_mismatch"),
		"the code must appear once, in brackets: %q", stderrLine)
	assert.Contains(t, stderrLine, event.DescribePhase("file_hash_mismatch"))
	assert.Contains(t, stderrLine, "Hint: "+event.PhaseHint("file_hash_mismatch"))
	assert.Contains(t, stderrLine, "alpacon exec --file")

	// A phase with no hint gets no hint line.
	stderrLine = remoteCommandOutcome(utils.Stdio, &event.RemoteCommandError{
		ReportedExitCode: new(1),
		ErrorPhase:       "agent_timeout",
	})
	assert.Equal(t, utils.Red("Error")+": [agent_timeout] "+event.DescribePhase("agent_timeout")+"\n", stderrLine)
}

type execUserCodedErr struct{ code string }

func (e execUserCodedErr) Error() string       { return "code: " + e.code }
func (e execUserCodedErr) ErrorCode() string   { return e.code }
func (e execUserCodedErr) ErrorSource() string { return "" }

func TestExecUserRefusal(t *testing.T) {
	t.Parallel()
	bare := execUserCodedErr{code: "server_username_groupname_invalid"}
	execExamples := []string{
		"  alpacon exec -u USERNAME SERVER -- COMMAND\n",
		"  alpacon exec USERNAME@SERVER -- COMMAND\n",
	}
	tests := []struct {
		name         string
		err          error
		parsed       RemoteExecArgs
		wantOK       bool
		wantMessage  string
		wantExamples []string
	}{
		{name: "bare code", err: bare, wantOK: true, wantExamples: execExamples},
		{name: "wrapped code", err: fmt.Errorf("failed to execute command on 'prod' server: %w", bare), wantOK: true, wantExamples: execExamples},
		{name: "websh renders websh syntax", err: bare, parsed: RemoteExecArgs{Server: "prod", InvokedAs: WebshInvocation}, wantOK: true, wantExamples: []string{
			"  alpacon websh -u USERNAME SERVER 'COMMAND'\n",
			"  alpacon websh USERNAME@SERVER 'COMMAND'\n",
		}},
		{name: "control bytes in the server name are stripped", err: bare, parsed: RemoteExecArgs{Server: "prod\n\x1b[2Kforged"}, wantOK: true,
			wantMessage: "no execution user was resolved for 'prodforged' server", wantExamples: execExamples},
		{name: "another code falls through", err: execUserCodedErr{code: "server_busy_with_user_work"}},
		{name: "plain error falls through", err: errors.New("boom")},
		{name: "code only in message text falls through", err: errors.New("code: server_username_groupname_invalid")},
		{name: "nil", err: nil},
		{name: "a named user keeps the server error", err: bare, parsed: RemoteExecArgs{Server: "prod", Username: "bob"}},
		{name: "a named group keeps the server error", err: bare, parsed: RemoteExecArgs{Server: "prod", Groupname: "ops"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			parsed := tt.parsed
			if parsed.Server == "" {
				parsed.Server = "prod"
			}
			message, hint, ok := execUserRefusal(utils.Stdio, tt.err, parsed)
			assert.Equal(t, tt.wantOK, ok)
			if !tt.wantOK {
				assert.Empty(t, message)
				assert.Empty(t, hint)
				return
			}
			wantMessage := tt.wantMessage
			if wantMessage == "" {
				wantMessage = "no execution user was resolved for 'prod' server"
			}
			assert.Equal(t, wantMessage, message)
			assert.Contains(t, hint, "Hint:")
			assert.Contains(t, hint, "Specify an execution user with -u USERNAME (and optionally -g GROUP), or use USERNAME@SERVER.\n")
			for _, example := range tt.wantExamples {
				assert.Contains(t, hint, example)
			}
			if tt.parsed.InvokedAs == WebshInvocation {
				assert.NotContains(t, hint, "alpacon exec")
			}
		})
	}
}

func TestCommandResultFailureReportsClientTimeoutInJSON(t *testing.T) {
	t.Parallel()
	ios, out, errOut := utils.TestIOStreams()
	require.NoError(t, ios.SetOutputFormat(utils.OutputFormatJSON))

	err := commandResultFailure(ios, errOut, &event.ClientTimeoutError{}, ExecInvocation)

	var exitErr *utils.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, utils.ExitCodeGeneralError, exitErr.Code)
	ios.FprintExitError(errOut, exitErr)
	assert.Empty(t, out.String())
	assert.JSONEq(t, `{"ok":false,"exit_code":1,"error_code":"cli_error","message":"[client_timeout] CLI gave up waiting for the server to report a result","context":{"operation":"command"}}`, errOut.String())
}

func TestCommandResultFailureReportsAStatusOnlyFailureInJSON(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, wantJSON string
		err            error
	}{
		{
			name:     "wrapped status",
			err:      fmt.Errorf("failed to execute command on 'srv' server: %w", &event.CommandStatusError{Status: "stuck"}),
			wantJSON: `{"ok":false,"exit_code":1,"error_code":"remote_command_failed","message":"the command failed with status stuck","context":{"operation":"command"}}`,
		},
		{
			name:     "status beside an exit code",
			err:      &event.CommandStatusError{Status: "cancelled", ReportedExitCode: new(23)},
			wantJSON: `{"ok":false,"exit_code":1,"error_code":"remote_command_failed","message":"the command failed with status cancelled","context":{"operation":"command"},"remote_exit_code":23}`,
		},
		{
			name:     "status beside a phase",
			err:      &event.CommandStatusError{Status: "stuck", ErrorPhase: "agent_disconnected"},
			wantJSON: `{"ok":false,"exit_code":1,"error_code":"remote_command_failed","message":"[agent_disconnected] agent never acknowledged the command (likely disconnected) (status=stuck)","context":{"operation":"command"}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ios, out, errOut := utils.TestIOStreams()
			require.NoError(t, ios.SetOutputFormat(utils.OutputFormatJSON))

			err := commandResultFailure(ios, errOut, tt.err, ExecInvocation)

			var exitErr *utils.ExitError
			require.ErrorAs(t, err, &exitErr)
			assert.Equal(t, utils.ExitCodeGeneralError, exitErr.Code)
			ios.FprintExitError(errOut, exitErr)
			assert.Empty(t, out.String())
			assert.JSONEq(t, tt.wantJSON, errOut.String())
		})
	}
}

func TestCommandResultFailureReportsInTable(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		err        error
		wantCode   int
		wantStderr string
	}{
		{
			name:       "client timeout",
			err:        &event.ClientTimeoutError{},
			wantCode:   utils.ExitCodeGeneralError,
			wantStderr: "Error: [client_timeout] CLI gave up waiting for the server to report a result\n",
		},
		{
			name:       "remote failure with a phase",
			err:        &event.RemoteCommandError{ReportedExitCode: new(23), ErrorPhase: "agent_timeout"},
			wantCode:   23,
			wantStderr: "Error: [agent_timeout] agent acknowledged the command but did not return a result in time\n",
		},
		{
			name:     "remote failure with no exit code",
			err:      &event.RemoteCommandError{},
			wantCode: utils.ExitCodeGeneralError,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ios, out, errOut := utils.TestIOStreams()

			err := commandResultFailure(ios, errOut, tt.err, ExecInvocation)

			var exitErr *utils.ExitError
			require.ErrorAs(t, err, &exitErr)
			assert.Equal(t, tt.wantCode, exitErr.Code)
			ios.FprintExitError(errOut, exitErr)
			assert.Empty(t, out.String())
			assert.Equal(t, tt.wantStderr, errOut.String())
		})
	}
}

func TestCommandResultFailureReportsRemoteStatus(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, phase, output, wantJSON string
		reportedExit                  *int
		wantCode                      int
	}{
		{name: "no exit code reported", wantCode: 1, wantJSON: `{"ok":false,"exit_code":1,"error_code":"remote_command_failed","message":"the remote command failed","context":{"operation":"command"}}`},
		{name: "remote failure", reportedExit: new(23), wantCode: 23, wantJSON: `{"ok":false,"exit_code":23,"error_code":"remote_command_failed","message":"the remote command exited with status 23","context":{"operation":"command"},"remote_exit_code":23}`},
		{name: "failure reported with exit code zero", reportedExit: new(0), wantCode: 1, wantJSON: `{"ok":false,"exit_code":1,"error_code":"remote_command_failed","message":"the remote command failed","context":{"operation":"command"},"remote_exit_code":0}`},
		{name: "sanitized phase", reportedExit: new(23), wantCode: 23, phase: "bad\x1b[31mphase", wantJSON: `{"ok":false,"exit_code":23,"error_code":"remote_command_failed","message":"[badphase] badphase","context":{"operation":"command"},"remote_exit_code":23}`},
		{name: "phase hint precedes sudo guidance", reportedExit: new(23), wantCode: 23, phase: "system_home_conflict", output: "Alpacon denied this sudo command (SUDO_NO_WORKSESSION_POLICY).", wantJSON: `{"ok":false,"exit_code":23,"error_code":"remote_command_failed","message":"[system_home_conflict] the account could not be created because its home directory already belongs to another account","context":{"operation":"command"},"remote_exit_code":23,"next_actions":[{"description":"Ask a server administrator to archive or clean up that directory."},{"description":"sudo was denied: this command is not covered by a session-authorized sudo policy in your work session. Add it and re-run (omit SESSION_ID to use the active session): alpacon work-session update [SESSION_ID] --sudo \"<command without sudo>\" The addition may require approval before it takes effect. Commas separate patterns. For commands containing commas, skip this update. If needed, request --scope command,sudo without --sudo and keep your other scopes. Once active, run the command and let a person approve it if prompted. If you already have both scopes, ask a person to add the exact command in the web console."}],"sudo_denial":{"category":"SUDO_NO_WORKSESSION_POLICY"}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ios, out, errOut := utils.TestIOStreams()
			require.NoError(t, ios.SetOutputFormat(utils.OutputFormatJSON))
			ios.ColorEnabled = true
			remoteErr := &event.RemoteCommandError{
				ReportedExitCode: tt.reportedExit,
				ErrorPhase:       tt.phase,
				Output:           tt.output,
			}

			err := commandResultFailure(ios, errOut, remoteErr, ExecInvocation)

			var exitErr *utils.ExitError
			require.ErrorAs(t, err, &exitErr)
			assert.Equal(t, tt.wantCode, exitErr.Code)
			ios.FprintExitError(errOut, exitErr)
			assert.Empty(t, out.String())
			assert.JSONEq(t, tt.wantJSON, errOut.String())
		})
	}
}

func TestPendingApprovalFailureReportsAnApprovedCommandWithoutAnApprovalPrompt(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ios, stdout, _ := utils.TestIOStreams()
	require.NoError(t, ios.SetOutputFormat(utils.OutputFormatJSON))
	const id = "550e8400-e29b-41d4-a716-446655440000"

	err := pendingApprovalFailure(ios, io.Discard, &event.PendingApprovalError{CommandID: id, Approved: true}, RemoteExecArgs{})

	var exitErr *utils.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, utils.ExitCodePendingApproval, exitErr.Code)
	var got struct {
		Message     string             `json:"message"`
		NextActions []utils.NextAction `json:"next_actions"`
	}
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &got), "stdout: %s", stdout)
	assert.NotContains(t, got.Message, "Approval required")
	require.Len(t, got.NextActions, 1)
	assert.Equal(t, "alpacon exec logs "+id, got.NextActions[0].Command, "a fresh --wait reads the error status as a failure")
}

func TestPendingApprovalFailureNamesTheResumeStepForAnApprovedCommandInAPausedSession(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ios, stdout, _ := utils.TestIOStreams()
	require.NoError(t, ios.SetOutputFormat(utils.OutputFormatJSON))
	const id = "550e8400-e29b-41d4-a716-446655440000"

	err := pendingApprovalFailure(ios, io.Discard, &event.PendingApprovalError{CommandID: id, Approved: true, WorkSessionStatus: "paused"}, RemoteExecArgs{})

	var exitErr *utils.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, utils.ExitCodePendingApproval, exitErr.Code)
	var got struct {
		NextActions []utils.NextAction `json:"next_actions"`
	}
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &got), "stdout: %s", stdout)
	require.Len(t, got.NextActions, 2)
	assert.Contains(t, got.NextActions[1].Description, "must select Resume for the paused Work Session")
}

func TestPendingApprovalFailureKeepsTheServerFieldsForAnApprovedCommand(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ios, stdout, _ := utils.TestIOStreams()
	require.NoError(t, ios.SetOutputFormat(utils.OutputFormatJSON))
	const id = "550e8400-e29b-41d4-a716-446655440000"
	pending := &event.PendingApprovalError{
		CommandID: id, Approved: true, WorkSessionPaused: true, WorkSessionStatus: "paused",
		WorkSessionID: "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47", ConsoleURL: "https://example.com/console",
	}

	err := pendingApprovalFailure(ios, io.Discard, pending, RemoteExecArgs{})

	var exitErr *utils.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, utils.ExitCodePendingApproval, exitErr.Code)
	var got struct {
		Server map[string]any `json:"server"`
	}
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &got), "stdout: %s", stdout)
	assert.Equal(t, map[string]any{
		"work_session_paused": true,
		"work_session_id":     "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47",
		"console_url":         "https://example.com/console",
	}, got.Server)
}

func TestHeldJobAction_NamesTheLogsCommandOnlyForAUUID(t *testing.T) {
	t.Parallel()
	const id = "550e8400-e29b-41d4-a716-446655440000"
	const description = "Wait for the held command to be decided; running the command again would submit it a second time"
	tests := []struct {
		name, commandID string
		want            utils.NextAction
	}{
		{name: "uuid", commandID: id, want: utils.NextAction{Command: "alpacon exec logs --wait " + id, Description: description}},
		{name: "shell syntax", commandID: "a b$(x)", want: utils.NextAction{Description: description + ": alpacon exec logs refuses the ID the server returned, so look the command up in the Alpacon web console"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := heldJobAction(tt.commandID, "")

			assert.Equal(t, tt.want, got)
		})
	}
}

func TestCommandPollFailure_NamesTheLogsCommandOnlyForAUUID(t *testing.T) {
	t.Parallel()
	const id = "550e8400-e29b-41d4-a716-446655440000"
	tests := []struct {
		name, commandID string
		want            utils.NextAction
	}{
		{name: "uuid", commandID: id, want: utils.NextAction{Command: "alpacon exec logs " + id, Description: "check the command before running it again"}},
		{name: "shell syntax", commandID: "a b$(x)", want: utils.NextAction{Description: "check the command before running it again: alpacon exec logs refuses the ID the server returned, so look the command up in the Alpacon web console"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ios, _, stderr := utils.TestIOStreams()
			require.NoError(t, ios.SetOutputFormat(utils.OutputFormatJSON))
			failure := &event.CommandPollError{CommandID: tt.commandID, Err: errors.New("poll failed")}

			err := commandPollFailure(ios, stderr, failure, failure)

			var exitErr *utils.ExitError
			require.ErrorAs(t, err, &exitErr)
			assert.Equal(t, utils.ExitCodeGeneralError, exitErr.Code)
			var envelope struct {
				NextActions []utils.NextAction `json:"next_actions"`
			}
			require.NoError(t, json.Unmarshal(stderr.Bytes(), &envelope), "stderr: %s", stderr)
			assert.Equal(t, []utils.NextAction{tt.want}, envelope.NextActions)
		})
	}
}

func TestMergePendingApprovalMetadataKeepsAnEarlierPauseConditional(t *testing.T) {
	t.Parallel()
	latest := &event.PendingApprovalError{}
	known := &event.PendingApprovalError{WorkSessionID: "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47", WorkSessionStatus: "paused"}

	mergePendingApprovalMetadata(latest, known)

	assert.Empty(t, latest.WorkSessionStatus, "the session may have resumed since the earlier read")
	assert.True(t, latest.SessionMayBePaused())
	assert.False(t, latest.WorkSessionPaused, "work_session_paused says the hold paused it")
	assert.Equal(t, known.WorkSessionID, latest.WorkSessionID)
}

func TestMergePendingApprovalMetadataTreatsAMarkerSeenBesideAnActiveSessionAsHistory(t *testing.T) {
	t.Parallel()
	latest := &event.PendingApprovalError{WorkSessionPaused: true}

	mergePendingApprovalMetadata(latest, &event.PendingApprovalError{WorkSessionPaused: true, WorkSessionStatus: "active"})

	assert.True(t, latest.WorkSessionPaused, "the envelope keeps the marker")
	assert.False(t, latest.SessionMayBePaused(), "the active read showed the marked pause had ended")
}

func TestMergePendingApprovalMetadataKeepsAMarkerFirstSeenAfterAnActiveRead(t *testing.T) {
	t.Parallel()
	latest := &event.PendingApprovalError{WorkSessionPaused: true}

	mergePendingApprovalMetadata(latest, &event.PendingApprovalError{WorkSessionStatus: "active"})

	assert.True(t, latest.SessionMayBePaused(), "the active read came before this pause")
}

func TestMergePendingApprovalMetadataKeepsAnEndedSession(t *testing.T) {
	t.Parallel()
	latest := &event.PendingApprovalError{}

	mergePendingApprovalMetadata(latest, &event.PendingApprovalError{WorkSessionStatus: "expired"})

	assert.Equal(t, "expired", latest.WorkSessionStatus, "an ended session never becomes active again")
}

// Serial: the wait reads through the getCommandByID seam.
func TestApprovalWaitSettledWithoutAGrantReportsItInJSON(t *testing.T) {
	for _, status := range []string{"rejected", "expired"} {
		t.Run(status, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				denial := stubApprovalWaitSeams(t, 10*time.Millisecond, "SUDO_APPROVAL_REQUIRED")
				runPresenceStepUp = func(*utils.IOStreams, *client.AlpaconClient, string, string, string, string, map[string]string, *worksession.Selection, string, io.Writer) error {
					return denial
				}
				getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
					return event.EventDetails{
						Status:          "completed",
						SudoGrantStatus: new(status),
						SudoGrant:       event.SudoGrantWire{Status: json.RawMessage(`"` + status + `"`), Held: json.RawMessage(`null`)},
					}, nil
				}
				waitErr := RunExecWithApprovalWait(utils.Stdio, nil, "srv", "sudo whoami", "", "", nil, worksession.Fixed(""), "", time.Second, io.Discard)
				ios, out, errOut := utils.TestIOStreams()
				require.NoError(t, ios.SetOutputFormat(utils.OutputFormatJSON))

				err := commandResultFailure(ios, errOut, waitErr, ExecInvocation)

				var exitErr *utils.ExitError
				require.ErrorAs(t, err, &exitErr)
				assert.Equal(t, utils.ExitCodeNotApproved, exitErr.Code)
				ios.FprintExitError(errOut, exitErr)
				assert.Empty(t, out.String())
				assert.JSONEq(t, `{"sudo_grant_status":"`+status+`","held":null,"sudo_denial":{"category":"SUDO_APPROVAL_REQUIRED"}}`, sudoKeys(t, errOut.String()))
			})
		})
	}
}

type pathedRefusal struct{ hintedRefusal }

func (pathedRefusal) ErrorNext() string { return "/api/events/commands/" }

type steppedRefusal struct{ hintedRefusal }

func (steppedRefusal) ErrorRefusalOutcome() utils.RefusalOutcome {
	const id = "550e8400-e29b-41d4-a716-446655440000"
	return utils.ParseRefusalOutcome(map[string]any{
		"code":         utils.CommandInlineCredential,
		"reason_class": "policy",
		"next_step":    map[string]any{"kind": "wait_for_command", "command": id, "status_path": "/api/events/commands/" + id + "/"},
	}, http.StatusForbidden)
}

func TestCommandResultFailureOffersTheEnvRewriteInJSON(t *testing.T) {
	t.Parallel()
	const description = "Replace SECRET_NAME with the environment variable that holds the secret, db-server with the target server, " +
		"and <command> with the remote command without the secret. --env reads the value from your shell. " +
		"Keep the other flags of the original run, such as -u, -g, --work-session and user@."
	execRewrite := utils.NextAction{Command: `alpacon exec --env="SECRET_NAME" db-server -- <command>`, Description: description}
	websh := utils.NextAction{Command: `alpacon websh --env="SECRET_NAME" db-server '<command>'`, Description: description}
	refusal := hintedRefusal{code: utils.CommandInlineCredential}
	tests := []struct {
		name      string
		err       error
		invokedAs Invocation
		want      []utils.NextAction
	}{
		{name: "exec", err: refusal, invokedAs: ExecInvocation, want: []utils.NextAction{execRewrite}},
		{name: "websh command mode", err: refusal, invokedAs: WebshInvocation, want: []utils.NextAction{websh}},
		{name: "unset invocation falls back to exec", err: refusal, want: []utils.NextAction{execRewrite}},
		{
			name: "server hint replaces the rewrite",
			err:  hintedRefusal{code: utils.CommandInlineCredential, hint: "server hint text"},
			want: []utils.NextAction{{Description: "server hint text"}},
		},
		{
			name: "rewrite comes before the server path",
			err:  pathedRefusal{refusal},
			want: []utils.NextAction{execRewrite, {Command: "alpacon api /api/events/commands/", Description: "Where the server says to check on this refusal"}},
		},
		{name: "unknown outcome offers no rewrite", err: utils.MarkOutcomeUnknown(refusal)},
		{
			name: "server step replaces the rewrite",
			err:  steppedRefusal{refusal},
			want: []utils.NextAction{{
				Command: "alpacon exec logs 550e8400-e29b-41d4-a716-446655440000",
				Argv:    []string{"alpacon", "exec", "logs", "550e8400-e29b-41d4-a716-446655440000"},
			}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ios, out, errOut := utils.TestIOStreams()
			require.NoError(t, ios.SetOutputFormat(utils.OutputFormatJSON))

			err := commandResultFailure(ios, errOut, tt.err, tt.invokedAs)

			var exitErr *utils.ExitError
			require.ErrorAs(t, err, &exitErr)
			assert.Equal(t, utils.ExitCodeGeneralError, exitErr.Code)
			assert.Empty(t, out.String())
			var envelope utils.JSONErrorEnvelope[map[string]any]
			require.NoError(t, json.Unmarshal(errOut.Bytes(), &envelope), "stderr: %s", errOut.String())
			assert.Equal(t, utils.CommandInlineCredential, envelope.ErrorCode)
			assert.Equal(t, tt.want, envelope.NextActions)
		})
	}
}

func TestCommandResultFailureKeepsTheInlineCredentialTableOutput(t *testing.T) {
	t.Parallel()
	ios, out, errOut := utils.TestIOStreams()

	err := commandResultFailure(ios, errOut, hintedRefusal{code: utils.CommandInlineCredential}, ExecInvocation)

	var exitErr *utils.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, utils.ExitCodeGeneralError, exitErr.Code)
	assert.Empty(t, out.String())
	assert.Equal(t, "Error: "+commandInlineCredentialMessage+".\n"+credentialInlineHint(ios, ExecInvocation), errOut.String())
}

// Serial: runExecHelper swaps process state.
func TestExecInlineCredentialEnvelopeNeverEchoesTheCommandLine(t *testing.T) {
	ts := newInlineCredentialDenialServer()
	defer ts.Close()

	_, stderr, exitCode := runExecHelper(t, ts.URL, "--output", "json", "--env=DB_PASS=hunter3", "prod", "--", "mysql", "-phunter2")

	assert.Equal(t, utils.ExitCodeGeneralError, exitCode)
	assert.Contains(t, stderr, "next_actions")
	for _, secret := range []string{"mysql", "hunter2", "hunter3", "DB_PASS"} {
		assert.NotContains(t, stderr, secret)
	}
}

// Serial: runExecHelper swaps process state.
func TestExecDetachReportsTheInlineCredentialRefusalLikeAForegroundRun(t *testing.T) {
	ts := newInlineCredentialDenialServer()
	defer ts.Close()

	for _, format := range []string{"table", "json"} {
		t.Run(format, func(t *testing.T) {
			_, foreground, _ := runExecHelper(t, ts.URL, "--output", format, "prod", "--", "mysql", "-phunter2")

			stdout, stderr, exitCode := runExecHelper(t, ts.URL, "--output", format, "--detach", "prod", "--", "mysql", "-phunter2")

			assert.Equal(t, utils.ExitCodeGeneralError, exitCode)
			assert.Empty(t, stdout)
			assert.Equal(t, foreground, stderr)
		})
	}
}
