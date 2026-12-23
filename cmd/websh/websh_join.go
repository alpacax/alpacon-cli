package websh

import (
	"strings"

	"github.com/alpacax/alpacon-cli/api/websh"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newJoinCommand(newClient clientFactory) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "join [URL]",
		Short: "Join a shared Websh session",
		Long: `Join an existing shared Websh session using the provided URL and password.
Give the URL as an argument or with --url. Always quote it: the shell reads an
unquoted & as a command separator, and zsh reads ? as a filename pattern.`,
		Example: `  alpacon websh join "https://myws.us1.alpacon.io/websh/join?channel=550e8400-e29b-41d4-a716-446655440000&region=us1" -p my-session-pass
  alpacon websh join --url "https://myws.us1.alpacon.io/websh/join?channel=550e8400-e29b-41d4-a716-446655440000&region=us1" --password my-session-pass`,
		Args: cobra.MaximumNArgs(1),
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			url, err := joinURL(cmd, args)
			if err != nil {
				return err
			}
			password, _ := cmd.Flags().GetString("password")

			alpaconClient, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			session, err := websh.JoinWebshSession(alpaconClient, url, password)
			if err != nil {
				return utils.NewExitError("Failed to join the session: %s.", utils.InteractiveOnly(err, "join a Websh session"))
			}

			if err = websh.OpenSharedTerminal(alpaconClient, session); err != nil {
				return utils.NewExitErrorWithCode(utils.ExitCodeGeneralError, "Websh session ended with error: %s.", err)
			}
			return nil
		}),
	}
	cmd.Flags().String("url", "", "URL of the shared session to join, instead of the URL argument")
	cmd.Flags().StringP("password", "p", "", "Password for the shared session (required)")
	_ = cmd.MarkFlagRequired("password")
	return cmd
}

// joinURL returns the shared session URL from the argument or --url, exactly one of which must be given.
func joinURL(cmd *cobra.Command, args []string) (string, error) {
	url, _ := cmd.Flags().GetString("url")
	fromFlag := cmd.Flags().Changed("url")
	switch {
	case fromFlag && len(args) > 0:
		return "", utils.NewUsageExitError("Give the shared session URL once: as an argument or with --url, not both.")
	case len(args) > 0:
		url = args[0]
	case !fromFlag:
		return "", utils.NewUsageExitError("Provide the shared session URL, as an argument or with --url.")
	}
	if strings.TrimSpace(url) == "" {
		return "", utils.NewUsageExitError("The shared session URL is empty.")
	}
	return url, nil
}
