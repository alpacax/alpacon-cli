package event

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/alpacax/alpacon-cli/api"
	"github.com/alpacax/alpacon-cli/api/iam"
	"github.com/alpacax/alpacon-cli/api/server"
	"github.com/alpacax/alpacon-cli/api/types"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/localsignal"
	"github.com/alpacax/alpacon-cli/utils"
)

const (
	getEventURL            = "/api/events/commands/"
	approvalRefreshTimeout = time.Second

	// Base tick utils.NextPollTick widens, for the poll behind a stream that may
	// have lost the fin.
	streamPollTick = time.Second

	// finDeliverablePollTick paces that poll while the stream can still deliver the
	// fin, bounding how late a lost fin is noticed. It is the slowest gap NextPollTick
	// reaches from streamPollTick, so a run whose fin arrives spends no service-token
	// quota on reads once a second.
	finDeliverablePollTick = 10 * time.Second
)

// CommandPollTick paces a command poll with no stream behind it. A var so a test's
// helper process, which no in-process seam reaches, can shorten it.
var CommandPollTick = time.Second

// maxGapWidth caps enumerated missing seqs (per gap and cumulatively) so a buggy or
// hostile server can't spin the CLI or grow the skipped/missing slices without bound.
// var, not const, so tests can lower it.
var maxGapWidth = 100_000

// Gap-fill re-fetches back off exponentially while a seq stays missing, then give up
// after gapFillMaxNoProgress no-progress attempts (~34s: 0.3+0.6+1.2+2.4+4.8+5*5).
// var, not const, so tests can shorten them.
var (
	gapFillInitialInterval = 300 * time.Millisecond
	gapFillBackoffFactor   = 2
	gapFillMaxInterval     = 5 * time.Second
	gapFillMaxNoProgress   = 11
)

// gapFillNow is a seam so tests drive backoff timing deterministically.
var gapFillNow = time.Now

// errPollCancelled ends a poll whose caller has already finished—a stream that
// exited on the fin event—so it stops instead of spending another request of the
// throttle budget this pacing exists to protect.
var errPollCancelled = errors.New("poll cancelled")

// commandSubmitter creates one command on the server. The stream and the
// polling fallback take one so the lane it submits on—a shell line or a
// verified file—is decided once, by whoever builds the closure.
type commandSubmitter func() (CommandResponse, error)

type SubmissionObserver interface {
	CommandSubmitted(commandID string)
}

// SettlementObserver is told the detail a finished command's run settled on. A writer that wraps
// this or a SubmissionObserver must implement Unwrap() io.Writer, or the observer is not found.
type SettlementObserver interface {
	CommandSettled(details EventDetails)
}

// pollSeams are what only a stream or a test supplies. A stream sets the policy
// for a poll beside it (cancel, finAtRisk, uncapped); a test sets the clock. The
// zero value polls uncancellably on the real clock at the tick it is given, under
// the failure cap.
// Passed rather than kept in package vars—a poll outlives the stream that started
// it by an in-flight request, and a test swapping a var would swap it under a
// loop still running.
type pollSeams struct {
	runRead          func(func() error) error
	transfer         bool      // download commands keep their original status and timeout
	initialDeadline  time.Time // setup may have spent part of the initial wait
	executionStarted bool      // the run deadline was set before polling
	cancel           <-chan struct{}
	// finAtRisk, for a poll beside a stream, closes once that stream may have lost
	// the fin. Until then the poll reads every finDeliverablePollTick.
	finAtRisk <-chan struct{}
	// finRead carries a fin's read that shows a delivery or an ended session.
	finRead <-chan finRead
	now     func() time.Time
	after   func(time.Duration) <-chan time.Time
	// uncapped lifts the failure cap, for a poll beside a stream whose fin can
	// still end the run while the result reads fail.
	uncapped bool
	// readFirst sends the first read at once rather than a gap later.
	readFirst          bool
	firstReadGrace     time.Duration // bounded final read when the approval window is already over
	fixedRunDeadline   bool          // the first delivered or running read starts the only run deadline, even if the delivery rolls back
	readHold           func(EventDetails) (EventDetails, bool)
	strictDeadlineRead bool          // require a status at the approval deadline
	ownLateNotice      bool          // the caller prints the late-result notice itself
	lossLimit          time.Duration // CommandPoll.LossLimit
	runTimeout         time.Duration // the run's ALPACON_EXEC_TIMEOUT when the caller already read it
}

// finRead is a command detail read by the stream loop, with the time it was seen.
type finRead struct {
	details EventDetails
	at      time.Time
}

// readHistory classifies reads of one command. Use it from only one goroutine at a time.
type readHistory struct {
	sessionEnded                            func(status string) bool // nil follows a hold whatever its session's state
	ended                                   *CommandWorkSession      // an ended session never becomes active again
	holdSeen, holdOpen, approved, delivered bool
	onHint                                  func(hint string) // PendingApprovalError.OnHint
}

func newSubmissionHistory(held *PendingApprovalError) *readHistory {
	history := &readHistory{sessionEnded: types.IsEndedWorkSessionStatus}
	if held != nil {
		history.observe(EventDetails{Status: "awaiting_approval", WorkSession: &CommandWorkSession{ID: held.WorkSessionID, Status: held.WorkSessionStatus}})
		history.onHint = held.OnHint
	}
	return history
}

func (h *readHistory) observe(d EventDetails) (EventDetails, bool) {
	if hint := d.WaitHint(); hint != "" && h.onHint != nil {
		h.onHint(hint)
	}
	switch status := d.WorkSessionStatus(); {
	case h.sessionEnded == nil:
	case status != "" && h.sessionEnded(status):
		h.ended = &CommandWorkSession{ID: d.WorkSessionID(), Status: status}
	case status == "" && h.ended != nil:
		d.WorkSession = &CommandWorkSession{ID: cmp.Or(d.WorkSessionID(), h.ended.ID), Status: h.ended.Status}
	}
	leftApproval := hasLeftApproval(d.Status)
	awaitingApproval := IsAwaitingApprovalStatus(d.Status)
	if h.holdOpen && !IsHeldStatus(d) {
		leftHold := leftApproval || d.Status == "queued" || d.Status == "scheduled"
		h.approved = h.approved || (leftHold && d.VerificationStatus == "")
		h.holdOpen = false
	}
	if d.VerificationStatus != "" {
		h.approved = d.VerificationStatus == "approved"
	}
	if d.VerificationStatus == "" {
		switch d.Status {
		case "queued", "scheduled":
			d.approvedHandoff = h.approved
		case "error":
			d.approvedHandoff = (h.approved || h.holdOpen) && IsHeldStatus(d)
		}
	}
	held := awaitingApproval || IsApprovedHandoff(d) ||
		((h.holdSeen || h.delivered) && IsHeldStatus(d)) || (h.delivered && IsUndispatchedStatus(d.Status))
	h.holdSeen = h.holdSeen || awaitingApproval
	h.holdOpen = h.holdOpen || awaitingApproval
	h.delivered = h.delivered || leftApproval
	d.endedHold = held && h.sessionEnded != nil && h.sessionEnded(d.WorkSessionStatus())
	return d, held
}

// readCommand bounds each GET separately because MFA can outlast the refused request.
func (s pollSeams) readCommand(ac *client.AlpaconClient, id api.PathID, remaining func() time.Duration) (detail EventDetails, timedOut, recoveryFailed bool, err error) {
	var refused bool
	var failures int
	read := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), remaining())
		defer cancel()
		readErr := ctx.Err()
		if readErr == nil {
			detail, readErr = getCommandByPathIDWithContext(ctx, ac, id)
		}
		timedOut = errors.Is(ctx.Err(), context.DeadlineExceeded) && !utils.IsAgentBlocked(readErr)
		if s.runRead != nil {
			refused = utils.StructuredErrorCode(readErr) == utils.AuthMFARequired && utils.HTTPStatusCode(readErr) != http.StatusTooManyRequests
			if utils.IsTransientRequestError(readErr) {
				failures++
			} else {
				failures = 0
			}
		}
		return readErr
	}
	if s.runRead == nil {
		err = read()
		return detail, timedOut, false, err
	}
	err = s.runRead(read)
	// An exhausted MFA retry loop must not start a second failure budget.
	recoveryFailed = err != nil && !timedOut && (refused || failures >= utils.MaxConsecutivePollFailures)
	return detail, timedOut, recoveryFailed, err
}

