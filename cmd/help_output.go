package cmd

import (
	"fmt"
	"strings"

	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

var exitCodes = []exitCode{
	{0, "success, or nothing has failed yet"},
	{utils.ExitCodeGeneralError, "general error"},
	{utils.ExitCodeUsageError, "usage error: fix the command line rather than retry it unchanged"},
	{utils.ExitCodeWorkSessionDenied, "refused by the work session gate"},
	{utils.ExitCodePendingApproval, "waiting on a human approver: check again later"},
	{utils.ExitCodeServerBusy, "the server is busy with user work"},
	{utils.ExitCodeNotApproved, "not approved: do not request approval again"},
	{utils.ExitCodePurposeRequired, "purpose required: answer what the command is for"},
	{utils.ExitCodeUpdateAvailable, "a newer release exists"},
	{utils.ExitCodeMFARequired, "MFA required: finish MFA in a browser, then run the command again"},
	{utils.ExitCodeCommandRunning, "command still running (command_still_running): follow it with alpacon exec logs --wait JOB_ID"},
	{utils.ExitCodePlanStepWaiting, "held behind the previous plan step: nothing was submitted"},
}

type exitCode struct {
	Code    int    `json:"code"`
	Meaning string `json:"meaning"`
}

func newOutputHelpCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "output",
		Short: "Understand the output contract",
		Long: `Stdout carries data only. --output takes precedence over a nonempty
ALPACON_OUTPUT. Both accept table and json. Without either, detected agents
get JSON and other callers get the usual table output.
Messages, warnings, and JSON-mode help go to stderr. Detected agents using
JSON get no color, progress, or prompts. Use --output table or
ALPACON_OUTPUT=table for the human interface.

If the CLI cannot write the full result to stdout, it reports the reason on
stderr and exits 1. An existing failure keeps its exit code and message.
A reader closing a pipe early gets no warning. To recover a remote command's
output without running it again, use 'alpacon exec logs JOB_ID'.

'server create' uses its own --json flag for the installation guide. With
--json, a new token's key appears only in the JSON result. Read token_key
for token-install or registration_token for ansible.

Commands that need a person at the terminal report exit 2 in agent mode.
See the README for commands that need interactive input.

These pass another program's output through to stdout, so --output json
cannot make it JSON:
  exec, websh with a command, exec logs   the remote command's output
  interactive websh, websh join/watch     the terminal session
  tunnel                                  its local command's output
  edit and others that open $EDITOR       the editor
  api                                     the response body
  work-session recording                  the recording
  user create                             the generated password
  completion                              the script

Under --output json a few outcomes print one object on stdout instead of a
result or an error object:
  exit 0  {"ok":true,"status":"running"}  exec logs, command not finished
  exit 4  {"status":"pending_approval"}   waiting on a human approver
  exit 7  {"status":"purpose_required"}   the gate asks what it is for
  exit 8  {"update_available":true}       update --check found a release
  exit 11 {"status":"plan_step_waiting"}  exec held behind the previous plan step

Every other failure under --output json ends stderr with one single-line
JSON object. A completed 'user permission can-i -q' denial exits quietly.
A permission check that fails to run prints an envelope. Ctrl+C at a
password prompt exits 1 with the message "password entry cancelled". The fields are ok
(false), exit_code (the process exit code, never 0), error_code, message,
context.operation, and usually command. Optional fields, only ever added:
http_status, retry_after, reason (why a work session refused it), server,
next_actions (its url is a page a person opens, such as an MFA link),
partial.count (rows already on stdout), context.work_session_id (the work
session the failed command created or waited on), context.created (check
these items, such as uploads, downloads or registration tokens, before
running the command again), and outcome_unknown (true when a workspace API
or acl write was sent but its own answer was lost, was a redirect the CLI
did not follow, or was an error from the address it was redirected to, or
when the CLI cannot parse the answer to an exec submission; it was not
resent, so check whether the server accepted the request before trying again).

For exit 10, check error_code on the last line of stderr. When the CLI
stops waiting, command_still_running includes context.command_id,
context.command_status and a follow-up command in next_actions. Stdout
keeps the remote output. A remote command that exits 10 itself reports
remote_command_failed.

error_code is the server's code when it sent one, otherwise the CLI's own:
usage_error, confirmation_required, not_logged_in, network_error,
not_approved, mfa_required, cli_error, command_still_running,
remote_command_failed, local_command_failed, purpose_refused, or http_<status>.

Exit codes:
` + exitCodeLines(),
	}
}

func exitCodeLines() string {
	lines := make([]string, len(exitCodes))
	for i, e := range exitCodes {
		lines[i] = fmt.Sprintf("  %d  %s", e.Code, e.Meaning)
	}
	return strings.Join(lines, "\n")
}
