package csr

import (
	"github.com/alpacax/alpacon-cli/api/cert"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newCsrDetailCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	return &cobra.Command{
		Use:     "describe CSR_ID",
		Aliases: []string{"desc"},
		Short:   "Show details of a CSR",
		Long: `
	The describe command fetches and displays detailed information about a specific certificate signing request, 
	including its csr text, certificate authority and other relevant attributes. 
	`,
		Example: `
	alpacon csr describe 550e8400-e29b-41d4-a716-446655440000
	alpacon csr desc 550e8400-e29b-41d4-a716-446655440000
	`,
		Args: cobra.ExactArgs(1),
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			csrID := args[0]

			alpaconClient, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			csrDetail, err := cert.GetCSRDetail(alpaconClient, csrID)
			if err != nil {
				return utils.NewExitError("Failed to retrieve the csr details: %s.", err)
			}

			return ios.PrintJSON(csrDetail)
		}),
	}
}
