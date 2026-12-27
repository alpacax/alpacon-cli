package event

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/alpacax/alpacon-cli/api"
	"github.com/alpacax/alpacon-cli/api/types"
	"github.com/alpacax/alpacon-cli/utils"
)

// phaseDescriptions humanizes server-classified error_phase identifiers.
// "client_timeout" is CLI-side only; the server does not emit it.
var phaseDescriptions = map[string]string{
	"agent_disconnected":              "agent never acknowledged the command (likely disconnected)",
	"agent_timeout":                   "agent acknowledged the command but did not return a result in time",
	"remote_command_exceeded_timeout": "remote command exceeded its execution timeout",
	"client_timeout":                  "CLI gave up waiting for the server to report a result",
	"system_home_conflict":            "the account could not be created because its home directory already belongs to another account",

	// File lane: the agent refused to run a file execution request.
	"file_hash_mismatch":    "the file changed after it was verified, so the agent refused to run it",
	"file_payload_invalid":  "the agent could not read the file execution request",
	"file_open_failed":      "the agent could not open the file on the server",
	"file_exec_unsupported": "this server's platform cannot run a file execution safely",
	"file_too_large":        "the file is larger than the agent will run",
}

// filePhasePrefix marks every error_phase the file execution lane can emit.
const filePhasePrefix = "file_"

// genericFilePhaseDescription and genericFilePhaseHint cover a file_* phase a
// newer server emits that this CLI does not know yet, so the user never sees a
// bare code.
const (
	genericFilePhaseDescription = "the agent refused to run the file"
	genericFilePhaseHint        = "Run `alpacon exec --file` again; if it keeps failing, update the CLI and contact your workspace admin."
)

// BlockTermination returns what to say of a command terminated because its AI agent was blocked,
// or "" for any other end.
func BlockTermination(phase, denialCode string) string {
	if phase != "terminated" || denialCode != utils.AgentBlocked {
		return ""
	}
	return "Command terminated because this AI agent was blocked. Stop and tell the person you are working for; do not retry."
}

// phaseHints gives the next step for phases with actionable guidance.
var phaseHints = map[string]string{
	"system_home_conflict": "Ask a server administrator to archive or clean up that directory.",

	"file_hash_mismatch":    "The file changed after it was verified. Run `alpacon exec --file` again to re-verify it, adding `--from-server` to submit the copy now on the server; a standing approval only covers the unchanged file.",
	"file_payload_invalid":  "Run `alpacon exec --file` again. If it keeps failing, update the CLI and the agent on the server.",
	"file_open_failed":      "Check that the file exists on the server, is a regular file, and is readable by the account the command runs as, then run `alpacon exec --file` again. To write it from a local copy in the same run, use `alpacon exec --upload --file PATH --file-from LOCAL_PATH SERVER`, adding `--overwrite` to replace what is at PATH.",
	"file_exec_unsupported": "File execution is not available on this server's platform. Run the command with `alpacon exec` instead.",
	"file_too_large":        "Reduce the file size, or move the logic out of the script, and run `alpacon exec --file` again.",
}

// RemoteCommandError is returned when the remote command completed but exited
// with a non-zero status.
type RemoteCommandError struct {
	Username         string
	ConsoleURL       string
	WorkSessionID    string
	Output           string
	ReportedExitCode *int // the server's exit_code, nil when it sent none
	ErrorPhase       string
	DenialCode       string
	// CommandID identifies the job this failure came from, so an approval wait
	// has something to poll. ApprovalRequestID is filled in by that wait, not
	// by the server response this error is built from.
	CommandID         string
	ApprovalRequestID string
	// Held is the open approval the command detail named, or the one the wait
	// read last; nil when there is none or the server predates the field.
	Held *utils.HeldRequest
	// SudoGrant is the detail's sudo_grant_status and held as sent, or as the wait read them last.
	SudoGrant SudoGrantWire
}

func (e *RemoteCommandError) ErrorHeld() *utils.HeldRequest { return e.Held }

