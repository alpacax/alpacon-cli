package ftp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	pathpkg "path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alpacax/alpacon-cli/api"
	"github.com/alpacax/alpacon-cli/api/event"
	"github.com/alpacax/alpacon-cli/api/mfa"
	"github.com/alpacax/alpacon-cli/api/server"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/httpclient"
	"github.com/alpacax/alpacon-cli/utils"
)

type transferPendingError struct{ error }

func (e *transferPendingError) Unwrap() error { return e.error }

// isTransferPending reports whether err only says the wait ended before the transfer settled.
func isTransferPending(err error) bool {
	_, pending := errors.AsType[*transferPendingError](err)
	return pending
}

func unlessPending(err error) error {
	if isTransferPending(err) {
		return nil
	}
	return err
}

// unconfirmedError is a step after the server accepted the transfer that failed without saying how
// the transfer ended, so it may have run either way; unlike a timeout, its error still ends the command.
type unconfirmedError struct{ error }

func (e *unconfirmedError) Unwrap() error { return e.error }

// sendTrigger runs send, the request that starts an upload the server already created, and marks
// its error unconfirmed when the server may have acted on it.
func sendTrigger(ctx context.Context, send func(ctx context.Context) ([]byte, error)) error {
	// Nothing is sent before the dial and the TLS handshake end. An answered attempt followed by another
	// hop was redirected, so it may have acted; a hop after a token renewal is the client's resend instead.
	var connected, answered, unanswered, renewed, redirected atomic.Bool
	ctx = httptrace.WithClientTrace(client.WithRenewalNotice(ctx, func() { renewed.Store(true) }), &httptrace.ClientTrace{
		GetConn: func(string) {
			switch {
			case !connected.Swap(false):
			case !answered.Swap(false):
				unanswered.Store(true)
			case !renewed.Swap(false):
				redirected.Store(true)
			}
		},
		GotConn:              func(httptrace.GotConnInfo) { connected.Store(true) },
		GotFirstResponseByte: func() { answered.Store(true) },
	})
	_, err := send(ctx)
	if err != nil && (unanswered.Load() || redirected.Load()) {
		return &unconfirmedError{err}
	}
	return unconfirmedIfAccepted(err, connected.Load())
}

func unconfirmedIfAccepted(err error, connected bool) error {
	if err == nil {
		return nil
	}
	status := utils.HTTPStatusCode(err)
	switch {
	case status >= 200 && status < 400, // a redirect the client refused to follow still answered the trigger
		status == http.StatusBadGateway, status == http.StatusGatewayTimeout, // a gateway error can arrive after the server acts
		status == 0 && connected:
		return &unconfirmedError{err}
	}
	return err
}

const (
	uploadAPIURL         = "/api/webftp/uploads/"
	uploadBulkAPIURL     = "/api/webftp/uploads/bulk/"
	uploadBulkTriggerURL = "/api/webftp/uploads/bulk-upload/"
	downloadAPIURL       = "/api/webftp/downloads/"
	downloadBulkAPIURL   = "/api/webftp/downloads/bulk/"

	backoffFactor = 2

	pollTick = 250 * time.Millisecond

	downloadMaxAttempts = 100

	// A server that answered "too many requests" is not persuaded by more of them,
	// and without Retry-After the window is a guess—so this errs small.
	throttledMaxAttempts = 10

	maxDrainedErrorBody = 8 << 10

	basePollTimeout    = 30 * time.Second
	perFilePollTimeout = 10 * time.Second
	perMBPollTimeout   = 5 * time.Second

	connectionLossLimit = 5 * time.Minute // how long a wait that can take hours rides through a lost connection

	bulkUploadConcurrency = 4 // uploads transfer payload bytes, keep low
	bulkPollConcurrency   = 8 // status polls are lightweight, allow more
)

// A brief blip recovers fast, while downloadMaxAttempts still spans ~99s.
// var, not const, so tests can shorten them.
var (
	initialDownloadRetryDelay = 250 * time.Millisecond
	maxDownloadRetryDelay     = time.Second
)

// backoffDelay returns initial doubled once per 0-based attempt, capped at limit.
func backoffDelay(attempt int, initial, limit time.Duration) time.Duration {
	d := min(initial, limit)
	for range attempt {
		d *= backoffFactor
		if d >= limit {
			return limit
		}
	}
	return d
}

type transferKind struct {
	name, apiURL string
	longWait     bool // the result can take hours, so a lost connection ends the wait only after connectionLossLimit
}

var (
	uploadTransfer   = transferKind{name: "upload", apiURL: uploadAPIURL}
	partsTransfer    = transferKind{name: "upload", apiURL: uploadAPIURL, longWait: true}
	downloadTransfer = transferKind{name: "download", apiURL: downloadAPIURL}
)

func transferStatusURL(kind transferKind, id api.PathID) string {
	return api.IDURL(kind.apiURL, id, "status", nil)
}

// Keep command and transfer outcomes out of the status request's MFA
// retry loop. pollTransfer returns the original error to the caller.
type terminalFailure struct{ error }

// commandProgress is what a pending transfer's command says about the wait.
type commandProgress struct {
	delivered time.Time // when a command held for approval was delivered, which starts a new execution window
	running   bool      // the agent is still working
}

type pendingCheck func() (commandProgress, error)

// maxRunningWait bounds the wait for a running command when the user set no limit. It outlasts the
// server's own limit for the largest transfer, so it only ends a wait the server never closes.
const maxRunningWait = 10 * time.Hour

func statusNotReady(err error) bool {
	return utils.HTTPStatusCode(err) == http.StatusConflict && utils.StructuredErrorCode(err) == "webftp_not_ready"
}

func pollTransferStatus(ac *client.AlpaconClient, kind transferKind, id api.PathID, timeout, tick time.Duration, onPending pendingCheck) (TransferStatusResponse, error) {
	statusURL := transferStatusURL(kind, id)

	start := time.Now()
	deadline := start.Add(timeout)
	budget := utils.NewThrottleBudget(timeout)
	failures := 0
	throttles := 0
	longWait := kind.longWait
	var firstLoss time.Time
	// lastThrottle is the 429 the latest poll got, if it got one, so a poll
	// that times out while throttled still carries the server's hint.
	var lastThrottle error

	// Checked before every request, since time.Sleep can oversleep the deadline.
	for time.Now().Before(deadline) {
		// A running transfer answers 200 with "success": null; only true or
		// false is terminal.
		respBody, err := ac.SendGetRequest(statusURL)
		var delay time.Duration
		lastThrottle = nil
		switch {
		case err == nil || statusNotReady(err):
			failures, throttles, firstLoss = 0, 0, time.Time{}
			// A not-ready response has the same meaning as null success.
			var statusResp TransferStatusResponse
			if err == nil {
				if err := json.Unmarshal(respBody, &statusResp); err != nil {
					return TransferStatusResponse{}, fmt.Errorf("failed to parse transfer status response: %w", err)
				}
			}
			if statusResp.Success != nil {
				if !*statusResp.Success {
					if statusResp.ErrorCode != "" {
						return TransferStatusResponse{}, terminalFailure{transferFailure{statusResp.ErrorCode, statusResp.Message}}
					}
					statusResp.Message = safeTransferMessage(statusResp.Message)
					if statusResp.Message == "" {
						statusResp.Message = failureWithoutReason
					}
				}
				return statusResp, nil
			}
			if onPending != nil {
				command, err := onPending()
				if err != nil {
					return TransferStatusResponse{}, terminalFailure{err}
				}
				if !command.delivered.IsZero() {
					start = command.delivered
					deadline = start.Add(timeout)
					budget.Reset()
				}
				longWait = longWait || command.running
				if command.running && !event.ExecTimeoutSet() && time.Since(start) < maxRunningWait {
					deadline = time.Now().Add(timeout)
				}
			}
			delay = utils.NextPollTick(tick, time.Since(start))
		case !utils.IsTransientRequestError(err):
			return TransferStatusResponse{}, fmt.Errorf("failed to check transfer status: %w", err)
		case utils.HTTPStatusCode(err) == http.StatusTooManyRequests:
			lastThrottle, firstLoss = err, time.Time{} // an answer, so the connection is back
			delay = utils.NextPollBackoff(tick, throttles, utils.RetryAfter(err))
			throttles++
			budget.WarnThrottled(delay)
			if newDeadline, extended := budget.Extend(deadline, delay); extended {
				deadline = newDeadline
			}
		default:
			failures++
			if firstLoss.IsZero() {
				firstLoss = time.Now()
			}
			code := utils.StructuredErrorCode(err)
			ridesOut := longWait && (code == "" || code == utils.WebFTPStorageUnavailable) && time.Since(firstLoss) < connectionLossLimit
			if failures >= utils.MaxConsecutivePollFailures && !ridesOut {
				return TransferStatusResponse{}, fmt.Errorf("failed to check transfer status: %w", err)
			}
			delay = utils.NextPollBackoff(tick, failures-1, utils.RetryAfter(err))
		}

		if !time.Now().Add(delay).Before(deadline) {
			break
		}
		time.Sleep(delay)
	}

	if err := ac.AgentBlock(); err != nil { // met by another transfer
		return TransferStatusResponse{}, fmt.Errorf("failed to check transfer status: %w", err)
	}
	timedOut := fmt.Sprintf("transfer status polling timed out after %v", timeout)
	return TransferStatusResponse{}, &transferPendingError{utils.HintOnly(timedOut, lastThrottle)}
}

