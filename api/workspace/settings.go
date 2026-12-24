package workspace

import (
	"fmt"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/utils"
)

// getSettings retrieves the settings at endpoint; name is what a failure calls them.
func getSettings(ac *client.AlpaconClient, endpoint, name string) ([]byte, error) {
	body, err := ac.SendGetRequest(endpoint)
	if err != nil {
		return nil, fmt.Errorf("failed to retrieve %s: %w", name, err)
	}
	return body, nil
}

// editSettings retrieves the settings at endpoint and returns them as edited in the user's editor.
func editSettings(ac *client.AlpaconClient, endpoint, name string) (any, error) {
	body, err := getSettings(ac, endpoint, name)
	if err != nil {
		return nil, err
	}
	return utils.ProcessEditedData(body)
}