func (s pollSeams) observeRead(d EventDetails) (EventDetails, bool) {
	if !s.transfer {
		d.Status = d.ExecutionStatus()
	}
	if s.readHold != nil {
		return s.readHold(d)
	}
	return d, IsHeldStatus(d)
}

// takeFinRead observes the fin's waiting read, or returns a zero finRead when there is none.
func (s pollSeams) takeFinRead() finRead {
	select {
	case read := <-s.finRead:
		read.details, _ = s.observeRead(read.details)
		return read
	default:
		return finRead{}
	}
}

func (s pollSeams) Now() time.Time {
	if s.now == nil {
		return time.Now()
	}
	return s.now()
}

// After hands back a channel rather than blocking, so a wait can lose to cancel.
func (s pollSeams) After(d time.Duration) <-chan time.Time {
	if s.after == nil {
		return time.After(d)
	}
	return s.after(d)
}

// gapFillState throttles gap-fill re-fetches while lastSeq is not advancing and
// records seqs given up on so they can be retried once at command end.
type gapFillState struct {
	lastAttempt time.Time
	noProgress  int
	skipped     []int
}

// giveUpGap advances past a never-filled hole, delivering the chunks it has and
// recording the still-missing seqs for one retry at command end. nextSeq is the
// live chunk that exposed the hole.
func (g *gapFillState) giveUpGap(lastSeq, nextSeq int, missing []Chunk, out io.Writer) int {
	if nextSeq-lastSeq-1 > maxGapWidth {
		// Gap too wide to track per-seq (buggy/hostile server): skip recording, but
		// still deliver fetched chunks (missing is response-bounded, the range isn't).
		for _, c := range missing {
			if c.Seq > lastSeq && c.Seq < nextSeq {
				_, _ = fmt.Fprint(out, c.Content)
			}
		}
		utils.CliWarning("chunk seq(s) %d..%d still missing after %d attempts; skipping (gap too large to recover); output may be incomplete",
			lastSeq+1, nextSeq-1, gapFillMaxNoProgress)
		g.noProgress = 0
		return nextSeq - 1
	}
	bySeq := chunkContent(missing)
	var lost []int
	recorded := 0
	for s := lastSeq + 1; s < nextSeq; s++ {
		if content, ok := bySeq[s]; ok {
			_, _ = fmt.Fprint(out, content)
		} else {
			lost = append(lost, s)
			// Bound g.skipped's total growth so a hostile server can't accumulate
			// unbounded skips via many sub-maxGapWidth gaps over a long stream.
			if len(g.skipped) < maxGapWidth {
				g.skipped = append(g.skipped, s)
				recorded++
			}
		}
		lastSeq = s
	}
	switch {
	case recorded == len(lost):
		utils.CliWarning("chunk seq(s) %s still missing after %d attempts; skipping for now (will retry at command end)",
			formatSeqs(lost), gapFillMaxNoProgress)
	case recorded > 0:
		// Budget filled mid-gap: only the recorded prefix gets the command-end retry.
		utils.CliWarning("chunk seq(s) %s still missing after %d attempts; skipping (recorded %d of %d for retry at command end, skip budget exhausted); output may be incomplete",
			formatSeqs(lost), gapFillMaxNoProgress, recorded, len(lost))
	default:
		utils.CliWarning("chunk seq(s) %s still missing after %d attempts; skipping (skip budget exhausted, no retry); output may be incomplete",
			formatSeqs(lost), gapFillMaxNoProgress)
	}
	g.noProgress = 0
	return lastSeq
}

// recoverSkipped makes a final fetch for seqs skipped mid-stream (giveUpGap),
// printing late content out of order and reporting still-absent seqs as lost.
// g.skipped is ascending, so the fetch is bounded to [first seq, last seq].
func (g *gapFillState) recoverSkipped(ac *client.AlpaconClient, cmdID api.PathID, out io.Writer) {
	if len(g.skipped) == 0 {
		return
	}
	final, err := getCommandChunks(ac, cmdID, g.skipped[0], g.skipped[len(g.skipped)-1])
	if err != nil {
		warnUnreadChunks(err, "failed to fetch skipped chunks (seq %s): %v; output may be incomplete", formatSeqs(g.skipped), err)
		return
	}
	bySeq := chunkContent(final)
	var recovered, lost []int
	for _, s := range g.skipped {
		if content, ok := bySeq[s]; ok {
			_, _ = fmt.Fprint(out, content)
			recovered = append(recovered, s)
		} else {
			lost = append(lost, s)
		}
	}
	if len(recovered) > 0 {
		utils.CliWarning("late chunk seq(s) %s recovered at command end (printed out of order)", formatSeqs(recovered))
	}
	if len(lost) > 0 {
		utils.CliWarning("chunk seq(s) %s never arrived; output may be incomplete", formatSeqs(lost))
	}
}

func gapFillInterval(noProgress int) time.Duration {
	d := gapFillInitialInterval
	for i := 1; i < noProgress; i++ {
		d *= time.Duration(gapFillBackoffFactor)
		if d >= gapFillMaxInterval {
			return gapFillMaxInterval
		}
	}
	return d
}

// GetEventList returns the newest tail commands. The endpoint sorts -scheduled_at,
// so the newest ones arrive first and the walk stops as soon as tail is reached.
func GetEventList(ac *client.AlpaconClient, tail int, serverName string, userName string) ([]EventAttributes, error) {
	params := map[string]string{}
	if serverName != "" {
		serverID, err := server.GetServerIDByName(ac, serverName)
		if err != nil {
			return nil, err
		}
		params["server"] = serverID
	}
	if userName != "" {
		userID, err := iam.GetUserIDByName(ac, userName)
		if err != nil {
			return nil, err
		}
		params["requested_by"] = userID
	}

	events, err := api.FetchPagesUpTo[EventDetails](ac, getEventURL, params, tail)
	if err != nil {
		return nil, err
	}

	eventList := make([]EventAttributes, 0, len(events))
	for _, event := range events {
		status := utils.BoolPointerToString(event.Success)
		cell := status
		if IsDeniedStatus(event.Status) {
			reason := event.Rejection().ErrorCode()
			if reason == "" {
				reason = "cause not recorded"
			}
			cell = "denied: " + utils.SanitizeTerminalText(reason)
		} else if event.IsRejected() {
			cell = event.Label()
		}
		eventList = append(eventList, EventAttributes{
			ID:                    event.ID,
			Server:                event.Server.Name,
			Shell:                 event.Shell,
			Command:               event.Line,
			Result:                utils.Truncate(event.Result, 70),
			Status:                status,
			StatusCell:            cell,
			ExitCode:              event.ExitCode,
			ErrorPhase:            event.ErrorPhase,
			Operator:              event.RequestedBy.Name,
			RequestedAt:           utils.RelativeTime(event.AddedAt),
			ApprovedFileExecution: event.ApprovedFileExecution,
			DenialCode:            event.DenialCode,
			CommandRejection:      event.CommandRejection,
		})
	}
	return eventList, nil
}

func SubmitCommand(ac *client.AlpaconClient, serverName, command string, username, groupname string, env map[string]string, workSessionID, purpose string) (CommandResponse, error) {
	serverID, err := server.GetServerIDByName(ac, serverName)
	if err != nil {
		return CommandResponse{}, utils.MarkSubmission(err)
	}
	commandRequest := newCommandRequest(serverID, username, groupname, workSessionID, purpose)
	commandRequest.Shell = "system"
	commandRequest.Line = command
	commandRequest.Env = env
	return postCommand(ac, serverName, commandRequest)
}

