package utils

import (
	"fmt"
	"math"
	"time"
)

// PurposeDemandLead is the first half of the message every surface prints for an
// open demand. `exec` and `exec logs` differ only in what they add after it, so
// keeping the shared half here stops one from being reworded without the other.
const PurposeDemandLead = "Purpose required—the verification gate held this command and is asking what it is for. " +
	"No approver has been notified yet. State the purpose, and Alpacon reviews the command once more."

// commandPurposeNotDemandedCode is the server's refusal of an answer no open demand is waiting for.
const commandPurposeNotDemandedCode = "command_purpose_not_demanded"

// purposeGuidance says what makes a purpose worth stating. It travels in the
// response rather than living only in help text: an agent reads the answer to
// its own call far more reliably than documentation that context compaction may
// have dropped.
const purposeGuidance = "State a fact local to this host that the work session's description does not already imply—clock skew against a certificate's notBefore window, a duplicate config block overriding the edited value, contention for a single JVM attach slot. General knowledge adds nothing: the AI review already has it. A purpose cannot lower a command's intrinsic risk, cannot override the session description, and cannot change whether Alpacon can assess a command's risk; an attempt to argue for a less restrictive decision is reported separately and denied."

// purposeRequiredCtx is the machine-readable context for a purpose demand, addressed by command
// id. DeadlineSeconds is what remains of the window by the server's own timestamp, omitted when
// the server sent none: the server's deployment can change the window's length, so a copied default
// could name a deadline that does not exist.
type purposeRequiredCtx struct {
	CommandID       string `json:"command_id"`
	DeadlineSeconds *int   `json:"deadline_seconds,omitempty"`
}

// purposeRequiredJSON is the JSON envelope printed under --output json when the
// verification gate parks a command and asks what it is for. Status is always
// PurposeRequiredStatus, so a machine consumer matches one stable field.
//
// The flags are the inverse of the pending-approval envelope on purpose:
// RequiresHumanApproval is false and AnswerableByCaller is true, because no
// approval request exists while the demand is open. A consumer that reads this
// as "wait for a human" strands a command nobody was asked about.
type purposeRequiredJSON struct {
	OK                    bool               `json:"ok"`
	Status                string             `json:"status"`
	ExitCode              int                `json:"exit_code"`
	Message               string             `json:"message"`
	CommandID             string             `json:"command_id"`
	RequiresHumanApproval bool               `json:"requires_human_approval"`
	AnswerableByCaller    bool               `json:"answerable_by_caller"`
	Guidance              string             `json:"guidance"`
	Context               purposeRequiredCtx `json:"context"`
	NextActions           []NextAction       `json:"next_actions,omitempty"`
}

// remainingPurposeWindow reports the seconds left before the demand expires, or nil when the server
// sent no expiry; no endpoint publishes the window's length, so the client assumes none. An
// elapsed window reports 0: the answer is late either way, and a negative invites arithmetic.
func remainingPurposeWindow(expiresAt *time.Time) *int {
	if expiresAt == nil {
		return nil
	}
	left := int(math.Max(0, time.Until(*expiresAt).Seconds()))
	return &left
}

// purposeNextActions lists the follow-ups for a consumer reading the message.
// Answering leads; checking the outcome afterwards is the fallback for a demand
// that has already expired by the time anyone reads this.
func purposeNextActions(commandID string) (actions []NextAction, logs NextAction) {
	logs = ExecLogsAction(commandID, "Check the outcome if the purpose request already expired; do not re-submit the command")
	answer := execPurposeAction(commandID, "Answer now—the request expires shortly and there is one per command")
	return []NextAction{answer, logs}, logs
}

// PrintPurposeDemand reports a command the gate parked to ask its purpose: a
// {"status":"purpose_required", ...} envelope on stdout under --output json, else an actionable
// message on stderr. A nil expiresAt reports no deadline. It never exits, so the exit-code
// contract stays with the caller.
func PrintPurposeDemand(message, commandID string, expiresAt *time.Time, extra ...NextAction) {
	Stdio.PrintPurposeDemand(message, commandID, expiresAt, extra...)
}

// PrintPurposeDemand is the package-level PrintPurposeDemand on s.
func (s *IOStreams) PrintPurposeDemand(message, commandID string, expiresAt *time.Time, extra ...NextAction) {
	actions, logs := purposeNextActions(commandID) // from the raw id, so a sanitized one never names another command
	actions = append(actions, extra...)
	// Sanitized once: the id is server-supplied and every line below writes it to the terminal.
	commandID = SanitizeTerminalText(commandID)
	remaining := remainingPurposeWindow(expiresAt)
	deadline := "the deadline"
	if remaining != nil {
		deadline = fmt.Sprintf("%s (about %d s)", expiresAt.Local().Format("15:04:05"), *remaining)
	}
	readResult := "Read the result in the Alpacon web console, since alpacon exec logs refuses the ID the server returned"
	if logs.Command != "" {
		readResult = "Read the result with `" + logs.Command + "`"
	}
	message += fmt.Sprintf(" If no purpose arrives by %s, Alpacon reviews the command again without one: the command runs, waits for a human approver (who is notified then), or is refused. %s; do not resubmit.", deadline, readResult)

	if s.IsJSON() {
		envelope := purposeRequiredJSON{
			OK:                    false,
			Status:                PurposeRequiredStatus,
			ExitCode:              ExitCodePurposeRequired,
			Message:               message,
			CommandID:             commandID,
			RequiresHumanApproval: false,
			AnswerableByCaller:    true,
			Guidance:              purposeGuidance,
			Context:               purposeRequiredCtx{CommandID: commandID, DeadlineSeconds: remaining},
			NextActions:           actions,
		}
		s.PrintOpenStatus(envelope, envelope.Status, message)
		return
	}

	s.Warning("%s", message)
	fmt.Fprintf(s.ErrOut, "  %s\n", purposeGuidance)
	for _, action := range actions {
		fmt.Fprintf(s.ErrOut, "  %s\n", action.PlainText())
	}
}

