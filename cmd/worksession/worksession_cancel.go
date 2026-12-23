package worksession

import (
	wsapi "github.com/alpacax/alpacon-cli/api/worksession"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newWorkSessionCancelCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	return &cobra.Command{
		Use:   "cancel SESSION_ID",
		Short: "Withdraw your own pending work session request",
		Long: `Withdraw your own pending work session request. If you're a superuser,
use the web console to cancel someone else's pending request.`,
		Args:    cobra.ExactArgs(1),
		Example: `  alpacon work-session cancel 550e8400-e29b-41d4-a716-446655440000`,
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			ac, err := newClient()
			if err != nil {
				return utils.NewEnvelopeExitError(opCancel, err, "Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			if err := wsapi.CancelWorkSession(ac, args[0]); err != nil {
				return utils.NewEnvelopeExitError(opCancel, err, "Failed to cancel work session: %s.", err)
			}

			output := newWorkSessionCancelOutput(args[0])
			if ios.IsJSON() {
				return printWorkSessionMutationJSON(ios, output)
			}
			ios.Success("%s", output.Message)
			return nil
		}),
	}
}
