package exec

import (
	"github.com/alpacax/alpacon-cli/api/event"
	"github.com/alpacax/alpacon-cli/config"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newPurposeCommand(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	return &cobra.Command{
		Use:   "purpose JOB_ID PURPOSE",
		Short: "State what a held command is for",
		Long: `State what a held command is for, and send it back for reassessment.

When a command an agent submitted draws a verdict that would queue it for a
human, the server holds it and asks what the command is for instead of opening
an approval request. No one has been notified. Only you can answer the
request for a purpose. This states it, and the assessor then evaluates the
command once more, taking the purpose into account. Whatever that second verdict
is—run, hold for a human, or deny—is reached by exactly the path an unheld
command takes.

The server asks once per command. The request expires about a minute
after the server sends it. If you don't answer, that alone won't block the
command; it takes the ordinary path, and the chance to explain it is gone. A
late or second answer is refused.

Only the principal that submitted the command may answer. The card and the
assessor both read this text as the requester's own statement, so someone else
writing it would make the record false.

Write a purpose that states a fact specific to this host which the work session's
description does not already imply—clock skew against a certificate's notBefore
window, a duplicate config block overriding the edited value, contention for a
single JVM attach slot. General knowledge adds nothing the assessor does not
already have. A purpose cannot lower a command's intrinsic risk, cannot outrank
the session description, and cannot change whether the assessor can measure a
command's risk; an attempt to argue for a less restrictive decision is reported
separately and denied.

Prefer stating it up front with 'alpacon exec --purpose': the assessor then
evaluates the command on the first pass without requesting a purpose.

Exit code 2 means the argument count is wrong, the JOB_ID is not a UUID, or
the PURPOSE is blank or too long.
Exit code 1 covers every refusal from the server. A settled command and an answer
from the wrong principal share one server error, so this cannot report which
happened; read the command's state with 'alpacon exec logs JOB_ID' rather than
re-submitting it.`,
		Example: `  # Answer a purpose request reported by 'alpacon exec' (exit code 7)
  alpacon exec purpose 550e8400-e29b-41d4-a716-446655440000 \
    'The host clock is 40s ahead, so the renewed cert reads as not-yet-valid.'

  # State it up front instead, and skip the question entirely
  alpacon exec --purpose 'chronyd drifted; the cert reads as future-dated' \
    prod-web -- systemctl restart chronyd`,
		Args: cobra.ExactArgs(2),
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			jobID, purpose := args[0], args[1]

			if !utils.IsUUID(jobID) {
				return utils.NewUsageExitError("invalid JOB_ID %q: must be a UUID (e.g. 550e8400-e29b-41d4-a716-446655440000)", jobID)
			}
			// Same ceiling and wording as --purpose, counted the same way.
			purpose, msg := checkPurpose("PURPOSE", purpose)
			if msg != "" {
				return utils.NewUsageExitError("%s", msg)
			}

			authMethod := config.ResolveAuthMethod()

			alpaconClient, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Consider re-logging.", err)
			}

			if err = event.AnswerPurposeDemand(alpaconClient, jobID, purpose); err != nil {
				if wsErr := utils.WorkSessionExitError(err, utils.OperationCommand, "", authMethod, ""); wsErr != nil {
					return wsErr
				}
				// The server answers a settled command and a bystander's answer with
				// one code, so this cannot say which happened—which is exactly the
				// branch a machine consumer needs a field rather than prose for.
				ios.PrintPurposeRefused(jobID, err)
				return utils.NewSilentExitError(utils.ExitCodeGeneralError)
			}

			// The command re-enters judgment on the worker, so there is no verdict to
			// report here; naming where to read it keeps the caller off a resubmit.
			ios.PrintPurposeAccepted(jobID)
			return nil
		}),
	}
}
