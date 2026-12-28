package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/alpacax/alpacon-cli/api/approval"
	"github.com/alpacax/alpacon-cli/api/event"
	apiworksession "github.com/alpacax/alpacon-cli/api/worksession"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/config"
	"github.com/alpacax/alpacon-cli/pkg/localsignal"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newLogsCommand(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	var wait bool
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "logs JOB_ID",
		Short: "Fetch the result of a submitted command",
		Long: `Fetch the result of a submitted command. JOB_ID is the ID that 'alpacon exec'
prints on stderr as "Command ID: <id>" in either output format. --detach prints it
on stdout instead, as "Job submitted: <id>" or as the job_id field, a
purpose_required object carries it as command_id, and 'alpacon exec ls' lists
every command's ID.

If the command is still running, a single check prints its status and exits 0.
With --wait, --timeout sets the initial wait for dispatch, verification or
approval, which rate limiting can extend. Once the command is delivered,
ALPACON_EXEC_TIMEOUT gives this check one window to wait for the result
(default 30m). It never stops the remote command. Use a positive duration
such as 45m or 1h. Zero or a negative duration exits 2 before the first
--wait request. If the CLI cannot parse the duration, it warns and uses 30m.
If the wait ends while the command is still running, the CLI exits 10.
Do not run the command again. Use 'alpacon exec logs --wait JOB_ID' to follow it.
With --output json, check error_code on the last line of stderr. A wait that
ends first reports command_still_running with context.command_id and a
follow-up command in next_actions. A remote command that exits 10 itself
reports remote_command_failed.
If the server refuses the command before delivery, the CLI exits 6.
If the WorkSession gate refuses a status read, the CLI
exits 3 and leaves the job in place. The CLI exits 4 when the initial wait
ends before delivery or when a held command's work session has ended.
Without --wait, an approved command that has yet to start also exits 4.

A finished command's output goes to stdout as raw text, under --output json
too. Without --wait, a single check under --output json prints a
{"status":"running", ...} object with command_id on stdout and exits 0
while the command runs. A hold prints {"status":"pending_approval", ...} with exit 4 or
{"status":"purpose_required", ...} with exit 7. So exit 0 with a running
object means not finished, and exit 0 with anything else, an empty stdout
included, is the finished command's output—unless that output is itself such
an object. A failed command with a remote exit status exits with it. A command
that ends in error, is cancelled or reports no exit status exits 1.
Either way stderr ends with an error envelope, which carries remote_exit_code
whenever the server reported an exit status. If a person can resolve a sudo denial,
the error envelope also includes sudo_denial.category, and sudo_grant_status,
sudo_grant_reason (why a rejected or expired grant ended) and held as the
command detail sends them, null included; all are left out when no denial
filed an approval and sudo_grant_status and held are null or missing. A command that exits 0
after such a denial ends stderr with one {"ok":true, ...} line carrying the
same keys.`,
		Example: `  alpacon exec logs 550e8400-e29b-41d4-a716-446655440000
  alpacon exec logs --wait --timeout 30m 550e8400-e29b-41d4-a716-446655440000`,
		Args: cobra.ExactArgs(1),
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			jobID := args[0]
			stdout, stderr := utils.TrackOutput(ios.Out), ios.ErrOut

			if !utils.IsUUID(jobID) {
				return utils.NewUsageExitError("invalid JOB_ID %q: must be a UUID (e.g. 550e8400-e29b-41d4-a716-446655440000)", jobID)
			}
			if cmd.Flags().Changed("timeout") && !wait {
				return utils.NewUsageExitError("--timeout applies only with --wait")
			}
			if timeout <= 0 {
				return utils.NewUsageExitError("--timeout must be a positive duration, got %s", timeout)
			}
			if wait {
				if err := event.ValidateExecTimeout(); err != nil {
					return utils.NewUsageExitError("%s", err)
				}
			}

			authMethod := config.ResolveAuthMethod()

			alpaconClient, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			resume := utils.ExecLogsAction(jobID, "Check the command's status again with a credential that permits you to read the command")
			if wait {
				resume = utils.ExecLogsWaitAction(jobID, "The command wasn't canceled. Resume waiting with a credential that permits you to read the command")
			}
			readStarted := time.Now()
			readCtx, cancelRead := context.Background(), context.CancelFunc(func() {})
			if wait { // the first read is bounded too, so a server that never answers cannot outlast --timeout
				readCtx, cancelRead = context.WithTimeout(readCtx, timeout)
			}
			details, err := event.GetCommandByIDWithContext(readCtx, alpaconClient, jobID)
			cancelRead()
			if wait && errors.Is(err, context.DeadlineExceeded) {
				return commandPollFailure(ios, stderr, err, &event.CommandPollError{CommandID: jobID, Err: err})
			}
			if err != nil {
				if wsErr := utils.WorkSessionReadExitError(err, utils.OperationCommand, authMethod, resume); wsErr != nil {
					return wsErr
				}
				// Any failed read but a 404, whose ID may be wrong, leaves a submitted command that stays submitted.
				if wait && utils.HTTPStatusCode(err) != http.StatusNotFound {
					return commandPollFailure(ios, stderr, err, &event.CommandPollError{CommandID: jobID, Err: err})
				}
				return utils.NewExitError("failed to fetch command result: %s", err)
			}
			details.Status = details.ExecutionStatus()
			if details.Status == "" {
				return commandPollFailure(ios, stderr, event.ErrNoCommandStatus, &event.CommandPollError{CommandID: jobID, Err: event.ErrNoCommandStatus})
			}
			waitTimedOut, pausedEarlier, bannerShown, pauseSignaled := false, false, false, false
			// The latest read's own marker and session state, before earlier reads' fields are carried into it.
			lastMarker, lastStatus := details.WorkSessionPaused, details.WorkSessionStatus()
			// A read named the session other than paused since the marker last appeared.
			markerStale := details.WorkSessionPaused && lastStatus != "" && lastStatus != apiworksession.StatusPaused
			pendingOf := func(d event.EventDetails) *event.PendingApprovalError {
				pending := pendingFromDetails(d, pausedEarlier)
				pending.PauseEnded = markerStale // the envelope keeps the marker; the guidance drops it
				return pending
			}
			signalPause := func(d event.EventDetails) { // only the latest read's own marker and state decide the banner
				if lastMarker && !pauseSignaled && !markerStale && (lastStatus == apiworksession.StatusPaused || lastStatus == "") {
					utils.EmitLocalSignal(localsignal.Paused, localsignal.Fields{Session: d.WorkSessionID(), ConsoleURL: d.ConsoleURL, Held: true, Unconfirmed: lastStatus == ""}, alpaconClient)
					pauseSignaled = true
				}
			}
			hintShown := ""
			noteHint := func(d event.EventDetails) { // each hint is shown once
				if hint := d.WaitHint(); hint != "" && hint != hintShown {
					ios.Hint(hint)
					hintShown = hint
				}
			}
			held := (event.IsAwaitingApprovalStatus(details.Status) || event.IsApprovedHandoff(details)) && !apiworksession.IsEndedStatus(details.WorkSessionStatus())
			if wait && (held || (event.IsRunningStatus(details.Status) && !event.IsApprovedHandoff(details))) { // an approval cannot run it in an ended session
				lateResultShown := false
				noticeLateResult := func(d event.EventDetails) bool {
					if lateResultShown || !d.AwaitingLateResult() {
						return false
					}
					lateResultShown = true
					ios.Progress("The command is still running. Waiting for its result...")
					return true
				}
				known, sawHold := details, false
				sawDelivery := event.IsRunningStatus(details.Status) && !event.IsUndispatchedStatus(details.Status)
				awaitsResume := func(d event.EventDetails) bool { // a delivery rolled back into a paused session cannot run until Resume
					status := d.WorkSessionStatus()
					rolledBack := event.IsUndispatchedStatus(d.Status) || (d.Status == "error" && event.IsHeldStatus(d))
					if status == apiworksession.StatusPaused { // nothing undispatched leaves a paused session
						return rolledBack || d.Status == "verifying"
					}
					return sawDelivery && rolledBack && status == "" && (d.WorkSessionPaused || pausedEarlier)
				}
				if event.IsAwaitingApprovalStatus(details.Status) {
					emitApprovalPending(details, alpaconClient)
					bannerShown = true
					noteHint(details)
				}
				if event.IsAwaitingApprovalStatus(details.Status) || event.IsApprovedHandoff(details) || awaitsResume(details) {
					signalPause(details)
				}
				definiteShown, conditionalShown := false, false // each kind of Resume guidance is shown once
				noteResume := func(d event.EventDetails) bool {
					switch {
					case definiteShown || logsWaitResumeGuidance(d, pausedEarlier) == "",
						!event.IsApprovedHandoff(d) && !event.IsAwaitingApprovalStatus(d.Status) && !awaitsResume(d): // only these lines carry it
						return false
					case d.WorkSessionStatus() == apiworksession.StatusPaused:
						definiteShown = true
					case conditionalShown:
						return false
					default:
						conditionalShown = true
					}
					return true
				}
				shown, approvedShown, runShown := noteResume(details), event.IsApprovedHandoff(details), sawDelivery
				if !noticeLateResult(details) {
					ios.Progress("%s", logsWaitMessage(details, !shown, pausedEarlier))
				}
				waited, ran, werr := event.WaitCommand(alpaconClient, jobID, details, readStarted, timeout, // the first read counts against both deadlines
					apiworksession.IsEndedStatus, func(d event.EventDetails, readHeld bool) {
						newMarker := d.WorkSessionPaused && !known.WorkSessionPaused // known keeps a marker a read omitted
						lastMarker, lastStatus = d.WorkSessionPaused, d.WorkSessionStatus()
						switch {
						case lastStatus != "" && lastStatus != apiworksession.StatusPaused: // the pause announced so far is over
							pauseSignaled, definiteShown, conditionalShown, markerStale = false, false, false, true
						case newMarker: // a repeated marker names the pause that ended, not a later one
							markerStale = false
						}
						pausedEarlier = keepKnownSessionFields(&d, known, pausedEarlier) // each read carries forward what the reads before it knew
						known, sawHold = d, sawHold || readHeld
						sawDelivery = sawDelivery || (event.IsRunningStatus(d.Status) && !event.IsUndispatchedStatus(d.Status))
						guide := d // the Resume guidance ignores a marker whose pause a later read saw end
						guide.WorkSessionPaused = guide.WorkSessionPaused && !markerStale
						if awaitsResume(d) { // a delivery its own pausing hold rolled back
							signalPause(d)
						}
						if !readHeld {
							if noticeLateResult(d) {
								runShown = true
							}
							if !runShown && event.IsRunningStatus(d.Status) && !event.IsUndispatchedStatus(d.Status) {
								runShown = true
								ios.Progress("%s", logsWaitMessage(d, true, pausedEarlier))
							}
							if noteResume(guide) { // a pause first read while the command waits for dispatch
								ios.Progress("%s", logsWaitMessage(guide, false, pausedEarlier))
							}
							return
						}
						showBanner := !bannerShown && event.IsAwaitingApprovalStatus(d.Status) && !apiworksession.IsEndedStatus(d.WorkSessionStatus())
						if showBanner {
							emitApprovalPending(d, alpaconClient) // the caller can act on the hold while the wait goes on
							bannerShown = true
						}
						noteHint(d)
						if event.IsAwaitingApprovalStatus(d.Status) || event.IsApprovedHandoff(d) {
							signalPause(d)
						}
						approvedNow := !approvedShown && event.IsApprovedHandoff(d) && !apiworksession.IsEndedStatus(d.WorkSessionStatus()) // say once that the approval came
						approvedShown = approvedShown || approvedNow
						if showResume := noteResume(guide); showBanner || showResume || approvedNow {
							ios.Progress("%s", logsWaitMessage(guide, !showResume, pausedEarlier))
						}
					})
				details, held = waited, (held || sawHold) && !ran // a run read after the last hold ends it
				pausedEarlier = keepKnownSessionFields(&details, known, pausedEarlier)
				clientTimeout, timedOut := errors.AsType[*event.ClientTimeoutError](werr)
				waitTimedOut = timedOut
				if waitTimedOut && !clientTimeout.DuringRun() && event.IsUndispatchedStatus(details.Status) { // a rolled-back delivery spent the run deadline
					if event.IsApprovedHandoff(details) {
						return approvedNotStarted(ios, jobID, pendingOf(details), false)
					}
					state := "had not been dispatched"
					if details.Status == "verifying" {
						state = "was still being verified"
					}
					ios.PrintPendingOutcomeWithError(
						fmt.Sprintf("Command %s %s when --timeout ended; it has not run.", utils.SanitizeTerminalText(jobID), state),
						pendingOf(details), append([]utils.NextAction{queuedJobAction(jobID, details.WorkSessionStatus(), held)},
							resumeActions(pendingOf(details))...)...,
					)
					return utils.NewSilentExitError(utils.ExitCodePendingApproval)
				}
				if waitTimedOut && event.IsRunningStatus(details.Status) && !event.IsUndispatchedStatus(details.Status) {
					return utils.NewCommandRunningExitError(jobID, details.Status, clientTimeout)
				}
				if waitTimedOut && (clientTimeout.DuringRun() || event.IsRunningStatus(details.Status)) {
					then := []utils.NextAction{utils.ExecLogsAction(jobID, "Check the command again, or wait on it with a larger ALPACON_EXEC_TIMEOUT; it was not cancelled")}
					guide := details
					guide.WorkSessionPaused = guide.WorkSessionPaused && !markerStale
					if event.IsApprovedHandoff(details) || awaitsResume(guide) { // a longer wait alone cannot start it in a paused session
						then = append(then, resumeActions(pendingOf(details))...)
					}
					return clientTimeoutFailure(clientTimeout, then...)
				}
				if werr != nil && !waitTimedOut {
					if pauseSignaled { // the reads already announced this pause
						werr = utils.MarkPauseSignaled(werr)
					}
					if wsErr := utils.WorkSessionReadExitError(werr, utils.OperationCommand, authMethod, resume); wsErr != nil {
						return wsErr
					}
					return commandPollFailure(ios, stderr, werr, &event.CommandPollError{CommandID: jobID, Err: werr})
				}
			}
			switch details.Status {
			case "completed", "success", "failed":
				if details.SudoGrantStatus != nil && *details.SudoGrantStatus == "pending_approval" {
					utils.EmitLocalSignal(localsignal.ApprovalPending, localsignal.Fields{
						Command: true, Argv0: localsignal.Argv0(details.Line), Server: details.Server.Name,
						Account: details.Username, Session: details.WorkSessionID(), ConsoleURL: details.ConsoleURL,
					}, alpaconClient)
				}
			}
			if line := event.StandingGrantLine(details); line != "" {
				_, _ = fmt.Fprintln(stderr, line)
			}

			// A parked command has no approval request, so this precedes the approval hold. This is the
			// detach path's only sight of the demand: SubmitCommand returns before the verdict.
			if event.IsAwaitingPurposeStatus(details.Status) {
				ios.PrintPurposeDemand(
					utils.PurposeDemandLead, jobID, details.PurposeExpiresAt,
				)
				return utils.NewSilentExitError(utils.ExitCodePurposeRequired)
			}

			sessionStatus := details.WorkSessionStatus()
			waitEndedAfterHold := held && (waitTimedOut || apiworksession.IsEndedStatus(sessionStatus))
			if event.IsApprovedHandoff(details) || (waitEndedAfterHold && !event.IsAwaitingApprovalStatus(details.Status) && (event.IsHeldStatus(details) || event.IsUndispatchedStatus(details.Status))) {
				confirmed := event.IsApprovedHandoff(details) && !waitTimedOut && !apiworksession.IsEndedStatus(sessionStatus)
				if !event.IsApprovedHandoff(details) { // the poll found no approval to report
					return notStarted(ios, jobID, pendingOf(details), false, "has not started yet")
				}
				if !wait { // a wait signaled from the reads themselves
					signalPause(details)
				}
				return approvedNotStarted(ios, jobID, pendingOf(details), confirmed)
			}

			// Exit 0 would read as a command that finished with nothing to show.
			if event.IsAwaitingApprovalStatus(details.Status) {
				assignee := details.ApprovalLane == event.ApprovalLaneAssignee
				if !bannerShown && !apiworksession.IsEndedStatus(sessionStatus) { // approval cannot run it in an ended session
					emitApprovalPending(details, alpaconClient)
				}
				if !wait { // a wait signaled from the reads themselves
					signalPause(details)
				}
				var requestID string
				var lookupErr error
				if !apiworksession.IsEndedStatus(sessionStatus) { // an ended session is reported at once
					lookupCtx, cancelLookup := context.WithTimeout(context.Background(), approvalLookupTimeout)
					requestID, lookupErr = approval.FindCommandApprovalRequestIDWithContext(lookupCtx, alpaconClient, jobID)
					cancelLookup()
				}
				if utils.IsAgentBlocked(lookupErr) {
					return utils.NewExitError("failed to read approval request: %s", lookupErr)
				}
				if lookupErr != nil {
					ios.Warning("failed to read approval request: %s", lookupErr)
				}
				message := heldCommandMessage(assignee, requestID, details.Status)
				pending := pendingOf(details)
				message = withSessionResumeGuidance(message, pending)
				cause := utils.WithSignalFields(pending, localsignal.Fields{}, alpaconClient) // the client's console origin
				ios.PrintPendingApprovalAwaitingWithError(message, requestID, cause, heldJobAction(jobID, pending.WorkSessionStatus), utils.NextAction{} /* retry: a re-run would submit it again */)
				if !ios.IsJSON() { // the envelope carries it under server
					noteHint(details)
				}
				return utils.NewSilentExitError(utils.ExitCodePendingApproval)
			}

			// Exit 6 through the envelope, as exec does: a retry is refused again or
			// files another approval request.
			if details.IsRejected() {
				rejected := details.Rejection()
				var refusal error = rejected
				switch current := details.WorkSessionStatus(); { // the envelope keeps the marker either way
				case pauseSignaled, current != "" && current != apiworksession.StatusPaused: // announced, or no longer paused
					refusal = utils.MarkPauseSignaled(rejected)
				case !lastMarker || markerStale || (lastStatus != apiworksession.StatusPaused && lastStatus != ""):
					refusal = utils.MarkTriggerHandled(rejected) // a historical marker; an explicit pause code still signals
				}
				utils.SignalRefusal(utils.WithSignalFields(refusal, localsignal.Fields{Command: true, Argv0: localsignal.Argv0(details.Line), Server: details.Server.Name, Account: details.Username}, alpaconClient))
				// A script-body refusal has file-execution guidance of its own.
				if rejected.WantsFileExecution() {
					accountFlags, accountNote, runnable := logsAccountFlags(details)
					return reportUseFileExecution(ios, stderr, refusal, rejected, details.Server.Name, accountFlags, false, accountNote, runnable)
				}
				rejected.CommandID = "" // the caller already named the job
				return commandRejectionFailure(ios, stderr, refusal, rejected)
			}

			// Fetch output only for statuses whose outcome prints it. A status-only failure prints a
			// line of its own, so a hanging chunk store would only cost the wait, unless a block ended
			// the command midway; a running status prints no output, so the fetch would be wasted.
			var readErr error
			if !event.IsRunningStatus(details.Status) && (!event.IsStatusOnlyFailure(details.Status) || endedByBlock(details)) {
				output, oerr := event.ResolveCommandOutput(alpaconClient, jobID, details.Result)
				if oerr != nil {
					readErr = oerr
				} else {
					details.Result = output
				}
			}

			// The stated purpose goes to stderr ahead of the outcome, keeping stdout the command's
			// output. It is sanitized because text one principal wrote reaches another principal's
			// terminal.
			if details.Purpose != "" {
				_, _ = fmt.Fprintf(stderr, "Stated purpose: %s\n",
					utils.SanitizeTerminalText(details.Purpose))
			}

			if event.IsRunningStatus(details.Status) {
				if err := ios.PrintCommandRunning(jobID, details.Status); err != nil {
					return utils.NewExitError("%s", err)
				}
				return nil
			}

			stdoutLine, stderrLine, exitCode := logsCommandOutcome(ios, details)
			if exitCode == 0 && stderrLine == "" && details.PurposeExpiresAt != nil {
				stderrLine = fmt.Sprintf("command finished (status: %s).\n", utils.SanitizeTerminalText(details.Status))
			}
			// The command's own failure carries the remote exit code this command
			// propagates, so it outranks an unreadable output—the order
			// runCommandFallbackFromID keeps on the polling path.
			if exitCode == 0 && readErr != nil && !utils.IsAgentBlocked(readErr) {
				return utils.NewExitError("failed to read command output: %s", readErr)
			}
			if stdoutLine != "" {
				_, _ = fmt.Fprintln(stdout, stdoutLine)
			}
			warnOfLaterBlock(ios, stderr, alpaconClient, details.StatusError())
			if exitCode == 0 {
				if stdout.Err() != nil {
					return commandOutputFailure(stdout.Err(), jobID, "The command ran on the server.", sudoGrantReport(details.SudoGrant, details.Result))
				}
				_, _ = fmt.Fprint(stderr, stderrLine)
				if ios.IsJSON() {
					utils.FprintSudoGrantNotice(stderr, sudoGrantReport(details.SudoGrant, details.Result))
				}
				return nil
			}
			failure := func() utils.Failure { return logsFailure(details) }
			return stdout.Finish(utils.NewFailureExitErrorFunc(exitCode, failure, func(w io.Writer, _ *utils.IOStreams) {
				_, _ = fmt.Fprint(w, stderrLine)
			}))
		}),
	}
	cmd.Flags().BoolVar(&wait, "wait", false, "Block while the command waits to be dispatched, verified or approved, and while it runs, then report its result")
	cmd.Flags().DurationVar(&timeout, "timeout", utils.DefaultApprovalWaitTimeout, "How long --wait waits on dispatch, verification and an approval hold before exiting 4")
	return cmd
}

