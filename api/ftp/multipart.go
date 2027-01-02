package ftp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alpacax/alpacon-cli/api"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/utils"
)

const (
	maxPartsPerRequest = 16     // the most part URLs the server signs at once
	maxPartCount       = 10_000 // the most parts object storage accepts
	partConcurrency    = 4      // part PUTs in flight for the whole command

	// A part storage answers with an error is retried this often. A lost connection is not an
	// answer: it is retried until nothing has got through for connectionLossLimit.
	maxPartRetries    = 5
	maxResendRounds   = 5
	partRetryTick     = time.Second
	maxPartRetryDelay = 30 * time.Second

	partIdleTimeout = time.Minute
	// The last bytes of a part sit in the socket buffer after net/http has read them, so the wait
	// for the answer covers their trip over a slow link too.
	partAnswerTimeout   = 2 * time.Minute
	partsRequestTimeout = time.Minute
	abortTimeout        = 10 * time.Second

	// How long to wait for the result of an upload in parts: the slowest transfer speed to allow for,
	// the least time it gets, the extra time for extracting an archive, and the time around it all.
	partsBytesPerSecond = 5 << 20
	minPartsCommandTime = time.Hour
	unzipCommandTime    = time.Hour
	partsSettleTime     = 75 * time.Minute
)

// onInterrupt is a seam for tests, which cannot signal their own process.
var onInterrupt = utils.OnFirstSignal

var (
	errUploadInterrupted = errors.New("the upload was interrupted")
	errOtherFileFailed   = errors.New("not started: another file in the batch failed to upload")
	errPartStalled       = fmt.Errorf("no data was sent for %s", partIdleTimeout)
	errPartUnanswered    = fmt.Errorf("storage did not answer for %s", partAnswerTimeout)
	errSourceChanged     = errors.New("the local file changed while it was being uploaded. Upload it again once it is no longer being written")
	errPartsUnsupported  = fmt.Errorf("a file over 5 GiB (%d bytes) must be uploaded in parts, which this server does not offer. "+
		"Update the Alpacon server and the server's Alpamon agent, or split the file", uploadSizeLimit)
)

// partsOffer is the server's offer to take an upload in parts.
type partsOffer struct {
	Threshold int64 `json:"threshold"`
}

type uploadPart struct {
	Number int    `json:"number"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type partGrant struct {
	Number  int               `json:"number"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
}

// wantsParts reports whether size bytes go to the slot in parts. An empty file never does, and
// an offer without a PUT URL leaves no other way.
func (r *UploadResponse) wantsParts(size int64) bool {
	return r.Multipart != nil && size > 0 && (size >= r.Multipart.Threshold || size > uploadSizeLimit || r.UploadURL == "")
}

// partsFile is a local file whose upload in parts the server accepted.
type partsFile struct {
	id       api.PathID
	file     *os.File
	opened   os.FileInfo
	size     int64
	partSize int64
	count    int
}

func (f *partsFile) section(number int) *io.SectionReader {
	offset := int64(number-1) * f.partSize
	return io.NewSectionReader(f.file, offset, min(f.partSize, f.size-offset))
}

// unchanged fails when the file was written since the upload began: its parts would then hold
// bytes of different versions.
func (f *partsFile) unchanged() error {
	info, err := f.file.Stat()
	if err != nil {
		return err
	}
	if info.Size() != f.size || !info.ModTime().Equal(f.opened.ModTime()) {
		return errSourceChanged
	}
	return nil
}

func (f *partsFile) hash(ctx context.Context, numbers []int) ([]uploadPart, error) {
	parts := make([]uploadPart, len(numbers))
	for i, number := range numbers {
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		section := f.section(number)
		digest := sha256.New()
		n, err := io.Copy(digest, section)
		if err != nil {
			return nil, err
		}
		if n != section.Size() {
			return nil, errSourceChanged
		}
		parts[i] = uploadPart{Number: number, Size: n, SHA256: hex.EncodeToString(digest.Sum(nil))}
	}
	return parts, f.unchanged()
}

// itemFailure is the cause that stops a run: the failure of one of its uploads.
type itemFailure struct {
	id  api.PathID
	err error
}

func (e *itemFailure) Error() string { return e.err.Error() }
func (e *itemFailure) Unwrap() error { return e.err }

type notifyingReader struct {
	io.Reader
	onRead func(n int)
}

func (r *notifyingReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n > 0 {
		r.onRead(n)
	}
	return n, err
}

