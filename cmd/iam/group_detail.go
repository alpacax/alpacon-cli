package iam

import (
	"github.com/alpacax/alpacon-cli/api/iam"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newGroupDetailCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	return &cobra.Command{
		Use:     "describe GROUP",
		Aliases: []string{"desc"},
		Short:   "Show details of a group",
		Long: `
	The describe command fetches and displays detailed information about a specific group, 
	including its description, member names and other relevant attributes. 
	`,
		Example: `
	alpacon group describe developers
	alpacon group desc developers
	`,
		Args: cobra.ExactArgs(1),
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			groupName := args[0]

			alpaconClient, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			groupID, err := iam.GetGroupIDByName(alpaconClient, groupName)
			if err != nil {
				return utils.NewExitError("Failed to retrieve the group details: %s. Please check if the groupname is correct and try again.", err)
			}
			groupDetail, err := iam.GetGroupDetail(alpaconClient, groupID)
			if err != nil {
				return utils.NewExitError("Failed to retrieve the group details: %s.", err)
			}

			return ios.PrintJSON(groupDetail)
		}),
	}
}