// SubmitFileCommand submits a verified file execution: the same endpoint as
// SubmitCommand, selected onto the file lane by the file object. The body
// carries no line, data or env—the server derives the first two and refuses
// all three by key presence. A nil Args is sent as an empty list, which is the
// server's default and the shape the contract names.
func SubmitFileCommand(ac *client.AlpaconClient, serverName string, file FileExecution, username, groupname, workSessionID, purpose string) (CommandResponse, error) {
	serverID, err := server.GetServerIDByName(ac, serverName)
	if err != nil {
		return CommandResponse{}, utils.MarkSubmission(err)
	}
	if file.Args == nil {
		file.Args = []string{}
	}
	commandRequest := newCommandRequest(serverID, username, groupname, workSessionID, purpose)
	commandRequest.File = &file
	return postCommand(ac, serverName, commandRequest)
}

// newCommandRequest fills the fields both lanes share; the caller sets the lane.
func newCommandRequest(serverID, username, groupname, workSessionID, purpose string) *CommandRequest {
	return &CommandRequest{
		Username:    username,
		Groupname:   groupname,
		Server:      serverID,
		RunAfter:    []string{},
		WorkSession: workSessionID,
		Purpose:     purpose,
		// Declared on every submission, --detach included: a demand is reported to the caller
		// as soon as it is seen, never waited out.
		PurposeDemandSupported: true,
	}
}

func postCommand(ac *client.AlpaconClient, serverName string, commandRequest *CommandRequest) (CommandResponse, error) {
	respBody, err := ac.SendPostRequest(getEventURL, commandRequest)
	if err != nil {
		return CommandResponse{}, utils.MarkSubmission(utils.OutcomeCheck(err, submittedCommandCheck(serverName)))
	}
	var cmdResponse []CommandResponse
	if err = json.Unmarshal(respBody, &cmdResponse); err != nil {
		// A close-delimited body cut short arrives without a read error.
		return CommandResponse{}, utils.OutcomeCheck(utils.MarkOutcomeUnknown(err), submittedCommandCheck(serverName))
	}
	if len(cmdResponse) == 0 {
		return CommandResponse{}, fmt.Errorf("server returned empty command list")
	}
	created := cmdResponse[0]
	pathID, err := api.RequireResponseID(created.ID, "command")
	if err != nil {
		return CommandResponse{}, fmt.Errorf("the server created the command, but its ID is unusable (%w); check for it before submitting again", err)
	}
	created.ID = pathID.String()
	created.pathID = pathID
	return created, nil
}

// submittedCommandCheck names the read that shows whether a lost submission reached serverName,
// unfiltered when POSIX shells and PowerShell cannot both take the name as one word.
func submittedCommandCheck(serverName string) utils.NextAction {
	command := "alpacon exec ls"
	if word, ok := utils.ShellWord(serverName); ok {
		command += " --server " + word
	}
	return utils.NextAction{Command: command, Description: "Check whether the command was submitted before running it again"}
}

// AnswerPurposeDemand states what a parked command is for and sends it back
// through verification. The server re-judges it once with the purpose in hand,
// and whatever that verdict is—run, hold for a human, or deny—follows the path an
// un-parked command takes.
//
// The server answers a command that is not parked and an answer from anyone but
// the requester with the same error, so a failure here cannot be read as "the
// deadline passed" specifically.
func AnswerPurposeDemand(ac *client.AlpaconClient, cmdID, purpose string) error {
	pathID, err := api.RequireID(cmdID, "command")
	if err != nil {
		return err
	}
	_, err = ac.SendPostRequest(api.IDURL(getEventURL, pathID, "purpose", nil), CommandPurposeRequest{Purpose: purpose})
	return err
}

func GetCommandByID(ac *client.AlpaconClient, cmdID string) (EventDetails, error) {
	return GetCommandByIDWithContext(context.Background(), ac, cmdID)
}

// GetCommandByIDWithContext reads a command's details within the caller's context.
func GetCommandByIDWithContext(ctx context.Context, ac *client.AlpaconClient, cmdID string) (EventDetails, error) {
	pathID, err := api.RequireID(cmdID, "command")
	if err != nil {
		return EventDetails{}, err
	}
	return getCommandByPathIDWithContext(ctx, ac, pathID)
}

func getCommandByPathID(ac *client.AlpaconClient, pathID api.PathID) (EventDetails, error) {
	return getCommandByPathIDWithContext(context.Background(), ac, pathID)
}

func getCommandByPathIDWithContext(ctx context.Context, ac *client.AlpaconClient, pathID api.PathID) (EventDetails, error) {
	responseBody, err := ac.SendGetRequestWithContext(ctx, api.IDURL(getEventURL, pathID, "", nil))
	if err != nil {
		return EventDetails{}, err
	}
	var response EventDetails
	if err = json.Unmarshal(responseBody, &response); err != nil {
		return EventDetails{}, err
	}
	if err = json.Unmarshal(responseBody, &response.SudoGrant); err != nil {
		return EventDetails{}, err
	}
	return response, nil
}

// CommandPoll keeps the command deadline and approval state across read retries.
type CommandPoll struct {
	Client   *client.AlpaconClient
	ID       api.PathID
	Transfer bool // keep the original status and deadline for downloads
	// RunRead wraps one detail request, including the final deadline read.
	RunRead func(func() error) error
	// LossLimit, when set, is how long reads may keep failing once the command was seen running,
	// in place of the cap on consecutive failures.
	LossLimit time.Duration
}

// PollExecution waits for the command to finish or enter an approval hold.
func (p CommandPoll) PollExecution() (EventDetails, error) {
	return pollCommandExecution(p.Client, p.ID, ExecutionTimeout(), CommandPollTick, false, pollSeams{runRead: p.RunRead, transfer: p.Transfer, lossLimit: p.LossLimit})
}

// PollCommandExecution polls a transfer command with the default timeout and tick. An MFA refusal
// (auth_mfa_required) is returned at once as the typed error, so the caller can wait
// for MFA and poll again; the poll only reads, so that is safe.
func PollCommandExecution(ac *client.AlpaconClient, cmdID api.PathID) (EventDetails, error) {
	return (CommandPoll{Client: ac, ID: cmdID, Transfer: true}).PollExecution()
}

// WaitCommand polls from known, read at started. A hold may last until started+timeout,
// and the run gets ALPACON_EXEC_TIMEOUT from the first delivered read. A hold in an ended session stops it.
// onRead gets each read in order and whether it is held; ran reports a delivered or running read after the last hold.
func WaitCommand(ac *client.AlpaconClient, cmdID string, known EventDetails, started time.Time, timeout time.Duration, sessionEnded func(status string) bool, onRead func(d EventDetails, held bool)) (details EventDetails, ran bool, err error) {
	pathID, err := api.RequireID(cmdID, "command")
	if err != nil {
		return known, false, err
	}
	return (CommandPoll{Client: ac, ID: pathID}).Wait(known, started, timeout, sessionEnded, onRead)
}

// Wait follows an approval hold through execution with the deadlines of WaitCommand.
func (p CommandPoll) Wait(known EventDetails, started time.Time, timeout time.Duration, sessionEnded func(string) bool, onRead func(EventDetails, bool)) (EventDetails, bool, error) {
	return p.waitCommandObserved(known, started, timeout, CommandPollTick, sessionEnded, onRead)
}

func waitCommand(ac *client.AlpaconClient, pathID api.PathID, known EventDetails, timeout, tick time.Duration, sessionEnded func(string) bool) (EventDetails, error) {
	details, _, err := (CommandPoll{Client: ac, ID: pathID}).waitCommandObserved(known, time.Now(), timeout, tick, sessionEnded, nil)
	return details, err
}

