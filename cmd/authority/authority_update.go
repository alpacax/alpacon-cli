package authority

import (
	"github.com/alpacax/alpacon-cli/api/cert"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newAuthorityUpdateCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	return &cobra.Command{
		Use:   "update AUTHORITY",
		Short: "Update a certificate authority",
		Long: `
	Update the certificate authority information in Alpacon.
	This command opens your editor with the current authority data, allowing you to modify fields such as
	validity period, organization, and other settings. Not all fields may be editable depending on your permissions.
	After saving, the updated authority information is displayed for verification.
	`,
		Example: `
	alpacon authority update "Root CA"
	`,
		Args: cobra.ExactArgs(1),
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			if err := ios.AgentInputError(""); err != nil {
				return err
			}
			authorityName := args[0]

			alpaconClient, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			authorityID, err := cert.GetAuthorityIDByName(alpaconClient, authorityName)
			if err != nil {
				return utils.NewExitError("Failed to find authority: %s.", err)
			}

			authorityDetail, err := cert.UpdateAuthority(alpaconClient, authorityID)
			if err != nil {
				if ios.ReportNoChanges(err) {
					return nil
				}
				return utils.NewExitError("Failed to update the authority info: %s.", err)
			}

			ios.Success("Authority updated: %s", authorityName)
			return ios.PrintChangedJSON(authorityDetail, "Authority %q was updated", authorityName)
		}),
	}
}