// ExitCode is the exit this process leaves with: the server's exit_code bounded by ProcessExitCode,
// or 1 when it sent none.
func (e *RemoteCommandError) ExitCode() int { return utils.ProcessExitCode(e.reportedExitCode()) }

func (e *RemoteCommandError) reportedExitCode() int {
	if e.ReportedExitCode == nil {
		return utils.ExitCodeGeneralError
	}
	return *e.ReportedExitCode
}

// CommandStatusError is returned when a command ended in a status that is its whole outcome.
type CommandStatusError struct {
	Status           string
	ErrorPhase       string
	DenialCode       string
	Output           string
	ReportedExitCode *int // the server's exit_code, nil when it sent none
}

func (e *CommandStatusError) Error() string {
	if message := BlockTermination(e.ErrorPhase, e.DenialCode); message != "" {
		return message
	}
	if e.ErrorPhase == "" {
		return "command failed with status: " + e.Status
	}
	msg := fmt.Sprintf("command failed: [%s] %s (status=%s)", e.ErrorPhase, DescribePhase(e.ErrorPhase), e.Status)
	if hint := PhaseHint(e.ErrorPhase); hint != "" {
		msg += "\nHint: " + hint
	}
	return msg
}

// ClientTimeoutError is returned when the CLI gave up polling for the command
// result before the server reported a terminal status.
//
// hint is the server's hint of the refusal the last poll got when the wait
// ended on it, so it still prints. Only the hint is kept, not the refusal: its
// code must not turn a timeout into that refusal (a work-session gate, say).
type ClientTimeoutError struct {
	// A pending delivery carries the ID for follow-up. Only a confirmed run carries a status.
	CommandID     string
	CommandStatus string
	hint          string
	run           bool
}

func (e *ClientTimeoutError) ErrorHint() string { return e.hint }

// DuringRun reports a deadline that ended the run wait, after a read showed the command delivered or running.
func (e *ClientTimeoutError) DuringRun() bool { return e.run }

// CommandPollError is returned when the poll of a submitted command ended on a
// failed read. The command was not cancelled, so running it again may run it twice.
type CommandPollError struct {
	CommandID string
	Err       error
}

func (e *CommandPollError) Unwrap() error { return e.Err }

// PendingApprovalError is returned when the server parked a command at the
// "awaiting_approval" status: a human must approve it out of band in the Alpacon
// console before it runs. CommandID identifies the parked job so a --wait caller can
// poll it; re-submitting would create a duplicate command and approval request.
type PendingApprovalError struct {
	Username          string
	ConsoleURL        string
	WorkSessionID     string
	WorkSessionStatus string
	CommandID         string
	// FileSuggestion is the server's proposal to run the held command as a
	// verified file instead; nil when the server made none.
	FileSuggestion *FileExecutionSuggestion
	// ScriptBodySuggestion says the held line carries a script body the file
	// lane could take instead; nil when the server sent none.
	ScriptBodySuggestion *ScriptBodySuggestion
	// ApprovalLane is the server's approval_lane: who decides the open request.
	// Empty on an older server.
	ApprovalLane string
	// WorkSessionPaused says this hold paused its work session.
	WorkSessionPaused bool
	// SessionPausedEarlier says an earlier read saw the session paused while the latest names no status.
	SessionPausedEarlier bool
	// PauseEnded says a read saw the pause behind the marker end, so the marker alone suggests no Resume.
	PauseEnded bool `json:"-"`
	// CommandStatus is the last read's status, empty when the wait recorded none.
	CommandStatus string `json:"-"`
	// VerificationStatus is the last read's own verification status, empty when it named none.
	VerificationStatus string `json:"-"`
	// Approved says the last read came between approval and the run.
	Approved bool
	// Hint is the server's advice for the held command (EventDetails.WaitHint).
	Hint string
	// HintShown says this run already printed Hint.
	HintShown bool `json:"-"`
	// OnHint, when set, gets the hint of every read in StreamApprovedCommand's wait. It runs on
	// the polling goroutine and can still be called shortly after the wait returned.
	OnHint func(hint string) `json:"-"`
}