// endedByBlock reports whether the command ended because its AI agent was blocked. It keeps the output it had by then.
func endedByBlock(details event.EventDetails) bool {
	return details.ErrorPhase != nil && event.BlockTermination(*details.ErrorPhase, details.DenialCode.Value) != ""
}

func logsWaitMessage(details event.EventDetails, resumeShown, pausedEarlier bool) string {
	resume := ""
	if !resumeShown {
		resume = logsWaitResumeGuidance(details, pausedEarlier)
	}
	if event.IsApprovedHandoff(details) {
		return "Waiting for the approved command to start" + resume + "..."
	}
	if details.Status == "verifying" {
		return "Waiting for the command to be verified" + resume + "..."
	}
	if event.IsUndispatchedStatus(details.Status) || details.Status == "error" { // an unapproved handoff here is a rolled-back delivery
		return "Waiting for the command to be dispatched" + resume + "..."
	}
	if event.IsRunningStatus(details.Status) {
		return "Waiting for the command to finish..."
	}
	action := "approval"
	if details.ApprovalLane == event.ApprovalLaneAssignee {
		action = "the assignee's confirmation"
	}
	return fmt.Sprintf("Waiting for %s in the Alpacon web console%s...", action, resume)
}

func logsWaitResumeGuidance(details event.EventDetails, pausedEarlier bool) string {
	switch details.WorkSessionStatus() {
	case apiworksession.StatusPaused:
		return "; an authorized person must also select Resume for the paused Work Session"
	case "":
		if details.WorkSessionPaused || pausedEarlier { // an earlier read's pause, when this one names no session
			return "; if the work session is still paused, an authorized person must also select Resume"
		}
	}
	return ""
}

