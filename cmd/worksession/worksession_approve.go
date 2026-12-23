package worksession

import (
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

// approveRejectExcludedMessage explains why the CLI does not approve or reject work sessions:
// approval happens in the Alpacon console, and the server refuses it (403) from the CLI. The
// subcommands stay so existing scripts get an actionable exit instead of "unknown command".
const approveRejectExcludedMessage = "Approvals must be done in the Alpacon console (web), not the CLI. " +
	"You can run commands and submit requests in the CLI, but approval and rejection happen out of band. " +
	"Use 'alpacon work-session ls' to track a session's status."

func newWorkSessionApproveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "approve",
		Short: "Approve a session (moved to the Alpacon console)",
		Long: `Approving work sessions has moved to the Alpacon console (web).

You can run commands and submit requests in the CLI. A person approves
or rejects Work Session requests in the web console or Slack. The server rejects
approve/reject requests made with CLI credentials. Use 'alpacon work-session ls'
to track status.`,
		Args: cobra.ArbitraryArgs,
		Example: `  # Approve in the Alpacon console (web), then track status here:
  alpacon work-session ls --status active`,
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			// Exit non-zero so a script that expected the approval to happen does not
			// mistake this for success—the CLI must never pretend to approve.
			return utils.NewExitError("%s", approveRejectExcludedMessage)
		}),
	}
}
