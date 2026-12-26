package ftp

import (
	"encoding/json"
	"errors"
	"io"

	"github.com/alpacax/alpacon-cli/api"
	"github.com/alpacax/alpacon-cli/api/server"
	"github.com/alpacax/alpacon-cli/api/types"
	"github.com/alpacax/alpacon-cli/utils"
)

// readOnly wraps an io.Reader to hide io.ReadCloser so that
// http.NewRequest does not close the underlying file handle.
type readOnly struct{ io.Reader }

// TransferCompleted, TransferFailed, and TransferPending are transfer result statuses.
const (
	TransferCompleted = "completed"
	TransferFailed    = "failed"
	TransferPending   = "pending" // completion is unconfirmed
)

// TransferResult records a created transfer's last known outcome.
type TransferResult struct {
	Source      string `json:"source"`
	Destination string `json:"destination"`
	FileID      string `json:"file_id"`
	Status      string `json:"status"`
	Message     string `json:"message,omitempty"`
	kind        transferKind
	cause       error
	serverPath  string // the target path the server recorded for an upload
	account     string // the account the server reported running the transfer as
}

// Account returns the account the server reported running the transfer as, or "" when it named none.
func (r TransferResult) Account() string {
	return r.account
}

// Reason returns why the transfer failed, without the file name a batch puts before Message.
func (r TransferResult) Reason() string {
	if slot, ok := errors.AsType[*slotError](r.cause); ok {
		return slot.err.Error()
	}
	return r.Message
}

// StatusPath returns the transfer's status API path, or an empty string for an unusable FileID.
func (r TransferResult) StatusPath() string {
	id, err := api.RequireResponseID(r.FileID, r.kind.name)
	if err != nil {
		return ""
	}
	return transferStatusURL(r.kind, id)
}

type DownloadRequest struct {
	Path         string `json:"path"`
	Name         string `json:"name"`
	Server       string `json:"server"`
	Username     string `json:"username"`
	Groupname    string `json:"groupname"`
	ResourceType string `json:"resource_type"`
	WorkSession  string `json:"work_session,omitempty"`
}

type DownloadResponse struct {
	ID               string              `json:"id"`
	Name             string              `json:"name"`
	Path             string              `json:"path"`
	Size             int64               `json:"size"`
	Server           types.ServerSummary `json:"server"`
	User             string              `json:"user"`
	Username         string              `json:"username"`
	Groupname        string              `json:"groupname"`
	ExpiresAt        string              `json:"expires_at"`
	UploadURL        string              `json:"upload_url"`
	DownloadURL      string              `json:"download_url"`
	DownloadLinkPath *string             `json:"download_link_path"`
	Command          string              `json:"command"`
}

type DownloadedFile struct {
	Path string
	Size int64
}

type UploadResponse struct {
	nullUploadURL bool
	UploadHeaders json.RawMessage     `json:"upload_headers"`
	ID            string              `json:"id"`
	Name          string              `json:"name"`
	Path          string              `json:"path"`
	Size          int64               `json:"size"`
	Server        types.ServerSummary `json:"server"`
	User          string              `json:"user"`
	Username      string              `json:"username"`
	Groupname     string              `json:"groupname"`
	ExpiresAt     string              `json:"expires_at"`
	UploadURL     string              `json:"upload_url"`
	Command       string              `json:"command"`
	Multipart     *partsOffer         `json:"multipart"` // absent when the server takes only the single PUT
}

// UnmarshalJSON distinguishes a withheld upload URL (null) from a legacy
// response with no PUT step (an omitted field or an empty string).
func (r *UploadResponse) UnmarshalJSON(data []byte) error {
	type wire UploadResponse
	var response wire
	if err := json.Unmarshal(data, &response); err != nil {
		return err
	}
	*r = UploadResponse(response)
	if r.UploadURL == "" {
		grant := struct {
			URL *string `json:"upload_url"`
		}{URL: new(string)}
		if err := json.Unmarshal(data, &grant); err != nil {
			return err
		}
		r.nullUploadURL = grant.URL == nil
	}
	return nil
}

type TransferStatusResponse struct {
	Success   *bool   `json:"success"`
	Message   string  `json:"message"`
	ErrorCode string  `json:"error_code"`
	Integrity string  `json:"integrity"`
	Size      *int64  `json:"size"`
	SHA256    *string `json:"sha256"`
}

func (s TransferStatusResponse) succeeded() bool {
	return s.Success != nil && *s.Success
}

type UploadRequest struct {
	DeclaredSize   int64  `json:"declared_size"`
	ExpectedSHA256 string `json:"expected_sha256,omitempty"`
	Name           string `json:"name"`
	Path           string `json:"path"`
	Server         string `json:"server"`
	Username       string `json:"username"`
	Groupname      string `json:"groupname"`
	AllowOverwrite bool   `json:"allow_overwrite"`
	AllowUnzip     bool   `json:"allow_unzip"`
	Multipart      bool   `json:"multipart,omitempty"` // asks the server whether it takes the file in parts
	WorkSession    string `json:"work_session,omitempty"`
}

type BulkUploadRequest struct {
	Names          []string `json:"names"`
	Path           string   `json:"path"`
	Server         string   `json:"server"`
	Username       string   `json:"username"`
	Groupname      string   `json:"groupname"`
	AllowOverwrite bool     `json:"allow_overwrite"`
	AllowUnzip     bool     `json:"allow_unzip"`
	Multipart      bool     `json:"multipart,omitempty"`
	WorkSession    string   `json:"work_session,omitempty"`
}

type BulkUploadTriggerRequest struct {
	IDs []string `json:"ids"`
}

type BulkDownloadRequest struct {
	Path        []string `json:"path"`
	Server      string   `json:"server"`
	Username    string   `json:"username"`
	Groupname   string   `json:"groupname"`
	WorkSession string   `json:"work_session,omitempty"`
}

type BulkDownloadResponse struct {
	ID               string              `json:"id"`
	Name             string              `json:"name"`
	Path             []string            `json:"path"`
	Size             int64               `json:"size"`
	Server           types.ServerSummary `json:"server"`
	User             string              `json:"user"`
	Username         string              `json:"username"`
	Groupname        string              `json:"groupname"`
	ExpiresAt        string              `json:"expires_at"`
	UploadURL        string              `json:"upload_url"`
	DownloadURL      string              `json:"download_url"`
	DownloadLinkPath *string             `json:"download_link_path"`
	Command          string              `json:"command"`
}

// remoteFile is one remote path and its last element, split by the server's rules.
type remoteFile struct {
	path string
	name string
}

func newRemoteFile(remotePath string, srv server.ServerRef) remoteFile {
	path := remotePath
	if srv.Windows() {
		path = utils.WindowsWirePath(remotePath)
	}
	return remoteFile{path: path, name: utils.RemotePathBase(path, srv.Windows())}
}

// PendingCause joins pending transfer errors so callers can recover their refusal hints.
func PendingCause(results []TransferResult) error {
	var causes []error
	for _, r := range results {
		if r.Status == TransferPending && r.cause != nil {
			causes = append(causes, r.cause)
		}
	}
	return errors.Join(causes...)
}
