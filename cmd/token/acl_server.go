package token

import (
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newACLServerCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "server",
		Short: "Manage server ACL rules for a token",
		Long: `Control which servers an API token can access.

Deny-by-default: if no server ACL exists for a token, access to all servers is denied.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return utils.RequireSubcommand(cmd)
		},
	}
	cmd.AddCommand(
		newACLServerAddCmd(newClient, ios),
		newACLServerListCmd(newClient, ios),
		newACLServerDeleteCmd(newClient, ios),
	)
	return cmd
}
