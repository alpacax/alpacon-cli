package iam

import (
	"time"

	"github.com/alpacax/alpacon-cli/api/rbac"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newUserRoleListCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	return &cobra.Command{
		Use:     "ls [USER]",
		Aliases: []string{"list"},
		Short:   "List the role bindings a user holds",
		Long: `List the RBAC role bindings a user holds, at every scope tier.

With no USER the subject is you. The SCOPE column reads 'workspace' for the
workspace-wide bindings that decide admin and superuser status; anything else is
an object-scoped binding managed by the resource that owns it.

Reading another user's bindings needs a workspace admin. Without that the server
limits results to your own bindings instead of rejecting the request, so an
empty table can mean "not visible to you" rather than "holds nothing".`,
		Example: `  alpacon user role ls
  alpacon user role ls john
  alpacon user role ls john --output json`,
		Args: cobra.MaximumNArgs(1),
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			alpaconClient, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			subj, err := resolveSubject(alpaconClient, args)
			if err != nil {
				return err
			}

			bindings, err := rbac.GetUserBindings(alpaconClient, subj.ID)
			if err != nil {
				return utils.NewExitError("Failed to retrieve the role bindings: %s.", describeRBACError(alpaconClient, gateRoleRead, err))
			}

			return ios.PrintTable(rbac.BindingAttributesFrom(bindings, time.Local))
		}),
	}
}