// putUpload refuses a missing grant and the workspace multipart endpoint.
// Only the storage service accepts a raw PUT.
func putUpload(ctx context.Context, ac *client.AlpaconClient, response UploadResponse, id api.PathID, file io.Reader, size int64) error {
	if response.UploadURL == "" {
		if !response.nullUploadURL {
			return nil // Legacy uploads without a PUT still need the trigger.
		}
		if bytes.Equal(response.UploadHeaders, []byte("null")) {
			return errors.New("unsupported upload transport: this server requires multipart uploads")
		}
		return errors.New("no upload URL available. Check the upload permission")
	}
	var headers map[string]string
	if len(response.UploadHeaders) > 0 {
		if err := json.Unmarshal(response.UploadHeaders, &headers); err != nil {
			return errors.New("invalid upload headers")
		}
	}
	return uploadToS3(ctx, ac, response.UploadURL, file, size, headers, triggerPathOf(id))
}

// triggerPathOf is the path that starts the upload, which must never be taken for storage. A workspace
// rename can leave it on another host, and the same host can also serve raw storage under another path.
func triggerPathOf(id api.PathID) string {
	// URL.Path is decoded. IDURL always produces a valid escaped path.
	path, _ := url.PathUnescape(api.IDURL(uploadAPIURL, id, "upload", nil))
	return path
}

// uploadToS3 sends the exact body and the storage headers supplied at create.
func uploadToS3(ctx context.Context, ac *client.AlpaconClient, uploadURL string, file io.Reader, size int64, headers map[string]string, triggerPath string) error {
	// A non-nil reader with length zero means unknown length to net/http.
	if size == 0 {
		file = http.NoBody
	}
	f, isFile := osFileFrom(file)
	if isFile {
		file = readOnly{f}
	}
	// Reuse the open file even if its original path changes during a redirect.
	var again func() io.Reader
	if isFile {
		again = func() io.Reader { return io.NewSectionReader(f, 0, size) }
	}
	return putObject(ctx, ac, uploadURL, file, again, size, headers, triggerPath)
}

// unsendableError is a storage link refused before anything was sent to it.
type unsendableError struct{ error }

func (e *unsendableError) Unwrap() error { return e.error }

// storageError is storage's own refusal of a PUT. It deliberately offers no HTTPStatusCode, which
// would let a caller take it for the workspace's answer.
type storageError struct {
	status     int
	retryAfter time.Duration
}

func (e *storageError) Error() string { return fmt.Sprintf("upload failed with status %d", e.status) }

// putObject PUTs size bytes of body to a presigned URL. again, when set, supplies the body anew for a redirect.
func putObject(ctx context.Context, ac *client.AlpaconClient, target string, body io.Reader, again func() io.Reader, size int64, headers map[string]string, triggerPath string) error {
	storage, err := httpclient.ForTransfer(ac.HTTPClient, target, func(target *url.URL) error {
		if target.Path == triggerPath {
			return errors.New("unsupported upload transport: this server requires multipart uploads")
		}
		return nil
	})
	if err != nil {
		return &unsendableError{err}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, target, body)
	if err != nil {
		return &unsendableError{utils.RedactURLErrorHostOnly(err)}
	}
	req.ContentLength = size
	for name, value := range headers {
		if strings.HasPrefix(strings.ToLower(name), "x-amz-") {
			req.Header.Set(name, value)
		}
	}
	if again != nil {
		req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(again()), nil }
	}

	resp, err := storage.Do(req)
	if err != nil {
		// The URL is presigned: its query holds a live signature.
		return utils.WithRedirectStatus(utils.RedactURLErrorHostOnly(err), resp)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		httpclient.DrainTransferError(resp.Body, maxDrainedErrorBody)
		return &storageError{resp.StatusCode, utils.RetryAfterFromHeader(resp.Header)}
	}
	return nil
}

func osFileFrom(r io.Reader) (*os.File, bool) {
	switch v := r.(type) {
	case *os.File:
		return v, true
	case readOnly:
		f, ok := v.Reader.(*os.File)
		return f, ok
	}
	return nil, false
}

func uploadResponseLabel(resp UploadResponse) string {
	if resp.Name != "" {
		return resp.Name
	}
	return resp.ID
}

// slotError names the file of a batch its error belongs to.
type slotError struct {
	label string
	err   error
}

func (e *slotError) Error() string { return e.label + ": " + e.err.Error() }

func (e *slotError) Unwrap() error { return e.err }

func snapshotBody(f io.Reader) (*os.File, int64, func(), error) {
	return utils.SpoolToTempFile("alpacon-upload-*", func(w io.Writer) error {
		_, err := io.Copy(w, f)
		return err
	})
}

// bulkUploadSource prepares a batch after its create. Bulk requests send names only.
type bulkUploadSource func() (files []io.Reader, sizes []int64, cleanup func(), err error)

func executeSingleUpload(ac *client.AlpaconClient, request *UploadRequest, file io.ReadSeeker) (TransferResult, error) {
	size, err := file.Seek(0, io.SeekEnd)
	if err != nil {
		return TransferResult{}, err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return TransferResult{}, err
	}
	if size > uploadSizeLimit && !request.Multipart {
		return TransferResult{}, errUploadTooLarge
	}
	// Over the limit only an upload in parts is possible, and each part carries its own digest.
	if size <= uploadSizeLimit {
		digest := sha256.New()
		if size, err = io.Copy(digest, file); err != nil {
			return TransferResult{}, err
		}
		if _, err = file.Seek(0, io.SeekStart); err != nil {
			return TransferResult{}, err
		}
		request.ExpectedSHA256 = fmt.Sprintf("%x", digest.Sum(nil))
	}
	request.DeclaredSize = size
	respBody, err := ac.SendPostRequest(uploadAPIURL, request)
	if err != nil {
		if size > uploadSizeLimit && utils.StructuredErrorCode(err) == utils.WebFTPFileTooLarge {
			err = utils.Reword(err, fmt.Sprintf("the server refused a file of %d bytes. A file over 5 GiB (%d bytes) needs an Alpacon server and an Alpamon agent "+
				"that take uploads in parts, and the server sets the largest size it takes", size, uploadSizeLimit))
		}
		return TransferResult{}, utils.MarkSubmission(err)
	}
	// The server accepted the upload; what fails after it is returned untagged,
	// so it never uploads again.
	return completeSingleUpload(ac, request.Server, respBody, file, size, request.AllowUnzip)
}

// completeSingleUpload sends the file to the slot the server created, starts
// the transfer and waits for it. Each request after the create is its own retry
// unit (transferStep): an MFA refusal of one is retried alone. The result has
// no FileID when the response names no usable transfer.
func completeSingleUpload(ac *client.AlpaconClient, serverID string, respBody []byte, file io.Reader, size int64, unzip bool) (TransferResult, error) {
	var response UploadResponse
	if err := json.Unmarshal(respBody, &response); err != nil {
		return TransferResult{}, err
	}
	pathID, err := api.RequireResponseID(response.ID, "upload")
	if err != nil {
		return TransferResult{}, err
	}
	err = sendSingleUpload(ac, serverID, response, pathID, file, size, unzip)
	result := settledResult(uploadTransfer, pathID.String(), err)
	result.serverPath, result.account = response.Path, response.Username
	return result, utils.WithCreatedSteps(err, transferStepDone(uploadTransfer, pathID))
}

func sendSingleUpload(ac *client.AlpaconClient, serverID string, response UploadResponse, pathID api.PathID, file io.Reader, size int64, unzip bool) error {
	if size > uploadSizeLimit && response.Multipart == nil {
		return errPartsUnsupported
	}
	run := newUploadRun(ac, serverID)
	inParts, err := run.store(response, pathID, file, size)
	if err == nil {
		var files []*partsFile
		if inParts != nil {
			files = []*partsFile{inParts}
		}
		triggerURL := api.IDURL(uploadAPIURL, pathID, "upload", nil)
		err = run.trigger(func(ctx context.Context) ([]byte, error) {
			return ac.SendGetRequestWithContext(ctx, triggerURL)
		}, files)
	}
	if err := run.finish(err); err != nil {
		return err
	}

	var status TransferStatusResponse
	if inParts != nil {
		status, err = pollTransfer(ac, serverID, partsTransfer, pathID, partsPollTimeout(size, unzip), time.Time{}, nil)
	} else {
		status, err = pollTransfer(ac, serverID, uploadTransfer, pathID, calcPollTimeout(1, size), time.Time{}, nil)
	}
	if err != nil {
		if !isUnconfirmed(err) && !isTransferPending(err) {
			return err
		}
		return fmt.Errorf("upload transfer status check failed: %w", err)
	}
	if !status.succeeded() {
		return errors.New(status.Message)
	}

	return nil
}

