package workspace

import (
	"fmt"

	"github.com/alpacax/alpacon-cli/client"
)

const (
	preferencesURL = "/api/workspaces/preferences/-/"
)

// GetPreferences retrieves the workspace preferences.
func GetPreferences(ac *client.AlpaconClient) ([]byte, error) {
	return getSettings(ac, preferencesURL, "workspace preferences")
}

// UpdatePreferences opens the current preferences in an editor and sends the changes.
func UpdatePreferences(ac *client.AlpaconClient) ([]byte, error) {
	data, err := editSettings(ac, preferencesURL, "workspace preferences")
	if err != nil {
		return nil, err
	}

	responseBody, err := ac.SendPatchRequest(preferencesURL, data)
	if err != nil {
		return nil, fmt.Errorf("failed to update workspace preferences: %w", err)
	}

	return responseBody, nil
}
