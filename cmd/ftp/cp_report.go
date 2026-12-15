package ftp

import (
	"errors"
	"fmt"
	"slices"

	"github.com/alpacax/alpacon-cli/api/ftp"
	"github.com/alpacax/alpacon-cli/utils"
)

// copyReport is cp's --output json result: one entry per source of a transfer the server created.
// Several sources can share an archive's transfer, and so its file_id.
type copyReport struct {
	OK          bool                 `json:"ok"`
	Direction   string               `json:"direction"`
	Results     []ftp.TransferResult `json:"results"`
	NextActions []utils.NextAction   `json:"next_actions,omitempty"`
}

// reportCopy prints each created transfer's outcome as JSON on stdout and returns the error cp
// exits with, which carries the status check of every transfer still pending.
func reportCopy(ios *utils.IOStreams, direction string, results []ftp.TransferResult, failure error) error {
	if len(results) == 0 {
		return failure
	}
	actions := pendingActions(direction, results)
	if len(actions) > 0 {
		if failure == nil {
			failure = pendingFailure(direction, actions, ftp.PendingCause(results))
		} else {
			actions := append(pendingHints(failure, ftp.PendingCause(results)), actions...)
			if exitErr, ok := errors.AsType[*utils.ExitError](failure); !ok || !exitErr.AppendFollowUps(actions) {
				warnPending(ios, actions)
			}
		}
	}
	if !ios.IsJSON() {
		return failure
	}
	report := copyReport{
		OK:          failure == nil && !slices.ContainsFunc(results, func(r ftp.TransferResult) bool { return r.Status == ftp.TransferFailed }),
		Direction:   direction,
		Results:     results,
		NextActions: actions,
	}
	if err := utils.PrintJSONValue(ios.Out, report); err != nil && failure == nil {
		return utils.NewExitError("failed to write the transfer results: %s", err)
	}
	return failure
}

// pendingActions names, once per transfer, how to read again a status cp stopped waiting on.
func pendingActions(direction string, results []ftp.TransferResult) []utils.NextAction {
	var actions []utils.NextAction
	var seen []string
	for _, r := range results {
		if r.Status != ftp.TransferPending || slices.Contains(seen, r.FileID) {
			continue
		}
		seen = append(seen, r.FileID)
		description := fmt.Sprintf("The %s of %s had not finished when cp stopped waiting; read its status instead of copying again", direction, r.Source)
		path := r.StatusPath()
		if path == "" || !utils.IsUUID(r.FileID) {
			actions = append(actions, utils.NextAction{Description: description + " (check transfer " + r.FileID + " in the Alpacon web console)"})
			continue
		}
		actions = append(actions, utils.NextAction{Command: "alpacon api " + path, Description: description}) // a UUID is one bare word in every shell
	}
	return actions
}

// pendingFailure is exit 1 for a copy cp could not confirm: actions point at its status rather
// than at a second copy, and cause keeps a hint the last status read carried.
func pendingFailure(direction string, actions []utils.NextAction, cause error) error {
	err := utils.NewEnvelopeExitErrorWithCode(utils.ExitCodeGeneralError, direction, cause,
		"the %s had not finished when cp stopped waiting; it may still complete", direction)
	if exitErr, ok := errors.AsType[*utils.ExitError](err); ok {
		exitErr.AppendFollowUps(actions)
	}
	return err
}

// pendingHints lists what cause, why the pending transfers are pending, advises that failure
// does not already say, such as a rate limit's hint to wait.
func pendingHints(failure, cause error) []utils.NextAction {
	said := utils.RefusalNextActions(failure)
	var hints []utils.NextAction
	for _, hint := range utils.RefusalNextActions(cause) {
		if !slices.ContainsFunc(said, func(a utils.NextAction) bool { return a.Command == hint.Command && a.Description == hint.Description }) {
			hints = append(hints, hint)
		}
	}
	return hints
}

// warnPending prints actions as table-mode warnings, for a failure that cannot carry them.
func warnPending(ios *utils.IOStreams, actions []utils.NextAction) {
	if ios.IsJSON() {
		return
	}
	for _, action := range actions {
		ios.Warning("%s", action.PlainText())
	}
}
