package ftp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/alpacax/alpacon-cli/api"
	"github.com/alpacax/alpacon-cli/api/event"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/utils"
)

const failureWithoutReason = "the server reported the transfer failed without a reason"

type transferFailure struct{ code, message string }

func (e transferFailure) ErrorCode() string {
	if utils.IsServerErrorCode(e.code) && strings.HasPrefix(e.code, "webftp_") {
		return e.code
	}
	return ""
}
func (e transferFailure) ErrorSource() string { return "" }
func (e transferFailure) Error() string {
	if msg := utils.WebFTPMessage(e.code); msg != "" {
		return msg
	}
	if msg := safeTransferMessage(e.message); msg != "" {
		return msg
	}
	return failureWithoutReason
}

// commandReadFailure keeps an expired poll deadline out of the MFA retry loop.
type commandReadFailure struct{ error }

func (e commandReadFailure) Unwrap() error { return e.error }

func safeTransferMessage(message string) string {
	if mayNameURL.MatchString(message) || strings.Contains(strings.ToLower(message), "x-amz-") {
		return ""
	}
	return strings.TrimSpace(utils.SanitizeTerminalBlockKeepingTabs(message))
}

type downloadSource struct {
	id             api.PathID
	mint           bool
	legacyURL      string
	verifiedSize   *int64
	verifiedSHA256 *string
}

// checkBody reports mismatches as read errors so the atomic save cannot commit them.
func (link downloadSource) checkBody(body io.Reader) io.Reader {
	if link.verifiedSize == nil && link.verifiedSHA256 == nil {
		return body
	}
	r := &downloadReader{body: body, wantSize: link.verifiedSize, wantSHA256: link.verifiedSHA256}
	if link.verifiedSHA256 != nil {
		r.digest = sha256.New()
	}
	return r
}

type downloadReader struct {
	body       io.Reader
	wantSize   *int64
	wantSHA256 *string
	digest     hash.Hash
	size       int64
}

func (r *downloadReader) Read(p []byte) (int, error) {
	n, err := r.body.Read(p)
	r.size += int64(n)
	end := err == io.EOF || err == io.ErrUnexpectedEOF
	if r.wantSize != nil && (r.size > *r.wantSize || (end && r.size != *r.wantSize)) {
		return n, downloadMismatch("size")
	}
	if r.digest != nil {
		_, _ = r.digest.Write(p[:n])
		if end && hex.EncodeToString(r.digest.Sum(nil)) != *r.wantSHA256 {
			return n, downloadMismatch("SHA-256")
		}
	}
	return n, err
}

type downloadMismatch string

func (field downloadMismatch) Error() string { return string(field) + " mismatch" }

type downloadLink struct {
	URL string `json:"url"`
}

// url mints immediately before each GET. Only older transfers reuse a URL.
func (link downloadSource) url(ac *client.AlpaconClient) (string, error) {
	if !link.mint {
		return link.legacyURL, nil
	}
	body, err := ac.SendPostRequest(api.IDURL(downloadAPIURL, link.id, "download-link", nil), struct{}{})
	if err != nil {
		if utils.StructuredErrorCode(err) == "webftp_not_ready" {
			return "", fmt.Errorf("download transfer %s: %w", link.id, err)
		}
		return "", fmt.Errorf("failed to get download link: %w", err)
	}
	var response downloadLink
	if err := json.Unmarshal(body, &response); err != nil {
		return "", errors.New("invalid download link response")
	}
	return response.URL, nil
}

func downloadReadyFile(ac *client.AlpaconClient, serverID string, id api.PathID, command string, path *string, legacy string, fetch func(downloadSource) (int64, error)) (int64, error) {
	var cmdID api.PathID
	if command != "" {
		var err error
		cmdID, err = api.RequireResponseID(command, "command")
		if err != nil {
			return 0, err
		}
	}
	link := downloadSource{id: id, mint: path != nil}
	if path != nil {
		if *path != api.IDURL(downloadAPIURL, id, "download-link", nil) {
			return 0, errors.New("the server returned an invalid download link path")
		}
	} else {
		if legacy == "" {
			return 0, errors.New("no download URL available. Check the downloaded_file:download permission")
		}
		link.legacyURL = legacy
	}

	timeout := event.ExecutionTimeout()
	// A rejected command can leave status pending forever on older servers.
	// Observe commands only while pending. A successful command still needs
	// transfer success, and lack of command access must not block the copy.
	checkCommand := pendingCommandCheck(ac, serverID, cmdID, timeout)
	status, statusErr := pollTransfer(ac, serverID, downloadTransfer, id, timeout, time.Time{}, checkCommand)
	if statusErr != nil {
		if !isUnconfirmed(statusErr) && !isTransferPending(statusErr) {
			return 0, statusErr
		}
		statusErr = fmt.Errorf("download transfer status check failed: %w", statusErr)
		_, missing := utils.ParseErrorGateAndMissing(statusErr)
		if command == "" || utils.HTTPStatusCode(statusErr) != http.StatusForbidden || utils.StructuredErrorCode(statusErr) != utils.APITokenScopeMissing ||
			(len(missing) > 0 && !slices.Contains(missing, "downloaded_file:status")) {
			return 0, statusErr
		}
		// A token may allow the command and the file but lack status access.
		// Keep the file on command success and still report it as unconfirmed.
		if err := waitDownloadCommand(ac, serverID, cmdID, timeout); err != nil {
			return 0, err
		}
	} else if !status.succeeded() {
		// A command can explain an uncoded failure. A failed diagnostic must
		// never hide the transfer's own result or authorize a fetch.
		if command != "" {
			detail, err := event.GetCommandByID(ac, cmdID.String())
			if utils.IsAgentBlocked(err) {
				return 0, fmt.Errorf("%s; %w", status.Message, err)
			}
			if err == nil {
				if detail.IsRejected() {
					return 0, detail.Rejection()
				}
				if status.Message == failureWithoutReason {
					if cause := downloadCommandFailure(detail); cause != nil {
						return 0, cause
					}
				}
			}
		}
		return 0, errors.New(status.Message)
	} else if status.Integrity == "verified" {
		link.verifiedSize, link.verifiedSHA256 = status.Size, status.SHA256
	}
	var written int64
	if err := transferStep(ac, serverID, func() (err error) { written, err = fetch(link); return err }); err != nil {
		if mismatch, ok := errors.AsType[downloadMismatch](err); ok {
			return 0, fmt.Errorf("%w for file ID %s. Run alpacon cp with the original remote source and a local destination to download it again", mismatch, id)
		}
		return 0, err
	}
	return written, statusErr
}

