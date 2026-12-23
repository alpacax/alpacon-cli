package server

import (
	"github.com/alpacax/alpacon-cli/api/server"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newServerDetailCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	return &cobra.Command{
		Use:     "describe SERVER",
		Aliases: []string{"desc"},
		Short:   "Show server details and all tags",
		Long:    "Show the full server response, including tag keys and values shortened in the server list.",
		Example: `
	alpacon server describe my-server
	alpacon server desc my-server
	`,
		Args: cobra.ExactArgs(1),
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			serverName := args[0]

			alpaconClient, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			serverDetail, err := server.GetServerDetail(alpaconClient, serverName)
			if err != nil {
				return utils.NewExitError("Failed to retrieve the server details: %s.", err)
			}

			return ios.PrintJSON(serverDetail)
		}),
	}
}
