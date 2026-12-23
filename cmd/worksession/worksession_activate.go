package worksession

import (
	wsapi "github.com/alpacax/alpacon-cli/api/worksession"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newWorkSessionActivateCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	return &cobra.Command{
		Use:     "activate SESSION_ID",
		Short:   "Activate an approved work session",
		Args:    cobra.ExactArgs(1),
		Example: `  alpacon work-session activate 550e8400-e29b-41d4-a716-446655440000`,
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			ac, err := newClient()
			if err != nil {
				return utils.NewEnvelopeExitError(opActivate, err, "Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			if err := wsapi.ActivateWorkSession(ac, args[0]); err != nil {
				return utils.NewEnvelopeExitError(opActivate, err, "Failed to activate work session: %s.", err)
			}

			ios.Success("Work session %s activated.", args[0])
			return nil
		}),
	}
}