func executeBulkUpload(ac *client.AlpaconClient, request *BulkUploadRequest, files []io.Reader, sizes []int64) ([]TransferResult, error) {
	return executeBulkUploadFrom(ac, request, func() ([]io.Reader, []int64, func(), error) {
		return files, sizes, func() {}, nil
	})
}

func executeBulkUploadFrom(ac *client.AlpaconClient, request *BulkUploadRequest, open bulkUploadSource) ([]TransferResult, error) {
	respBody, err := ac.SendPostRequest(uploadBulkAPIURL, request)
	if err != nil {
		return nil, utils.MarkSubmission(err)
	}
	// The server accepted the uploads; what fails after it is returned untagged,
	// so it never uploads again.
	return completeBulkUpload(ac, request.Server, respBody, open, request.AllowUnzip)
}

// completeBulkUpload sends each file to the slot the server created for it,
// starts the transfers and waits for them. Each request after the create is its
// own retry unit (transferStep). A transfer still pending when its wait ends
// is a result, not a failure.
func completeBulkUpload(ac *client.AlpaconClient, serverID string, respBody []byte, open bulkUploadSource, unzip bool) (_ []TransferResult, err error) {
	var responses []UploadResponse
	if err := json.Unmarshal(respBody, &responses); err != nil {
		return nil, err
	}
	var done []utils.CreatedStep
	defer func() { err = utils.WithCreatedSteps(err, done...) }()
	pathIDs := make([]api.PathID, len(responses))
	var unusable error
	for i := range responses {
		pathID, err := api.RequireResponseID(responses[i].ID, "upload")
		if err != nil {
			unusable, responses[i].ID = err, ""
			continue
		}
		pathIDs[i] = pathID
		responses[i].ID = pathID.String()
		done = append(done, transferStepDone(uploadTransfer, pathID))
	}
	results := make([]TransferResult, len(responses))
	settle := func(i int, err error) {
		results[i] = settledResult(uploadTransfer, responses[i].ID, err)
		results[i].serverPath, results[i].account = responses[i].Path, responses[i].Username
	}
	failAll := func(err error) ([]TransferResult, error) {
		for i := range results {
			if results[i].Status == "" {
				settle(i, err)
			}
		}
		return results, err
	}
	if unusable != nil {
		for i := range results {
			if responses[i].ID != "" {
				settle(i, errors.New("not started: the server returned an unusable ID for another file in the batch"))
			}
		}
		return results, unusable
	}

	files, sizes, cleanup, err := open()
	if err != nil {
		return failAll(err)
	}
	defer cleanup()

	if len(responses) != len(files) {
		return failAll(fmt.Errorf("server returned %d upload slots but %d files were provided", len(responses), len(files)))
	}

	ids := make([]string, len(responses))
	anyParts := false
	for i, resp := range responses {
		ids[i] = resp.ID
		if sizes[i] > uploadSizeLimit && resp.Multipart == nil { // nothing is sent for a batch that cannot finish
			return failAll(&slotError{uploadResponseLabel(resp), errPartsUnsupported})
		}
		anyParts = anyParts || resp.wantsParts(sizes[i])
	}

	run := newUploadRun(ac, serverID)
	inParts := make([]*partsFile, len(responses))
	uploadErrs := runConcurrent(len(responses), bulkUploadConcurrency, func(i int) error {
		resp := responses[i]
		var err error
		if inParts[i], err = run.store(resp, pathIDs[i], files[i], sizes[i]); err != nil {
			if anyParts { // an upload in parts can take hours the failed batch would waste
				run.fail(pathIDs[i], err)
			}
			if errors.Is(err, errOtherFileFailed) || errors.Is(err, errUploadInterrupted) {
				return err
			}
			return &slotError{uploadResponseLabel(resp), fmt.Errorf("failed to upload to storage: %w", err)}
		}
		return nil
	})
	if errors.Is(errors.Join(uploadErrs...), errUploadInterrupted) {
		return failAll(run.finish(errUploadInterrupted))
	}
	for i, err := range uploadErrs {
		if errors.Is(err, errOtherFileFailed) {
			uploadErrs[i] = nil // listed as not started, not as a failure of its own
		}
	}
	if uploadFailures := nonNil(uploadErrs); len(uploadFailures) > 0 {
		for i, err := range uploadErrs {
			if err == nil {
				err = errOtherFileFailed
			}
			settle(i, err)
		}
		var failure error = &utils.BatchError{Header: fmt.Sprintf("upload failed for %d file(s)", len(uploadFailures)), Failures: uploadFailures}
		// A workspace refusal of one file's parts ended the whole batch, so its code is the command's.
		if len(uploadFailures) == 1 && utils.StructuredErrorCode(uploadFailures[0]) != "" {
			failure = uploadFailures[0]
		}
		return results, run.finish(failure)
	}

	triggerRequest := &BulkUploadTriggerRequest{IDs: ids}
	err = run.trigger(func(ctx context.Context) ([]byte, error) {
		return ac.SendPostRequestWithContext(ctx, uploadBulkTriggerURL, triggerRequest)
	}, slices.DeleteFunc(slices.Clone(inParts), func(f *partsFile) bool { return f == nil }))
	if err := run.finish(err); err != nil {
		return failAll(err)
	}

	var singlePutBytes int64 // an upload in parts has its own limit
	for i, s := range sizes {
		if inParts[i] == nil {
			singlePutBytes += s
		}
	}
	timeout := calcPollTimeout(len(files), singlePutBytes)

	// One start time for the whole batch: the polls queue behind the concurrency
	// limit, and all of them belong to this command's MFA wait.
	batchStart := time.Now()
	pollErrs := runConcurrent(len(responses), bulkPollConcurrency, func(i int) error {
		resp := responses[i]
		var status TransferStatusResponse
		var err error
		if inParts[i] != nil {
			status, err = pollTransfer(ac, serverID, partsTransfer, pathIDs[i], partsPollTimeout(sizes[i], unzip), batchStart, nil)
		} else {
			status, err = pollTransfer(ac, serverID, uploadTransfer, pathIDs[i], timeout, batchStart, nil)
		}
		if err != nil {
			return &slotError{uploadResponseLabel(resp), err}
		}
		if !status.succeeded() {
			return &slotError{uploadResponseLabel(resp), errors.New(status.Message)}
		}
		return nil
	})
	var failures []error
	var failed, unconfirmed int
	for i, err := range pollErrs {
		settle(i, err)
		if unlessPending(err) == nil {
			continue
		}
		failures = append(failures, err)
		if results[i].Status == TransferFailed {
			failed++
		} else {
			unconfirmed++
		}
	}
	if len(failures) > 0 {
		var header []string
		if failed > 0 {
			header = append(header, fmt.Sprintf("upload failed for %d file(s)", failed))
		}
		if unconfirmed > 0 {
			header = append(header, fmt.Sprintf("could not confirm the upload of %d file(s)", unconfirmed))
		}
		return results, &utils.BatchError{Header: strings.Join(header, "; "), Failures: failures}
	}

	return results, nil
}

func runConcurrent(count, limit int, fn func(int) error) []error {
	if count == 0 {
		return nil
	}
	limit = min(max(limit, 1), count)

	errs := make([]error, count)
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	for i := range count {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			errs[i] = fn(i)
		})
	}
	wg.Wait()
	return errs
}

func nonNil(errs []error) []error {
	var failures []error
	for _, err := range errs {
		if err != nil {
			failures = append(failures, err)
		}
	}
	return failures
}

// UploadFile uploads local files to a remote server.
// Uses the single upload API for one file, or the bulk API for multiple files.
// A transfer still pending when its wait ends is a result, not an error.
// workSessionID is optional; when non-empty it is attached to the request body.
func UploadFile(ac *client.AlpaconClient, src []string, dest, username, groupname string, allowOverwrite bool, workSessionID string) ([]TransferResult, error) {
	p, err := PrepareUploadFiles(src)
	if err != nil {
		return nil, err
	}
	defer p.Close()
	return p.Upload(ac, dest, username, groupname, allowOverwrite, workSessionID)
}