func pendingCommandCheck(ac *client.AlpaconClient, serverID string, id api.PathID, timeout time.Duration) pendingCheck {
	if id.String() == "" {
		return nil
	}
	done := false
	untilDone := !event.ExecTimeoutSet() // a limit the user set ends the wait even while the command runs
	return func() (commandProgress, error) {
		if done {
			return commandProgress{}, nil
		}
		detail, err := event.GetCommandByID(ac, id.String())
		if err != nil {
			// Missing command visibility is permanent for this token. A later
			// poll can still see a rejection after an MFA or network error.
			switch utils.HTTPStatusCode(err) {
			case http.StatusNotFound:
				done = true
			case http.StatusForbidden:
				switch utils.StructuredErrorCode(err) {
				case "", utils.APITokenScopeMissing, "permission_denied":
					done = true
				}
			}
			return commandProgress{}, nil
		}
		detail, delivered, err := waitDownloadApproval(ac, serverID, id, detail, timeout)
		if untilDone && timedOutRunning(err) {
			return commandProgress{delivered, true}, nil // the approval wait's own run limit
		}
		if err != nil {
			return commandProgress{}, err
		}
		if event.IsRunningStatus(detail.Status) || detail.Status == "" {
			running := detail.Status != "" && !event.IsUndispatchedStatus(detail.Status)
			return commandProgress{delivered, running}, nil
		}
		done = true
		return commandProgress{delivered: delivered}, downloadCommandFailure(detail)
	}
}

func downloadCommandPoll(ac *client.AlpaconClient, serverID string, id api.PathID) event.CommandPoll {
	return event.CommandPoll{Client: ac, ID: id, Transfer: true, LossLimit: connectionLossLimit, RunRead: func(read func() error) error {
		return runTransferStep(ac, serverID, time.Time{}, func() error {
			err := read()
			if errors.Is(err, context.DeadlineExceeded) {
				return commandReadFailure{err}
			}
			return err
		}, nil, true)
	}}
}

func waitDownloadApproval(ac *client.AlpaconClient, serverID string, id api.PathID, detail event.EventDetails, timeout time.Duration) (event.EventDetails, time.Time, error) {
	var delivered time.Time
	if !event.IsAwaitingApprovalStatus(detail.Status) && !event.IsApprovedHandoff(detail) {
		return detail, delivered, nil
	}
	// The first delivered read starts the run, even if WaitCommand only
	// returns much later. A fast run may first be seen at completion.
	observe := func(d event.EventDetails, held bool) {
		if delivered.IsZero() && !held && !event.IsUndispatchedStatus(d.Status) {
			delivered = time.Now()
		}
	}
	detail, _, err := downloadCommandPoll(ac, serverID, id).Wait(detail, time.Now(), timeout, nil, observe)
	// The last approval refresh can return a terminal result with the prior timeout.
	terminal := detail.IsRejected() || event.IsCompletedStatus(detail.Status) || detail.Status == "success" || detail.Status == "failed" ||
		(event.IsStatusOnlyFailure(detail.Status) && !event.IsHeldStatus(detail))
	if _, timedOut := errors.AsType[*event.ClientTimeoutError](err); timedOut && terminal {
		err = nil
	}
	return detail, delivered, err
}

func timedOutRunning(err error) bool {
	timeout, ok := errors.AsType[*event.ClientTimeoutError](err)
	return ok && timeout.DuringRun()
}

func waitDownloadCommand(ac *client.AlpaconClient, serverID string, id api.PathID, timeout time.Duration) error {
	for {
		detail, err := downloadCommandPoll(ac, serverID, id).PollExecution()
		if err != nil {
			return err
		}
		detail, _, err = waitDownloadApproval(ac, serverID, id, detail, timeout)
		if timedOutRunning(err) && !event.ExecTimeoutSet() {
			continue // PollExecution follows a running command past the approval wait's run limit
		}
		if err != nil {
			return err
		}
		return downloadCommandFailure(detail)
	}
}
