package token

import (
	"errors"

	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newACLCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "acl",
		Short: "Manage access control for API tokens",
		Long: `Configure fine-grained access control for API tokens.

Three independent ACL types enforce deny-by-default:
  command  — which shell commands the token can execute via websh/exec
  server   — which servers the token can access
  file     — which file paths the token can read/write via cp

If no ACL rule exists for a given type, that access is denied entirely.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return utils.RequireSubcommand(cmd)
		},
	}
	cmd.AddCommand(
		newACLCommandCmd(newClient, ios),
		newACLServerCmd(newClient, ios),
		newACLFileCmd(newClient, ios),
		// Legacy top-level aliases (deprecated, hidden)
		newACLAddCmd(newClient, ios),
		newACLListCmd(newClient, ios),
		newACLDeleteCmd(newClient, ios),
	)
	return cmd
}

func aclAddError(ios *utils.IOStreams, err error, message string) error {
	if pending, ok := errors.AsType[*utils.PendingWrite](err); ok {
		return ios.PendingWriteExit(pending, "The ACL change is waiting for approval and has not been applied yet.", nil)
	}
	return utils.NewExitError("%s: %v.", message, err)
}
