package webftp

import (
	"fmt"

	"github.com/alpacax/alpacon-cli/api"
	"github.com/alpacax/alpacon-cli/api/iam"
	"github.com/alpacax/alpacon-cli/api/server"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/utils"
)

const (
	webftpLogURL = "/api/history/webftp-logs/"
)

func GetWebFTPLogList(ac *client.AlpaconClient, tail int, serverName string, userName string, action string) ([]WebFTPLogAttributes, error) {
	params := map[string]string{}
	if serverName != "" {
		serverID, err := server.GetServerIDByName(ac, serverName)
		if err != nil {
			return nil, fmt.Errorf("--server %q: %w", serverName, err)
		}
		params["server"] = serverID
	}
	if userName != "" {
		userID, err := iam.GetUserIDByName(ac, userName)
		if err != nil {
			return nil, fmt.Errorf("--user %q: %w", userName, err)
		}
		params["user"] = userID
	}
	if action != "" {
		params["action"] = action
	}

	// On error the entries read so far are still projected and returned.
	entries, err := api.FetchCursorPages[WebFTPLogEntry](ac, webftpLogURL, params, tail)

	var logList []WebFTPLogAttributes
	for _, entry := range entries {
		entryServerName := ""
		if entry.Server != nil {
			entryServerName = entry.Server.Name
		}
		entryUserName := ""
		if entry.User != nil {
			entryUserName = entry.User.Name
		}
		logList = append(logList, WebFTPLogAttributes{
			Server:   entryServerName,
			FileName: entry.FileName,
			Action:   entry.Action,
			Size:     (*transferSize)(entry.Size),
			Success:  entry.Success,
			User:     entryUserName,
			RemoteIP: entry.RemoteIP,
			Message:  entry.Message,
			AddedAt:  utils.RelativeTime(entry.AddedAt),
		})
	}

	return logList, err
}