func (p CommandPoll) waitCommandObserved(known EventDetails, started time.Time, timeout, tick time.Duration, sessionEnded func(string) bool, onRead func(EventDetails, bool)) (details EventDetails, ran bool, err error) {
	history := &readHistory{sessionEnded: sessionEnded}
	if !p.Transfer {
		known.Status = known.ExecutionStatus()
	}
	known, _ = history.observe(known)
	history.holdSeen = history.holdSeen || IsHeldStatus(known)
	delivered := history.delivered
	readHold := func(d EventDetails) (EventDetails, bool) {
		d, held := history.observe(d)
		switch {
		case held:
			ran = false
		case hasLeftApproval(d.Status):
			ran = true
		}
		if onRead != nil {
			onRead(d, held)
		}
		return d, held
	}
	seams := pollSeams{runRead: p.RunRead, transfer: p.Transfer, lossLimit: p.LossLimit, executionStarted: delivered, fixedRunDeadline: true, strictDeadlineRead: true, readHold: readHold, ownLateNotice: true}
	runTimeout := ExecutionTimeout() // read once, so an invalid value warns once
	seams.runTimeout = runTimeout
	seams.initialDeadline = started.Add(timeout)
	if delivered {
		seams.initialDeadline = started.Add(runTimeout)
	}
	details, err = pollCommandExecution(p.Client, p.ID, runTimeout, tick, !delivered, seams)
	err = requireStatus(details, err)
	if details.Status == "" {
		details = known
	}
	if !delivered {
		details, err = refreshApprovalPoll(p.Client, p.ID, details, err, tick, seams)
	}
	return details, ran, err
}

// ErrNoCommandStatus is a command detail read that named no status, which says nothing about the command.
var ErrNoCommandStatus = errors.New("the command details included no status")

func execTimeoutValue() string {
	return strings.TrimSpace(os.Getenv("ALPACON_EXEC_TIMEOUT"))
}

// ValidateExecTimeout rejects nonpositive waits before submission. Leave parse
// errors to ExecutionTimeout so the wait still warns and uses its default.
func ValidateExecTimeout() error {
	if d, err := time.ParseDuration(execTimeoutValue()); err == nil && d <= 0 {
		return utils.MarkUsageError(errors.New("ALPACON_EXEC_TIMEOUT must be a positive duration (e.g. 30m or 1h)"))
	}
	return nil
}

// ExecTimeoutSet reports whether ALPACON_EXEC_TIMEOUT holds a value, even one ExecutionTimeout
// cannot read and replaces with the default.
func ExecTimeoutSet() bool { return execTimeoutValue() != "" }

// ExecutionTimeout is the wait budget shared by command and download polling.
func ExecutionTimeout() time.Duration {
	if v := execTimeoutValue(); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
		utils.CliWarning("ALPACON_EXEC_TIMEOUT=%q is not a valid duration (e.g. \"30m\", \"1h\"), using default 30m", v)
	}
	return 30 * time.Minute
}

// isPollWaitStatus keeps a stream open through execution, pending delivery
// after approval and, when requested, the approval hold itself.
func isPollWaitStatus(details EventDetails, waitApproval bool) bool {
	return IsRunningStatus(details.ExecutionStatus()) || IsApprovedHandoff(details) || (waitApproval && IsHeldStatus(details))
}

// IsHeldStatus reports an approval hold, the transient error status after an approval included.
func IsHeldStatus(details EventDetails) bool {
	return IsAwaitingApprovalStatus(details.Status) ||
		(details.Status == "error" && (details.ErrorPhase == nil || *details.ErrorPhase == ""))
}

// hasLeftApproval reports a status past the approval hold: the command was delivered or is running.
func hasLeftApproval(status string) bool {
	return IsRunningStatus(status) && !IsUndispatchedStatus(status)
}

// IsUndispatchedStatus reports a command not yet delivered to the agent, which can still be verified and held.
func IsUndispatchedStatus(status string) bool {
	return status == "verifying" || status == "queued" || status == "scheduled"
}

// mayPredateDelivery reports a read that can be older than a delivery another read saw.
func mayPredateDelivery(details EventDetails) bool {
	return IsHeldStatus(details) || IsUndispatchedStatus(details.Status)
}

// IsApprovedHandoff reports approval of a command whose delivery is still pending.
// A wait may infer it from earlier reads when verification_status is absent.
func IsApprovedHandoff(details EventDetails) bool {
	return (details.VerificationStatus == "approved" || details.approvedHandoff) && !IsAwaitingApprovalStatus(details.Status) &&
		(IsHeldStatus(details) || IsUndispatchedStatus(details.Status))
}

