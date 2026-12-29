package exec

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/alpacax/alpacon-cli/api/event"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/utils"
)

const (
	// planStepWaitTimeout bounds how long exec reads the previous plan step's command after a
	// held answer; no read, and no wait between reads, goes past it.
	planStepWaitTimeout = 60 * time.Second
	// planStepPollTick is the base gap between those reads, widened as the wait ages.
	planStepPollTick = time.Second
)

// heldPlanStep is the --output json object for a command held behind the previous step of its
// execution plan, printed on stdout in place of output.
type heldPlanStep struct {
	OK              bool               `json:"ok"`
	Status          string             `json:"status"`
	ExitCode        int                `json:"exit_code"`
	Message         string             `json:"message"`
	Decision        string             `json:"decision,omitempty"`
	ReasonClass     string             `json:"reason_class"`
	PreviousCommand previousStepState  `json:"previous_command"`
	NextActions     []utils.NextAction `json:"next_actions"`
}

// previousStepState is the previous plan step's command as its last read found it. Success and
// ExitCode stay null until the server reports them, and Status is left out when no read was made.
type previousStepState struct {
	ID       string `json:"id"`
	Status   string `json:"status,omitempty"`
	Finished bool   `json:"finished"`
	Success  *bool  `json:"success"`
	ExitCode *int   `json:"exit_code"`
}

// heldPlanStepFailure answers the server holding a command because the previous step of its
// work session's execution plan has not finished. Nothing was submitted, and nothing is sent
// again: it reads the previous step's command for up to planStepWaitTimeout, reports the state
// it reached, and exits ExitCodePlanStepWaiting whatever that is. It returns nil when err is not
// that answer, or when the previous step's command cannot be read, which leaves err to the refusal
// it is. A read refused because the AI agent was blocked is the final error instead.
//
// Without wait, for a detached submission, it reads nothing and reports only that the previous
// step has not finished.
func heldPlanStepFailure(ios *utils.IOStreams, ac *client.AlpaconClient, stdout, stderr io.Writer, err error, wait bool) error {
	held, ok := utils.HeldStepWait(err)
	if !ok {
		return nil
	}
	if !wait {
		message := fmt.Sprintf("The previous plan step (command %s) has not finished, so this command was not submitted. Check it with 'alpacon exec logs %s' before sending this command again.",
			held.CommandID, held.CommandID)
		return reportHeldPlanStep(ios, stdout, stderr, err, held, message, previousStepState{ID: held.CommandID})
	}
	if !ios.IsJSON() {
		_, _ = fmt.Fprintf(stderr, "Held: the previous plan step (command %s) has not finished, so this command was not submitted. Waiting up to %ds for it...\n",
			held.CommandID, int(planStepWaitTimeout/time.Second))
	}
	previous, readErr := waitForPreviousStep(ac, held.CommandID)
	if utils.IsAgentBlocked(readErr) {
		return utils.NewExitError("%s", utils.WithCreatedSteps(readErr, utils.CreatedSteps(err)...))
	}
	if readErr != nil {
		ios.Warning("could not read the previous plan step's command: %s", readErr)
		return nil
	}

	details, finished := previous.details, previous.finished
	status := utils.SanitizeTerminalText(details.Status)
	outcome := "status: " + status
	if details.ExitCode != nil {
		outcome += fmt.Sprintf(", exit code %d", *details.ExitCode)
	}
	const (
		tellTheUser     = "so this command cannot follow it. Tell the user, and do not send this command again unless they ask."
		sendIfSucceeded = "Send this command again only if that step succeeded and this is still the next step. If it failed or never ran, tell the user instead."
	)
	var message string
	var actions []utils.NextAction
	switch {
	case neverRan(details):
		message = fmt.Sprintf("The previous plan step ended without running (status: %s), %s", status, tellTheUser)
	case finished && failed(details):
		message = fmt.Sprintf("The previous plan step finished but failed (%s), %s", outcome, tellTheUser)
	case finished && details.Success != nil:
		message = fmt.Sprintf("The previous plan step finished (%s). Send this command again if it is still the next step.", outcome)
	case finished:
		message = fmt.Sprintf("The previous plan step ended, but the server did not say whether it succeeded (%s). Check it with 'alpacon exec logs %s'. %s",
			outcome, held.CommandID, sendIfSucceeded)
	case event.IsAwaitingPurposeStatus(details.Status):
		message = fmt.Sprintf("The previous plan step is waiting for its purpose. Answer with 'alpacon exec purpose %s \"...\"' within about a minute, then check the result with 'alpacon exec logs %s'. %s",
			held.CommandID, held.CommandID, sendIfSucceeded)
		actions = append(actions, utils.ExecPurposeAction(held.CommandID, "answer what the previous plan step's command is for"))
	case event.IsAwaitingApprovalStatus(details.Status):
		message = fmt.Sprintf("The previous plan step is waiting for a person to approve it. Tell the user, then check the result with 'alpacon exec logs %s'. %s",
			held.CommandID, sendIfSucceeded)
	case previous.cutShort > 0:
		message = fmt.Sprintf("The previous plan step had not finished when the wait ended early, after %ds, because reading it kept failing or the server asked to slow down (status: %s). Check it with 'alpacon exec logs %s' before sending this command again.",
			int(previous.cutShort/time.Second), status, held.CommandID)
	default:
		message = fmt.Sprintf("The previous plan step has not finished within %ds (status: %s). Check it with 'alpacon exec logs %s' before sending this command again.",
			int(planStepWaitTimeout/time.Second), status, held.CommandID)
	}
	return reportHeldPlanStep(ios, stdout, stderr, err, held, message, previousStepState{
		ID:       held.CommandID,
		Status:   status,
		Finished: finished,
		Success:  details.Success,
		ExitCode: details.ExitCode,
	}, actions...)
}

