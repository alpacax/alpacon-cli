package iam

import (
	"errors"
	"fmt"

	"github.com/alpacax/alpacon-cli/api"
	"github.com/alpacax/alpacon-cli/api/iam"
	"github.com/alpacax/alpacon-cli/api/server"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newGroupCreateCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	return &cobra.Command{
		Use:   "create",
		Short: "Create a new group",
		Long: `
	Create a new group in Alpacon. 
	This command allows you to add a new group by specifying required group information such as name, servers, and other relevant details.
	`,
		Example: ` 
	alpacon group create
	`,
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			if err := ios.AgentInputError(""); err != nil {
				return err
			}

			alpaconClient, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			if err := alpaconClient.LoadCurrentUser(); err != nil {
				return utils.NewExitError("Failed to load current user: %s", err)
			}

			if alpaconClient.Privileges == "general" {
				return utils.NewExitError("You do not have permission to create groups.")
			}

			serverList, err := server.GetServerList(alpaconClient)
			if err != nil {
				return utils.NewExitError("Failed to retrieve the server list: %s", err)
			}

			groupRequest, err := promptForGroup(ios, serverList)
			if err != nil {
				return err
			}

			err = iam.CreateGroup(alpaconClient, groupRequest)
			if pending, ok := errors.AsType[*utils.PendingWrite](err); ok {
				return ios.PendingWriteExit(pending, "The group was created. Its server assignments are waiting for approval and have not been applied yet.", nil)
			}
			if err != nil {
				return utils.NewExitError("Failed to create the new group: %s", err)
			}

			ios.Success("Group created: %s", groupRequest.Name)
			return nil
		}),
	}
}

func promptForGroup(ios *utils.IOStreams, serverList []server.ServerAttributes) (iam.GroupCreateRequest, error) {
	var groupRequest iam.GroupCreateRequest
	var err error

	if groupRequest.Name, err = utils.ReadRequiredInput("Name(required): "); err != nil {
		return groupRequest, err
	}
	if groupRequest.DisplayName, err = utils.ReadRequiredInput("Display name(required): "); err != nil {
		return groupRequest, err
	}
	if groupRequest.Tags, err = utils.ReadInput("Tags(optional, Add tags to this group so that people can find it easily. Tags should start with \"#\" and be comma-separated.): "); err != nil {
		return groupRequest, err
	}
	if groupRequest.Description, err = utils.ReadInput("Description(optional): "); err != nil {
		return groupRequest, err
	}

	displayServers(ios, serverList)
	servers, err := selectServerIDs(serverList)
	if err != nil {
		return groupRequest, err
	}
	groupRequest.Servers = servers

	groupRequest.IsLdapGroup = utils.PromptForBool("LDAP status: ")

	return groupRequest, nil
}

func displayServers(ios *utils.IOStreams, serverList []server.ServerAttributes) {
	_, _ = fmt.Fprintln(ios.ErrOut, "Servers:")
	for i, server := range serverList {
		fmt.Fprintf(ios.ErrOut, "[%d] %s\n", i+1, server.Name)
	}
}

func selectServerIDs(serverList []server.ServerAttributes) ([]string, error) {
	chosenServers, err := utils.ReadInput("Select servers (e.g., 1,2): ")
	if err != nil {
		return nil, err
	}
	intServers, err := utils.ParseIntList(chosenServers)
	if err != nil {
		return nil, err
	}

	var serverIDs []string

	for _, serverIndex := range intServers {
		if serverIndex < 1 || serverIndex > len(serverList) {
			return nil, utils.NewExitError("Invalid server index: %d", serverIndex)
		}

		chosen := serverList[serverIndex-1]
		serverID, err := api.RequireResponseID(chosen.ID, "server")
		if err != nil {
			return nil, utils.NewExitError("Failed to select server %q: %s", chosen.Name, err)
		}
		serverIDs = append(serverIDs, serverID.String())
	}

	return serverIDs, nil
}
