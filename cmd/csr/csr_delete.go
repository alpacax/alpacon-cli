package csr

import (
	"github.com/alpacax/alpacon-cli/api/cert"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newCsrDeleteCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "delete CSR_ID",
		Aliases: []string{"rm"},
		Short:   "Delete a CSR",
		Long: `
 	Removes a Certificate Signing Request from the system, 
	effectively canceling the request and any associated processing.
	`,
		Example: `
	alpacon csr delete 550e8400-e29b-41d4-a716-446655440000
	alpacon csr rm 550e8400-e29b-41d4-a716-446655440000
	alpacon csr delete 550e8400-e29b-41d4-a716-446655440000 -y
	`,
		Args: cobra.ExactArgs(1),
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			csrID := args[0]

			yes, _ := cmd.Flags().GetBool("yes")
			if !yes {
				if proceed, err := utils.Confirm("Delete CSR '%s'?", csrID); err != nil || !proceed {
					return err
				}
			}

			alpaconClient, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			err = cert.DeleteCSR(alpaconClient, csrID)
			if err != nil {
				return utils.NewExitError("Failed to delete the CSR: %s.", err)
			}

			ios.Success("CSR deleted: %s", csrID)
			return nil
		}),
	}
	cmd.Flags().BoolP("yes", "y", false, "Skip confirmation prompt")
	return cmd
}
