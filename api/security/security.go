package security

import (
	"github.com/alpacax/alpacon-cli/api"
	"github.com/alpacax/alpacon-cli/client"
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

func AddCommandACL(ac *client.AlpaconClient, request CommandACLRequest) error {
	_, err := ac.SendPostRequest(commandACLURL, request)
	return err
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
	_, err := ac.SendPostRequest(serverACLURL, request)
	return err
}

func BulkAddServerACL(ac *client.AlpaconClient, request ServerACLBulkRequest) error {
	_, err := ac.SendPostRequest(serverACLBulkURL, request)
	return err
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
	_, err := ac.SendPostRequest(fileACLURL, request)
	return err
}

func DeleteFileACL(ac *client.AlpaconClient, fileACLID string) error {
	pathID, err := api.RequireID(fileACLID, "file ACL")
	if err != nil {
		return err
	}
	_, err = ac.SendDeleteRequest(api.IDURL(fileACLURL, pathID, "", nil))
	return err
}