// ApprovalLaneAssignee is the approval_lane of a held command whose
// confirmation belongs to the session's assignee, not to an approver.
const ApprovalLaneAssignee = "assignee"

// AssigneeConfirms says the held command is the session assignee's own to
// confirm; any other lane, or none, is an approver's decision.
func (e *PendingApprovalError) AssigneeConfirms() bool {
	return e.ApprovalLane == ApprovalLaneAssignee
}

// LocalSignalAssignee lets the pending-approval signal word itself for the assignee.
func (e *PendingApprovalError) LocalSignalAssignee() bool { return e.AssigneeConfirms() }

// HasCommandDetails reports whether this result includes a successful command detail read.
func (e *PendingApprovalError) HasCommandDetails() bool { return e.CommandStatus != "" }

// FileExecutionSuggestion is a held command line the server recognized as a
// script on the target, restated as a verified file: the script's path, its
// interpreter and its arguments. Interpreter is set only when the command line
// named it by absolute path; a bare name such as bash leaves it null and
// arrives in InterpreterName, since only the target knows where it resolves.
type FileExecutionSuggestion struct {
	Path            string   `json:"path"`
	Interpreter     string   `json:"interpreter"`
	InterpreterName string   `json:"interpreter_name"`
	Args            []string `json:"args"`
}

// ScriptBodySuggestion is the server's signal that a held command line carries
// a script body (a multi-line inline program, a heredoc, or an encoded body
// decoded into an interpreter) that could run as a verified file instead.
// Signal names what the server detected; the server proposes no path or
// interpreter.
type ScriptBodySuggestion struct {
	Signal string `json:"signal"`
}

// AwaitingPurposeError is returned when the server parked a command at the
// "awaiting_purpose" status: instead of queuing it for a human, the gate asks the
// requester what the command is for. Nobody has been notified, so the answer is the
// caller's to give, with 'alpacon exec purpose'. CommandID identifies the parked job;
// re-submitting would create a second command that may run twice.
type AwaitingPurposeError struct {
	CommandID string
	// When the demand stops being answerable, as the server computed it; nil on an
	// older server or a command never asked. No endpoint publishes the window's
	// length, so the remaining window is stated only when this is present.
	ExpiresAt *time.Time
}

type EventAttributes struct {
	ID                    string              `json:"id"`
	Server                string              `json:"server"`
	Shell                 string              `json:"shell"`
	Command               string              `json:"command"`
	Result                utils.TruncatedText `json:"result"`
	Status                string              `json:"status" table:"-"`
	StatusCell            string              `json:"-" table:"Status"`
	ExitCode              *int                `json:"exit_code" table:"-"`
	ErrorPhase            *string             `json:"error_phase" table:"-"`
	Operator              string              `json:"operator"`
	RequestedAt           utils.Timestamp     `json:"requested_at" table:"Requested At"`
	ApprovedFileExecution *json.RawMessage    `json:"approved_file_execution,omitempty" table:"-"`
	DenialCode            types.SentString    `json:"denial_code,omitzero" table:"-"`
	CommandRejection      `table:"-"`
}