// pollCommandExecution waits for a command to settle, with a separate throttle budget for each phase.
// A fixed run deadline starts on the first delivered or running read, unless setup already set it.
func pollCommandExecution(ac *client.AlpaconClient, pathID api.PathID, timeout, tick time.Duration, waitApproval bool, seams pollSeams) (EventDetails, error) {
	var response EventDetails
	seenRunning := seams.executionStarted
	lateResultShown := false
	executionAfterApproval := seenRunning
	running := !seams.transfer && seams.executionStarted

	started := seams.Now()
	deadline := seams.initialDeadline
	if deadline.IsZero() {
		deadline = started.Add(timeout)
	}
	finAtRisk := seams.finAtRisk // nil once closed, so a wait never selects it again
	// pace returns the next wait and the signal that cuts it short, nil when none should.
	pace := func() (time.Duration, <-chan struct{}) {
		if finAtRisk != nil {
			select {
			case <-finAtRisk:
				finAtRisk = nil
			default:
				return finDeliverablePollTick, finAtRisk
			}
		}
		return utils.NextPollTick(tick, seams.Now().Sub(started)), nil
	}
	delay, lost := pace()
	readFirst := seams.readFirst
	if readFirst {
		delay, lost = 0, nil
	}
	failures, throttles := 0, 0
	var firstLoss time.Time // of the reads failing now
	budget := utils.NewThrottleBudget(deadline.Sub(started))
	lastRefusalHint := ""

	startRun := func(at time.Time) {
		seenRunning = true
		executionAfterApproval = waitApproval
		waitApproval = false
		budget = utils.NewThrottleBudget(timeout)
		deadline = at.Add(timeout)
	}
	// takeFinRead reports whether the fin's read was the first to see a delivery. It keeps a hold that ended for good.
	takeFinRead := func() bool {
		read := seams.takeFinRead()
		firstDelivery := !seenRunning && hasLeftApproval(read.details.Status)
		if firstDelivery || read.details.endedHold {
			response = read.details
		}
		if firstDelivery {
			running = true
			startRun(read.at)
		}
		return firstDelivery
	}

	for {
		select {
		case <-seams.cancel:
			return response, errPollCancelled
		default:
		}
		// Never sleep past the deadline, or the timeout lands a whole gap late—10
		// ticks at the slow pace, 60 once throttled. An extended deadline always
		// leaves the whole wait, so a throttled retry still gets its poll.
		if wait := min(delay, deadline.Sub(seams.Now())); wait > 0 {
			select {
			case <-seams.After(wait):
			case <-lost: // read now: a fresh gap from here could land later than this one
			case <-seams.cancel:
				return response, errPollCancelled
			}
		}
		if takeFinRead(); response.endedHold {
			return response, nil
		}
		var grace time.Duration
		if readFirst {
			grace = seams.firstReadGrace
			readFirst = false
		}
		// Without an approval wait, no caller reads again for a delivery since the last read.
		checkAtDeadline := running || executionAfterApproval || (seams.fixedRunDeadline && !waitApproval)
		var finalRead bool
		current, timedOut, recoveryFailed, err := seams.readCommand(ac, pathID, func() time.Duration {
			remaining := max(deadline.Sub(seams.Now()), grace)
			if remaining <= 0 && checkAtDeadline {
				finalRead = true // An MFA retry can be the final read.
				return approvalRefreshTimeout
			}
			return remaining
		})
		if recoveryFailed {
			return response, err
		}
		// A failed final read leaves the last running status in effect. A gate denial still wins.
		if finalRead && running && (err != nil || current.Status == "") && !refusesRead(err) {
			return response, &ClientTimeoutError{hint: cmp.Or(utils.RefusalHint(err), lastRefusalHint), run: true}
		}
		if err != nil && timedOut {
			if checkAtDeadline && !finalRead {
				continue
			}
			if finalRead && seams.strictDeadlineRead {
				return response, err // an unanswered read says nothing about whether the run is over
			}
			return response, &ClientTimeoutError{hint: lastRefusalHint, run: seenRunning}
		}
		lastRefusalHint = ""
		switch {
		case err != nil && !utils.IsTransientRequestError(err):
			return response, err
		case err != nil && finalRead && seams.strictDeadlineRead && (seams.lossLimit == 0 || !seenRunning):
			return response, err // a failed read says nothing about whether the run is over
		case err != nil && finalRead:
			return response, &ClientTimeoutError{hint: utils.RefusalHint(err), run: seenRunning}
		case err != nil && utils.HTTPStatusCode(err) == http.StatusTooManyRequests:
			firstLoss = time.Time{}
			lastRefusalHint = utils.RefusalHint(err) // kept for a timeout that ends while throttled
			delay, lost = utils.NextPollBackoff(tick, throttles, utils.RetryAfter(err)), nil
			throttles++
			// The wait can reach two timeouts, and nothing else on this path
			// prints while it lasts.
			budget.WarnThrottled(delay)
			// The server is alive: the command may be done, only its result GET refused.
			// Budgeted so a token stuck over quota gives up—extending by exactly the
			// wait would keep the deadline ahead forever.
			if newDeadline, extended := budget.Extend(deadline, delay); extended {
				deadline = newDeadline
			}
			continue
		case err != nil:
			failures++
			if firstLoss.IsZero() {
				firstLoss = seams.Now()
			}
			ridesOut := seams.uncapped || (seenRunning && utils.StructuredErrorCode(err) == "" && seams.Now().Sub(firstLoss) < seams.lossLimit)
			if failures >= utils.MaxConsecutivePollFailures && !ridesOut {
				return response, err
			}
			delay, lost = utils.NextPollBackoff(tick, failures-1, utils.RetryAfter(err)), nil
			continue
		}
		failures, throttles, firstLoss = 0, 0, time.Time{}
		finStarted := takeFinRead()
		if mayPredateDelivery(current) {
			if response.endedHold {
				return response, nil
			}
			if finStarted {
				delay, lost = 0, nil
				continue
			}
		}
		var approvalHold bool
		response, approvalHold = seams.observeRead(current)

		running = !seams.transfer && hasLeftApproval(response.Status)
		started := hasLeftApproval(response.Status) || (!waitApproval && !seams.fixedRunDeadline && IsRunningStatus(response.Status))
		firstRun := finStarted
		if started && !seenRunning {
			startRun(seams.Now())
			firstRun = true
		}
		// An acknowledgement timeout leaves the command open but cannot renew the wait forever.
		lateResult := !seams.transfer && current.AwaitingLateResult()
		if lateResult && !lateResultShown && !seams.ownLateNotice {
			utils.Stdio.Progress("The command is still running. Waiting for its result...")
			lateResultShown = true
		}
		renew := !seams.fixedRunDeadline && IsRunningStatus(current.Status)
		if !finalRead && !seams.executionStarted && started && renew {
			deadline = seams.Now().Add(timeout)
		}
		waiting := IsRunningStatus(response.Status) || (waitApproval && approvalHold) || (!seams.transfer && IsApprovedHandoff(response))
		retryingDelivery := seams.fixedRunDeadline && seenRunning && approvalHold && !IsAwaitingApprovalStatus(response.Status)
		if (!waiting && !retryingDelivery) || response.endedHold {
			return response, nil
		}
		if finalRead && !firstRun {
			return response, &ClientTimeoutError{run: seenRunning}
		}
		delay, lost = pace()
	}
}

// RunCommandStreaming runs a command and streams its output to out over the
// event WebSocket, falling back to polling (runCommandFallback) when WS setup fails.
func RunCommandStreaming(ac *client.AlpaconClient, serverName, command, username, groupname string, env map[string]string, workSessionID, purpose string, out io.Writer) error {
	return runCommandStreamingWithWriter(ac, serverName, command, username, groupname, env, workSessionID, purpose, out)
}

func runCommandStreamingWithWriter(ac *client.AlpaconClient, serverName, command, username, groupname string, env map[string]string, workSessionID, purpose string, out io.Writer) error {
	stream := NewCommandStream(ac)
	defer stream.Close()
	return stream.RunCommand(serverName, command, username, groupname, env, workSessionID, purpose, out)
}

// RunFileCommandStreaming is RunCommandStreaming for the file lane.
// Only the submission differs: the command it creates is followed, polled and
// read like any other.
func RunFileCommandStreaming(ac *client.AlpaconClient, serverName string, file FileExecution, username, groupname, workSessionID, purpose string, out io.Writer) error {
	stream := NewCommandStream(ac)
	defer stream.Close()
	return stream.RunFileCommand(serverName, file, username, groupname, workSessionID, purpose, out)
}

// CommandStream runs submissions over one output listener. A submission the
// server refuses leaves the listener connected for the next one, so a caller
// that retries a refused command, as the MFA wait does once a second, opens one
// event session rather than one per attempt. A listener that could not connect
// is not dialed again: later submissions go straight to polling. Close releases
// a listener no submission used. A CommandStream is not safe for concurrent use.
type CommandStream struct {
	ac       *client.AlpaconClient
	listener *CommandOutputListener
	// unavailable is why the listener could not connect, once that happened.
	unavailable error
}

// NewCommandStream returns a CommandStream that connects on its first submission.
func NewCommandStream(ac *client.AlpaconClient) *CommandStream {
	return &CommandStream{ac: ac}
}

// RunCommand is RunCommandStreaming over this stream's listener.
func (s *CommandStream) RunCommand(serverName, command, username, groupname string, env map[string]string, workSessionID, purpose string, out io.Writer) error {
	return s.run(func() (CommandResponse, error) {
		return SubmitCommand(s.ac, serverName, command, username, groupname, env, workSessionID, purpose)
	}, out)
}

// RunFileCommand is RunFileCommandStreaming over this stream's listener.
func (s *CommandStream) RunFileCommand(serverName string, file FileExecution, username, groupname, workSessionID, purpose string, out io.Writer) error {
	return s.run(func() (CommandResponse, error) {
		return SubmitFileCommand(s.ac, serverName, file, username, groupname, workSessionID, purpose)
	}, out)
}

// Close stops a listener that no submission went on to use.
func (s *CommandStream) Close() {
	if s.listener != nil {
		s.listener.Stop()
		s.listener = nil
	}
}

// run opens the output stream unless one is already waiting, submits through
// submit, and streams the command it created; the lane is the closure's business.
// The listener subscribes only after a submission names a command, so one left
// idle across a refused attempt serves the next as if it had just connected, and
// the warm-fire read in streamSubscribed covers any reconnect in between.
func (s *CommandStream) run(submit commandSubmitter, out io.Writer) error {
	if s.unavailable != nil {
		return runCommandFallback(s.ac, submit, out, CommandPollTick, s.unavailable)
	}
	if s.listener == nil {
		listener := NewCommandOutputListener(s.ac)
		listener.Start()
		if !listener.WaitConnected(commandOutputConnectTimeout) {
			listener.Stop()
			s.unavailable = listenerFailure(listener)
			return runCommandFallback(s.ac, submit, out, CommandPollTick, s.unavailable)
		}
		s.listener = listener
	}

	cmdResp, err := submit()
	if err != nil {
		return err
	}
	notifySubmitted(out, cmdResp.ID)

	// The command exists now and may already be running; what fails from here on
	// is returned untagged, so it never submits the command again.
	listener := s.listener
	s.listener = nil
	return streamSubscribed(s.ac, listener, cmdResp.pathID, cmdResp.Server.ID, out, ExecutionTimeout(), nil)
}

func notifySubmitted(out io.Writer, commandID string) {
	if observer, ok := observerOf[SubmissionObserver](out); ok {
		observer.CommandSubmitted(commandID)
	}
}

