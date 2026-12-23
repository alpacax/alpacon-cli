package iam

import (
	"github.com/alpacax/alpacon-cli/api/iam"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newMemberDeleteCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	var memberDeleteRequest iam.MemberDeleteRequest
	cmd := &cobra.Command{
		Use:     "delete",
		Aliases: []string{"rm"},
		Short:   "Remove a member from a group",
		Long: `
	This command removes an existing member from the specified group. 
	It's useful for managing group membership and ensuring only current members have access.
	`,
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			if memberDeleteRequest.Group == "" || memberDeleteRequest.User == "" {
				if err := promptForDeleteMembers(ios, &memberDeleteRequest); err != nil {
					return err
				}
			}

			yes, _ := cmd.Flags().GetBool("yes")
			if !yes {
				if proceed, err := utils.Confirm("Remove member '%s' from group '%s'?", memberDeleteRequest.User, memberDeleteRequest.Group); err != nil || !proceed {
					return err
				}
			}

			alpaconClient, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			err = iam.DeleteMember(alpaconClient, memberDeleteRequest)
			if err != nil {
				return utils.NewExitError("Failed to remove the member from the group: %s.", err)
			}

			ios.Success("Member %s removed from group %s", memberDeleteRequest.User, memberDeleteRequest.Group)
			return nil
		}),
	}
	cmd.Flags().StringVarP(&memberDeleteRequest.Group, "group", "g", "", "Group")
	cmd.Flags().StringVarP(&memberDeleteRequest.User, "user", "u", "", "User")
	cmd.Flags().BoolP("yes", "y", false, "Skip confirmation prompt")
	return cmd
}

func promptForDeleteMembers(ios *utils.IOStreams, memberDeleteRequest *iam.MemberDeleteRequest) error {
	var err error
	if memberDeleteRequest.Group == "" {
		if err := ios.AgentInputError("--group"); err != nil {
			return err
		}
		if memberDeleteRequest.Group, err = utils.ReadRequiredInput("Group: "); err != nil {
			return err
		}
	}
	if memberDeleteRequest.User == "" {
		if err := ios.AgentInputError("--user"); err != nil {
			return err
		}
		if memberDeleteRequest.User, err = utils.ReadRequiredInput("User: "); err != nil {
			return err
		}
	}
	return nil
}
