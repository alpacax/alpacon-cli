package exec

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/alpacax/alpacon-cli/api/event"
	"github.com/alpacax/alpacon-cli/api/mfa"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/cmd/worksession"
	"github.com/alpacax/alpacon-cli/config"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

// clientFactory builds the client a command sends its requests with; a test hands in one for its
// own server.
type clientFactory = func() (*client.AlpaconClient, error)

var selectWorkSession = worksession.Select

var (
	submitCommand     = event.SubmitCommand
	submitFileCommand = event.SubmitFileCommand
)

func NewExecCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "exec [flags] [USER@]SERVER [--] [COMMAND...]", // [flags] stays first: words after SERVER go to the remote command
		Short: "Execute a command on a remote server",
		Long: `Execute a command on a remote server.

This command executes a specified command on a remote server and returns the output.
It supports SSH-like syntax for specifying the user and server.

` + utils.AgentSessionScopeHelp + `
For a restart after log rotation, use --scope command,sudo --sudo "systemctl restart rsyslog".
For an application health check, use --scope command.

Once the server accepts a command, its ID goes to stderr as "Command ID: <id>" in
either output format, so stdout carries only the remote command's output; a command
run again after a sudo approval or an MFA step-up gets its own line. Pass the ID to
'alpacon exec logs', or find it in the ID column of 'alpacon exec ls'. --detach
prints the ID on stdout instead: "Job submitted: <id>", or an object whose job_id
field holds it under --output json. Under --output json and without --detach, a
command held for approval or purpose prints its status object on stdout in
place of output.

ALPACON_EXEC_TIMEOUT sets how long the CLI waits for the command to be delivered
and, once it is, for its result (default 30m). A command that keeps running does
not extend the timeout, so set a longer duration for a longer command. It never
stops the remote command. Use a positive duration such as 45m or 1h. Zero or a
negative duration exits 2 before submission.
If the CLI cannot parse the duration, it warns and uses 30m. --detach skips
the wait, except for the download that --from-server makes first.

Use -- to separate alpacon flags from the remote command, ensuring that flags
intended for the remote command (e.g., -U, -d) are not interpreted as alpacon flags.

All flags must be placed before the server name.

Alpacon reviews each command against the session purpose. An agent
should pass --purpose with each command, so the server won't ask for the
command's purpose later.

Subcommand names (ls, logs, purpose) win over a server of the same name. To reach
a server literally named 'ls', 'logs' or 'purpose', put -- before it:
alpacon exec -- ls uptime

Shell metacharacters (;, |, &, $) pass through unquoted to the remote shell.
To send a literal metacharacter, wrap the argument in quotes:
  alpacon exec server 'echo hello;world'

Verified file execution (--file) submits a script as structured data instead of a
command line: the platform hashes the bytes the reviewer sees, and the agent
verifies at execution time that the file it runs on the server matches those
bytes. The file must already exist at that path on the target server, or
--upload writes it there first; the CLI reads the content from the same path
locally (or from --file-from) so the reviewer and the AI review check what you
are about to run.
A script that exists only on the server takes --from-server: the CLI reads the
file from the server as the account the script runs as, and submits those
bytes, so no local copy is needed. With --upload the bytes written are the bytes submitted, and the agent still
hashes the file at execution and refuses a mismatch. A file --upload wrote stays
on the server even when the submission is then refused. --upload and
--from-server move the file through WebFTP, so the work session needs the webftp
scope as well as command. An approval applies to
exactly those bytes, on that server, as that account, with those arguments—it
does not mean "the file is safe". Environment, libraries, the interpreter's
version and anything the script fetches at run time are your responsibility;
only the first entrypoint is verified. Composition (pipes, redirection, &&) goes
inside the script, where it is reviewed and hashed with it; a one-off
composition around a script stays on the ordinary command line. A command line
that carries a script, or only runs one by its path with an interpreter and
plain arguments, gets a hint on stderr naming the --file command to use next
time. A reviewer can mark an approval standing, and you can reuse that approval
for unchanged runs until it expires. Changing even one byte sends the script
back for review. The approver decides whether to grant reuse, and a grant always
expires: after the days --reuse-days proposed, or at the workspace ceiling (1 to
366 days, default 90).

--file runs the verified file on the host, so it cannot reach into a container
or pod. For code that runs inside one (docker, podman, nerdctl or kubectl
exec), put the container command and the whole program in one host script,
with the program written into the script as a heredoc passed on stdin:
  kubectl exec -i POD -c CONTAINER -- python - "$1" <<'PY'
  ...
  PY
  alpacon exec --upload --file /tmp/container-work.sh --file-from ./container-work.sh my-server -- --dry-run
The reviewer then reads the program, and --reuse-days can make an unchanged
re-run reusable. A script that only calls manage.py <command> or decodes a
base64 or compressed payload gains nothing: the reviewer still cannot read
what runs.

The server refuses a command line over its length limit. exec then exits 1 and
names the --upload --file command to run instead, with /bin/sh, the shell a
command line runs in. Nothing is written to the server until you run it. -u, -g,
--work-session, --purpose, --detach, --wait and --wait-approval carry over.
--env does not: set the variables inside the script. A file is capped at 64 KB and must be valid UTF-8.

Flags:
  -u, --username [USER_NAME]    Specify the username for command execution.
  -g, --groupname [GROUP_NAME]  Specify the group name for command execution.
  --env="KEY"                   Pass an environment variable to the remote command,
                                reading its value from the current shell. This keeps
                                the value off your local alpacon command line—use it
                                for secrets such as passwords or tokens.
  --env="KEY=VALUE"             Set 'KEY' to a literal value. Discouraged: the value
                                stays on your local alpacon command line, so it lands
                                in shell history, ps output, and CI job logs. Never
                                pass credentials this way.
  --file PATH                   Run the script at PATH on the server as a verified
                                file instead of a command line. PATH is absolute on
                                the target; the content is read from the same path
                                locally and sent byte-for-byte (64 KB at most). The
                                script's arguments go after --; --file takes no
                                command line and no --env. Arguments are recorded
                                with the command and shown to the reviewer, so a
                                secret goes in a file or the environment the
                                script reads at run time, never in an argument.
  --file-from LOCAL_PATH        Read the script's content from LOCAL_PATH instead of
                                PATH. The file on the server must be byte-identical,
                                or the agent refuses to run it.
  --upload                      Write the script to PATH on the server first, then
                                submit it, in one step. The file is written as the
                                account and group the script runs as (-u or USER@,
                                -g, or the server's default account when neither
                                is given): a new file takes that account's umask,
                                missing directories are created, and the
                                interpreter reads the file, so no execute bit is
                                needed. An existing file is refused unless
                                --overwrite is given. PATH must be clean: no
                                '.' or '..' and no repeated or trailing slash.
  --overwrite                   With --upload, replace a file already at PATH. The
                                file keeps its owner and mode.
  --from-server                 Read the script's content from PATH on the server
                                instead of a local file, as the account and group
                                the script runs as, and submit those bytes. Use it
                                for a script that already exists only on the
                                server. Cannot be combined with --upload or
                                --file-from.
  --interpreter PATH            Interpreter for --file (default /bin/bash). Must be
                                an absolute path; a bare name would let the server's
                                PATH decide what runs.
  --reuse-days N                Propose how long an approval of --file stays
                                reusable, 1 to 366 days. The approver decides
                                whether to grant reuse, and a grant expires after
                                N days or at the workspace ceiling (1 to 366 days,
                                default 90), whichever is sooner. A ceiling lower
                                than N refuses the request. Without the flag no
                                duration is proposed; the approver may still
                                grant reuse up to the ceiling.
  --work-session [UUID]         Attach this command to a work-session.
                                Overrides the workspace's active session set via
                                'alpacon work-session use'.
  --purpose "TEXT"              State what this command is for (max 2000 chars).
                                Alpacon takes it into account when reviewing the
                                command, so a command that would otherwise queue
                                for a human may clear on its own. State a fact
                                specific to this host that the session
                                description does not already imply; general
                                knowledge adds nothing the AI review lacks, and
                                a purpose cannot lower a command's intrinsic risk.
  --detach                      Submit the command and return immediately without
                                waiting for completion. Prints the job ID to stdout.
                                Use 'alpacon exec logs JOB_ID' to retrieve the result;
                                its help lists what it prints before the command ends.
                                Inside an agent-requester work session, the server
                                may hold a command for about a minute while it
                                waits for you to state its purpose. Without a
                                purpose, Alpacon reviews the command again. The
                                command runs, waits for a human approver (who is
                                notified then), or is refused. Pass --purpose to
                                skip the hold, or read the result with 'exec
                                logs'; do not resubmit.
  --wait                        Wait for approval in the Alpacon console (web), up to
                                5m by default. Stream a held command once it starts,
                                or retry a denied sudo command after approval.
  --wait-approval DURATION      Like --wait with a custom wait timeout (e.g. 30m;
                                default 5m). Implies --wait.

A command allowed by a standing file-execution grant is marked in the result.

Exit code 3 indicates a WorkSession gate denial; run with --output json to
parse a machine-readable diagnostic on stderr.
Exit code 4 indicates pending human approval, or an approved command that has
not started yet. A held command runs after approval and any required
WorkSession resume. Wait for it with 'alpacon exec logs --wait JOB_ID'; running
it again would submit it a second time. It never runs in a WorkSession that has
ended: --wait then stops at once, and 'alpacon exec logs JOB_ID' reads its
state. A sudo command denied pending approval must be run again once approved.
Pass --wait on the first run to wait for approval. With --output json, pending
approval emits {"status":"pending_approval", ...} on stdout.
Exit code 7 indicates the verification gate held the command and is asking what
it is for. Nobody has been notified and no approval request exists: answer with
'alpacon exec purpose JOB_ID "..."' within about a minute, or pass --purpose up
front to skip the question. --wait does not apply—only you can answer the
purpose request. An approver may still need to review the command. --output json
emits {"status":"purpose_required", ...} on stdout, carrying the command id and
what makes a purpose useful.
Exit code 10 means the CLI stopped waiting while the command was still running.
Do not run it again. Follow it with 'alpacon exec logs --wait JOB_ID'.
With --output json, check error_code on the last line of stderr. A wait that
ends first reports command_still_running with context.command_id and a
follow-up command in next_actions. Stdout keeps the remote output received
so far. A remote command that exits 10 itself reports remote_command_failed.
Exit code 11 indicates the server held the command, unsubmitted, because it is
a step of the work session's execution plan and the previous step's command has
not finished. exec reads that command for up to 60 seconds and reports its
state, then exits 11 whether it finished (its status and exit code are shown),
ended without running or is still running when the 60 seconds end. It stops
reading at once when that command is waiting for its purpose, so that you can
answer with 'alpacon exec purpose' in time, or for a person's approval. With
--detach it reads nothing and names only the command's ID. The held command is
never sent again: send it once more when the previous step succeeded and it is
still the next step, without --upload and --overwrite if --upload already wrote
the script. If the previous step failed or never ran, tell the user instead.
With --output json,
{"status":"plan_step_waiting", ...} on stdout carries that command's state under
previous_command (id, status, finished, success, exit_code; no status with
--detach). A remote command that exits 11 itself has already run and reports
remote_command_failed, so do not send it again on the exit code alone. If the
previous command cannot be read, the hold is reported as an error with exit
code 1 and the 'alpacon exec logs' command that reads it.
The server rejects a command whose command line contains a credential—a
-p/--password flag, a KEY=VALUE secret such as PGPASSWORD=..., or a
user:pass@host connection string—before it runs, with exit code 1. Pass the
secret with --env="KEY" instead. A --file script that contains a credential is
refused the same way; take the secret out of the script and have the script
read it on the host at run time. --output json emits an error envelope on
stderr with error_code command_inline_credential.
A command with a script body on its command line—a heredoc, a multi-line -c or -e
body, or a decoded payload piped into a shell—can be refused when the
workspace approval policy blocks script bodies, with exit code 6 and the code
use_file_execution. Then save the script to a local file and run it on the
same server as the same account with --upload --file PATH --file-from
LOCAL_PATH, which writes it to PATH and runs it in one step, or with --file
PATH --from-server when the script is already at PATH on the server. Add
--interpreter ABSOLUTE_PATH for a script /bin/bash does not run, such as a perl
-e body.
Browser login and personal API tokens require an active, approved WorkSession
for command execution. Service tokens use endpoint-specific authorization.
This is client guidance; personal-token enforcement depends on the server version.`,
		Example: `  # Simple command execution
  alpacon exec prod-docker docker ps
  alpacon exec root@prod-docker docker ps

  # Use -- to pass flags to the remote command
  alpacon exec root@db-server -- docker exec postgres psql -U myproject -d myproject
  alpacon exec my-server -- grep -r "pattern" /var/log

  # Specify user and group with flags
  alpacon exec -u root prod-docker systemctl status nginx
  alpacon exec -g docker user@server docker images

  # Pass a secret via the shell env; the value stays off the alpacon command line.
  # Read it in rather than typing it inline, so it stays out of shell history too.
  # psql reads PGPASSWORD from the environment, so it never reaches the remote argv.
  printf 'PGPASSWORD: ' && read -rs PGPASSWORD && export PGPASSWORD
  alpacon exec --env="PGPASSWORD" db-server -- psql -h localhost -U app -c 'SELECT 1'

  # Submit a command asynchronously and retrieve the result later
  alpacon exec --detach web-server -- apt-get update
  alpacon exec logs 550e8400-e29b-41d4-a716-446655440000

  # Block up to 30 minutes for a reviewer to approve a sudo command
  alpacon exec --wait-approval 30m root@prod-docker -- systemctl restart nginx

  # State the command's purpose so Alpacon can consider it
  alpacon exec --purpose 'chronyd drifted 40s; the renewed cert reads as future-dated' \
    prod-web -- systemctl restart chronyd

  # Run a script the reviewer can read, verified byte-for-byte on the server.
  # /opt/deploy.sh must exist on prod-web; its content is read from the same path
  # locally unless --file-from names another copy. Script arguments go after --.
  alpacon exec --file /opt/deploy.sh root@prod-web -- --fast
  alpacon exec --file /opt/deploy.sh --file-from ./deploy.sh --interpreter /bin/sh prod-web

  # Run a script that exists only on the server; its content is read from there.
  alpacon exec --file /opt/deploy.sh --from-server root@prod-web -- --fast

  # Write a local script to the server and run it as a verified file, in one step.
  alpacon exec --upload --file /opt/deploy.sh --file-from ./deploy.sh root@prod-web -- --fast

  # Propose that the approval stay reusable for 30 days; the approver decides
  alpacon exec --file /opt/deploy.sh --reuse-days 30 root@prod-web -- --fast`,
		// Cobra would otherwise consume remote command flags (e.g. -U, -d); Run parses flags itself.
		DisableFlagParsing: true,
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			parsed := ParseRemoteExecArgs(ios, args)
			if err := ios.ResolveOutput(parsed.OutputFormat, parsed.OutputGiven); err != nil && !parsed.OutputMissing {
				return utils.NewUsageExitError("%s", err)
			}
			if parsed.ShowHelp {
				return cmd.Help()
			}
			if parsed.Err != "" {
				return ios.NewParseExitError(cmd, "", parsed.Err)
			}

			if parsed.Server == "" {
				_ = cmd.Help()
				return utils.NewUsageExitError("server name is required.")
			}

			if parsed.Command == "" && parsed.File == nil {
				return utils.NewUsageExitError("You must specify a command to execute, or a script with --file.")
			}

			return RemoteExec(ios, newClient, ios.Out, ios.ErrOut, parsed)
		}),
	}
	cmd.AddCommand(newListCommand(newClient, ios), newLogsCommand(newClient, ios), newPurposeCommand(newClient, ios))
	return cmd
}