// uploadRun stores the files of one upload command and hands them to the server. Uploads in parts
// share its slots, and it cancels each one it opened unless the server took it.
type uploadRun struct {
	ac         *client.AlpaconClient
	serverID   string
	ctx        context.Context
	cancel     context.CancelCauseFunc
	slots      chan struct{}
	bytesMoved atomic.Int64 // when bytes last went to storage, in Unix nanoseconds
	partStored atomic.Int64 // when storage last took a part

	mu          sync.Mutex
	opened      []api.PathID
	stopSignals func()
	triggering  bool // only the command's own goroutine reads or writes it
}

func newUploadRun(ac *client.AlpaconClient, serverID string) *uploadRun {
	ctx, cancel := context.WithCancelCause(context.Background())
	return &uploadRun{ac: ac, serverID: serverID, ctx: ctx, cancel: cancel, slots: make(chan struct{}, partConcurrency)}
}

func (r *uploadRun) pause(attempt int, retryAfter time.Duration) error {
	delay := utils.NextPollBackoff(partRetryTick, attempt, retryAfter)
	if retryAfter <= 0 {
		delay = min(delay, maxPartRetryDelay)
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-r.ctx.Done():
		return context.Cause(r.ctx)
	}
}

func (r *uploadRun) fail(id api.PathID, err error) { r.cancel(&itemFailure{id, err}) }

// stopped returns why the run ended, as the upload id reports it.
func (r *uploadRun) stopped(id api.PathID) error {
	cause := context.Cause(r.ctx)
	if failure, ok := errors.AsType[*itemFailure](cause); ok {
		if failure.id == id {
			return failure.err
		}
		return errOtherFileFailed
	}
	return cause
}

// step is transferStep that also ends when the run does: an MFA wait does not watch for Ctrl+C.
func (r *uploadRun) step(send func() error) error {
	done := make(chan error, 1)
	go func() { done <- transferStep(r.ac, r.serverID, send) }()
	select {
	case err := <-done:
		return err
	case <-r.ctx.Done():
		return context.Cause(r.ctx)
	}
}

// post sends a request that may be repeated, riding through a lost connection and a busy server.
func (r *uploadRun) post(requestURL string, body any) ([]byte, error) {
	answer := make(chan []byte, 1)
	err := r.step(func() error {
		var firstFailure time.Time
		for attempt := 0; ; attempt++ {
			ctx, cancel := context.WithTimeout(client.WithRepeatable(r.ctx), partsRequestTimeout)
			respBody, err := r.ac.SendPostRequestWithContext(ctx, requestURL, body)
			cancel()
			switch {
			case err == nil:
				answer <- respBody
				return nil
			case r.ctx.Err() != nil:
				return context.Cause(r.ctx)
			case !utils.IsTransientRequestError(err):
				return err
			}
			if firstFailure.IsZero() {
				firstFailure = time.Now()
			}
			if lostFor(&r.bytesMoved, firstFailure) {
				return err
			}
			if err := r.pause(attempt, utils.RetryAfter(err)); err != nil {
				return err
			}
		}
	})
	if err != nil {
		return nil, err
	}
	return <-answer, nil
}

// store sends one file to its slot, by the single PUT or in parts. The returned partsFile is nil
// for a file sent by the single PUT.
func (r *uploadRun) store(response UploadResponse, id api.PathID, file io.Reader, size int64) (*partsFile, error) {
	if r.ctx.Err() != nil {
		return nil, r.stopped(id)
	}
	if !response.wantsParts(size) {
		err := putUpload(r.ctx, r.ac, response, id, file, size)
		if err == nil {
			return nil, nil
		}
		if r.ctx.Err() != nil {
			return nil, r.stopped(id)
		}
		// The PUT URL can expire while a folder is archived. A server that takes parts then still
		// takes this file, whatever its size.
		answer, answered := errors.AsType[*storageError](err)
		expired := answered && (answer.status == http.StatusForbidden || answer.status == http.StatusBadRequest)
		if !expired || response.Multipart == nil || size == 0 {
			return nil, err
		}
	}
	f, ok := osFileFrom(file)
	if !ok {
		return nil, errors.New("only a local file can be uploaded in parts")
	}
	opened, err := r.open(id, f, size)
	if err != nil {
		return nil, err
	}
	numbers := make([]int, opened.count)
	for i := range numbers {
		numbers[i] = i + 1
	}
	return opened, r.sendParts(opened, numbers)
}

