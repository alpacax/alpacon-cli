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
// ExitCode stay null until the server reports them.
type previousStepState struct {
	ID       string `json:"id"`
	Status   string `json:"status"`
	Finished bool   `json:"finished"`
	Success  *bool  `json:"success"`
	ExitCode *int   `json:"exit_code"`
}

// heldPlanStepFailure answers the server holding a command because the previous step of its
// work session's execution plan has not finished. Nothing was submitted, and nothing is sent
// again: it reads the previous step's command for up to planStepWaitTimeout, reports whether
// that command finished or is still running, and exits ExitCodePlanStepWaiting either way. It
// returns nil when err is not that answer, or when the previous step's command cannot be read,
// which leaves err to the refusal it is.
func heldPlanStepFailure(ios *utils.IOStreams, ac *client.AlpaconClient, stdout, stderr io.Writer, err error) error {
	held, ok := utils.HeldStepWait(err)
	if !ok {
		return nil
	}
	if !ios.IsJSON() {
		_, _ = fmt.Fprintf(stderr, "Held: the previous plan step (command %s) has not finished, so this command was not submitted. Waiting up to %ds for it...\n",
			held.CommandID, int(planStepWaitTimeout/time.Second))
	}
	details, finished, readErr := waitForPreviousStep(ac, held.CommandID)
	if readErr != nil {
		ios.Warning("could not read the previous plan step's command: %s", readErr)
		return nil
	}

	status := utils.SanitizeTerminalText(details.Status)
	var message string
	if finished {
		exitCode := ""
		if details.ExitCode != nil {
			exitCode = fmt.Sprintf(", exit code %d", *details.ExitCode)
		}
		message = fmt.Sprintf("The previous plan step finished (status: %s%s). Send this command again if it is still the next step.", status, exitCode)
	} else {
		message = fmt.Sprintf("The previous plan step has not finished within %ds (status: %s). Check it with 'alpacon exec logs %s' before sending this command again.",
			int(planStepWaitTimeout/time.Second), status, held.CommandID)
	}

	if ios.IsJSON() {
		report := heldPlanStep{
			Status:      utils.PlanStepWaitingStatus,
			ExitCode:    utils.ExitCodePlanStepWaiting,
			Message:     message,
			Decision:    held.Decision,
			ReasonClass: held.ReasonClass,
			PreviousCommand: previousStepState{
				ID:       held.CommandID,
				Status:   status,
				Finished: finished,
				Success:  details.Success,
				ExitCode: details.ExitCode,
			},
			NextActions: []utils.NextAction{utils.ExecLogsAction(held.CommandID, "read the previous plan step's command")},
		}
		if printErr := utils.PrintJSONValue(stdout, report); printErr != nil {
			return utils.NewExitError("failed to print the held plan step: %s", printErr)
		}
	} else {
		_, _ = fmt.Fprintln(stderr, message)
	}
	return utils.NewSilentExitError(utils.ExitCodePlanStepWaiting)
}

// previousStepFinished reports whether details shows the previous plan step's command ended. A
// command still queued or running has not finished, and neither has one held for approval or for
// its purpose; an empty status says nothing either way. Once a read has seen the approval hold
// (sawHold), a phase-less error is the server's state between the approval and the delivery to
// the agent, not an end.
func previousStepFinished(details event.EventDetails, sawHold bool) bool {
	status := details.Status
	if status == "" || event.IsRunningStatus(status) || event.IsAwaitingApprovalStatus(status) || event.IsAwaitingPurposeStatus(status) {
		return false
	}
	delivering := status == "error" && (details.ErrorPhase == nil || *details.ErrorPhase == "")
	return !sawHold || !delivering
}

// waitForPreviousStep reads commandID until it finishes or planStepWaitTimeout ends, and returns
// its last read and whether that read shows it finished. The first read goes out at once, since
// the command may have finished by the time the held answer arrived. A failed read is retried
// within the window, a 429 after its Retry-After, up to utils.MaxConsecutivePollFailures in a
// row; a refused read ends the wait. An error means no read succeeded, or one failed for good, so
// there is no state to report.
func waitForPreviousStep(ac *client.AlpaconClient, commandID string) (event.EventDetails, bool, error) {
	started := time.Now()
	deadline := started.Add(planStepWaitTimeout)
	var last event.EventDetails
	var lastErr error
	read, sawHold := false, false
	failures, throttles := 0, 0
	for {
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		details, err := getCommandByID(ctx, ac, commandID)
		cancel()
		var gap time.Duration
		switch {
		case err == nil:
			last, read = details, true
			failures, throttles = 0, 0
			if previousStepFinished(details, sawHold) {
				return details, true, nil
			}
			sawHold = sawHold || event.IsAwaitingApprovalStatus(details.Status)
			gap = utils.NextPollTick(planStepPollTick, time.Since(started))
		case read && time.Until(deadline) <= 0:
			// The window ended during this read; the read before it is the state to report.
		case !isPollFailure(err):
			return last, false, err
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
				return last, false, err
			}
			gap = utils.NextPollBackoff(planStepPollTick, failures-1, utils.RetryAfter(err))
		}
		// A read that would start at or past the deadline could not finish inside the window.
		if gap >= time.Until(deadline) {
			break
		}
		time.Sleep(gap)
	}
	if !read {
		return last, false, lastErr
	}
	return last, false, nil
}