// RemoteExec is the shared post-parse execution path for exec and websh command mode, returning
// the failure as a utils.ExitError. Requires Server, Command or File, and the parsed --output applied.
func RemoteExec(ios *utils.IOStreams, newClient clientFactory, stdout, stderr io.Writer, parsed RemoteExecArgs) error {
	var uploaded []utils.CreatedStep
	out := utils.TrackOutput(stdout)
	streams := *ios
	streams.Out = out
	err := remoteExec(&streams, newClient, out, stderr, parsed, &uploaded)
	return keepUploadedScript(out.Finish(err), uploaded)
}

// remoteExec is RemoteExec, adding the upload --upload made to uploaded.
func remoteExec(ios *utils.IOStreams, newClient clientFactory, stdout *utils.OutputWriter, stderr io.Writer, parsed RemoteExecArgs, uploaded *[]utils.CreatedStep) error {
	transfersFile := parsed.File != nil && (parsed.File.Upload || parsed.File.FromServer)
	// A detached submission only waits when it downloads a script first.
	if !parsed.Detach || (parsed.File != nil && parsed.File.FromServer) {
		if err := event.ValidateExecTimeout(); err != nil {
			return utils.NewUsageExitError("%s", err)
		}
	}
	// A local script is read before any network call, so a missing or oversized file fails here;
	// a --from-server script is read once the client exists.
	var file *event.FileExecution
	if parsed.File != nil && !parsed.File.FromServer {
		loaded, msg := loadFileExecution(*parsed.File)
		if msg != "" {
			return utils.NewExitError("%s", msg)
		}
		file = &loaded
	}

	authMethod := config.ResolveAuthMethod()

	alpaconClient, err := newClient()
	if err != nil {
		return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
	}

	operation := worksession.Command
	if transfersFile {
		operation = worksession.FileCommand
	}
	selection, err := selectWorkSession(ios, alpaconClient, parsed.WorkSessionID, worksession.Need{
		Operation: operation,
		Server:    parsed.Server,
		Account:   parsed.Username,
		Command:   strings.TrimPrefix(string(parsed.InvokedAs), "alpacon "), // empty for exec itself
	})
	if err != nil {
		return utils.NewExitError("%s", err)
	}

	if file != nil && parsed.File.Upload {
		created, err := uploadFile(ios, stderr, alpaconClient, parsed, *file, selection, authMethod)
		if err != nil {
			return err
		}
		*uploaded = append(*uploaded, created)
		selection.ResumeWith(uploadedRerun)
	}
	if parsed.File != nil && parsed.File.FromServer {
		loaded, err := downloadFile(ios, stderr, alpaconClient, parsed, selection, authMethod)
		if err != nil {
			return err
		}
		file = &loaded
	}

	env := parsed.Env

	if parsed.Detach {
		submit := func() (event.CommandResponse, error) {
			if file != nil {
				return submitFileCommand(alpaconClient, parsed.Server, *file, parsed.Username, parsed.Groupname, selection.ID(), parsed.Purpose)
			}
			return submitCommand(alpaconClient, parsed.Server, parsed.Command, parsed.Username, parsed.Groupname, env, selection.ID(), parsed.Purpose)
		}
		resp, err := submit()
		if err != nil {
			err = utils.HandleCommonErrors(err, parsed.Server, selection.Offer(mfa.ErrorCallbacks(alpaconClient, func() error {
				resp, err = submit()
				return err
			})))
		}
		if err != nil {
			err = uploadedBefore(err, *uploaded)
			if exitErr, ok := errors.AsType[*utils.ExitError](err); ok {
				return exitErr
			}
			if failure := heldPlanStepFailure(ios, alpaconClient, stdout, stderr, err, false); failure != nil {
				return failure
			}
			signalArgs := parsed
			signalArgs.WorkSessionID = selection.ID()
			err = utils.WithSignalFields(err, commandSignalFields(err, signalArgs), alpaconClient)
			utils.SignalRefusal(err)
			if utils.IsOutcomeUnknown(err) { // ahead of every refusal remedy: a redirect hop's refusal says nothing of the command
				return utils.NewExitError("failed to submit command on '%s': %s", parsed.Server, err)
			}
			if file == nil && isLineTooLong(err) {
				return lineTooLongFailure(ios, stderr, err, parsed)
			}
			if failure := selection.WorkSessionExitError(err, utils.OperationCommand, parsed.Server, authMethod); failure != nil {
				return failure
			}
			if failure := submitFailure(ios, stderr, err, parsed, file != nil); failure != nil {
				return failure
			}
			if isCommandInlineCredentialError(err) {
				return commandResultFailure(ios, stderr, err, parsed.InvokedAs)
			}
			return utils.NewExitError("failed to submit command on '%s': %s", parsed.Server, err)
		}
		if ios.IsJSON() {
			data, err := json.Marshal(map[string]string{"job_id": resp.ID})
			if err != nil {
				return utils.NewExitError("failed to marshal JSON: %s", err)
			}
			if err := ios.PrintJSON(data); err != nil {
				return commandOutputFailure(err, resp.ID, "The command was submitted.", nil)
			}
			return nil
		}
		line1, line2 := detachResultLines(resp.ID)
		_, _ = fmt.Fprintln(stdout, line1)
		if stdout.Err() != nil {
			return commandOutputFailure(stdout.Err(), resp.ID, "The command was submitted.", nil)
		}
		_, _ = fmt.Fprintln(stderr, line2)
		return nil
	}

	// Buffer remote output so a pending approval or purpose demand can take its place under --output json.
	var sink io.Writer = stdout
	var buf *bytes.Buffer
	if ios.IsJSON() {
		buf = &bytes.Buffer{}
		sink = buf
	}
	out := &commandIDWriter{Writer: sink, stderr: stderr}

	if file != nil {
		err = RunFileExecWithApprovalWait(ios, alpaconClient, parsed.Server, *file, parsed.Username, parsed.Groupname, selection, parsed.Purpose, parsed.WaitTimeout(), out)
	} else {
		err = RunExecWithApprovalWait(ios, alpaconClient, parsed.Server, parsed.Command, parsed.Username, parsed.Groupname, env, selection, parsed.Purpose, parsed.WaitTimeout(), out)
	}
	err = uploadedBefore(err, *uploaded)
	if parsed.File != nil && parsed.File.Upload && errors.Is(err, errLateSudoApproval) {
		return utils.NewEnvelopeExitErrorWithCode(utils.ExitCodeGeneralError, "command", errLateSudoApproval,
			"%s Re-run the command without --upload and --overwrite to use the script already on the server.", lateSudoApprovalMessage)
	}
	if exitErr, ok := errors.AsType[*utils.ExitError](err); ok {
		if buf != nil && errors.Is(err, errSudoGrantUsed) { // the run's output stands, as for a rejected grant
			_, _ = stdout.Write(buf.Bytes())
		}
		return exitErr
	}
	if utils.IsOutcomeUnknown(err) { // ahead of every refusal remedy, as in the detach lane
		if buf != nil {
			_, _ = stdout.Write(buf.Bytes())
		}
		return utils.NewExitError("%s", err)
	}
	// Nothing ran, so under --output json the report takes stdout in place of the empty buffer.
	if failure := heldPlanStepFailure(ios, alpaconClient, stdout, stderr, err, true); failure != nil {
		return failure
	}
	if file == nil && isLineTooLong(err) {
		return lineTooLongFailure(ios, stderr, err, parsed)
	}
	if pollFailure, ok := errors.AsType[*event.CommandPollError](err); ok { // submitted: a resubmission would run it twice
		then := utils.ExecLogsAction(pollFailure.CommandID, "The submitted command wasn't canceled. Check its status again with a credential that permits you to read the command")
		if failure := utils.WorkSessionReadExitError(err, utils.OperationCommand, authMethod, then); failure != nil {
			return failure
		}
	}
	if failure := selection.WorkSessionExitError(err, utils.OperationCommand, parsed.Server, authMethod); failure != nil {
		return failure
	}
	// A purpose demand has no approval request yet, so it is reported before the pending-approval
	// path, which would name a queue the command is not in.
	if failure := purposeDemandFailure(ios, err); failure != nil {
		return failure
	}
	// Before commandResultFailure, which would treat the pending denial as a plain failure.
	if failure := pendingApprovalFailure(ios, stderr, err, parsed); failure != nil {
		return failure
	}
	// The command never ran, so under --output json nothing reaches stdout: the
	// buffer holds only the server's own wording of the refusal.
	if failure := useFileExecutionFailure(ios, stderr, err, parsed); failure != nil {
		return failure
	}
	if buf != nil {
		_, _ = stdout.Write(buf.Bytes())
	}
	if timeout, ok := errors.AsType[*event.ClientTimeoutError](err); ok && timeout.CommandID != "" {
		if timeout.CommandStatus == "" {
			return clientTimeoutFailure(timeout, utils.ExecLogsAction(timeout.CommandID, "Check whether the command has started; it was not cancelled"))
		}
		return utils.NewCommandRunningExitError(timeout.CommandID, timeout.CommandStatus, timeout)
	}
	if commandFinished(err) {
		if scriptRanToEnd(alpaconClient, err) {
			hintArgs := parsed
			hintArgs.WorkSessionID = selection.ID()
			printScriptHint(stderr, hintArgs) // ahead of any JSON line, which stays last on stderr
		}
		warnOfLaterBlock(ios, stderr, alpaconClient, err)
	}
	if err == nil {
		if stdout.Err() != nil {
			return commandOutputFailure(stdout.Err(), out.id, "The command ran on the server.", out.settledGrant())
		}
		if buf != nil {
			utils.FprintSudoGrantNotice(stderr, out.settledGrant())
		}
	}
	// A file-lane refusal names the server in its guidance, which
	// commandResultFailure does not know; it answers only its own codes.
	if failure := submitFailure(ios, stderr, err, parsed, file != nil); failure != nil {
		return failure
	}
	return commandResultFailure(ios, stderr, err, parsed.InvokedAs)
}