type EventDetails struct {
	ID                    string              `json:"id"`
	Shell                 string              `json:"shell"`
	Line                  string              `json:"line"`
	Success               *bool               `json:"success"`
	ExitCode              *int                `json:"exit_code"`
	ErrorPhase            *string             `json:"error_phase"`
	VerificationStatus    string              `json:"verification_status"` // "approved" once the gate passed it; empty on an older server
	Result                string              `json:"result"`
	Status                string              `json:"status"`
	DenialCode            types.SentString    `json:"denial_code,omitzero"`
	Cancellable           bool                `json:"cancellable"`
	ResponseDelay         float64             `json:"response_delay"`
	ElapsedTime           float64             `json:"elapsed_time"`
	AddedAt               time.Time           `json:"added_at"`
	Server                types.ServerSummary `json:"server"`
	RequestedBy           types.UserSummary   `json:"requested_by"`
	ApprovedFileExecution *json.RawMessage    `json:"approved_file_execution,omitempty"`
	// What the requester said this command is for, and when the ask expires. Both are
	// absent on an older server and on any command nobody was asked, so nil and empty
	// are ordinary here. The expiry is read rather than purpose_requested_at because no
	// endpoint publishes the window's length; purpose_requested_at is deliberately not
	// parsed: nothing shows it.
	Purpose          string     `json:"purpose"`
	PurposeExpiresAt *time.Time `json:"purpose_expires_at"`
	// The server fills these only on the command detail; the list response omits
	// them, and this struct decodes both. Pointers so an absent field stays
	// distinguishable from a status the server deliberately left empty.
	SudoApprovalRequestID *string `json:"sudo_approval_request_id"`
	SudoGrantStatus       *string `json:"sudo_grant_status"`
	// Held is the open approval deciding this command's sudo. Null, or absent on
	// an older server, says nothing about whether a wait has ended.
	Held *utils.HeldRequest `json:"held"`
	// Only a decoded command detail fills SudoGrant.
	SudoGrant SudoGrantWire `json:"-"`
	// FileExecutionSuggestion is set on a held command line the server reads as
	// a script on the target; absent otherwise and on older servers.
	FileExecutionSuggestion *FileExecutionSuggestion `json:"file_execution_suggestion"`
	// ScriptBodySuggestion is set on a held command line that carries a script
	// body the file lane could take; absent otherwise and on older servers.
	ScriptBodySuggestion *ScriptBodySuggestion `json:"script_body_suggestion"`
	// ApprovalLane names who decides the open approval holding the command:
	// "assignee" is the session's assignee, any other lane an approver. Null
	// unless the command awaits approval, and absent on an older server.
	ApprovalLane string `json:"approval_lane"`
	ConsoleURL   string `json:"console_url,omitempty"`
	// Hint is the server's advice, absent on an older server. Read it through WaitHint.
	Hint string `json:"hint,omitempty"`
	CommandRejection
	// RejectionNote is what the approver wrote when rejecting the hold: null unless a
	// person rejected it, sent only to the requester and the approvers, and absent on
	// an older server.
	RejectionNote *string `json:"rejection_note"`
	// The account the command ran as and the work session it ran under, so a
	// re-run printed from the detail repeats them. WorkSession is null when the
	// command ran under none.
	Username    string              `json:"username"`
	Groupname   string              `json:"groupname"`
	WorkSession *CommandWorkSession `json:"work_session"`
	// WorkSessionPaused marks the denial or hold that paused its work session.
	// FlatWorkSessionID is the flat work_session_id the server sends beside
	// it. Both are absent otherwise and on an older server. Read the session
	// through WorkSessionID, never from either session field directly.
	WorkSessionPaused bool   `json:"work_session_paused"`
	FlatWorkSessionID string `json:"work_session_id"`
	approvedHandoff   bool   // inferred during a wait when verification_status is absent
	endedHold         bool
}

// CommandWorkSession is the work session a command detail names.
type CommandWorkSession struct {
	ID     string `json:"id"`
	Status string `json:"status,omitempty"`
}

// SudoGrantWire holds sudo_grant_status and held verbatim; a nil field is a key the server did not
// send, which an explicit null is not.
type SudoGrantWire struct {
	Status json.RawMessage `json:"sudo_grant_status"`
	Held   json.RawMessage `json:"held"`
}

