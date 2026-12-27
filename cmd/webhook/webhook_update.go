package webhook

import (
	"github.com/alpacax/alpacon-cli/api/webhook"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newWebhookUpdateCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	return &cobra.Command{
		Use:   "update WEBHOOK",
		Short: "Update a webhook configuration",
		Long: `
	Update an existing webhook configuration in Alpacon.
	This command opens your editor with the current webhook data, allowing you to modify fields such as
	name, URL, SSL verification, and enabled status. After saving, the updated webhook information
	is displayed for verification.
	`,
		Example: `
	alpacon webhook update my-webhook
	`,
		Args: cobra.ExactArgs(1),
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			if err := ios.AgentInputError(""); err != nil {
				return err
			}
			webhookName := args[0]

			alpaconClient, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			webhookDetail, err := webhook.UpdateWebhook(alpaconClient, webhookName)
			if err != nil {
				if ios.ReportNoChanges(err) {
					return nil
				}
				return utils.NewExitError("Failed to update the webhook: %s.", err)
			}

			ios.Success("Webhook updated: %s", webhookName)
			return ios.PrintChangedJSON(webhookDetail, "Webhook %q was updated", webhookName)
		}),
	}
}