const uploadedRerun = "re-run this command without --upload and --overwrite, since the script is already on the server"

// uploadedBefore records the uploaded script on a submission or run failure before any report prints it,
// and words a fresh-MFA rerun so it does not upload the script again.
func uploadedBefore(err error, uploaded []utils.CreatedStep) error {
	if err == nil || len(uploaded) == 0 {
		return err
	}
	return utils.WithRerun(utils.WithCreatedSteps(err, uploaded...), uploadedRerun)
}

// keepUploadedScript names the script --upload wrote in a later failure's envelope, so a re-run
// knows the script is already on the server.
func keepUploadedScript(err error, uploaded []utils.CreatedStep) error {
	if err == nil || len(uploaded) == 0 {
		return err
	}
	marked := utils.WithCreatedSteps(err, uploaded...)
	if exitErr, ok := errors.AsType[*utils.ExitError](err); ok {
		return exitErr.KeepCreatedSteps(marked)
	}
	return marked
}

func commandOutputFailure(err error, id, outcome string, grant *utils.SudoGrant) error {
	action := utils.ExecLogsAction(id, "Read the command output")
	message := fmt.Sprintf("%s Alpacon %s.", outcome, err)
	return utils.NewFailureExitErrorFunc(utils.ExitCodeGeneralError, func() utils.Failure {
		return utils.Failure{
			Operation: utils.OperationCommand, CommandID: utils.SanitizeTerminalText(id),
			Message: message, NextActions: []utils.NextAction{action}, SudoGrant: grant,
		}
	}, func(w io.Writer, s *utils.IOStreams) {
		_, _ = fmt.Fprintf(w, "%s: %s\n%s\n", s.Red("Error"), utils.SanitizeTerminalText(message), action.PlainText())
	}, err)
}

