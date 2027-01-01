package iam

import (
	"errors"
	"strings"

	"github.com/alpacax/alpacon-cli/api/iam"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newMemberAddCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	var memberRequest iam.MemberAddRequest
	cmd := &cobra.Command{
		Use:   "add",
		Short: "Add a member to a group with a specific role",
		Long: `
	This command adds a new member to the specified group and assigns a role to them. 
	It's used for managing group memberships and roles within the group.
	`,
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			if memberRequest.Group == "" || memberRequest.User == "" || memberRequest.Role == "" {
				if err := promptForMembers(ios, &memberRequest); err != nil {
					return err
				}
			}

			alpaconClient, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			err = iam.AddMember(alpaconClient, memberRequest)
			if pending, ok := errors.AsType[*utils.PendingWrite](err); ok {
				return ios.PendingWriteExit(pending, "The membership change is waiting for approval and has not been applied yet.", nil)
			}
			if err != nil {
				return utils.NewExitError("Failed to add the member to the group: %s.", err)
			}

			ios.Success("Member %s added to group %s", memberRequest.User, memberRequest.Group)
			return nil
		}),
	}
	cmd.Flags().StringVarP(&memberRequest.Group, "group", "g", "", "Group")
	cmd.Flags().StringVarP(&memberRequest.User, "user", "u", "", "User")
	cmd.Flags().StringVarP(&memberRequest.Role, "role", "r", "", "Role of member within the group (owner, manager, member). Not an RBAC workspace role—for those see 'alpacon user role'")
	return cmd
}

func promptForMembers(ios *utils.IOStreams, memberRequest *iam.MemberAddRequest) error {
	var err error
	if memberRequest.Group == "" {
		if err := ios.AgentInputError("--group"); err != nil {
			return err
		}
		if memberRequest.Group, err = utils.ReadRequiredInput("Group: "); err != nil {
			return err
		}
	}
	if memberRequest.User == "" {
		if err := ios.AgentInputError("--user"); err != nil {
			return err
		}
		if memberRequest.User, err = utils.ReadRequiredInput("User: "); err != nil {
			return err
		}
	}
	if memberRequest.Role == "" {
		if err := ios.AgentInputError("--role"); err != nil {
			return err
		}
		if memberRequest.Role, err = promptForRole(ios); err != nil {
			return err
		}
	}
	return nil
}

func promptForRole(ios *utils.IOStreams) (string, error) {
	for {
		role, err := utils.ReadRequiredInput("Role(owner, manager, member): ")
		if err != nil {
			return "", err
		}
		if strings.ToLower(role) == "owner" || strings.ToLower(role) == "manager" || strings.ToLower(role) == "member" {
			return role, nil
		}
		ios.Warning("Invalid role. Please choose 'owner', 'manager', or 'member'.")
	}
}