// Upload sends the prepared files to the remote destination.
func (p *PreparedUpload) Upload(ac *client.AlpaconClient, dest, username, groupname string, allowOverwrite bool, workSessionID string) ([]TransferResult, error) {
	src := p.paths
	serverName, remotePath, err := utils.SplitPath(dest)
	if err != nil {
		return nil, err
	}

	srv, err := server.GetServerByName(ac, serverName)
	if err != nil {
		return nil, utils.MarkSubmission(err)
	}
	if err := refuseDriveRelative(srv, remotePath); err != nil {
		return nil, err
	}
	serverID := srv.ID
	typed := remotePath // the results name the destination as the user wrote it

	if len(src) == 1 {
		if srv.Windows() {
			remotePath = utils.WindowsWirePath(remotePath)
		}
		f, cleanup, err := p.singleFile()
		if err != nil {
			return nil, err
		}
		defer cleanup()

		spinner := utils.NewSpinner(fmt.Sprintf("Uploading %s...", filepath.Base(src[0])))
		spinner.Start()
		defer spinner.Stop()

		request := &UploadRequest{
			Name:           filepath.Base(src[0]),
			Path:           remotePath,
			Server:         serverID,
			Username:       username,
			Groupname:      groupname,
			AllowOverwrite: allowOverwrite,
			Multipart:      true,
			WorkSession:    workSessionID,
		}
		result, err := executeSingleUpload(ac, request, f)
		var into []string
		if endsWithSeparator(typed, srv.Windows()) {
			into = []string{request.Name}
		}
		return resolvedResults(uploadResults([]TransferResult{result}, src, serverName, typed, into), serverName), unlessPending(err)
	}

	remotePath = remoteDirPath(remotePath, srv.Windows())

	if p.openErr != nil {
		return nil, p.openErr
	}
	names := make([]string, len(src))
	readers := make([]io.Reader, len(src))
	sizes := make([]int64, len(src))
	for i, source := range p.sources {
		f := source.file
		sizes[i] = source.size
		names[i] = filepath.Base(src[i])
		if f == nil {
			readers[i] = http.NoBody
			continue
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		readers[i] = readOnly{f}
	}

	spinner := utils.NewSpinner(fmt.Sprintf("Uploading %d files...", len(src)))
	spinner.Start()
	defer spinner.Stop()

	request := &BulkUploadRequest{
		Names:          names,
		Path:           remotePath,
		Server:         serverID,
		Username:       username,
		Groupname:      groupname,
		AllowOverwrite: allowOverwrite,
		Multipart:      true,
		WorkSession:    workSessionID,
	}

	results, err := executeBulkUpload(ac, request, readers, sizes)
	return resolvedResults(uploadResults(results, src, serverName, typedDir(typed, srv.Windows()), names), serverName), err
}

// UploadLocalFileAs uploads one local file to the exact remote file path, whatever the local
// file is named.
func UploadLocalFileAs(ac *client.AlpaconClient, localPath, serverName, remotePath, username, groupname, workSessionID string) error {
	p, err := PrepareUploadFiles([]string{localPath})
	if err != nil {
		return err
	}
	defer p.Close()
	srv, err := server.GetServerByName(ac, serverName)
	if err != nil {
		return utils.MarkSubmission(err)
	}
	// A bad remote path is the caller's to fix whatever the local file holds.
	remoteName, remoteDir, err := splitRemoteFilePath(remotePath, srv.Windows())
	if err != nil {
		return err
	}
	f, cleanup, err := p.singleFile()
	if err != nil {
		return err
	}
	defer cleanup()
	_, err = uploadToExactPath(ac, srv.ID, remoteName, remoteDir, f, username, groupname, workSessionID, true)
	return err
}

// UploadContentAs uploads content itself, not a reopened file, to the exact remote path as username and
// groupname, refusing an existing file unless allowOverwrite, and returns the upload it created.
func UploadContentAs(ac *client.AlpaconClient, serverName, remotePath string, content []byte, username, groupname, workSessionID string, allowOverwrite bool) (utils.CreatedStep, error) {
	srv, err := server.GetServerByName(ac, serverName)
	if err != nil {
		return utils.CreatedStep{}, utils.MarkSubmission(err)
	}
	remoteName, remoteDir, err := splitRemoteFilePath(remotePath, srv.Windows())
	if err != nil {
		return utils.CreatedStep{}, err
	}
	// A bytes.Reader lets net/http replay the body on a redirect.
	return uploadToExactPath(ac, srv.ID, remoteName, remoteDir, bytes.NewReader(content), username, groupname, workSessionID, allowOverwrite)
}

func uploadToExactPath(ac *client.AlpaconClient, serverID, remoteName, remoteDir string, body io.ReadSeeker, username, groupname, workSessionID string, allowOverwrite bool) (utils.CreatedStep, error) {
	request := &UploadRequest{
		Name:           remoteName,
		Path:           remoteDir,
		Server:         serverID,
		Username:       username,
		Groupname:      groupname,
		AllowOverwrite: allowOverwrite,
		WorkSession:    workSessionID,
	}
	result, err := executeSingleUpload(ac, request, body)
	if result.FileID == "" {
		return utils.CreatedStep{}, err
	}
	return utils.CreatedStep{Step: uploadTransfer.name, ID: result.FileID}, err
}

// splitRemoteFilePath splits an exact remote file path into the name and the directory an
// upload request carries: empty for a bare name, otherwise ending in a slash.
func splitRemoteFilePath(remotePath string, windows bool) (name, dir string, err error) {
	name, err = utils.RemoteFileName(remotePath, windows)
	if err != nil {
		return "", "", err
	}
	prefix := strings.TrimSuffix(remotePath, name)
	if windows {
		prefix = utils.WindowsWirePath(prefix)
	}
	uncRoot := windows && strings.HasPrefix(prefix, "//")
	aboveHome := strings.HasPrefix(prefix, "~/") && slices.Contains(strings.Split(prefix, "/"), "..")
	if !uncRoot && !aboveHome { // cleaning would drop a UNC root or fold what ".." climbs out of into the home
		prefix = cleanDir(prefix, windows)
	}
	if namesCurrentDir(prefix) {
		return name, "", nil
	}
	return name, remoteDirPath(prefix, false), nil
}

// refuseDriveRelative refuses, on a Windows server, a path that names a drive without its root.
func refuseDriveRelative(srv server.ServerRef, remotePaths ...string) error {
	if !srv.Windows() {
		return nil
	}
	for _, p := range remotePaths {
		if err := utils.RefuseWindowsDriveRelative(p); err != nil {
			return err
		}
	}
	return nil
}

func cleanDir(dir string, windows bool) string {
	if windows && len(dir) >= 4 && dir[0] == '/' && dir[2] == ':' && dir[3] == '/' { // a ".." at a drive's root stays there
		return dir[:3] + pathpkg.Clean(dir[3:])
	}
	return pathpkg.Clean(dir)
}

func namesCurrentDir(prefix string) bool {
	if strings.HasPrefix(prefix, "/") {
		return false
	}
	for seg := range strings.SplitSeq(prefix, "/") {
		if seg != "" && seg != "." {
			return false
		}
	}
	return true
}

func remoteDirPath(remotePath string, windows bool) string {
	if windows {
		remotePath = utils.WindowsWirePath(remotePath)
	}
	if strings.HasSuffix(remotePath, "/") {
		return remotePath
	}
	return remotePath + "/"
}

func createFolderZipTempFile(folderPath string) (*os.File, int64, func(), error) {
	return utils.SpoolToTempFile("alpacon-folder-*.zip", func(w io.Writer) error {
		return utils.ZipToWriter(folderPath, w)
	})
}

// checkFolderReadable fails for a path that does not exist or whose entries
// cannot be listed.
func checkFolderReadable(folderPath string) error {
	dir, err := os.Open(folderPath)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	if _, err := dir.Readdirnames(1); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// The most the server extracts from one upload.
var maxFolder = utils.FolderSize{Bytes: 50 << 30, Entries: 1_000_000}

// A smaller folder skips the free space check: the archive usually fits even when the source would not.
const minSpaceCheckBytes int64 = 100 << 20

// checkFolderLimits refuses folders the server would refuse to extract, or whose archives may not
// fit in the temp directory, before anything is archived. Every archive of a batch exists at once.
func checkFolderLimits(folders []string, limit utils.FolderSize, freeSpace func(string) (uint64, error)) error {
	var total int64
	for _, folder := range folders {
		size, err := utils.MeasureFolder(folder, func(s utils.FolderSize) bool {
			return s.Bytes > limit.Bytes || s.Entries > limit.Entries
		})
		if err != nil {
			continue // archiving reports an entry that cannot be read
		}
		if size.Bytes > limit.Bytes {
			return fmt.Errorf("%s holds more than %d GiB (%d bytes) of files, the most the server extracts from one upload. Copy its subfolders separately", folder, limit.Bytes>>30, limit.Bytes)
		}
		if size.Entries > limit.Entries {
			return fmt.Errorf("%s holds more than %d files and folders, the most the server extracts from one upload. Copy its subfolders separately", folder, limit.Entries)
		}
		total += size.Bytes
	}
	if total < minSpaceCheckBytes {
		return nil
	}
	free, err := freeSpace(os.TempDir())
	if err != nil || free >= uint64(total) {
		return nil // an unreadable free space is no reason to refuse
	}
	setting := "TMPDIR"
	if runtime.GOOS == "windows" {
		setting = "TMP"
	}
	return fmt.Errorf("the archive may need up to %d bytes in %s, which has %d bytes free. Free some space, or set %s to a directory on another disk", total, os.TempDir(), free, setting)
}

// UploadFolder uploads local folders to a remote server.
// Each folder is zipped before upload and extracted on the server side.
// Uses the single upload API for one folder, or the bulk API for multiple folders.
// A transfer still pending when its wait ends is a result, not an error.
// workSessionID is optional; when non-empty it is attached to the request body.
func UploadFolder(ac *client.AlpaconClient, src []string, dest, username, groupname string, allowOverwrite bool, workSessionID string) ([]TransferResult, error) {
	serverName, remotePath, err := utils.SplitPath(dest)
	if err != nil {
		return nil, err
	}

	srv, err := server.GetServerByName(ac, serverName)
	if err != nil {
		return nil, utils.MarkSubmission(err)
	}
	if err := refuseDriveRelative(srv, remotePath); err != nil {
		return nil, err
	}
	serverID := srv.ID
	typed := remotePath // the results name the destination as the user wrote it
	remotePath = remoteDirPath(remotePath, srv.Windows())

	// A folder that is missing or cannot be listed fails here, before the server
	// is asked for an upload slot it would then leave orphaned.
	for _, folderPath := range src {
		if err := checkFolderReadable(folderPath); err != nil {
			return nil, err
		}
	}

	if err := checkFolderLimits(src, maxFolder, utils.FreeDiskSpace); err != nil {
		return nil, err
	}

	// A single upload declares the final ZIP bytes. Bulk creates only need names.
	if len(src) == 1 {
		spinner := utils.NewSpinner(fmt.Sprintf("Uploading %s...", filepath.Base(src[0])))
		spinner.Start()
		defer spinner.Stop()

		request := &UploadRequest{
			Name:           filepath.Base(src[0]) + ".zip",
			Path:           remotePath,
			Server:         serverID,
			Username:       username,
			Groupname:      groupname,
			AllowOverwrite: allowOverwrite,
			AllowUnzip:     true,
			Multipart:      true,
			WorkSession:    workSessionID,
		}
		zipFile, _, cleanup, err := createFolderZipTempFile(src[0])
		if err != nil {
			return nil, err
		}
		defer cleanup()
		result, err := executeSingleUpload(ac, request, zipFile)
		return uploadResults([]TransferResult{result}, src, serverName, typedDir(typed, srv.Windows()), []string{filepath.Base(src[0])}), unlessPending(err)
	}

	names := make([]string, len(src))
	for i, folderPath := range src {
		names[i] = filepath.Base(folderPath) + ".zip"
	}

	spinner := utils.NewSpinner(fmt.Sprintf("Uploading %d folders...", len(src)))
	spinner.Start()
	defer spinner.Stop()

	request := &BulkUploadRequest{
		Names:          names,
		Path:           remotePath,
		Server:         serverID,
		Username:       username,
		Groupname:      groupname,
		AllowOverwrite: allowOverwrite,
		AllowUnzip:     true,
		Multipart:      true,
		WorkSession:    workSessionID,
	}

	results, err := executeBulkUploadFrom(ac, request, func() ([]io.Reader, []int64, func(), error) {
		readers := make([]io.Reader, len(src))
		sizes := make([]int64, len(src))
		var cleanups []func()
		cleanup := func() {
			for _, c := range cleanups {
				c()
			}
		}
		for i, folderPath := range src {
			zipFile, size, closeZip, err := createFolderZipTempFile(folderPath)
			if err != nil {
				cleanup()
				return nil, nil, nil, err
			}
			cleanups = append(cleanups, closeZip)
			readers[i] = readOnly{zipFile}
			sizes[i] = size
		}
		return readers, sizes, cleanup, nil
	})
	folders := make([]string, len(src))
	for i, folderPath := range src {
		folders[i] = filepath.Base(folderPath)
	}
	return uploadResults(results, src, serverName, typedDir(typed, srv.Windows()), folders), err
}

// namesAFile reports whether path can replace the destination as typed. An older server may echo
// a directory as sent, without the file name.
func namesAFile(path string) bool {
	return path != "" && !strings.HasSuffix(path, "/")
}

// resolvedResults replaces each file's destination with the path the server resolved "~" or a
// directory to.
func resolvedResults(results []TransferResult, serverName string) []TransferResult {
	for i, result := range results {
		if result.Source != "" && namesAFile(result.serverPath) {
			results[i].Destination = serverName + ":" + result.serverPath
		}
	}
	return results
}

func endsWithSeparator(remotePath string, windows bool) bool {
	return strings.HasSuffix(remotePath, "/") || windows && strings.HasSuffix(remotePath, `\`)
}

// typedDir ends remotePath with a separator in the style the user wrote it in.
func typedDir(remotePath string, windows bool) string {
	switch {
	case endsWithSeparator(remotePath, windows):
		return remotePath
	case windows && strings.Contains(remotePath, `\`):
		return remotePath + `\`
	}
	return remotePath + "/"
}

// uploadResults names each result's destination remotePath, joined with its entry of names
// when names is given.
func uploadResults(results []TransferResult, src []string, serverName, remotePath string, names []string) []TransferResult {
	paired := len(results) == len(src) // mismatched counts make positional attribution unsafe
	var named []TransferResult
	for i, result := range results {
		if result.FileID == "" {
			continue
		}
		result.Destination = serverName + ":" + remotePath
		if paired {
			result.Source = src[i]
			if names != nil {
				result.Destination += names[i]
			}
		}
		named = append(named, result)
	}
	return named
}

func fetchFromURLToFile(ac *client.AlpaconClient, link downloadSource, filePath string, maxAttempts int) (int64, error) {
	resp, err := fetchFromURL(ac, link, maxAttempts)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()

	// Remote files routinely carry secrets, so a new download lands owner-only.
	return utils.SaveStreamAtomic(filePath, link.checkBody(resp.Body), 0600)
}

// fetchFromURLLimited reads at most limit bytes. The caller must reject a
// full buffer because LimitReader can stop before the integrity check sees EOF.
func fetchFromURLLimited(ac *client.AlpaconClient, link downloadSource, limit int64, maxAttempts int) ([]byte, error) {
	resp, err := fetchFromURL(ac, link, maxAttempts)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	data, err := io.ReadAll(io.LimitReader(link.checkBody(resp.Body), limit))
	if err != nil {
		return nil, fmt.Errorf("network error while downloading: %w", utils.RedactURLErrorHostOnly(err))
	}
	return data, nil
}

// fetchFromURL opens a ready download. Each new attempt needs its own signature.
func fetchFromURL(ac *client.AlpaconClient, link downloadSource, maxAttempts int) (*http.Response, error) {
	if link.mint {
		maxAttempts = min(maxAttempts, throttledMaxAttempts)
	}
	var resp *http.Response
	for count := range maxAttempts {
		target, err := link.url(ac)
		if err != nil {
			return nil, err
		}
		storage, err := httpclient.ForTransfer(ac.HTTPClient, target, nil)
		if err != nil {
			return nil, err
		}
		resp, err = storage.Get(target)
		if err != nil {
			return nil, fmt.Errorf("network error while downloading: %w", utils.WithRedirectStatus(utils.RedactURLErrorHostOnly(err), resp))
		}

		if resp.StatusCode == http.StatusOK {
			break
		}
		// Only an unsigned, workspace-local legacy endpoint can return
		// a workspace refusal. Storage bodies can echo the signed request.
		var body []byte
		if !link.mint && !strings.Contains(target, "?") && ac.IsWorkspaceResponse(resp) && resp.Request.URL.RawQuery == "" {
			body, _ = io.ReadAll(io.LimitReader(resp.Body, maxDrainedErrorBody))
		} else {
			httpclient.DrainTransferError(resp.Body, maxDrainedErrorBody)
		}
		_ = resp.Body.Close()
		if utils.IsFatalClientError(resp.StatusCode) {
			return nil, fetchRefusal(resp, body, 0)
		}

		budget := maxAttempts
		if utils.IsRetryLaterStatus(resp.StatusCode) {
			budget = min(budget, throttledMaxAttempts)
		}
		if count >= budget-1 {
			if utils.IsRefusalStatus(resp.StatusCode) {
				return nil, fetchRefusal(resp, body, count+1)
			}
			return nil, fmt.Errorf("download failed after %d attempts (last status: %d)", count+1, resp.StatusCode)
		}
		delay := backoffDelay(count, initialDownloadRetryDelay, maxDownloadRetryDelay)
		if retryAfter := utils.RetryAfterFromHeader(resp.Header); resp.StatusCode == http.StatusTooManyRequests && retryAfter > 0 {
			delay = utils.NextPollBackoff(initialDownloadRetryDelay, 0, retryAfter)
		}
		time.Sleep(delay)
	}
	return resp, nil
}

func downloadedFilePath(dest string, src remoteFile) (string, error) {
	// cp semantics: an existing directory or a trailing separator takes the remote name;
	// anything else is the target file path.
	info, err := os.Stat(dest)
	if err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("failed to access destination %q: %w", dest, err)
	}
	destHasTrailingSep := len(dest) > 0 && os.IsPathSeparator(dest[len(dest)-1])
	if (err == nil && info.IsDir()) || destHasTrailingSep {
		name := src.name
		if name == "." || name == ".." || strings.ContainsRune(name, '/') || // ., .. or a bare root names no file in dest
			strings.ContainsRune(name, filepath.Separator) || filepath.VolumeName(name) != "" {
			return "", utils.MarkUsageError(fmt.Errorf("remote path %q names no file to save in %s", src.path, dest))
		}
		return filepath.Join(dest, name), nil
	}

	return dest, nil
}

func reserveDownloadArchiveTempPath(dest string) (string, error) {
	if err := os.MkdirAll(dest, 0755); err != nil {
		return "", fmt.Errorf("failed to create destination directory: %w", err)
	}

	// Reserve a hidden path in dest so archive downloads never collide with
	// user-visible files returned by the server, such as "download.zip".
	f, err := os.CreateTemp(dest, ".alpacon-download-*.zip")
	if err != nil {
		return "", fmt.Errorf("failed to create temp archive: %w", err)
	}
	name := f.Name()
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return "", fmt.Errorf("failed to close temp archive: %w", err)
	}

	return name, nil
}

// saveDownloadedURL saves the file at url under dest, extracting it there when recursive,
// and returns the local path and the bytes written.
func saveDownloadedURL(ac *client.AlpaconClient, link downloadSource, dest string, src remoteFile, recursive bool, maxAttempts int) (string, int64, error) {
	if recursive {
		filePath, err := reserveDownloadArchiveTempPath(dest)
		if err != nil {
			return "", 0, err
		}
		defer func() { _ = utils.DeleteFile(filePath) }()

		written, err := fetchFromURLToFile(ac, link, filePath, maxAttempts)
		if err != nil {
			return dest, written, err
		}
		if err := utils.Unzip(filePath, dest); err != nil {
			return dest, written, fmt.Errorf("failed to extract downloaded folder: %w", err)
		}

		return dest, written, nil
	}

	filePath, err := downloadedFilePath(dest, src)
	if err != nil {
		return "", 0, err
	}

	written, err := fetchFromURLToFile(ac, link, filePath, maxAttempts)
	return filePath, written, err
}

func downloadSingleFileWithResult(ac *client.AlpaconClient, src remoteFile, dest, serverID, username, groupname, resourceType, workSessionID string, recursive bool) (DownloadedFile, TransferResult, error) {
	if !recursive { // refuse a name with nowhere to land before the server runs the download
		if _, err := downloadedFilePath(dest, src); err != nil {
			return DownloadedFile{}, TransferResult{}, err
		}
	}
	spinner := utils.NewSpinner(fmt.Sprintf("Downloading %s...", src.name))
	spinner.Start()
	defer spinner.Stop()

	postBody, err := createSingleDownload(ac, src, serverID, username, groupname, resourceType, workSessionID)
	if err != nil {
		return DownloadedFile{}, TransferResult{}, err
	}
	// The server accepted the download and runs it; what fails after it is
	// returned untagged, so it never starts another.
	return completeSingleDownload(ac, serverID, postBody, src, dest, recursive)
}

// createSingleDownload asks the server to start downloading one remote path.
// Its refusal is tagged as the submission, the one request a retry may resend.
func createSingleDownload(ac *client.AlpaconClient, src remoteFile, serverID, username, groupname, resourceType, workSessionID string) ([]byte, error) {
	name := src.name
	if resourceType == "folder" && (name == "/" || name == `\`) { // a root has no name of its own, and the server refuses a separator here
		name = "root"
	}
	downloadRequest := &DownloadRequest{
		Path:         src.path,
		Name:         name,
		Server:       serverID,
		Username:     username,
		Groupname:    groupname,
		ResourceType: resourceType,
		WorkSession:  workSessionID,
	}
	postBody, err := ac.SendPostRequest(downloadAPIURL, downloadRequest)
	if err != nil {
		return nil, utils.MarkSubmission(err)
	}
	return postBody, nil
}

// completeSingleDownload waits for the download the server started, fetches
// the file to dest after the transfer succeeds.
func completeSingleDownload(ac *client.AlpaconClient, serverID string, postBody []byte, src remoteFile, dest string, recursive bool) (DownloadedFile, TransferResult, error) {
	var localPath string
	written, result, err := completeSingleDownloadWith(ac, serverID, postBody, func(link downloadSource) (written int64, err error) {
		localPath, written, err = saveDownloadedURL(ac, link, dest, src, recursive, downloadMaxAttempts)
		return written, err
	})
	if err != nil {
		return DownloadedFile{}, result, err
	}
	// Size is what reached disk, not the server's possibly stale size; the edit size guard
	// reads it.
	return DownloadedFile{Path: localPath, Size: written}, result, nil
}

// completeSingleDownloadWith waits for the download the server started, hands
// the ready transfer to fetch and returns the bytes read.
// Each request after the create is its own retry unit (transferStep).
// The result has no FileID when the response names no usable transfer.
func completeSingleDownloadWith(ac *client.AlpaconClient, serverID string, postBody []byte, fetch func(link downloadSource) (int64, error)) (_ int64, result TransferResult, err error) {
	var downloadResponse DownloadResponse
	if err := json.Unmarshal(postBody, &downloadResponse); err != nil {
		return 0, TransferResult{}, err
	}
	transferID, err := api.RequireResponseID(downloadResponse.ID, "download")
	if err != nil {
		return 0, TransferResult{}, err
	}
	defer func() { err = utils.WithCreatedSteps(err, transferStepDone(downloadTransfer, transferID)) }()
	defer func() {
		result = settledResult(downloadTransfer, transferID.String(), err)
		result.account = downloadResponse.Username
	}()
	written, err := downloadReadyFile(ac, serverID, transferID, downloadResponse.Command, downloadResponse.DownloadLinkPath, downloadResponse.DownloadURL, fetch)
	return written, result, err
}

// downloadBulk downloads multiple remote files as a single zip archive using the bulk API.
func downloadBulk(ac *client.AlpaconClient, remotePaths []string, dest, serverID, username, groupname, workSessionID string) (TransferResult, error) {
	spinner := utils.NewSpinner(fmt.Sprintf("Downloading %d files...", len(remotePaths)))
	spinner.Start()
	defer spinner.Stop()

	request := &BulkDownloadRequest{
		Path:        remotePaths,
		Server:      serverID,
		Username:    username,
		Groupname:   groupname,
		WorkSession: workSessionID,
	}

	respBody, err := ac.SendPostRequest(downloadBulkAPIURL, request)
	if err != nil {
		return TransferResult{}, utils.MarkSubmission(err)
	}
	// The server accepted the download and runs it; what fails after it is
	// returned untagged, so it never starts another.
	return completeBulkDownload(ac, serverID, respBody, dest)
}

// completeBulkDownload waits for the archive the server builds, fetches and
// extracts it after the transfer succeeds. Each request after the create is its
// own retry unit (transferStep). The result has no FileID when the response
// names no usable transfer.
func completeBulkDownload(ac *client.AlpaconClient, serverID string, respBody []byte, dest string) (result TransferResult, err error) {
	var response BulkDownloadResponse
	if err := json.Unmarshal(respBody, &response); err != nil {
		return TransferResult{}, err
	}
	transferID, err := api.RequireResponseID(response.ID, "download")
	if err != nil {
		return TransferResult{}, err
	}
	defer func() { err = utils.WithCreatedSteps(err, transferStepDone(downloadTransfer, transferID)) }()
	defer func() {
		result = settledResult(downloadTransfer, transferID.String(), err)
		result.account = response.Username
	}()
	_, err = downloadReadyFile(ac, serverID, transferID, response.Command, response.DownloadLinkPath, response.DownloadURL, func(link downloadSource) (int64, error) {
		zipPath, err := reserveDownloadArchiveTempPath(dest)
		if err != nil {
			return 0, err
		}
		defer func() { _ = utils.DeleteFile(zipPath) }()
		written, err := fetchFromURLToFile(ac, link, zipPath, downloadMaxAttempts)
		if err != nil {
			return 0, fmt.Errorf("failed to save downloaded archive: %w", err)
		}
		if err := utils.Unzip(zipPath, dest); err != nil {
			return 0, fmt.Errorf("failed to extract downloaded archive: %w", err)
		}
		return written, nil
	})
	return result, err
}

// mayNameURL is a best-effort sign of a URL whose query or userinfo could hold a credential,
// such as a presigned URL's signature.
var mayNameURL = regexp.MustCompile(`//|@|\?[A-Za-z0-9_.~%-]+=`)

// downloadCommandFailure returns why the download's transfer command produced no file,
// or nil when it did. A completed status alone is not success: success carries the outcome.
func downloadCommandFailure(status event.EventDetails) error {
	if status.IsRejected() {
		return status.Rejection()
	}
	if event.IsStatusOnlyFailure(status.Status) {
		return status.StatusError()
	}
	switch status.Status {
	case "completed", "success", "failed":
		if status.Status != "failed" && (status.Success == nil || *status.Success) {
			return nil
		}
		result := strings.TrimSpace(utils.SanitizeTerminalBlockKeepingTabs(status.Result))
		switch {
		case result == "":
			return errors.New("download command failed on the server")
		case mayNameURL.MatchString(result):
			return errors.New("download command failed on the server; its output is not shown because it includes a URL that may contain credentials")
		default:
			return errors.New(result)
		}
	default:
		return fmt.Errorf("unexpected download command status: %s", status.Status)
	}
}

// DownloadFile downloads files from a remote server. Each source should be in
// "server:/path" format. Uses the bulk API for multiple files, or the
// single-file API for a single file. A transfer still pending when its wait
// ends is a result, not an error.
// workSessionID is optional; when non-empty it is attached to the request body.
func DownloadFile(ac *client.AlpaconClient, sources []string, dest, username, groupname string, recursive bool, workSessionID string) ([]TransferResult, error) {
	if len(sources) == 0 {
		return nil, fmt.Errorf("no source paths provided")
	}

	serverName, firstPath, err := utils.SplitPath(sources[0])
	if err != nil {
		return nil, err
	}

	remotePaths := make([]string, 0, len(sources))
	remotePaths = append(remotePaths, strings.Trim(firstPath, "\""))
	for _, src := range sources[1:] {
		name, p, err := utils.SplitPath(src)
		if err != nil {
			return nil, err
		}
		if name != serverName {
			return nil, fmt.Errorf("all sources must be on the same server (got %q and %q)", serverName, name)
		}
		remotePaths = append(remotePaths, strings.Trim(p, "\""))
	}

	srv, err := server.GetServerByName(ac, serverName)
	if err != nil {
		return nil, utils.MarkSubmission(err)
	}

	if err := refuseDriveRelative(srv, remotePaths...); err != nil {
		return nil, err
	}
	if len(remotePaths) > 1 {
		if srv.Windows() {
			for i, p := range remotePaths {
				remotePaths[i] = utils.WindowsWirePath(p)
			}
		}
		// One archive carries every source, so they share its transfer.
		result, err := downloadBulk(ac, remotePaths, dest, srv.ID, username, groupname, workSessionID)
		if result.FileID == "" {
			return nil, err
		}
		results := make([]TransferResult, len(sources))
		for i, src := range sources {
			results[i] = result
			results[i].Source, results[i].Destination = src, dest
		}
		return results, unlessPending(err)
	}

	resourceType := "file"
	if recursive {
		resourceType = "folder"
	}

	src := newRemoteFile(remotePaths[0], srv)
	file, result, err := downloadSingleFileWithResult(ac, src, dest, srv.ID, username, groupname, resourceType, workSessionID, recursive)
	if result.FileID == "" {
		return nil, err
	}
	result.Source, result.Destination = sources[0], file.Path
	if file.Path == "" {
		result.Destination = dest
		if localPath, pathErr := downloadedFilePath(dest, src); !recursive && pathErr == nil {
			result.Destination = localPath
		}
	}
	return []TransferResult{result}, unlessPending(err)
}

func DownloadFileToPath(ac *client.AlpaconClient, serverName, remotePath, localPath, username, groupname, workSessionID string) (DownloadedFile, error) {
	srv, err := server.GetServerByName(ac, serverName)
	if err != nil {
		return DownloadedFile{}, utils.MarkSubmission(err)
	}
	if err := refuseDriveRelative(srv, remotePath); err != nil {
		return DownloadedFile{}, err
	}
	file, _, err := downloadSingleFileWithResult(ac, newRemoteFile(remotePath, srv), localPath, srv.ID, username, groupname, "file", workSessionID, false)
	return file, err
}

// DownloadFileContent reads at most limit bytes of one remote file into memory.
// Pass one more than the largest acceptable size and reject any result of
// length limit. At that length the data may be incomplete or unverified.
func DownloadFileContent(ac *client.AlpaconClient, serverName, remotePath, username, groupname, workSessionID string, limit int64) ([]byte, error) {
	srv, err := server.GetServerByName(ac, serverName)
	if err != nil {
		return nil, utils.MarkSubmission(err)
	}
	if err := refuseDriveRelative(srv, remotePath); err != nil {
		return nil, err
	}
	serverID := srv.ID
	src := newRemoteFile(remotePath, srv)

	spinner := utils.NewSpinner(fmt.Sprintf("Downloading %s...", src.name))
	spinner.Start()
	defer spinner.Stop()

	postBody, err := createSingleDownload(ac, src, serverID, username, groupname, "file", workSessionID)
	if err != nil {
		return nil, err
	}
	// The server accepted the download and runs it; what fails after it is
	// returned untagged, so it never starts another.
	var content []byte
	_, _, err = completeSingleDownloadWith(ac, serverID, postBody, func(link downloadSource) (int64, error) {
		data, err := fetchFromURLLimited(ac, link, limit, downloadMaxAttempts)
		content = data
		return int64(len(data)), err
	})
	if err != nil {
		return nil, err
	}
	return content, nil
}

// calcPollTimeout scales the poll timeout with the file count and total size.
func calcPollTimeout(fileCount int, totalBytes int64) time.Duration {
	timeout := basePollTimeout +
		time.Duration(fileCount)*perFilePollTimeout +
		time.Duration(totalBytes/(1024*1024))*perMBPollTimeout
	return timeout
}

// fetchStatusError records the HTTP status and retry advice for a failed GET.
// Only a legacy workspace response can add a code, MFA refusal or hint.
// attempts is set when the refusal is the last of a retried status that ran
// out of attempts.
type fetchStatusError struct {
	fields       map[string]any
	status       int
	code, source string
	hint         string
	attempts     int
	outcome      utils.RefusalOutcome
	retryAfter   time.Duration
}

func (e fetchStatusError) Error() string {
	if e.attempts > 0 {
		return fmt.Sprintf("download failed after %d attempts (last status: %d)", e.attempts, e.status)
	}
	return fmt.Sprintf("download failed with client error: %d", e.status)
}
func (e fetchStatusError) HTTPStatusCode() int                       { return e.status }
func (e fetchStatusError) ErrorCode() string                         { return e.code }
func (e fetchStatusError) ErrorSource() string                       { return e.source }
func (e fetchStatusError) ErrorHint() string                         { return e.hint }
func (e fetchStatusError) ErrorRefusalOutcome() utils.RefusalOutcome { return e.outcome }
func (e fetchStatusError) RetryAfter() time.Duration                 { return e.retryAfter }

func (e fetchStatusError) ErrorFields() map[string]any { return e.fields }
func (e fetchStatusError) ErrorGate() string           { gate, _ := e.fields["gate"].(string); return gate }

func fetchRefusal(resp *http.Response, body []byte, attempts int) fetchStatusError {
	result := fetchStatusError{status: resp.StatusCode, attempts: attempts}
	retryAfter := utils.RetryAfterFromHeader(resp.Header)
	if resp.StatusCode == http.StatusTooManyRequests {
		result.retryAfter = retryAfter
	}
	result.hint = utils.ParseRefusalHint(body, resp.StatusCode)
	fields, ok := utils.DecodeErrorObject(body)
	if !ok {
		return result
	}
	result.fields = fields
	result.outcome = utils.ParseRefusalOutcome(fields, resp.StatusCode)
	result.outcome.ProjectFields(fields, resp.StatusCode)
	if utils.HasRefusalOutcome(result) {
		result.code, _ = fields["code"].(string)
		result.source, _ = fields["source"].(string)
		result.retryAfter = retryAfter
		delete(fields, "code")
	} else if attempts != 0 || resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		var refusal utils.ErrorResponse
		if json.Unmarshal(body, &refusal) == nil {
			result.code, result.source = refusal.Code, refusal.Source
		}
	}
	return result
}

// mfaGate lets the requests of transfers on one client and server share one MFA
// wait: the bulk status polls run concurrently and are refused together. The
// lock is held only for the wait itself. endedAt and endErr record when the
// last wait ended and how, so a request refused before that moment takes its
// outcome instead of starting another wait. Transfers of another client or
// server have their own gate.
type mfaGate struct {
	lock    chan struct{} // not a sync.Mutex: synctest never counts a mutex wait as durably blocked
	endedAt time.Time
	endErr  error
}

func newMFAGate() *mfaGate { return &mfaGate{lock: make(chan struct{}, 1)} }

type mfaGateKey struct {
	ac       *client.AlpaconClient
	serverID string
}

var mfaGates sync.Map // mfaGateKey -> *mfaGate

func gateFor(ac *client.AlpaconClient, serverID string) *mfaGate {
	gate, _ := mfaGates.LoadOrStore(mfaGateKey{ac: ac, serverID: serverID}, newMFAGate())
	return gate.(*mfaGate)
}

// await runs wait unless one ended after refusedAt, in which case it returns
// that wait's outcome. waited reports whether this call ran the wait.
func (g *mfaGate) await(refusedAt time.Time, wait func() error) (waited bool, err error) {
	g.lock <- struct{}{}
	defer func() { <-g.lock }()
	if g.endedAt.After(refusedAt) {
		return false, g.endErr
	}
	err = wait()
	g.endedAt, g.endErr = time.Now(), err
	return true, err
}

func transferStepDone(kind transferKind, id api.PathID) utils.CreatedStep {
	return utils.CreatedStep{Step: kind.name, ID: id.String()}
}

// transferStep sends one request of a transfer the server already created, as
// its own retry unit. If MFA freshness lapsed and the server refuses it for
// MFA, the user is prompted and only that request is sent again once MFA
// completes; the transfer is never created a second time. Any other result is
// returned as is, untagged: a request after the create is never a submission
// that may be resent. Refusals that arrive together share one MFA wait, and
// when it fails each of them returns its error without prompting again. An agent
// is never prompted: it gets the link as the error, or one resend when MFA is
// already fresh.
func transferStep(ac *client.AlpaconClient, serverID string, step func() error) error {
	return transferStepProbed(ac, serverID, time.Time{}, step, nil)
}

// agentLinkOnly hands an agent's MFA refusal the link fetch returns and never sends the refused request again;
// with no link, a person runs recovery in table mode (see ErrorHandlerCallbacks.MFARecoveryRun).
func agentLinkOnly(err error, fetch func(string) (string, error), recovery string) error {
	return utils.HandleCommonErrors(utils.MarkSubmission(err), "", utils.ErrorHandlerCallbacks{MFALink: fetch, MFARecoveryRun: recovery})
}

// transferStepProbed is transferStep for a step that is a whole loop of
// requests, a status poll: a person's MFA wait retries probe, one request, and the
// step runs again in full only after the wait, outside the gate, so the
// refused steps of sibling transfers proceed in parallel. A nil probe is the
// step itself.
//
// A refusal that began before the last wait ended takes that wait's outcome. For
// a step of its own that moment is when the step started (a zero refusedAt). The
// polls of one bulk command are queued behind a concurrency limit, so some start
// only after a wait ended; the command passes the time it began so all of them
// count as refused before it. A refusal from a separate, later command starts
// after and still prompts.
func transferStepProbed(ac *client.AlpaconClient, serverID string, refusedAt time.Time, step, probe func() error) error {
	return runTransferStep(ac, serverID, refusedAt, step, probe, false)
}

func runTransferStep(ac *client.AlpaconClient, serverID string, refusedAt time.Time, step, probe func() error, commandRead bool) error {
	if refusedAt.IsZero() {
		refusedAt = time.Now()
	}
	retry, recovery := probe, "the status check" // a probed step is a status poll, which cp must not repeat
	if retry == nil {
		retry, recovery = step, ""
	}
	waits := 0
	agent, resent := utils.Stdio.AgentMode(), false
	for {
		err := step()
		if utils.HTTPStatusCode(err) == http.StatusTooManyRequests || utils.StructuredErrorCode(err) != utils.AuthMFARequired || utils.HasIssuedRefusalStep(err) {
			return err
		}
		if isUnconfirmed(err) {
			if !agent {
				return err // a request that may have arrived is never sent again
			}
			link, linkErr := mfa.ServerIDLinkForAgent(ac, serverID)("")
			if utils.IsAgentBlocked(linkErr) {
				return &unconfirmedError{linkErr}
			}
			if link == "" || linkErr != nil {
				return err // no link to hand: checking the transfer's status, never running cp again, comes next
			}
			return utils.WithMFALink(err, link)
		}
		// A step still refused after this many waits of its own is not a lapse
		// but a refusal MFA does not clear; end it instead of issuing links
		// without limit.
		if waits >= utils.MaxConsecutivePollFailures {
			return err
		}

		if resent {
			// No second resend, as for a submission, but a lapse since the first one has a new link.
			return agentLinkOnly(err, func(serverName string) (string, error) {
				link, linkErr := mfa.ServerIDLinkForAgent(ac, serverID)(serverName)
				if linkErr == nil && link == "" {
					return "", mfa.ErrNoMFALink
				}
				return link, linkErr
			}, recovery)
		}

		var pollErr error
		waited, werr := gateFor(ac, serverID).await(refusedAt, func() error {
			waitErr := utils.HandleCommonErrors(utils.MarkSubmission(err), "", utils.ErrorHandlerCallbacks{
				OnMFARequired:  func(string) error { return mfa.HandleMFAErrorForServerID(ac, serverID) },
				MFALink:        mfa.ServerIDLinkForAgent(ac, serverID),
				MFARecoveryRun: recovery,
				RetryOperation: func() error {
					if agent {
						return nil // sent again below, outside the gate, so a stalled resend holds up no other request
					}
					rerr := retry()
					if commandRead {
						pollErr = rerr
					}
					if _, local := errors.AsType[commandReadFailure](rerr); local {
						return rerr
					}
					if isUnconfirmed(rerr) {
						return rerr // a request that may have arrived is never sent again
					}
					return utils.MarkSubmission(rerr)
				},
			})
			// Keep the command read error out of sibling transfers after MFA retries end.
			if utils.IsTransientRequestError(pollErr) && errors.Is(waitErr, pollErr) {
				return nil
			}
			return waitErr
		})
		if werr != nil {
			return werr
		}
		if pollErr != nil {
			return pollErr
		}
		if waited {
			waits++
		}
		resent = agent // a covered request's next send is its one resend too
		if waited && probe == nil && !resent {
			// The retried request was the step itself, and it went through.
			return nil
		}
		// Only the probe proved MFA, an agent's resend is due, or another request's wait covered this
		// refusal. Run the step again: a person's later lapse postdates that wait and gets its own.
		refusedAt = time.Now()
	}
}

// pollTransfer is pollTransferStatus with the poll as a retry unit. refusedAt is
// the time the command began, for polls queued behind a concurrency limit; the
// zero time means the poll's own start (see transferStepProbed). A poll
// refused for MFA cannot say how the transfer ended, so when it is refused and
// the wait does not end in an answer, the error says the transfer may already
// have completed.
func pollTransfer(ac *client.AlpaconClient, serverID string, kind transferKind, id api.PathID, timeout time.Duration, refusedAt time.Time, onPending pendingCheck) (status TransferStatusResponse, err error) {
	refused := false
	note := func(stepErr error) error {
		if utils.StructuredErrorCode(stepErr) == utils.AuthMFARequired {
			refused = true
		}
		return stepErr
	}
	err = transferStepProbed(ac, serverID, refusedAt,
		func() error {
			var stepErr error
			status, stepErr = pollTransferStatus(ac, kind, id, timeout, pollTick, onPending)
			return note(stepErr)
		},
		func() error {
			// One status read: it tells whether MFA went through without
			// running the whole poll under the gate. A transient failure is
			// ridden through as the full poll rides through it, so a flaky read
			// does not end the wait.
			statusURL := transferStatusURL(kind, id)
			var probeErr error
			for failures := range utils.MaxConsecutivePollFailures {
				_, probeErr = ac.SendGetRequest(statusURL)
				if statusNotReady(probeErr) {
					return nil
				}
				if probeErr == nil || !utils.IsTransientRequestError(probeErr) {
					break
				}
				time.Sleep(utils.NextPollBackoff(pollTick, failures, utils.RetryAfter(probeErr)))
			}
			return note(probeErr)
		})
	if failure, ok := errors.AsType[terminalFailure](err); ok {
		return TransferStatusResponse{}, failure.error
	}
	if err != nil && refused {
		err = fmt.Errorf("%w (the %s may already have completed on the server; check before running it again)", err, kind.name)
	}
	if err != nil && !isTransferPending(err) {
		err = &unconfirmedError{err}
	}
	return status, err
}

func isUnconfirmed(err error) bool {
	_, ok := errors.AsType[*unconfirmedError](err)
	return ok
}

func settledResult(kind transferKind, fileID string, err error) TransferResult {
	result := TransferResult{FileID: fileID, Status: TransferCompleted, kind: kind}
	switch {
	case err == nil:
	case isTransferPending(err) || isUnconfirmed(err):
		result.Status, result.cause = TransferPending, err
	default:
		result.Status, result.Message, result.cause = TransferFailed, err.Error(), err
	}
	return result
}
