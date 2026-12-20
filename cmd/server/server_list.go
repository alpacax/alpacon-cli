package server

import (
	"strings"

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
			var filters []string
			for _, tag := range tags {
				filter, err := tagFilter(tag)
				if err != nil {
					return err
				}
				filters = append(filters, filter)
			}
			alpaconClient, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Consider re-logging.", err)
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

func tagFilter(tag string) (string, error) {
	key, value, hasValue := strings.Cut(tag, "=")
	if strings.TrimSpace(key) == "" {
		return "", utils.NewUsageExitError("--tag requires a nonempty KEY or KEY=VALUE")
	}
	if strings.Contains(tag, ",") {
		return "", utils.NewUsageExitError("--tag cannot contain a comma because it separates filters. Repeat --tag for each condition.")
	}
	if strings.Contains(key, ":") && value == "" {
		return "", utils.NewUsageExitError("A --tag key with a colon needs a nonempty value. Use KEY=VALUE, for example --tag cloud:region=us-east-1.")
	}
	if hasValue {
		return key + ":" + value, nil
	}
	return key, nil
}