// logsFailure is the --output json report of a failed command, its sudo approval state included.
func logsFailure(details event.EventDetails) utils.Failure {
	failure := logsFailureOutcome(details)
	failure.SudoGrant = sudoGrantReport(details.SudoGrant, details.Result)
	switch approvalOutcomeOf(details.SudoGrantStatus) {
	case outcomeRejected, outcomeExpired, outcomeUsed: // no reviewer can approve this request anymore
		failure.NextActions = slices.DeleteFunc(failure.NextActions, isPendingApprovalAdvice)
	}
	return failure
}

// logsFailureOutcome matches logsCommandOutcome's branches.
func logsFailureOutcome(details event.EventDetails) utils.Failure {
	var phase string
	if details.ErrorPhase != nil {
		phase = *details.ErrorPhase
	}
	switch {
	case event.IsStatusOnlyFailure(details.Status):
		return remoteFailure(details.ExitCode, phase, details.DenialCode.Value, details.Result, details.Status)
	case details.Success != nil || details.Failed():
		return remoteFailure(details.ExitCode, phase, details.DenialCode.Value, details.Result, "" /* status */)
	}
	return utils.Failure{
		ErrorCode:      utils.ErrorCodeCLI,
		Message:        "the command ended with unrecognised status " + utils.SanitizeTerminalText(details.Status),
		Operation:      "command",
		RemoteExitCode: details.ExitCode,
	}
}

