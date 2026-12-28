package revoke

import (
	"github.com/alpacax/alpacon-cli/api/cert"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newRevokeApproveCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	return &cobra.Command{
		Use:   "approve REQUEST_ID",
		Short: "Approve a revoke request",
		Long: `
	Approves a pending certificate revoke request, advancing the request to the next step in
	the certificate revocation process.
	`,
		Example: `alpacon revoke approve 550e8400-e29b-41d4-a716-446655440000`,
		Args:    cobra.ExactArgs(1),
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			requestID := args[0]

			alpaconClient, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			_, err = cert.ApproveRevokeRequest(alpaconClient, requestID)
			if err != nil {
				return utils.NewExitError("Failed to approve the revoke request: %s.", err)
			}

			ios.Success("Revoke request approved. Run 'alpacon revoke ls' to verify status.")
			return nil
		}),
	}
}
