package csr

import (
	certapi "github.com/alpacax/alpacon-cli/api/cert"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newCsrDownloadCrtCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "download-crt CSR_ID",
		Short: "Download the certificate for a CSR",
		Long: `
	Download the signed certificate associated with a CSR.
	The CSR must be in 'signed' status for the certificate to be available.
	Use 'alpacon csr ls' to check the status of your CSRs.`,
		Example: `
	alpacon csr download-crt 550e8400-e29b-41d4-a716-446655440000 --out=/path/to/certificate.crt`,
		Args: cobra.ExactArgs(1),
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			csrID := args[0]
			filePath, _ := cmd.Flags().GetString("out")
			if filePath == "" {
				if err := ios.AgentInputError("--out"); err != nil {
					return err
				}
				var err error
				if filePath, err = promptForCrtPath(); err != nil {
					return err
				}
			}

			alpaconClient, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			err = certapi.DownloadCertificateByCSR(alpaconClient, csrID, filePath)
			if err != nil {
				return utils.NewExitError("Failed to download the certificate: %s.", err)
			}

			ios.Success("Certificate downloaded: %s", filePath)
			return nil
		}),
	}
	var filePath string
	cmd.Flags().StringVarP(&filePath, "out", "o", "", "path where certificate should be stored")
	return cmd
}

func promptForCrtPath() (string, error) {
	return utils.ReadRequiredInput("Path to certificate (e.g., /path/to/certificate.crt): ")
}