type CommandRequest struct {
	Shell       string            `json:"shell"`
	Line        string            `json:"line"`
	Env         map[string]string `json:"env"`
	Data        string            `json:"data"`
	Username    string            `json:"username"`
	Groupname   string            `json:"groupname"`
	ScheduledAt *time.Time        `json:"scheduled_at"`
	Server      string            `json:"server"`
	RunAfter    []string          `json:"run_after"`
	WorkSession string            `json:"work_session,omitempty"`
	// What this one command is for. Sent only when the caller supplied it;
	// with it in hand the assessor judges on the first pass and the demand
	// round trip never happens.
	Purpose string `json:"purpose,omitempty"`
	// Declares that this client answers a purpose demand; the gate does not arm
	// without it. Unconditional because every exec path surfaces the demand to its
	// caller instead of stalling on it.
	PurposeDemandSupported bool `json:"purpose_demand_supported,omitempty"`
	// File selects the verified file lane. Its presence is what the server
	// switches on, so it is omitted from every generic-lane request and no
	// existing request changes shape. When set, MarshalJSON leaves shell,
	// line, env and data out of the body entirely—see fileLaneRequest.
	File *FileExecution `json:"file,omitempty"`
	// FileContent is the file an install line writes, for the approver to read. A pointer, since an
	// empty file is sent as "". An older server ignores the key.
	FileContent *string `json:"file_content,omitempty"`
}

// FileExecution is what a file-lane submission runs: the file at Path on the
// target host, through Interpreter, with Args. Content is the bytes the
// reviewer and the assessor judge and the server hashes; the agent hashes the
// file on the target's disk and runs it only when the two digests match, so
// Content is sent byte-for-byte—never trimmed, re-encoded, or normalized.
// Content itself never travels to the agent.
type FileExecution struct {
	Path        string   `json:"path"`
	Interpreter string   `json:"interpreter"`
	Args        []string `json:"args"`
	Content     string   `json:"content"`
	// ReuseDays proposes how long an opted-in grant lasts, in days; 0 leaves
	// the key out, the shape a server older than the field accepts.
	ReuseDays int `json:"reuse_days,omitempty"`
	// InstallLine, when set, is the command that installs the file instead of running it. The
	// submission is then this line on the generic lane with Content beside it, and no file object.
	InstallLine string `json:"-"`
}

// fileLaneRequest is the wire shape of a file-lane submission: CommandRequest
// minus shell, line, env and data. The server refuses a file-lane body that
// carries line, data or env by key presence—an empty string counts—so those
// fields cannot simply be omitempty: the generic lane sends them as it always
// has, and this struct is what keeps them out of the other lane.
type fileLaneRequest struct {
	Username               string         `json:"username"`
	Groupname              string         `json:"groupname"`
	ScheduledAt            *time.Time     `json:"scheduled_at"`
	Server                 string         `json:"server"`
	RunAfter               []string       `json:"run_after"`
	WorkSession            string         `json:"work_session,omitempty"`
	Purpose                string         `json:"purpose,omitempty"`
	PurposeDemandSupported bool           `json:"purpose_demand_supported,omitempty"`
	File                   *FileExecution `json:"file"`
}

// CommandPurposeRequest is the body of the purpose-demand answer. Write-only on
// the server side: the 202 carries no echo of what was just sent.
type CommandPurposeRequest struct {
	Purpose string `json:"purpose"`
}

type CommandResponse struct {
	ID          string              `json:"id"`
	Shell       string              `json:"shell"`
	Line        string              `json:"line"`
	Data        string              `json:"data"`
	Username    string              `json:"username"`
	Groupname   string              `json:"groupname"`
	AddedAt     time.Time           `json:"added_at"`
	ScheduledAt time.Time           `json:"scheduled_at"`
	Server      types.ServerSummary `json:"server"`
	RequestedBy types.UserSummary   `json:"requested_by"`
	RunAfter    []any               `json:"run_after"`
	pathID      api.PathID
}

// MarshalJSON renders a generic-lane request as its fields stand and a file-lane
// request as fileLaneRequest, so the keys the server refuses on that lane are
// absent rather than empty.
func (r CommandRequest) MarshalJSON() ([]byte, error) {
	if r.File == nil {
		// A local alias type carries the fields but not this method, so the
		// default encoding applies instead of recursing.
		type generic CommandRequest
		return json.Marshal(generic(r))
	}
	return json.Marshal(fileLaneRequest{
		Username:               r.Username,
		Groupname:              r.Groupname,
		ScheduledAt:            r.ScheduledAt,
		Server:                 r.Server,
		RunAfter:               r.RunAfter,
		WorkSession:            r.WorkSession,
		Purpose:                r.Purpose,
		PurposeDemandSupported: r.PurposeDemandSupported,
		File:                   r.File,
	})
}

