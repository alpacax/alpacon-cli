package ftp

import (
	"fmt"
	"io"
	"slices"

	"github.com/alpacax/alpacon-cli/api/ftp"
	"github.com/alpacax/alpacon-cli/utils"
)

// copyReport is cp's --output json result: one entry per transfer the server created.
type copyReport struct {
	OK          bool                 `json:"ok"`
	Direction   string               `json:"direction"`
	Results     []ftp.TransferResult `json:"results"`
	NextActions []utils.NextAction   `json:"next_actions,omitempty"`
}

// reportCopy prints how each created transfer ended, as JSON on stdout, and returns the error cp
// exits with: failure, the pending failure when a transfer had not settled, or a failed write.
func reportCopy(ios *utils.IOStreams, direction string, results []ftp.TransferResult, failure error) error {
	if len(results) == 0 {
		return failure
	}
	actions := pendingActions(direction, results)
	if failure == nil && len(actions) > 0 {
		failure = pendingFailure(direction, actions)
	} else if !ios.IsJSON() {
		for _, action := range actions {
			ios.Warning("%s", action.PlainText())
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

// pendingFailure is exit 1 for a copy cp could not confirm, which is not a failed one: the
// transfer may still finish, so actions point at its status rather than at a second copy.
func pendingFailure(direction string, actions []utils.NextAction) error {
	message := fmt.Sprintf("the %s had not finished when cp stopped waiting; it may still complete", direction)
	failure := utils.Failure{ExitCode: utils.ExitCodeGeneralError, Operation: direction, Message: message, NextActions: actions}
	return utils.NewFailureExitError(failure, func(w io.Writer, s *utils.IOStreams) {
		_, _ = fmt.Fprintf(w, "%s: %s.\n", s.Red("Error"), message)
		_, _ = fmt.Fprintln(w, "Next:")
		for _, action := range actions {
			_, _ = fmt.Fprintf(w, "  %s\n", action.PlainText())
		}
	})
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
