package note

import (
	"github.com/alpacax/alpacon-cli/api/note"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newNoteUpdateCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	return &cobra.Command{
		Use:   "update NOTE_ID",
		Short: "Update a note",
		Long: `
	Update an existing note in Alpacon.
	This command opens your editor with the current note data, allowing you to modify fields such as
	content and privacy settings. After saving, the updated note information is displayed for verification.
	`,
		Example: `
	alpacon note update 550e8400-e29b-41d4-a716-446655440000
	`,
		Args: cobra.ExactArgs(1),
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			if err := ios.AgentInputError(""); err != nil {
				return err
			}
			noteID := args[0]

			alpaconClient, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			noteDetail, err := note.UpdateNote(alpaconClient, noteID)
			if err != nil {
				if ios.ReportNoChanges(err) {
					return nil
				}
				return utils.NewExitError("Failed to update the note: %s.", err)
			}

			ios.Success("Note updated: %s", noteID)
			return ios.PrintChangedJSON(noteDetail, "Note %q was updated", noteID)
		}),
	}
}