type commandIDWriter struct {
	id string
	io.Writer
	stderr  io.Writer
	settled *event.EventDetails // the detail the last run finished on
}

var (
	_ event.SubmissionObserver = (*commandIDWriter)(nil)
	_ event.SettlementObserver = (*commandIDWriter)(nil)
)

func (w *commandIDWriter) CommandSubmitted(commandID string) {
	w.id = commandID
	w.settled = nil
	_, _ = fmt.Fprintf(w.stderr, "Command ID: %s\n", utils.SanitizeTerminalText(commandID))
}

func (w *commandIDWriter) CommandSettled(details event.EventDetails) {
	w.settled = &details
}

// settledGrant reads only the server's result, which is in run order: a streamed chunk recovered
// late lands out of order, so an empty result names no category.
func (w *commandIDWriter) settledGrant() *utils.SudoGrant {
	if w.settled == nil {
		return nil
	}
	return sudoGrantReport(w.settled.SudoGrant, w.settled.Result)
}

// submitFailure reports the refusals of a submission whose guidance needs the parsed command line,
// and returns nil for any other error.
func submitFailure(ios *utils.IOStreams, stderr io.Writer, err error, parsed RemoteExecArgs, fileLane bool) error {
	if failure := fileExecFailure(ios, stderr, err, parsed.Server); failure != nil {
		return failure
	}
	if failure := execUserFailure(ios, stderr, err, parsed); failure != nil {
		return failure
	}
	if fileLane {
		return fileExecInlineCredentialFailure(ios, stderr, err, parsed.File != nil && parsed.File.Upload)
	}
	return nil
}

