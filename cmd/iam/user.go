package iam

import (
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

// clientFactory builds the API client a command talks to.
type clientFactory = func() (*client.AlpaconClient, error)

func NewUserCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "user",
		Short: "List, create, describe, update, and delete users",
		Long:  "Manage user accounts and their permissions within the Alpacon workspace.",
		RunE: func(cmd *cobra.Command, args []string) error {
			return utils.RequireSubcommand(cmd)
		},
	}
	cmd.AddCommand(
		newUserListCmd(newClient, ios),
		newUserDetailCmd(newClient, ios),
		newUserDeleteCmd(newClient, ios),
		newUserCreateCmd(newClient, ios),
		newUserUpdateCmd(newClient, ios),
		newUserInviteCmd(newClient, ios),
		newUserRoleCmd(newClient, ios),
		newUserPermissionCmd(newClient, ios),
	)
	return cmd
}

// consoleOnlyRefusal words the refusal of a deletion or a reactivation without a session the server
// accepts, and returns nil for any other failure. The server's hint for the code offers any CLI
// sign-in, but these two refuse one that goes through Auth0.
func consoleOnlyRefusal(err error) error {
	if utils.IsOutcomeUnknown(err) || utils.StructuredErrorCode(err) != utils.AuthSessionPrincipalRequired {
		return nil
	}
	return utils.NewExitError("%s", utils.ReplaceHint(err, "Delete or reactivate users in the Alpacon web console, on the user's page. On a self-hosted workspace without Auth0, you can also sign in to the CLI with a username and password, then retry."))
}
