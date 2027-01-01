package security

import (
	"github.com/alpacax/alpacon-cli/api"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/utils"
)

const (
	commandACLURL       = "/api/security/command-acl/"
	serverACLURL        = "/api/security/server-acl/"
	serverACLBulkURL    = "/api/security/server-acl/bulk/"
	serverACLBulkDelURL = "/api/security/server-acl/bulk/delete/"
	fileACLURL          = "/api/security/file-acl/"
)

func GetCommandACLList(ac *client.AlpaconClient, tokenID string) ([]CommandACLResponse, error) {
	params := map[string]string{
		"token": tokenID,
	}
	return api.FetchAllPages[CommandACLResponse](ac, commandACLURL, params)
}

func addACL(ac *client.AlpaconClient, endpoint string, request any) error {
	body, status, err := ac.SendPostRequestWithStatus(endpoint, request)
	if err != nil {
		return err
	}
	if pending := utils.ParsePendingWrite(ac, status, body); pending != nil {
		return pending
	}
	return nil
}

func AddCommandACL(ac *client.AlpaconClient, request CommandACLRequest) error {
	return addACL(ac, commandACLURL, request)
}

func DeleteCommandACL(ac *client.AlpaconClient, commandACLID string) error {
	pathID, err := api.RequireID(commandACLID, "command ACL")
	if err != nil {
		return err
	}
	_, err = ac.SendDeleteRequest(api.IDURL(commandACLURL, pathID, "", nil))
	return err
}

func GetServerACLList(ac *client.AlpaconClient, tokenID string) ([]ServerACLAttributes, error) {
	params := map[string]string{"token": tokenID}
	raw, err := api.FetchAllPages[serverACLResponse](ac, serverACLURL, params)
	if err != nil {
		return nil, err
	}
	out := make([]ServerACLAttributes, len(raw))
	for i, r := range raw {
		out[i] = ServerACLAttributes{
			ID:         r.ID,
			TokenName:  r.TokenName,
			ServerName: r.Server.Name,
		}
	}
	return out, nil
}

func AddServerACL(ac *client.AlpaconClient, request ServerACLRequest) error {
	return addACL(ac, serverACLURL, request)
}

func BulkAddServerACL(ac *client.AlpaconClient, request ServerACLBulkRequest) error {
	return addACL(ac, serverACLBulkURL, request)
}

func BulkDeleteServerACL(ac *client.AlpaconClient, request ServerACLBulkRequest) error {
	_, err := ac.SendPostRequest(serverACLBulkDelURL, request)
	return err
}

func DeleteServerACL(ac *client.AlpaconClient, serverACLID string) error {
	pathID, err := api.RequireID(serverACLID, "server ACL")
	if err != nil {
		return err
	}
	_, err = ac.SendDeleteRequest(api.IDURL(serverACLURL, pathID, "", nil))
	return err
}

func GetFileACLList(ac *client.AlpaconClient, tokenID string) ([]FileACLResponse, error) {
	params := map[string]string{"token": tokenID}
	return api.FetchAllPages[FileACLResponse](ac, fileACLURL, params)
}

func AddFileACL(ac *client.AlpaconClient, request FileACLRequest) error {
	return addACL(ac, fileACLURL, request)
}

func DeleteFileACL(ac *client.AlpaconClient, fileACLID string) error {
	pathID, err := api.RequireID(fileACLID, "file ACL")
	if err != nil {
		return err
	}
	_, err = ac.SendDeleteRequest(api.IDURL(fileACLURL, pathID, "", nil))
	return err
}
