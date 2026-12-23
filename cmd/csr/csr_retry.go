package csr

import (
	"github.com/alpacax/alpacon-cli/api/cert"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newCsrRetryCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	return &cobra.Command{
		Use:   "retry CSR_ID",
		Short: "Retry a failed CSR",
		Long: `
	Retries a previously failed Certificate Signing Request,
	resubmitting it for processing in the signing pipeline.
	`,
		Example: `alpacon csr retry 550e8400-e29b-41d4-a716-446655440000`,
		Args:    cobra.ExactArgs(1),
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			csrID := args[0]

			alpaconClient, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			_, err = cert.RetryCSR(alpaconClient, csrID)
			if err != nil {
				return utils.NewExitError("Failed to retry the csr: %s.", err)
			}

			ios.Success("CSR retried. Run 'alpacon csr ls' to verify status.")
			return nil
		}),
	}
}