func emitApprovalPending(details event.EventDetails, ac *client.AlpaconClient) {
	fields := localsignal.Fields{Command: true, Argv0: localsignal.Argv0(details.Line), Server: details.Server.Name, Account: details.Username,
		ConsoleURL: details.ConsoleURL, Assignee: details.ApprovalLane == event.ApprovalLaneAssignee, Session: details.WorkSessionID()}
	utils.EmitLocalSignal(localsignal.ApprovalPending, fields, ac)
}

// approvalLookupTimeout bounds the optional read of a held command's approval request.
var approvalLookupTimeout = time.Second // a variable so a test can shorten it

// keepKnownSessionFields fills the session, console and lane fields a later read left out from an earlier one.
// It preserves a known ended status and reports whether an earlier pause may still apply.
func keepKnownSessionFields(latest *event.EventDetails, known event.EventDetails, knownPausedEarlier bool) (pausedEarlier bool) {
	latest.WorkSessionPaused = latest.WorkSessionPaused || known.WorkSessionPaused
	if latest.ApprovalLane == "" {
		latest.ApprovalLane = known.ApprovalLane
	}
	if latest.WorkSessionID() == "" {
		latest.FlatWorkSessionID = known.WorkSessionID()
	}
	if latest.ConsoleURL == "" {
		latest.ConsoleURL = known.ConsoleURL
	}
	knownStatus := known.WorkSessionStatus()
	if latest.WorkSessionStatus() == "" && apiworksession.IsEndedStatus(knownStatus) { // an ended session never becomes active again
		if latest.WorkSession == nil {
			latest.WorkSession = &event.CommandWorkSession{}
		}
		latest.WorkSession.ID, latest.WorkSession.Status = latest.WorkSessionID(), knownStatus
	}
	return latest.WorkSessionStatus() == "" && (knownStatus == apiworksession.StatusPaused || (knownStatus == "" && knownPausedEarlier))
}

