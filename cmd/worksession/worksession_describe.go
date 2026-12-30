package worksession

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	wsapi "github.com/alpacax/alpacon-cli/api/worksession"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

type describeRow struct {
	Field string `table:"Field"`
	Value string `table:"Value"`
}

func newWorkSessionDescribeCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	return &cobra.Command{
		Use:     "describe SESSION_ID",
		Aliases: []string{"desc"},
		Short:   "Show details of a work session",
		Args:    cobra.ExactArgs(1),
		Example: `  alpacon work-session describe 550e8400-e29b-41d4-a716-446655440000
  alpacon work-session desc 550e8400-e29b-41d4-a716-446655440000`,
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			ac, err := newClient()
			if err != nil {
				return utils.NewEnvelopeExitError(opDescribe, err, "Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			if ios.IsJSON() {
				body, err := wsapi.GetWorkSessionRaw(ac, args[0])
				if err != nil {
					return utils.NewEnvelopeExitError(opDescribe, err, "Failed to retrieve work session: %s.", err)
				}
				return ios.PrintJSON(body)
			}

			session, err := wsapi.GetWorkSession(ac, args[0])
			if err != nil {
				return utils.NewEnvelopeExitError(opDescribe, err, "Failed to retrieve work session: %s.", err)
			}
			changeRows, err := describeChangeInfo(session)
			if err != nil {
				return utils.NewEnvelopeExitError(opDescribe, err, "Failed to read the work session's change information: %s.", err)
			}

			createdBy := ""
			if session.CreatedBy != nil {
				createdBy = session.CreatedBy.Name
			}
			assignedUser := ""
			if session.AssignedUser != nil {
				assignedUser = session.AssignedUser.Name
			}
			startedAt := ""
			if session.StartedAt != nil {
				startedAt = session.StartedAt.Local().Format("2006-01-02 15:04")
			}
			completedAt := ""
			if session.CompletedAt != nil {
				completedAt = session.CompletedAt.Local().Format("2006-01-02 15:04")
			}

			rows := []describeRow{
				{"ID", session.ID},
				{"Description", session.Description},
				{"Status", session.Status},
			}
			rows = append(rows, describeAdmission(session)...)
			rows = append(rows, changeRows...)
			rows = append(rows, []describeRow{
				{"Requester type", session.RequesterType},
				{"Scopes", strings.Join(session.Scopes, ", ")},
				{"Servers", wsapi.ServerList(session)},
				{"Clusters", wsapi.ClusterList(session)},
				{"Created by", createdBy},
				{"Assigned user", assignedUser},
				{"Expires at", wsapi.FormatExpiresAt(session.ExpiresAt)},
				{"Started at", startedAt},
				{"Completed at", completedAt},
				{"Added at", session.AddedAt.Local().Format("2006-01-02 15:04")},
			}...)

			if err := ios.PrintTable(rows); err != nil {
				return err
			}

			if block := formatAdjustments(session.Adjustments); block != "" {
				fmt.Fprintf(ios.Out, "\nAdjustments:\n%s\n", block)
			}
			if block := formatRecommendations(session.Recommendations); block != "" {
				fmt.Fprintf(ios.Out, "\nRecommendations:\n%s\n", block)
			}
			return nil
		}),
	}
}

func describeChangeInfo(session *wsapi.WorkSession) ([]describeRow, error) {
	if session.ChangeInfo == nil {
		return nil, nil
	}
	var info struct {
		Kind      string `json:"kind"`
		Reference string `json:"reference"`
		Recovery  string `json:"recovery"`
	}
	if err := json.Unmarshal(session.ChangeInfo, &info); err != nil {
		return nil, err
	}
	var rows []describeRow
	if info.Kind != "" {
		kind := info.Kind
		switch kind {
		case "read":
			kind = "Read"
		case "change":
			kind = "Change"
		case "emergency_change":
			kind = "Emergency change"
		}
		rows = append(rows, describeRow{"Kind", kind})
	}
	if info.Reference != "" {
		rows = append(rows, describeRow{"Ticket", info.Reference})
	}
	if info.Recovery != "" {
		// Show line breaks and invisible characters before PrintTable strips them.
		quoted := strconv.QuoteToGraphic(info.Recovery)
		rows = append(rows, describeRow{"If something goes wrong", quoted[1 : len(quoted)-1]})
	} else if session.RequesterType == "agent" && info.Kind == "emergency_change" {
		rows = append(rows, describeRow{"If something goes wrong", "Not stated"})
	}
	return rows, nil
}
