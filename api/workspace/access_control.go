package workspace

import (
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/utils"
)

const (
	accessControlURL = "/api/workspaces/access-control/-/"
)

// GetAccessControl retrieves the workspace access control settings.
func GetAccessControl(ac *client.AlpaconClient) ([]byte, error) {
	return getSettings(ac, accessControlURL, "access control settings")
}

// EditAccessControl retrieves current settings and opens them in an editor for editing.
// Returns the edited data ready to be sent as a PATCH request.
func EditAccessControl(ac *client.AlpaconClient) (any, error) {
	return editSettings(ac, accessControlURL, "access control settings")
}

// PatchAccessControl sends the edited access control settings to the server. The error is only
// tagged with utils.MarkSubmission, so ParseErrorResponse still reads its structure.
func PatchAccessControl(ac *client.AlpaconClient, data any) ([]byte, error) {
	body, err := ac.SendPatchRequest(accessControlURL, data)
	return body, utils.MarkSubmission(err)
}