// pendingFromDetails carries the command's work session and console fields into a pending envelope.
func pendingFromDetails(details event.EventDetails, pausedEarlier bool) *event.PendingApprovalError {
	return &event.PendingApprovalError{
		SessionPausedEarlier: pausedEarlier && details.WorkSessionStatus() == "",
		WorkSessionPaused:    details.WorkSessionPaused,
		WorkSessionID:        details.WorkSessionID(),
		WorkSessionStatus:    details.WorkSessionStatus(),
		ConsoleURL:           details.ConsoleURL,
		ApprovalLane:         details.ApprovalLane,
		Hint:                 details.WaitHint(),
	}
}

// heldCommandMessage words a held command for exec logs: the session assignee's
// own confirmation on the assignee lane, an approver's decision on any other.
func heldCommandMessage(assignee bool, requestID, status string) string {
	request := ""
	if requestID != "" {
		request = fmt.Sprintf(" (approval request: %s)", utils.SanitizeTerminalText(requestID))
	}
	if assignee {
		return fmt.Sprintf("Confirmation required—this command is awaiting the work session assignee's own confirmation, not an approver's%s, in the Alpacon web console; status %s. It runs automatically once confirmed.", request, status)
	}
	return fmt.Sprintf("Approval required—this command is awaiting human approval%s in the Alpacon web console; status %s. It runs automatically once approved.", request, status)
}