func (e *RemoteCommandError) Error() string {
	if message := BlockTermination(e.ErrorPhase, e.DenialCode); message != "" {
		return message
	}
	if e.ErrorPhase != "" {
		return fmt.Sprintf("remote command failed (%s, exit %d)", e.ErrorPhase, e.reportedExitCode())
	}
	return fmt.Sprintf("remote command exited with code %d", e.reportedExitCode())
}

func (*ClientTimeoutError) Error() string {
	return "CLI timed out waiting for command result"
}

func (e *CommandPollError) Error() string {
	return fmt.Sprintf("command %s was submitted and not cancelled, but its result could not be read: %v", e.CommandID, e.Err)
}

func (*PendingApprovalError) Error() string {
	return "command is awaiting human approval"
}

func (*AwaitingPurposeError) Error() string {
	return "command is awaiting the requester's stated purpose"
}

// DescribePhase returns the human-readable description for an error_phase,
// or the raw identifier when the phase is unknown. An unknown file_* phase
// gets a generic file lane description instead of the bare code.
func DescribePhase(phase string) string {
	if desc, ok := phaseDescriptions[phase]; ok {
		return desc
	}
	if strings.HasPrefix(phase, filePhasePrefix) {
		return genericFilePhaseDescription
	}
	return phase
}

// PhaseHint returns the actionable next step for an error_phase, or "" when
// the phase has none. An unknown file_* phase gets a generic file lane hint.
func PhaseHint(phase string) string {
	if hint, ok := phaseHints[phase]; ok {
		return hint
	}
	if strings.HasPrefix(phase, filePhasePrefix) {
		return genericFilePhaseHint
	}
	return ""
}

// AwaitingLateResult reports an acknowledgement without a timely result, both
// on the original detail and after ExecutionStatus has labeled it running.
func (d EventDetails) AwaitingLateResult() bool {
	return (d.Status == "stuck" || d.Status == "running") && d.ErrorPhase != nil && *d.ErrorPhase == "agent_timeout"
}

// ExecutionStatus treats an acknowledged command as running while the server
// still accepts a late result. Transfers keep the original status.
func (d EventDetails) ExecutionStatus() string {
	if d.AwaitingLateResult() {
		return "running"
	}
	return d.Status
}

// IsRunningStatus reports whether status represents an in-progress (non-terminal) command.
func IsRunningStatus(status string) bool {
	switch status {
	case "queued", "scheduled", "delivered", "verifying", "running", "acked":
		return true
	default:
		return false
	}
}

// IsAwaitingApprovalStatus reports whether status is the server's hold for a
// command awaiting out-of-band human approval, not yet delivered to the agent.
func IsAwaitingApprovalStatus(status string) bool {
	return status == "awaiting_approval"
}

// IsAwaitingPurposeStatus reports whether status is the server's hold state for
// a command parked while the gate asks the requester what it is for.
// Unlike the approval hold this one is answerable here and expires on its own
// in about a minute, after which the command takes the ordinary path.
func IsAwaitingPurposeStatus(status string) bool {
	return status == "awaiting_purpose"
}

// IsCompletedStatus reports whether status is the server's terminal state for a
// command the agent finished, successfully or not.
func IsCompletedStatus(status string) bool {
	return status == "completed"
}

// IsRejectedStatus reports whether status is the server's terminal state for a
// command refused before it ran.
func IsRejectedStatus(status string) bool {
	return status == "rejected"
}

// IsDeniedStatus reports whether status is the server's terminal state for a
// submitted command it refused to run, with the reason in denial_code.
func IsDeniedStatus(status string) bool {
	return status == "denied"
}

// IsStatusOnlyFailure reports failures with no printable result. For shell
// commands use ExecutionStatus first, since the phase can change the outcome.
func IsStatusOnlyFailure(status string) bool {
	return status == "stuck" || status == "error" || status == "cancelled"
}

