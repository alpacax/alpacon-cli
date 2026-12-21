package webftp

import (
	"strconv"
	"time"

	"github.com/alpacax/alpacon-cli/api/types"
	"github.com/alpacax/alpacon-cli/utils"
)

type WebFTPLogEntry struct {
	AddedAt  time.Time            `json:"added_at"`
	FileName string               `json:"file_name"`
	Action   string               `json:"action"`
	Size     *int64               `json:"size"`
	Success  bool                 `json:"success"`
	User     *types.UserSummary   `json:"user"`
	Server   *types.ServerSummary `json:"server"`
	RemoteIP string               `json:"remote_ip"`
	Message  string               `json:"message"`
}

type WebFTPLogAttributes struct {
	Server   string          `json:"server"`
	FileName string          `json:"file_name" table:"File Name"`
	Action   string          `json:"action"`
	Size     *transferSize   `json:"size"`
	Success  bool            `json:"success"`
	User     string          `json:"user"`
	RemoteIP string          `json:"remote_ip" table:"Remote IP"`
	Message  string          `json:"message" table:"-"`
	AddedAt  utils.Timestamp `json:"added_at" table:"Added At"`
}

// transferSize keeps the JSON byte count nullable and labels missing values in tables.
type transferSize int64

func (s *transferSize) String() string {
	if s == nil {
		return "unknown"
	}
	return strconv.FormatInt(int64(*s), 10)
}