// reportHeldPlanStep prints the held step, the actions ahead of the one that reads the previous
// step's command, and returns the exit for it.
func reportHeldPlanStep(ios *utils.IOStreams, stdout, stderr io.Writer, err error, held utils.HeldStep, message string, previous previousStepState, actions ...utils.NextAction) error {
	if len(utils.CreatedSteps(err)) > 0 {
		message += " The script is already on the server, so leave out --upload and --overwrite when you send it again."
	}
	if ios.IsJSON() {
		report := heldPlanStep{
			Status:          utils.PlanStepWaitingStatus,
			ExitCode:        utils.ExitCodePlanStepWaiting,
			Message:         message,
			Decision:        held.Decision,
			ReasonClass:     held.ReasonClass,
			PreviousCommand: previous,
			NextActions:     append(actions, utils.ExecLogsAction(held.CommandID, "read the previous plan step's command")),
		}
		if printErr := utils.PrintJSONValue(stdout, report); printErr != nil {
			return utils.NewExitError("failed to print the held plan step: %s", printErr)
		}
	} else {
		_, _ = fmt.Fprintln(stderr, message)
	}
	return utils.NewSilentExitError(utils.ExitCodePlanStepWaiting)
}

// previousStepOpen reports whether the previous plan step's command may still run or finish. That
// covers one queued or running, one whose late result the server still accepts, one held for its
// purpose or for approval, and one on its way to the agent after an approval. An empty status says
// nothing either way, so it reads as open too.
func previousStepOpen(details event.EventDetails) bool {
	status := details.ExecutionStatus()
	return status == "" || event.IsRunningStatus(status) || event.IsAwaitingPurposeStatus(status) || event.IsHeldStatus(details)
}

// neverRan leaves out a command terminated while it ran, which can also read as cancelled.
func neverRan(details event.EventDetails) bool {
	terminated := details.ErrorPhase != nil && *details.ErrorPhase == "terminated"
	return details.IsRejected() || (details.Status == "cancelled" && !terminated)
}

func failed(details event.EventDetails) bool {
	return details.Failed() || event.IsStatusOnlyFailure(details.Status)
}

// previousStepRead is the last successful read of the previous plan step's command. finished
// means it ran and ended. cutShort is how long the wait lasted when failed reads ended it before
// the window did, and zero otherwise.
type previousStepRead struct {
	details  event.EventDetails
	finished bool
	cutShort time.Duration
}

// waitForPreviousStep reads commandID until it ends, waits for a purpose or an approval, or
// planStepWaitTimeout passes. The first read goes out at once, since the command may have finished
// by the time the held answer arrived. A failed read is retried within the window, a 429 after its
// Retry-After, up to utils.MaxConsecutivePollFailures in a row; a refused read ends the wait. An
// error means no read succeeded, or one failed for good, so there is no state to report.
func waitForPreviousStep(ac *client.AlpaconClient, commandID string) (previousStepRead, error) {
	started := time.Now()
	deadline := started.Add(planStepWaitTimeout)
	var last previousStepRead
	var lastErr error
	read := false
	failures, throttles := 0, 0
	for {
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		details, err := getCommandByID(ctx, ac, commandID)
		cancel()
		var gap time.Duration
		switch {
		case err == nil:
			last, read = previousStepRead{details: details}, true
			failures, throttles = 0, 0
			if !previousStepOpen(details) {
				last.finished = !neverRan(details)
				return last, nil
			}
			// A purpose question stays open for about a minute, and an approval takes a person: the
			// caller can act on either now.
			if event.IsAwaitingPurposeStatus(details.Status) || event.IsAwaitingApprovalStatus(details.Status) {
				return last, nil
			}
			gap = utils.NextPollTick(planStepPollTick, time.Since(started))
		case read && time.Until(deadline) <= 0:
			// The window ended during this read; the read before it is the state to report.
		case !isPollFailure(err):
			return last, err
		case utils.HTTPStatusCode(err) == http.StatusTooManyRequests:
			// A 429 says the server is answering, so it does not count toward the failure cap; the
			// window bounds it.
			lastErr = err
			gap = utils.NextPollBackoff(planStepPollTick, throttles, utils.RetryAfter(err))
			throttles++
		default:
			lastErr = err
			failures++
			if failures >= utils.MaxConsecutivePollFailures {
				return last, err
			}
			gap = utils.NextPollBackoff(planStepPollTick, failures-1, utils.RetryAfter(err))
		}
		// A read that would start at or past the deadline could not finish inside the window.
		if remaining := time.Until(deadline); gap >= remaining {
			if err != nil && remaining > 0 {
				last.cutShort = time.Since(started)
			}
			break
		}
		time.Sleep(gap)
	}
	if !read {
		return last, lastErr
	}
	return last, nil
}
