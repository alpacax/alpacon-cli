package token

import (
	"github.com/alpacax/alpacon-cli/api/auth"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newTokenDeleteCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "delete TOKEN",
		Aliases: []string{"rm"},
		Short:   "Delete a specified API token",
		Long: `
	Removes an existing API token from the system. 
	This command requires the token name to identify the token to be deleted.
	`,
		Example: `
	alpacon token delete my-api-token
	alpacon token rm my-api-token
	alpacon token delete my-api-token -y
	`,
		Args: cobra.ExactArgs(1),
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			tokenID := args[0]

			yes, _ := cmd.Flags().GetBool("yes")
			if !yes {
				if proceed, err := utils.Confirm("Delete API token '%s'?", tokenID); err != nil || !proceed {
					return err
				}
			}

			alpaconClient, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			if !utils.IsUUID(tokenID) {
				tokenID, err = auth.GetAPITokenIDByName(alpaconClient, tokenID)
				if err != nil {
					return utils.NewExitError("Failed to delete the api token: %s.", err)
				}
			}

			err = auth.DeleteAPIToken(alpaconClient, tokenID)
			if err != nil {
				return utils.NewExitError("Failed to delete the api token: %s.", err)
			}

			ios.Success("API token deleted: %s", tokenID)
			return nil
		}),
	}
	cmd.Flags().BoolP("yes", "y", false, "Skip confirmation prompt")
	return cmd
}