func (r *uploadRun) open(id api.PathID, f *os.File, size int64) (*partsFile, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() != size {
		return nil, errSourceChanged
	}
	// Listed before the request, whose answer can be lost after the server acted on it.
	r.mu.Lock()
	r.opened = append(r.opened, id)
	if r.stopSignals == nil {
		r.stopSignals = onInterrupt(func() {
			r.cancel(errUploadInterrupted)
			utils.CliWarning("Canceling the unfinished upload. Press Ctrl+C again to quit at once")
		})
	}
	r.mu.Unlock()

	body, err := r.post(api.IDURL(uploadAPIURL, id, "multipart", nil), map[string]int64{"size": size})
	if err != nil {
		if r.ctx.Err() != nil {
			return nil, r.stopped(id)
		}
		return nil, err
	}
	var plan struct {
		PartSize  int64 `json:"part_size"`
		PartCount int   `json:"part_count"`
	}
	if err := json.Unmarshal(body, &plan); err != nil || plan.PartSize <= 0 || plan.PartCount > maxPartCount ||
		int64(plan.PartCount) != (size-1)/plan.PartSize+1 {
		return nil, errors.New("the server returned an invalid part size for the upload")
	}
	return &partsFile{id: id, file: f, opened: info, size: size, partSize: plan.PartSize, count: plan.PartCount}, nil
}

func (r *uploadRun) sign(id api.PathID, parts []uploadPart) ([]partGrant, error) {
	body, err := r.post(api.IDURL(uploadAPIURL, id, "parts", nil), map[string][]uploadPart{"parts": parts})
	if err != nil {
		return nil, err
	}
	var response struct {
		Parts []partGrant `json:"parts"`
	}
	invalid := errors.New("the server returned invalid part links for the upload")
	if err := json.Unmarshal(body, &response); err != nil || len(response.Parts) != len(parts) {
		return nil, invalid // the body holds signed links, so the decode error is not shown
	}
	grants := make([]partGrant, len(parts))
	for i, part := range parts {
		at := slices.IndexFunc(response.Parts, func(g partGrant) bool { return g.Number == part.Number })
		if at < 0 || response.Parts[at].URL == "" {
			return nil, invalid
		}
		grants[i] = response.Parts[at]
	}
	return grants, nil
}