func notifySettled(out io.Writer, details EventDetails) {
	if observer, ok := observerOf[SettlementObserver](out); ok {
		observer.CommandSettled(details)
	}
}

type streamApproval struct {
	held    *PendingApprovalError
	setup   EventDetails
	history *readHistory
}

func (a *streamApproval) submissionHistory() *readHistory {
	if a == nil {
		return newSubmissionHistory(nil)
	}
	if a.history == nil {
		a.history = newSubmissionHistory(a.held)
	}
	return a.history
}

// StreamApprovedCommand resubscribes to an already-submitted command and streams
// its output, waiting through the awaiting_approval hold (bounded by timeout)
// until a reviewer approves it and it runs. A parked job has produced no output
// yet, so resubscribing loses nothing.
func StreamApprovedCommand(ac *client.AlpaconClient, held *PendingApprovalError, out io.Writer, timeout time.Duration) error {
	pathID, err := api.RequireID(held.CommandID, "command")
	if err != nil {
		return err
	}
	deadline := time.Now().Add(timeout)
	approval := &streamApproval{held: held}
	listener := NewCommandOutputListener(ac)
	listener.Start()
	if !listener.WaitConnected(min(commandOutputConnectTimeout, timeout)) {
		listener.Stop()
		return runCommandFallbackFromID(ac, pathID, out, time.Until(deadline), CommandPollTick, approval, listenerFailure(listener))
	}
	// The fin event targets the server, which only the command itself names here.
	// A failed read just skips the subscription; the poll still ends the run.
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	details, readErr := getCommandByPathIDWithContext(ctx, ac, pathID)
	cancel()
	if readErr == nil && details.Status != "" {
		details.Status = details.ExecutionStatus()
		details, _ = approval.submissionHistory().observe(details)
		approval.setup = details
		if details.endedHold || !isPollWaitStatus(details, true) {
			listener.Stop()
			return writePolledResult(ac, pathID, out, details)
		}
		if hasLeftApproval(details.Status) {
			deadline = time.Now().Add(ExecutionTimeout())
		}
	}
	if time.Until(deadline) <= 0 && !hasLeftApproval(details.Status) {
		listener.Stop()
		details, err := refreshApprovalPoll(ac, pathID, details, &ClientTimeoutError{}, CommandPollTick, submissionSeams(approval.submissionHistory(), deadline))
		if err != nil {
			return streamPollError(pathID, details, err, approval, func(details EventDetails) error {
				return writePolledResult(ac, pathID, out, details)
			})
		}
		return writePolledResult(ac, pathID, out, details)
	}
	return streamSubscribed(ac, listener, pathID, details.Server.ID, out, time.Until(deadline), approval)
}

// listenerFailure names why the listener never connected: the last error a session
// attempt recorded, or the connect budget when no attempt got that far.
func listenerFailure(listener *CommandOutputListener) error {
	if err := listener.Err(); err != nil {
		return err
	}
	return fmt.Errorf("timed out connecting to the event WebSocket")
}

// streamSubscribed subscribes to cmdID's output channel and to serverID's fin
// channel, warm-fires persisted chunks, then writes live chunks to out until the
// fin event or the poll reports a terminal state.
func streamSubscribed(ac *client.AlpaconClient, listener *CommandOutputListener, cmdID api.PathID, serverID string, out io.Writer, timeout time.Duration, approval *streamApproval) error {
	waitApproval := approval != nil && !hasLeftApproval(approval.setup.Status)
	deadline := time.Now().Add(timeout)
	commandID := cmdID.String()
	if err := listener.subscribeTo(commandID, serverID); err != nil {
		listener.Stop()
		return runCommandFallbackFromID(ac, cmdID, out, time.Until(deadline), CommandPollTick, approval, err)
	}

	// Warm-fire: write chunks already persisted, advancing lastSeq only over contiguous
	// seqs so a later chunk filling a gap is still written rather than skipped as a
	// duplicate.
	lastSeq := -1
	if existing, err := getCommandChunks(ac, cmdID, 0, noSeqBound); err == nil {
		for _, c := range existing {
			if c.Seq != lastSeq+1 {
				break
			}
			_, _ = fmt.Fprint(out, c.Content)
			lastSeq = c.Seq
		}
	}

	gap := &gapFillState{}

	pollResult := make(chan EventDetails, 1)
	pollErr := make(chan error, 1)
	finReads := make(chan finRead, 1)
	var polledDetails EventDetails
	// The poll ends when this function does: an exit on the fin event would
	// otherwise leave it polling a command that is already over.
	pollCancel := make(chan struct{})
	defer close(pollCancel)
	go func() {
		// The fin subscription went in after the submit, so a command that finished
		// first sent its fin before anyone listened: read once at the start.
		seams := submissionSeams(approval.submissionHistory(), deadline)
		seams.cancel, seams.uncapped, seams.readFirst = pollCancel, true, true
		seams.finAtRisk, seams.finRead = listener.FinAtRisk(), finReads
		details, err := pollCommandExecution(ac, cmdID, ExecutionTimeout(), streamPollTick, waitApproval, seams)
		if waitApproval {
			details, err = refreshApprovalPoll(ac, cmdID, details, err, streamPollTick, seams)
		}
		err = requireStatus(details, err)
		switch {
		case errors.Is(err, errPollCancelled): // the stream is gone; nobody reads these
		case err != nil:
			polledDetails = details
			pollErr <- err
		default:
			pollResult <- details
		}
	}()

	// Runs on whichever terminal signal arrives first, the fin event or the poll.
	finish := func(details EventDetails) error {
		if details.skipRefusalOutput() {
			listener.Stop()
			return errorFromDetails(cmdID, details)
		}
		// select picks among ready cases at random, so delivered chunks may still be queued.
		for delivered := true; delivered; {
			select {
			case chunk := <-listener.Chunks():
				lastSeq = applyChunk(ac, cmdID, lastSeq, chunk, out, gap)
			default:
				delivered = false
			}
		}
		lastSeq = drainRemainingChunks(ac, cmdID, lastSeq, out)
		gap.recoverSkipped(ac, cmdID, out)
		listener.Stop()
		// Nothing was streamed: fall back to the buffered Result so output is never
		// silently dropped.
		if lastSeq < 0 && details.Result != "" {
			_, _ = fmt.Fprint(out, details.Result)
		}
		printStandingGrant(details)
		// Output is already streamed; errorFromDetails keeps it on the error for
		// inspection, such as the sudo-denial hint, not for reprinting.
		SignalPendingSudoApproval(ac, details)
		notifySettled(out, details)
		return errorFromDetails(cmdID, details)
	}

	// Read the exit state because fin carries none. Leave an error without a phase to the poll,
	// which can tell from earlier reads whether the command was delivered.
	over := func() (EventDetails, bool) {
		details, err := getCommandByPathID(ac, cmdID)
		if err == nil && details.Status != "" && (hasLeftApproval(details.ExecutionStatus()) || types.IsEndedWorkSessionStatus(details.WorkSessionStatus())) {
			select {
			case finReads <- finRead{details: details, at: time.Now()}:
			default: // the poll has yet to take an earlier one, which wakes it as well
			}
		}
		return details, err == nil && details.Status != "" && !isPollWaitStatus(details, waitApproval) &&
			(IsAwaitingApprovalStatus(details.Status) || !IsHeldStatus(details))
	}
	for {
		select {
		case chunk := <-listener.Chunks():
			lastSeq = applyChunk(ac, cmdID, lastSeq, chunk, out, gap)
		case <-listener.Finished():
			if details, done := over(); done {
				return finish(details)
			}
			listener.markFinAtRisk() // that fin is spent, so only the poll can end the run
		case details := <-pollResult:
			return finish(details)
		case err := <-pollErr:
			defer listener.Stop()
			return streamPollError(cmdID, polledDetails, ac.AgentBlockOr(err), approval, finish)
		case <-ac.AgentBlocked(): // met by any read of the stream
			select {
			case details := <-pollResult: // already over, so its result stands
				return finish(details)
			default:
			}
			listener.Stop()
			return commandPollError(cmdID, ac.AgentBlock())
		}
	}
}