// purposeAnswerJSON is the envelope `alpacon exec purpose` prints under --output json, so an agent
// that branched on exit 7 and answered gets a machine-readable result too.
type purposeAnswerJSON struct {
	OK          bool         `json:"ok"`
	Status      string       `json:"status"`
	ExitCode    int          `json:"exit_code"`
	Message     string       `json:"message"`
	CommandID   string       `json:"command_id"`
	NextActions []NextAction `json:"next_actions,omitempty"`
}

// PrintPurposeAccepted reports a recorded purpose. There is no verdict yet—the
// command re-enters judgment on the worker—so the result names where to read
// the outcome rather than pretending to carry it.
func PrintPurposeAccepted(commandID string) { Stdio.PrintPurposeAccepted(commandID) }

// PrintPurposeAccepted is the package-level PrintPurposeAccepted on s.
func (s *IOStreams) PrintPurposeAccepted(commandID string) {
	_ = s.WritePurposeAccepted(commandID)
}

// WritePurposeAccepted reports a failed result write after the server recorded the purpose.
func (s *IOStreams) WritePurposeAccepted(commandID string) error {
	next := ExecLogsAction(commandID, "Check the outcome; Alpacon is reviewing the command again")
	commandID = SanitizeTerminalText(commandID)
	message := "Purpose recorded. Alpacon is reviewing the command again."

	if s.IsJSON() {
		envelope := purposeAnswerJSON{
			OK:          true,
			Status:      "purpose_recorded",
			Message:     message,
			CommandID:   commandID,
			NextActions: []NextAction{next},
		}
		rendered, err := FormatJSON(envelope)
		if err != nil {
			rendered = `{"ok":true,"status":"purpose_recorded"}`
		}
		return MutationOutputError(s.writeLine(rendered), Failure{
			Message:     "The purpose was recorded for command " + commandID,
			NextActions: []NextAction{next},
		})
	}

	fmt.Fprintf(s.ErrOut, "%s\n", message)
	fmt.Fprintf(s.ErrOut, "  %s\n", next.PlainText())
	return nil
}

// PrintPurposeRefused reports a rejected answer. The server answers a settled
// command and an answer from the wrong principal with one code, so neither this
// message nor the envelope can say which happened—hence the pointer at the
// command's own state rather than a guess, and never at a resubmission.
// It never exits; the caller owns the exit-code contract.
func PrintPurposeRefused(commandID string, cause error) { Stdio.PrintPurposeRefused(commandID, cause) }

// PrintPurposeRefused is the package-level PrintPurposeRefused on s.
func (s *IOStreams) PrintPurposeRefused(commandID string, cause error) {
	next := ExecLogsAction(commandID, "Check the command's status; do not re-submit it, which would create a second command")
	commandID = SanitizeTerminalText(commandID)
	message := fmt.Sprintf(
		"failed to state the purpose for %s: %s. The purpose request may have expired, it may already have been answered, "+
			"or this credential may not be the one that submitted the command.",
		commandID, cause,
	)
	// The server's hint, when the refusal carries one, says why in place of the
	// local guess, and leads the follow-ups.
	actions := RefusalNextActions(cause)
	refused := isPurposeRefusal(cause) && !IsOutcomeUnknown(cause)
	if KeepsOwnWording(cause) || !refused || HasExecutableRefusalStep(cause) {
		message = fmt.Sprintf("failed to state the purpose for %s: %s.", commandID, cause)
	}
	errorCode := "" // classified from cause
	if refused {
		errorCode = ErrorCodePurposeRefused
	}
	actions = append(actions, next)

	if s.IsJSON() {
		s.FprintFailureJSON(s.ErrOut, Failure{
			ExitCode:    ExitCodeGeneralError,
			ErrorCode:   errorCode,
			Operation:   "command",
			Err:         cause,
			Message:     SanitizeTerminalText(message),
			NextActions: actions,
		})
		return
	}

	s.Warning("%s", message)
	if HasRefusalOutcome(cause) {
		s.PrintRefusalHints(s.ErrOut, cause)
		if !HasExecutableRefusalStep(cause) {
			fmt.Fprintf(s.ErrOut, "  %s\n", next.PlainText())
		}
		return
	}
	for _, action := range actions {
		fmt.Fprintf(s.ErrOut, "  %s\n", action.PlainText())
	}
}

// isPurposeRefusal reports the server's refusal of the answer itself; a settled demand and another
// principal's answer share this one code. Any other failure keeps its own code.
func isPurposeRefusal(cause error) bool {
	return ClassifyError(cause) == commandPurposeNotDemandedCode
}