// queuedJobAction names the wait for a command that has not run, held or not yet dispatched.
func queuedJobAction(jobID, sessionStatus string, held bool) utils.NextAction {
	if held || apiworksession.IsEndedStatus(sessionStatus) {
		return heldJobAction(jobID, sessionStatus)
	}
	return utils.ExecLogsWaitAction(jobID, "Wait for the command to be dispatched; running the command again would submit it a second time")
}

// logsAccountFlags repeats the refused run's -u, -g and --work-session flags from the command detail, with a
// placeholder and a note for a value it cannot give as a word; runnable is false for a session ID it cannot give.
func logsAccountFlags(details event.EventDetails) (flags []string, note string, runnable bool) {
	runnable = true
	flags = runAsFlags(RemoteExecArgs{Username: details.Username, Groupname: details.Groupname})
	if details.WorkSessionID() != "" { // an earlier read's session counts when this one names none
		// ShellWord, not argvQuote, which is POSIX-only.
		quoted, ok := utils.ShellWord(details.WorkSessionID())
		if !ok {
			quoted, runnable = "WORK_SESSION", false
			note = "replace WORK_SESSION with the work session's ID, which the command details show but the CLI can't safely quote across all supported shells"
		}
		flags = append(flags, "--work-session "+quoted)
	}
	if details.Username != "" {
		return flags, note, runnable
	}
	// Bare words, not <account>: a shell reads angle brackets as redirections.
	placeholders := []string{"-u ACCOUNT"}
	sessionNote := note
	note = "the command detail does not name the account the command ran as, so replace ACCOUNT with that account"
	if details.Groupname == "" {
		placeholders = append(placeholders, "-g GROUP")
		note += " and GROUP with its group, or drop -g if it had none"
	}
	note += ": without -u the command runs as the server's default account"
	if sessionNote != "" {
		note += "; " + sessionNote
	}
	return append(placeholders, flags...), note, runnable
}

