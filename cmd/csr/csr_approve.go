package csr

import (
	"github.com/alpacax/alpacon-cli/api/cert"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newCsrApproveCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	return &cobra.Command{
		Use:   "approve CSR_ID",
		Short: "Approve a CSR",
		Long: `
	Reviews and approves a pending Certificate Signing Request, 
	moving it forward in the signing process to eventually be issued as a valid certificate.
	`,
		Example: `alpacon csr approve 550e8400-e29b-41d4-a716-446655440000`,
		Args:    cobra.ExactArgs(1),
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			csrID := args[0]

			alpaconClient, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			_, err = cert.ApproveCSR(alpaconClient, csrID)
			if err != nil {
				return utils.NewExitError("Failed to approve the csr: %s.", err)
			}

			ios.Success("CSR approved. Run 'alpacon csr ls' to verify status.")
			return nil
		}),
	}
}
