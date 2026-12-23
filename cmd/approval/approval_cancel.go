package approval

import (
	approvalapi "github.com/alpacax/alpacon-cli/api/approval"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newApprovalCancelCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	return &cobra.Command{
		Use:   "cancel REQUEST_ID",
		Short: "Cancel a pending approval request you submitted",
		Long: `Cancel a pending approval request you submitted. If you're a superuser,
use the web console to cancel someone else's pending request.

Canceling a work session request also cancels the linked session.`,
		Args:    cobra.ExactArgs(1),
		Example: `  alpacon approval cancel 550e8400-e29b-41d4-a716-446655440000`,
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			ac, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			if err := approvalapi.CancelRequest(ac, args[0]); err != nil {
				return utils.NewExitError("Failed to cancel request: %s.", err)
			}

			ios.Success("Approval request %s cancelled.", args[0])
			return nil
		}),
	}
}