// sendParts uploads the numbered parts of f. Its first failure ends the whole run.
func (r *uploadRun) sendParts(f *partsFile, numbers []int) error {
	type hashedBatch struct {
		parts []uploadPart
		err   error
	}
	var wg sync.WaitGroup
	// One batch is hashed ahead, so a slow disk leaves no slot idle. Links are still signed only when due.
	batches := make(chan hashedBatch)
	wg.Go(func() {
		defer close(batches)
		for batch := range slices.Chunk(numbers, maxPartsPerRequest) {
			parts, err := f.hash(r.ctx, batch)
			select {
			case batches <- hashedBatch{parts, err}:
			case <-r.ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	})
	for batch := range batches {
		parts, err := batch.parts, batch.err
		var grants []partGrant
		if err == nil {
			grants, err = r.sign(f.id, parts)
		}
		if err != nil {
			r.fail(f.id, err) // keeps the first cause when the run already ended
			break
		}
		for i, part := range parts {
			select {
			case r.slots <- struct{}{}:
			case <-r.ctx.Done():
			}
			if r.ctx.Err() != nil {
				break
			}
			wg.Go(func() {
				defer func() { <-r.slots }()
				if err := r.sendPart(f, part, grants[i]); err != nil {
					r.fail(f.id, err)
				}
			})
		}
		if r.ctx.Err() != nil {
			break
		}
	}
	wg.Wait()
	if r.ctx.Err() == nil {
		if err := f.unchanged(); err != nil {
			r.fail(f.id, err)
		}
	}
	if r.ctx.Err() != nil {
		return r.stopped(f.id)
	}
	return nil
}

// sendPart PUTs one part until storage takes it, with a new link for each retry.
func (r *uploadRun) sendPart(f *partsFile, part uploadPart, grant partGrant) error {
	refusals, breaks := 0, 0
	var firstLoss time.Time
	for attempt := 0; ; attempt++ {
		moved, err := r.putPart(f, part, grant)
		if err == nil {
			r.partStored.Store(time.Now().UnixNano())
			return nil
		}
		if r.ctx.Err() != nil {
			return context.Cause(r.ctx)
		}
		if _, refused := errors.AsType[*unsendableError](err); refused {
			return err
		}
		// Storage refuses bytes that no longer match the signed digest, so name the reason first.
		if changed := f.unchanged(); changed != nil {
			return changed
		}
		var retryAfter time.Duration
		if answer, answered := errors.AsType[*storageError](err); answered {
			if refusals++; refusals > maxPartRetries {
				return fmt.Errorf("part %d of %d failed after %d attempts: %w", part.Number, f.count, refusals, err)
			}
			retryAfter = answer.retryAfter
			firstLoss = time.Time{}
		} else {
			if firstLoss.IsZero() {
				firstLoss = time.Now()
			}
			// Bytes taken into a connection that then breaks are not progress by themselves; a stored part is.
			lost := lostFor(&r.bytesMoved, firstLoss)
			if moved {
				breaks++
				lost = breaks > maxPartRetries && lostFor(&r.partStored, firstLoss)
			}
			if lost {
				return fmt.Errorf("storage could not be reached for %s: %w", connectionLossLimit, err)
			}
		}
		if err := r.pause(attempt, retryAfter); err != nil {
			return err
		}
		grants, err := r.sign(f.id, []uploadPart{part})
		if err != nil {
			return err
		}
		grant = grants[0]
	}
}

// putPart sends one part once. moved reports whether any of it was handed to a connection.
func (r *uploadRun) putPart(f *partsFile, part uploadPart, grant partGrant) (moved bool, err error) {
	ctx, cancel := context.WithCancelCause(r.ctx)
	defer cancel(nil)
	var sentAll atomic.Bool
	idle := time.AfterFunc(partIdleTimeout, func() {
		if sentAll.Load() {
			cancel(errPartUnanswered)
		} else {
			cancel(errPartStalled)
		}
	})
	defer idle.Stop()
	var sent atomic.Int64
	newBody := func() io.Reader {
		var read int64
		return &notifyingReader{f.section(part.Number), func(n int) {
			read += int64(n)
			sent.Add(int64(n))
			r.bytesMoved.Store(time.Now().UnixNano())
			sentAll.Store(read >= part.Size)
			if read >= part.Size {
				idle.Reset(partAnswerTimeout)
			} else {
				idle.Reset(partIdleTimeout)
			}
		}}
	}
	err = putObject(ctx, r.ac, grant.URL, newBody(), newBody, part.Size, grant.Headers, triggerPathOf(f.id))
	if cause := context.Cause(ctx); err != nil && (errors.Is(cause, errPartStalled) || errors.Is(cause, errPartUnanswered)) {
		err = cause
	}
	return sent.Load() > 0, err
}

// trigger hands the stored uploads to the server. When the server lists missing parts of an upload
// in files, it has started nothing, so those parts are sent again and the trigger is repeated.
func (r *uploadRun) trigger(send func(context.Context) ([]byte, error), files []*partsFile) error {
	rounds, attempt := 0, 0
	var firstFailure time.Time
	for {
		r.triggering = true
		var sendErr error
		err := r.step(func() error {
			sendErr = sendTrigger(r.ctx, send)
			if len(files) > 0 && utils.StructuredErrorCode(sendErr) != utils.AuthMFARequired {
				return nil // decided below: the MFA wait would also resend after a 503 the server may have acted on
			}
			return sendErr
		})
		sent := err == nil // false when the run or an MFA wait ended instead
		if sent {
			err = sendErr
		}
		if err == nil || len(files) == 0 || r.ctx.Err() != nil || isUnconfirmed(err) {
			return err
		}
		unsent := sent && utils.HTTPStatusCode(err) == 0 // with an answer lost, it would be unconfirmed
		code, status := utils.StructuredErrorCode(err), utils.HTTPStatusCode(err)
		switch {
		case code == utils.WebFTPMultipartIncomplete:
			missing := missingParts(err, files)
			if len(missing) == 0 || rounds >= maxResendRounds {
				return utils.Reword(err, "the server is still missing parts of the upload. Upload it again")
			}
			rounds++
			attempt, firstFailure = 0, time.Time{}
			r.triggering = false
			for f, numbers := range missing {
				if err := r.sendParts(f, numbers); err != nil {
					return err
				}
			}
		case unsent, status == http.StatusTooManyRequests, code == utils.WebFTPStorageUnavailable: // the server changed nothing
			if firstFailure.IsZero() {
				firstFailure = time.Now()
			}
			if lostFor(&r.bytesMoved, firstFailure) {
				return err
			}
			r.triggering = false
			if err := r.pause(attempt, utils.RetryAfter(err)); err != nil {
				return err
			}
			attempt++
		default:
			return err
		}
	}
}

// finish ends the storing and triggering that returned err. It cancels every upload the run opened
// unless the server took it or may have.
func (r *uploadRun) finish(err error) error {
	defer r.cancel(nil)
	r.mu.Lock()
	opened, stop := r.opened, r.stopSignals
	r.mu.Unlock()
	if stop == nil {
		return err
	}
	if err == nil {
		stop()
		if r.ctx.Err() != nil { // Ctrl+C after the server took the upload
			return &unconfirmedError{errUploadInterrupted}
		}
		return nil
	}
	defer stop()
	interrupted := errors.Is(context.Cause(r.ctx), errUploadInterrupted)
	if isUnconfirmed(err) && !interrupted {
		return err
	}
	canceled, taken := r.abort(opened)
	if interrupted {
		err = errUploadInterrupted
	}
	// The trigger is all or nothing, so one upload that could be canceled proves it started none.
	if r.triggering && !canceled && (interrupted || taken) {
		return &unconfirmedError{err}
	}
	return err
}

// abort discards unfinished uploads. It reports whether the server confirmed canceling one, and
// whether it refused because it had already taken one. It runs on its own clock because the run
// may have ended already.
func (r *uploadRun) abort(ids []api.PathID) (canceled, taken bool) {
	ctx, cancel := context.WithTimeout(client.WithRepeatable(context.Background()), abortTimeout)
	defer cancel()
	var anyCanceled, anyTaken atomic.Bool
	runConcurrent(len(ids), bulkPollConcurrency, func(i int) error {
		err := r.abortOne(ctx, ids[i])
		switch {
		case err == nil:
			anyCanceled.Store(true)
		case utils.HTTPStatusCode(err) == http.StatusConflict:
			anyTaken.Store(true)
		case utils.HTTPStatusCode(err) == http.StatusNotFound: // nothing is left to cancel
		default:
			utils.CliWarning("Could not cancel the unfinished upload %s: %s. The server discards it when its time limit ends", ids[i], err)
		}
		return nil
	})
	return anyCanceled.Load(), anyTaken.Load()
}

func (r *uploadRun) abortOne(ctx context.Context, id api.PathID) error {
	for attempt := 0; ; attempt++ {
		_, err := r.ac.SendDeleteRequestWithContext(ctx, api.IDURL(uploadAPIURL, id, "multipart", nil))
		if err == nil || !utils.IsTransientRequestError(err) {
			return err
		}
		select {
		case <-time.After(utils.NextPollBackoff(partRetryTick, attempt, utils.RetryAfter(err))):
		case <-ctx.Done():
			return err
		}
	}
}

// lostFor reports whether progress stood still for connectionLossLimit, counted from the first
// failure of the step that asks, so an idle time before it is not held against it.
func lostFor(progress *atomic.Int64, firstFailure time.Time) bool {
	last := time.Unix(0, progress.Load())
	if last.Before(firstFailure) {
		last = firstFailure
	}
	return time.Since(last) >= connectionLossLimit
}

// missingParts reads the parts a webftp_multipart_incomplete refusal lists, or returns nil when
// it names an upload or a part that is not in files.
func missingParts(err error, files []*partsFile) map[*partsFile][]int {
	carrier, ok := errors.AsType[interface {
		error
		ErrorFields() map[string]any
	}](err)
	if !ok {
		return nil
	}
	raw, _ := json.Marshal(carrier.ErrorFields())
	type listed struct {
		ID    string `json:"id"`
		Parts []int  `json:"parts"`
	}
	var body struct {
		listed
		Items []listed `json:"items"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return nil
	}
	if len(body.Items) == 0 && len(files) == 1 {
		body.Items = []listed{{files[0].id.String(), body.Parts}}
	}
	missing := map[*partsFile][]int{}
	for _, item := range body.Items {
		at := slices.IndexFunc(files, func(f *partsFile) bool { return f.id.String() == item.ID })
		if at < 0 || len(item.Parts) == 0 {
			return nil
		}
		f := files[at]
		numbers := slices.Compact(slices.Sorted(slices.Values(item.Parts)))
		if numbers[0] < 1 || numbers[len(numbers)-1] > f.count {
			return nil
		}
		missing[f] = numbers
	}
	return missing
}

// partsPollTimeout is how long the server gives an upload in parts from its trigger to its result.
func partsPollTimeout(size int64, unzip bool) time.Duration {
	limit := max(minPartsCommandTime, time.Duration((size+partsBytesPerSecond-1)/partsBytesPerSecond)*time.Second)
	if unzip {
		limit += unzipCommandTime
	}
	return limit + partsSettleTime
}