// reRunHint reconstructs the exec invocation (server, command, any -u/-g/--work-session flags and
// --env keys) so the pending-approval message shows what to re-run once the request is approved.
// -- precedes the command so remote flags are never re-parsed as alpacon flags. The server is
// quoted with argvQuote and the -u/-g/--work-session values come quoted from runAsFlags; --env
// keys are not quoted. Command stays executable as is; with --env keys the caveat goes in
// Description, since a consumer replaying Command would otherwise submit without them.
// It names exec even when invoked as websh, which has no --wait.
// On the file lane it repeats only the --file flags the user gave, each quoted with argvQuote since
// they were argv, never a shell line. It drops --upload and --overwrite, because the first run
// already wrote the file and the re-run verifies it in place, and keeps --from-server, since there
// may be no local copy to read.
func reRunHint(parsed RemoteExecArgs) utils.NextAction {
	parts := append([]string{string(ExecInvocation)}, runAsFlags(parsed)...)
	// Env keys only, never values: the rerun re-reads each value from the shell, keeping secrets
	// off stderr and out of the logs.
	keys := make([]string, 0, len(parsed.Env))
	for k := range parsed.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		parts = append(parts, "--env="+k)
	}
	if parsed.File != nil {
		parts = append(parts, "--file "+argvQuote(parsed.File.Path))
		if parsed.File.From != "" {
			parts = append(parts, "--file-from "+argvQuote(parsed.File.From))
		}
		if parsed.File.FromServer {
			parts = append(parts, "--from-server")
		}
		if parsed.File.Interpreter != "" {
			parts = append(parts, "--interpreter "+argvQuote(parsed.File.Interpreter))
		}
		if parsed.File.ReuseDays > 0 {
			parts = append(parts, "--reuse-days "+strconv.Itoa(parsed.File.ReuseDays))
		}
		parts = append(parts, argvQuote(parsed.Server))
		if len(parsed.File.Args) > 0 {
			parts = append(parts, "--")
			for _, a := range parsed.File.Args {
				parts = append(parts, argvQuote(a))
			}
		}
	} else {
		parts = append(parts, argvQuote(parsed.Server), "--", parsed.Command)
	}

	action := utils.NextAction{Command: strings.Join(parts, " ")}
	if len(keys) > 0 {
		action.Description = "--env values are re-read from your shell; export them before re-running"
	}
	return action
}

