package iam

import (
	"errors"

	"github.com/alpacax/alpacon-cli/api/iam"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newGroupUpdateCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	return &cobra.Command{
		Use:   "update GROUP",
		Short: "Update a group",
		Long: `
	Update the group information in Alpacon.
	This command opens your editor with the current group data, allowing you to modify fields such as
	display name, tags, servers, and other configuration. Not all fields may be editable depending on your permissions.
	After saving, the updated group information is displayed for verification.
	`,
		Example: `
	alpacon group update my-group
	`,
		Args: cobra.ExactArgs(1),
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			if err := ios.AgentInputError(""); err != nil {
				return err
			}
			groupName := args[0]

			alpaconClient, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			groupDetail, err := iam.UpdateGroup(alpaconClient, groupName)
			if pending, ok := errors.AsType[*utils.PendingWrite](err); ok {
				return ios.PendingAssignment(pending)
			}
			if err != nil {
				if ios.ReportNoChanges(err) {
					return nil
				}
				return utils.NewExitError("Failed to update the group info: %s.", err)
			}

			ios.Success("Group updated: %s", groupName)
			return ios.PrintChangedJSON(groupDetail, "Group %q was updated", groupName)
		}),
	}
}