// refusesRead reports a refusal that decides a wait even when it answers the wait's last read.
func refusesRead(err error) bool {
	return utils.IsWorkSessionRefusal(err) || utils.IsAgentBlocked(err)
}

// refreshApprovalPoll reads the latest approval state at the deadline. If the
// command has started, a fresh execution wait can run alongside the live stream.
func refreshApprovalPoll(ac *client.AlpaconClient, cmdID api.PathID, details EventDetails, err error, tick time.Duration, seams pollSeams) (EventDetails, error) {
	if timeout, timedOut := errors.AsType[*ClientTimeoutError](err); !timedOut || timeout.DuringRun() || hasLeftApproval(details.Status) {
		return details, err
	}
	refreshed, _, _, readErr := seams.readCommand(ac, cmdID, func() time.Duration { return approvalRefreshTimeout })
	if refusesRead(readErr) {
		return details, readErr // the gate's answer, which the earlier reads would have returned as well
	}
	if seams.strictDeadlineRead && readErr != nil {
		return details, readErr // an unanswered read says nothing about whether the command is still held
	}
	fin := seams.takeFinRead()
	delivered := hasLeftApproval(fin.details.Status)
	unanswered := readErr != nil || refreshed.Status == ""
	switch {
	case (delivered || fin.details.endedHold) && (unanswered || mayPredateDelivery(refreshed)):
		refreshed = fin.details
	case readErr != nil:
		return details, err
	case unanswered:
		return details, ErrNoCommandStatus
	default:
		refreshed, _ = seams.observeRead(refreshed)
	}
	if refreshed.endedHold {
		return refreshed, nil
	}
	if !hasLeftApproval(refreshed.Status) {
		return refreshed, err
	}

	seams.initialDeadline = time.Time{}
	seams.executionStarted = true
	seams.readFirst = false
	seams.firstReadGrace = 0
	runTimeout := seams.runTimeout
	if runTimeout == 0 {
		runTimeout = ExecutionTimeout()
	}
	if delivered {
		seams.initialDeadline = fin.at.Add(runTimeout)
	}
	details, err = pollCommandExecution(ac, cmdID, runTimeout, tick, false, seams)
	err = requireStatus(details, err)
	if details.Status == "" {
		details = refreshed
	}
	return details, err
}

// streamPollError distinguishes a pending approval, an unfinished run and a failed read.
func streamPollError(cmdID api.PathID, details EventDetails, err error, approval *streamApproval, finish func(EventDetails) error) error {
	timeout, timedOut := errors.AsType[*ClientTimeoutError](err)
	if timedOut && approval != nil && details.Status == "" {
		details = approval.setup
	}
	if timedOut && hasLeftApproval(details.Status) {
		timeout.CommandID, timeout.CommandStatus = cmdID.String(), details.Status
		return timeout
	}
	waitApproval := approval != nil && !hasLeftApproval(approval.setup.Status)
	if timedOut && details.Status != "" && (timeout.DuringRun() || !waitApproval) {
		timeout.CommandID = cmdID.String()
		return timeout
	}
	if timedOut && waitApproval {
		switch {
		case details.Status == "":
			return approval.held
		case IsHeldStatus(details), IsUndispatchedStatus(details.Status):
			return pendingApprovalFromDetails(cmdID, details)
		case details.IsRejected():
			return errorFromDetails(cmdID, details)
		case !IsRunningStatus(details.Status):
			return finish(details)
		}
	}
	return commandPollError(cmdID, err)
}

// applyChunk skips duplicates, fills gaps via REST, and writes content in seq order,
// returning the new lastSeq. While a gap stays open re-fetches back off; after
// gapFillMaxNoProgress attempts the missing seq is skipped so streaming resumes.
func applyChunk(ac *client.AlpaconClient, cmdID api.PathID, lastSeq int, chunk ChunkEvent, out io.Writer, g *gapFillState) int {
	if chunk.Seq <= lastSeq {
		return lastSeq
	}
	if chunk.Seq > lastSeq+1 {
		if g.noProgress > 0 && gapFillNow().Sub(g.lastAttempt) < gapFillInterval(g.noProgress) {
			return lastSeq
		}
		before := lastSeq
		missing, err := getCommandChunks(ac, cmdID, lastSeq+1, chunk.Seq-1)
		g.lastAttempt = gapFillNow()
		if err != nil {
			// Back off but don't give up: skipping needs a successful fetch confirming the
			// seq is absent, or a transient error would drop output that may exist.
			g.noProgress++
			warnUnreadChunks(err, "failed to fetch missing chunks (seq %d..%d): %v; output may be incomplete",
				lastSeq+1, chunk.Seq-1, err)
		} else {
			// Advance only over contiguous seqs, so a gap-fill racing ahead of persistence
			// can't skip a not-yet-stored seq. The c.Seq > chunk.Seq clip keeps an old server
			// that ignores seq__lte from overrunning the live chunk.
			for _, c := range missing {
				if c.Seq != lastSeq+1 || c.Seq > chunk.Seq {
					break
				}
				_, _ = fmt.Fprint(out, c.Content)
				lastSeq = c.Seq
			}
			if lastSeq > before {
				g.noProgress = 0 // progress: a real gap-fill stays responsive
			} else {
				g.noProgress++
				if g.noProgress >= gapFillMaxNoProgress {
					lastSeq = g.giveUpGap(lastSeq, chunk.Seq, missing, out)
				}
			}
		}
	}
	if chunk.Seq == lastSeq+1 {
		_, _ = fmt.Fprint(out, chunk.Content)
		lastSeq = chunk.Seq
	}
	return lastSeq
}

// formatSeqs lists seqs verbatim up to a small limit, then collapses to a
// range summary so a near-maxGapWidth gap can't dump thousands of ints to stderr.
func formatSeqs(seqs []int) string {
	if len(seqs) <= 20 {
		return fmt.Sprintf("%v", seqs)
	}
	return fmt.Sprintf("%d..%d (%d seqs)", seqs[0], seqs[len(seqs)-1], len(seqs))
}

func chunkContent(chunks []Chunk) map[int]string {
	m := make(map[int]string, len(chunks))
	for _, c := range chunks {
		m[c.Seq] = c.Content
	}
	return m
}

// warnUnreadChunks warns that err kept output from being read. The caller reports a blocked AI agent.
func warnUnreadChunks(err error, msg string, args ...any) {
	if !utils.IsAgentBlocked(err) {
		utils.CliWarning(msg, args...)
	}
}

func drainRemainingChunks(ac *client.AlpaconClient, cmdID api.PathID, lastSeq int, out io.Writer) int {
	final, err := getCommandChunks(ac, cmdID, lastSeq+1, noSeqBound)
	if err != nil {
		warnUnreadChunks(err, "failed to fetch trailing chunks (from seq %d): %v; output may be incomplete",
			lastSeq+1, err)
		return lastSeq
	}
	var missing []int
	truncated := false
	for _, c := range final {
		if c.Seq <= lastSeq {
			continue
		}
		// Bound the total enumerated so a hostile server can't grow missing without
		// limit; excess is summarized. Compare by subtraction, which cannot overflow,
		// rather than adding to a server-controlled gap.
		if gap := c.Seq - lastSeq - 1; gap > 0 {
			if gap > maxGapWidth-len(missing) {
				truncated = true
			} else {
				for s := lastSeq + 1; s < c.Seq; s++ {
					missing = append(missing, s)
				}
			}
		}
		_, _ = fmt.Fprint(out, c.Content)
		lastSeq = c.Seq
	}
	switch {
	case len(missing) > 0 && truncated:
		utils.CliWarning("chunk seq(s) %s never arrived, and there are further gaps; output may be incomplete", formatSeqs(missing))
	case len(missing) > 0:
		utils.CliWarning("chunk seq(s) %s never arrived; output may be incomplete", formatSeqs(missing))
	case truncated:
		utils.CliWarning("chunk seq(s) never arrived (gap too large to list); output may be incomplete")
	}
	return lastSeq
}