// logsCommandOutcome guarantees a non-empty stderrLine ends with \n. Neither the
// awaiting_purpose demand, the awaiting_approval hold, a rejection, nor a running
// command reaches here: the caller answers all four on their own contracts first.
func logsCommandOutcome(ios *utils.IOStreams, details event.EventDetails) (stdoutLine, stderrLine string, exitCode int) {
	// These lines are written raw, outside the Cli* helpers. A Status that reached a branch equals
	// the literal it was compared against and needs no strip; an unknown phase and the
	// unrecognized-status fallback carry the server's own text and do.
	blocked := ""
	if details.ErrorPhase != nil {
		blocked = blockTerminationLine(ios, *details.ErrorPhase, details.DenialCode.Value)
	}
	if event.IsStatusOnlyFailure(details.Status) {
		if blocked != "" {
			return details.Result, blocked, 1
		}
		if details.ErrorPhase != nil && *details.ErrorPhase != "" {
			phase, desc := sanitizedPhaseParts(*details.ErrorPhase)
			stderrLine = fmt.Sprintf("%s: [%s] %s (status=%s)\n",
				ios.Red("Error"), phase, desc, details.Status) +
				phaseHintLine(*details.ErrorPhase)
		} else {
			stderrLine = fmt.Sprintf("%s: command failed with status: %s\n",
				ios.Red("Error"), details.Status)
		}
		return "", stderrLine, 1
	}

	if details.Failed() {
		exitCode = 1
		if details.ExitCode != nil {
			exitCode = utils.ProcessExitCode(*details.ExitCode)
		}
		if blocked != "" {
			stderrLine = blocked
		} else if details.ErrorPhase != nil && *details.ErrorPhase != "" {
			phase, desc := sanitizedPhaseParts(*details.ErrorPhase)
			stderrLine = fmt.Sprintf("%s: [%s] %s\n", ios.Red("Error"), phase, desc) +
				phaseHintLine(*details.ErrorPhase)
		}
		return details.Result, stderrLine, exitCode
	}

	if details.Success != nil {
		return details.Result, "", 0
	}

	// A nil Success on a known-success status means Alpamon reported no failure: it sends
	// success=(exitCode==0).
	if details.Status == "completed" || details.Status == "success" {
		return details.Result, "", 0
	}

	stderrLine = fmt.Sprintf("%s: command ended with unrecognised status: %s\n",
		ios.Red("Error"), utils.SanitizeTerminalText(details.Status))
	return details.Result, stderrLine, 1
}