// heldNote ends a hint that offers a resubmission of a held command. The CLI
// cannot cancel the held command, which runs if approved, so submitting the
// resubmission as well would file a second approval request for the same work.
const heldNote = "; the held command stays queued and runs if approved, so cancel it in the Alpacon console (Commands) before submitting this"

// scriptBodyAction answers the server's script_body_suggestion: the held line
// carries a script body, so the hint is to save that body to a local file and
// run it as a verified file, whose content the reviewer reads. The command is a
// template to fill in, never the held command rewritten. It answers false when
// there is no suggestion or the command was already on the file lane.
func scriptBodyAction(parsed RemoteExecArgs, s *event.ScriptBodySuggestion) (utils.NextAction, bool) {
	if s == nil || parsed.File != nil {
		return utils.NextAction{}, false
	}
	action := uploadScriptAction(runAsFlags(parsed), parsed.Server)
	action.Description = "to have the reviewer read the script body, save it to a local file and run it as a verified file " +
		"(for code that runs inside a container, put the container command and the program in that one script; see 'alpacon exec --help'), " +
		"adding --overwrite to replace a file already at that path and " + interpreterNote
	if len(parsed.Env) > 0 {
		action.Description += ". --env doesn't work with verified file execution, so the script must read the values on the host"
	}
	action.Description += heldNote
	return action, true
}

