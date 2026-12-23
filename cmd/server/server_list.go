package server

import (
	"github.com/alpacax/alpacon-cli/api/server"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newServerListCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	var tags []string
	cmd := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List servers",
		Long: `List servers that match every --tag filter. Use KEY to check for a tag
or KEY=VALUE to match its value. A key containing a colon needs a nonempty
value. Values cannot contain commas.

On servers that support filtering by keys containing a colon,
--tag cloud:region=us-east-1 matches either cloud:region=us-east-1 or
cloud=region:us-east-1. Older servers split the filter at the first colon
and match only cloud=region:us-east-1.

The table shows up to two tags, with cloud: keys last. The JSON list omits
tags. Run alpacon server describe SERVER for all tags.`,
		Example: `  alpacon server ls
  alpacon server ls --tag env=prod --tag team
  alpacon server ls --tag cloud:region=us-east-1`,
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			if len(args) != 0 {
				return utils.NewUsageExitError("server ls accepts no positional arguments. Repeat --tag for each condition.")
			}
			filters, err := utils.ParseTagFilters(tags)
			if err != nil {
				return err
			}
			alpaconClient, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			serverList, err := server.GetServerList(alpaconClient, filters...)
			if err != nil {
				return utils.NewExitError("Failed to retrieve the servers: %s.", err)
			}

			return ios.PrintTable(serverList)
		}),
	}
	cmd.Flags().StringArrayVar(&tags, "tag", nil, "Match KEY or KEY=VALUE (repeat to require every tag)")
	return cmd
}
