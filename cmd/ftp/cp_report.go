package ftp

import (
	"fmt"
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

// reportCopy prints how each created transfer ended, as JSON on stdout or a pending notice on
// stderr, and returns failure, the error cp exits with, or a failure to write the report.
func reportCopy(ios *utils.IOStreams, direction string, results []ftp.TransferResult, failure error) error {
	if len(results) == 0 {
		return failure
	}
	actions := pendingActions(direction, results)
	if !ios.IsJSON() {
		for _, action := range actions {
			ios.Warning("%s", action.PlainText())
		}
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

func hasPending(results []ftp.TransferResult) bool {
	return slices.ContainsFunc(results, func(r ftp.TransferResult) bool { return r.Status == ftp.TransferPending })
}