// fileSuggestionAction renders the server's file_execution_suggestion for a
// held command line as the --file --from-server command that submits the same
// script on the verified file lane, keeping the account, group and work
// session of the original. A suggestion whose interpreter was a bare name
// (interpreter null, interpreter_name set) gets an --interpreter placeholder
// instead, since --file takes only an absolute interpreter and only the target
// knows where that name resolves. It answers false when there is no
// suggestion, when the command was already on the file lane, when it carried
// --env (the file lane cannot, so the script would run without them), or when
// the suggestion names a path or interpreter --file would refuse or holds a
// control character argvQuote would print as is.
func fileSuggestionAction(parsed RemoteExecArgs, s *event.FileExecutionSuggestion) (utils.NextAction, bool) {
	if s == nil || parsed.File != nil || len(parsed.Env) > 0 || !strings.HasPrefix(s.Path, "/") {
		return utils.NextAction{}, false
	}
	if slices.ContainsFunc(append([]string{s.Path, s.Interpreter}, s.Args...), hasControlChar) {
		return utils.NextAction{}, false
	}
	description := "to run the script as a verified file instead, whose content the reviewer reads and whose approval an unchanged re-run can reuse" + heldNote
	interpreter := s.Interpreter
	switch {
	case interpreter == DefaultInterpreter:
		interpreter = ""
	case interpreter != "":
		if !strings.HasPrefix(interpreter, "/") {
			return utils.NextAction{}, false
		}
	case isInterpreterName(s.InterpreterName):
		interpreter = "<absolute-path-of-" + s.InterpreterName + ">"
		description = fmt.Sprintf("to run the script as a verified file instead, replace %s with the absolute path of %s on the server, which 'command -v %s' prints there"+heldNote,
			interpreter, s.InterpreterName, s.InterpreterName)
	default:
		return utils.NextAction{}, false
	}
	suggested := RemoteExecArgs{
		Username:      parsed.Username,
		Groupname:     parsed.Groupname,
		WorkSessionID: parsed.WorkSessionID,
		Server:        parsed.Server,
		File: &FileExecArgs{
			Path:        s.Path,
			Interpreter: interpreter,
			Args:        s.Args,
			FromServer:  true,
		},
	}
	return utils.NextAction{
		Command:     reRunHint(suggested).Command,
		Description: description,
	}, true
}

// hasControlChar reports whether s holds a C0 or C1 control character.
func hasControlChar(s string) bool {
	return strings.ContainsFunc(s, unicode.IsControl)
}

// isInterpreterName reports whether name is a bare command name safe to print
// in a placeholder and a 'command -v' hint: no path separator, no quoting.
func isInterpreterName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	for _, r := range name {
		if r == '/' || !isArgvSafe(r) {
			return false
		}
	}
	return true
}
