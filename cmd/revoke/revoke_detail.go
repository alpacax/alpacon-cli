package revoke

import (
	"github.com/alpacax/alpacon-cli/api/cert"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newRevokeDetailCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	return &cobra.Command{
		Use:     "describe REQUEST_ID",
		Aliases: []string{"desc"},
		Short:   "Show details of a revoke request",
		Long: `
	The describe command fetches and displays detailed information about a specific certificate
	revoke request, including its status, reason, and associated certificate details.
	`,
		Example: `
	alpacon revoke describe 550e8400-e29b-41d4-a716-446655440000
	alpacon revoke desc 550e8400-e29b-41d4-a716-446655440000
	`,
		Args: cobra.ExactArgs(1),
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			requestID := args[0]

			alpaconClient, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			requestDetail, err := cert.GetRevokeRequestDetail(alpaconClient, requestID)
			if err != nil {
				return utils.NewExitError("Failed to retrieve the revoke request details: %s.", err)
			}

			return ios.PrintJSON(requestDetail)
		}),
	}
}
