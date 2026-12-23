package csr

import (
	"github.com/alpacax/alpacon-cli/api/cert"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newCsrDenyCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	return &cobra.Command{
		Use:   "deny CSR_ID",
		Short: "Deny a CSR awaiting a decision",
		Long: `
	Rejects a Certificate Signing Request that is still awaiting a decision
	(status 'requested') and marks it as denied.
	A request the CA is already signing (status 'signing') cannot be denied:
	the server refuses it with 400 'cert_request_in_progress'.
	`,
		Example: `alpacon csr deny 550e8400-e29b-41d4-a716-446655440000`,
		Args:    cobra.ExactArgs(1),
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			csrID := args[0]

			alpaconClient, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			_, err = cert.DenyCSR(alpaconClient, csrID)
			if err != nil {
				return utils.NewExitError("Failed to deny the csr: %s.", err)
			}

			ios.Success("CSR denied. Run 'alpacon csr ls' to verify status.")
			return nil
		}),
	}
}
