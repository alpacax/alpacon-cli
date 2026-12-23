package ftp

import (
	"errors"
	"fmt"
	"slices"

	"github.com/alpacax/alpacon-cli/api/ftp"
	"github.com/alpacax/alpacon-cli/utils"
)

// copyReport holds one result per source, or per upload when the uploads do not pair with the sources.
// Sources in one archive share a file_id.
type copyReport struct {
	OK          bool                 `json:"ok"`
	Direction   string               `json:"direction"`
	Results     []ftp.TransferResult `json:"results"`
	NextActions []utils.NextAction   `json:"next_actions,omitempty"`
}

func reportCopy(ios *utils.IOStreams, direction string, results []ftp.TransferResult, failure error) error {
	if len(results) == 0 {
		return failure
	}
	actions := pendingActions(direction, results)
	if len(actions) > 0 {
		if failure == nil {
			failure = withCreatedTransfers(pendingFailure(direction, actions, ftp.PendingCause(results)), direction, results)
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
		return withCreatedTransfers(utils.NewExitError("failed to write the transfer results: %s", err), direction, results)
	}
	return failure
}

// withCreatedTransfers names every transfer in results as created on failure, a failure cp words itself.
func withCreatedTransfers(failure error, direction string, results []ftp.TransferResult) error {
	exitErr, ok := errors.AsType[*utils.ExitError](failure)
	if !ok {
		return failure
	}
	var steps []utils.CreatedStep
	for _, r := range results {
		step := utils.CreatedStep{Step: direction, ID: r.FileID}
		if r.FileID != "" && !slices.Contains(steps, step) {
			steps = append(steps, step)
		}
	}
	return exitErr.KeepCreatedSteps(utils.WithCreatedSteps(failure, steps...))
}

func pendingActions(direction string, results []ftp.TransferResult) []utils.NextAction {
	var actions []utils.NextAction
	var seen []string
	for _, r := range results {
		if r.Status != ftp.TransferPending || slices.Contains(seen, r.FileID) {
			continue
		}
		seen = append(seen, r.FileID)
		description := fmt.Sprintf("cp could not confirm the %s of %s. Check its status before copying again", direction, r.Source)
		if !utils.IsUUID(r.FileID) {
			actions = append(actions, utils.NextAction{Description: description + " (check transfer " + r.FileID + " in the Alpacon web console)"})
			continue
		}
		actions = append(actions, utils.NextAction{Command: "alpacon api " + r.StatusPath(), Description: description}) // UUIDs need no shell quoting
	}
	return actions
}

func pendingFailure(direction string, actions []utils.NextAction, cause error) error {
	err := utils.NewEnvelopeExitErrorWithCode(utils.ExitCodeGeneralError, direction, cause,
		"cp could not confirm the %s; it may still complete", direction)
	if exitErr, ok := errors.AsType[*utils.ExitError](err); ok {
		exitErr.AppendFollowUps(actions)
	}
	return err
}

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

func warnPending(ios *utils.IOStreams, actions []utils.NextAction) {
	if ios.IsJSON() {
		return
	}
	for _, action := range actions {
		ios.Warning("%s", action.PlainText())
	}
}
