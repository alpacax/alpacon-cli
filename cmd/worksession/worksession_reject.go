package worksession

import (
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newWorkSessionRejectCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "reject",
		Short: "Reject a session (moved to the Alpacon console)",
		Long: `Rejecting work sessions has moved to the Alpacon console (web).

You can run commands and submit requests in the CLI. A person approves
or rejects Work Session requests in the web console or Slack. The server rejects
approve/reject requests made with CLI credentials. Use 'alpacon work-session ls'
to track status.`,
		Args: cobra.ArbitraryArgs,
		Example: `  # Reject in the Alpacon console (web), then track status here:
  alpacon work-session ls --status rejected`,
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			// Exit non-zero so a script that expected the reject to happen does not
			// mistake this for success—the CLI must never pretend to reject.
			return utils.NewExitError("%s", approveRejectExcludedMessage)
		}),
	}
}