func pendingApprovalFromDetails(id api.PathID, d EventDetails) *PendingApprovalError {
	return &PendingApprovalError{
		CommandID: id.String(), Username: d.Username, ConsoleURL: d.ConsoleURL,
		WorkSessionID: d.WorkSessionID(), ApprovalLane: d.ApprovalLane,
		FileSuggestion: d.FileExecutionSuggestion, ScriptBodySuggestion: d.ScriptBodySuggestion,
		WorkSessionStatus: d.WorkSessionStatus(), WorkSessionPaused: d.WorkSessionPaused,
		CommandStatus: d.Status, VerificationStatus: d.VerificationStatus, Hint: d.WaitHint(),
		Approved: IsApprovedHandoff(d) || (!d.endedHold && IsHeldStatus(d) && !IsAwaitingApprovalStatus(d.Status)),
	}
}

// errorFromDetails maps a terminal command status to an error so unrecognized statuses are
// not masked as success. id names the command on the error; the response's own id is unchecked.
func errorFromDetails(id api.PathID, d EventDetails) error {
	// A switch case cannot call a predicate, so every status this function answers
	// specially is handled ahead of the switch—a server-side rename then lands in
	// types.go alone.
	if IsAwaitingPurposeStatus(d.Status) {
		return &AwaitingPurposeError{CommandID: id.String(), ExpiresAt: d.PurposeExpiresAt}
	}
	if IsAwaitingApprovalStatus(d.Status) || d.endedHold {
		return pendingApprovalFromDetails(id, d)
	}
	if d.IsRejected() {
		rejected := d.Rejection()
		rejected.CommandID = id.String()
		return rejected
	}
	if IsStatusOnlyFailure(d.Status) {
		return d.StatusError()
	}
	switch d.Status {
	case "completed", "success", "failed":
		if d.Failed() {
			phase := ""
			if d.ErrorPhase != nil {
				phase = *d.ErrorPhase
			}
			return &RemoteCommandError{
				Username:         d.Username,
				ConsoleURL:       d.ConsoleURL,
				WorkSessionID:    d.WorkSessionID(),
				Output:           d.Result,
				ReportedExitCode: d.ExitCode,
				ErrorPhase:       phase,
				DenialCode:       d.DenialCode.Value,
				CommandID:        id.String(),
				Held:             d.Held,
				SudoGrant:        d.SudoGrant,
			}
		}
		return nil
	default:
		return fmt.Errorf("unexpected command status: %s (command may still be running)", d.Status)
	}
}

// SignalPendingSudoApproval signals a successful command whose sudo grant awaits approval.
func SignalPendingSudoApproval(ac *client.AlpaconClient, details EventDetails) {
	if errorFromDetails(api.PathID{}, details) == nil && details.SudoGrantStatus != nil && *details.SudoGrantStatus == "pending_approval" {
		utils.EmitLocalSignal(localsignal.ApprovalPending, localsignal.Fields{
			Command: true, Argv0: localsignal.Argv0(details.Line), Server: details.Server.Name,
			Account: details.Username, Session: details.WorkSessionID(), ConsoleURL: details.ConsoleURL,
		}, ac)
	}
}

// commandPollError marks a poll of a submitted command that ended on a failed read.
// A timeout keeps its own type, which already says the command was not cancelled.
func commandPollError(cmdID api.PathID, err error) error {
	var timeout *ClientTimeoutError
	if errors.As(err, &timeout) {
		return err
	}
	return &CommandPollError{CommandID: cmdID.String(), Err: err}
}

// runCommandFallback submits the command and polls it in place of the stream.
func runCommandFallback(ac *client.AlpaconClient, submit commandSubmitter, out io.Writer, tick time.Duration, cause error) error {
	if utils.IsAgentBlocked(cause) {
		return cause
	}
	cmdResp, err := submit()
	if err != nil {
		// Unwrapped: the MFA retry reads the utils.MarkSubmission tag off it as returned.
		return err
	}
	notifySubmitted(out, cmdResp.ID)
	// The command exists now; a failed poll or output read is returned untagged,
	// so it never submits the command again.
	return runCommandFallbackFromID(ac, cmdResp.pathID, out, ExecutionTimeout(), tick, nil, cause)
}

// runCommandFallbackFromID polls an already-submitted command by ID instead of
// resubmitting it, and writes its output to out. Approval waits read immediately since
// connecting to the stream may have spent the remaining wait.
func runCommandFallbackFromID(ac *client.AlpaconClient, cmdID api.PathID, out io.Writer, timeout, tick time.Duration, approval *streamApproval, cause error) error {
	if utils.IsAgentBlocked(cause) {
		return commandPollError(cmdID, cause)
	}
	if !utils.Stdio.AgentMode() {
		utils.CliWarning("real-time output unavailable (%v); falling back to polling", cause)
	}
	waitApproval := approval != nil && !hasLeftApproval(approval.setup.Status)
	finish := func(details EventDetails) error {
		return writePolledResult(ac, cmdID, out, details)
	}
	// Even a wait shorter than the first poll interval needs a chance to learn the status.
	seams := submissionSeams(approval.submissionHistory(), time.Now().Add(timeout))
	seams.readFirst = approval != nil || timeout <= tick
	expiredApproval := waitApproval && timeout <= 0
	if expiredApproval {
		seams.firstReadGrace = approvalRefreshTimeout
	}
	details, err := pollCommandExecution(ac, cmdID, ExecutionTimeout(), tick, waitApproval, seams)
	if expiredApproval && err != nil {
		// The immediate read was the final refresh, so a failure leaves the known hold.
		if details.Status == "" && !refusesRead(err) {
			err = &ClientTimeoutError{hint: utils.RefusalHint(err)}
		}
		return streamPollError(cmdID, details, err, approval, finish)
	}
	if waitApproval {
		details, err = refreshApprovalPoll(ac, cmdID, details, err, tick, seams)
	}
	if err = requireStatus(details, err); err != nil {
		return streamPollError(cmdID, details, err, approval, finish)
	}
	return finish(details)
}

func writePolledResult(ac *client.AlpaconClient, cmdID api.PathID, out io.Writer, details EventDetails) error {
	if details.skipRefusalOutput() {
		return errorFromDetails(cmdID, details)
	}
	output, oerr := resolveCommandOutputByPathID(ac, cmdID, details.Result)
	if output != "" {
		_, _ = fmt.Fprint(out, output)
	}
	printStandingGrant(details)
	// The command's own failure carries the remote exit code the caller
	// propagates, so it outranks an unreadable output. The warning above names a
	// lost stream, not a lost output, so it cannot stand in for this error.
	SignalPendingSudoApproval(ac, details)
	notifySettled(out, details)
	if err := errorFromDetails(cmdID, details); err != nil {
		return err
	}
	if oerr != nil && ac.AgentBlock() == nil { // the caller reports a block beside the outcome
		return fmt.Errorf("failed to read command output: %w", oerr)
	}
	return nil
}

// observerOf finds T on out or on a writer it wraps, such as the spinner's stop writer of a held wait.
func observerOf[T any](out io.Writer) (T, bool) {
	for out != nil {
		if observer, ok := out.(T); ok {
			return observer, true
		}
		wrapper, ok := out.(interface{ Unwrap() io.Writer })
		if !ok {
			break
		}
		out = wrapper.Unwrap()
	}
	var zero T
	return zero, false
}

func submissionSeams(history *readHistory, deadline time.Time) pollSeams {
	return pollSeams{initialDeadline: deadline, executionStarted: history.delivered, fixedRunDeadline: true, readHold: history.observe}
}

func requireStatus(details EventDetails, err error) error {
	if err == nil && details.Status == "" {
		return ErrNoCommandStatus
	}
	return err
}