func (e *CommandRejectedError) RejectedCommand() bool {
	return !utils.IsApprovalLapse(e.ErrorCode())
}
func (e *CommandRejectedError) ErrorGate() string { return e.Gate }

// TriggeredPause reports that this hold paused its work session.
func (e *PendingApprovalError) TriggeredPause() bool { return e.WorkSessionPaused }

// CurrentWorkSessionStatus reports the latest known state, separate from the pause trigger.
func (e *PendingApprovalError) CurrentWorkSessionStatus() string { return e.WorkSessionStatus }

// SessionMayBePaused reports a pause the hold caused or an earlier read saw, for conditional Resume guidance.
func (e *PendingApprovalError) SessionMayBePaused() bool {
	return (e.WorkSessionPaused && !e.PauseEnded) || e.SessionPausedEarlier
}

func (e *PendingApprovalError) ErrorFields() map[string]any {
	if e.ConsoleURL == "" && e.WorkSessionID == "" && !e.WorkSessionPaused && e.Hint == "" {
		return nil
	}
	fields := make(map[string]any)
	if e.Hint != "" {
		fields["hint"] = e.Hint
	}
	if e.ConsoleURL != "" {
		fields["console_url"] = e.ConsoleURL
	}
	if e.WorkSessionID != "" {
		fields["work_session_id"] = e.WorkSessionID
	}
	if e.WorkSessionPaused {
		fields["work_session_paused"] = true
	}
	return fields
}

// WorkSessionID is the one reader of the work session a detail names: the
// nested work_session, else the flat work_session_id of a pause trigger.
func (d EventDetails) WorkSessionID() string {
	if d.WorkSession != nil && d.WorkSession.ID != "" {
		return d.WorkSession.ID
	}
	return d.FlatWorkSessionID
}

// WorkSessionStatus reads the current session status, empty when the server sends none.
func (d EventDetails) WorkSessionStatus() string {
	if d.WorkSession != nil {
		return d.WorkSession.Status
	}
	return ""
}

// WaitHint returns the server's hint for a command awaiting approval, safe to print on one
// line, or "" in any other status.
func (d EventDetails) WaitHint() string {
	if !IsAwaitingApprovalStatus(d.Status) {
		return ""
	}
	return utils.SanitizeWaitHint(d.Hint)
}

// Failed reports whether the command ran and failed. A failed status needs no success field to say so.
func (d EventDetails) Failed() bool {
	if d.Success == nil {
		return d.Status == "failed"
	}
	return !*d.Success
}

// StatusError returns d's status-only failure; the caller checks IsStatusOnlyFailure first.
func (d EventDetails) StatusError() *CommandStatusError {
	phase := ""
	if d.ErrorPhase != nil {
		phase = *d.ErrorPhase
	}
	return &CommandStatusError{Status: d.Status, ErrorPhase: phase, DenialCode: d.DenialCode.Value, Output: d.Result, ReportedExitCode: d.ExitCode}
}

// Equal reports whether both keys were sent alike with the same bytes.
func (w SudoGrantWire) Equal(other SudoGrantWire) bool {
	return (w.Status == nil) == (other.Status == nil) && bytes.Equal(w.Status, other.Status) &&
		(w.Held == nil) == (other.Held == nil) && bytes.Equal(w.Held, other.Held)
}

func (e *RemoteCommandError) ErrorFields() map[string]any {
	if e.ConsoleURL == "" && e.WorkSessionID == "" {
		return nil
	}
	fields := make(map[string]any)
	if e.ConsoleURL != "" {
		fields["console_url"] = e.ConsoleURL
	}
	if e.WorkSessionID != "" {
		fields["work_session_id"] = e.WorkSessionID
	}
	return fields
}

func (e *CommandRejectedError) LocalSignalAccount() string { return e.Username }
func (e *PendingApprovalError) LocalSignalAccount() string { return e.Username }
func (e *RemoteCommandError) LocalSignalAccount() string   { return e.Username }
