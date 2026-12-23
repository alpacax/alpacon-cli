package note

import (
	"github.com/alpacax/alpacon-cli/api/note"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newNoteCreateCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	var noteRequest note.NoteCreateRequest
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a note on the specified server",
		Long: `
	This command allows you to create a new note on a server. 
	You can specify the server name, note content, and privacy settings.
	`,
		Example: `
	alpacon note create
	alpacon note create -s my-server -c "hello world!" -p true
	`,
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			var err error
			if noteRequest.Server == "" {
				if err := ios.AgentInputError("--server"); err != nil {
					return err
				}
				if noteRequest.Server, err = utils.ReadRequiredInput("Server Name: "); err != nil {
					return err
				}
			}
			if noteRequest.Content == "" {
				if err := ios.AgentInputError("--content"); err != nil {
					return err
				}
				if noteRequest.Content, err = utils.ReadRequiredInput("Content(max 512 characters): "); err != nil {
					return err
				}
			}

			if len(noteRequest.Content) > 512 {
				const tooLong = "Note content exceeds the 512 character limit (current length: %d). Please shorten your note and try again"
				if cmd.Flags().Changed("content") {
					return utils.NewUsageExitError(tooLong, len(noteRequest.Content))
				}
				return utils.NewExitError(tooLong, len(noteRequest.Content))
			}

			alpaconClient, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			err = note.CreateNote(alpaconClient, noteRequest)
			if err != nil {
				return utils.NewExitError("Failed to create the new note: %s.", err)
			}

			ios.Success("Note created on server %s", noteRequest.Server)
			return nil
		}),
	}
	cmd.Flags().StringVarP(&noteRequest.Server, "server", "s", "", "Specify the server name where the note will be created.")
	cmd.Flags().StringVarP(&noteRequest.Content, "content", "c", "", "Enter the note content (up to 512 characters).")
	cmd.Flags().BoolVarP(&noteRequest.Private, "private", "p", false, "Set this flag to mark the note as private.")
	return cmd
}
