package event

import (
	"fmt"
	"strings"

	"github.com/alpacax/alpacon-cli/api/types"
	"github.com/alpacax/alpacon-cli/utils"
)

// CommandRejectedError is a type so the CLI can exit with ExitCode: a retry is
// refused again or files another approval request.
type CommandRejectedError struct {
	Username      string
	ConsoleURL    string
	WorkSessionID string
	CommandID     string
	Expired       bool
	Denied        bool
	// DenialCode is the server's denial_code on a denied command.
	DenialCode types.SentString
	Result     string
	// Cause is the server's rejection_cause, such as approval_rejected.
	Cause string
	// Gate is the server's rejection_gate; null for the account and signature causes, so empty.
	Gate string
	// Reported says the detail sent either key; Cause and Gate are empty without it.
	Reported bool
	// SudoGrant marks an outcome read from the sudo grant this command raised; with
	// no cause and not Expired, a reviewer decided it.
	SudoGrant bool
	// SudoGrantReason is the server's sudo_grant_reason, empty on an older server.
	SudoGrantReason string
	// Note is the reason the approver wrote, empty when they gave none.
	Note string
	// WorkSessionPaused says this denial paused its work session.
	WorkSessionPaused bool
	resultTruncated   bool
}

// RejectionCauseUseFileExecution is the rejection_cause of a command line that
// carries a script body; it covers one command on one server.
const RejectionCauseUseFileExecution = "use_file_execution"

const (
	rejectionCauseCommandACLDenied = "command_acl_denied"
	// rejectionCauseWorkSessionTerminated is a sudo_grant_reason too.
	rejectionCauseWorkSessionTerminated = "work_session_terminated"
	RejectionCauseApprovalExpired       = utils.ApprovalExpired
	RejectionCauseApprovalRejected      = "approval_rejected"
	// RejectionCauseSignatureInvalid comes with status completed, since the agent
	// refuses the file after delivery, and IsRejected still counts it a rejection.
	RejectionCauseSignatureInvalid = "signature_invalid"
	// RejectionCauseApprovalRuleChanged closes a command held for the session's
	// assignee when the rules no longer send it there at the moment of
	// confirmation. Sent again, the command is judged under the rules then.
	RejectionCauseApprovalRuleChanged = utils.ApprovalRuleChanged
)

// rejectionText is what the CLI says about one cause or gate: what happened and
// one step, never to submit the same command again. approval_rule_changed is the
// one exception: nobody refused that command, and sending it again is how it is
// judged under the rule that holds now.
type rejectionText struct {
	what string
	next utils.NextAction
}

const workSessionCurrent = "alpacon work-session current"

var causeTexts = map[string]rejectionText{
	rejectionCauseCommandACLDenied:      {"the command ACL did not admit it", utils.NextAction{Description: "The command needs a pre-approved command entry in this workspace; without one it is refused the same way."}},
	"command_acl_unavailable":           {"the command ACL's verdict could not be obtained", utils.NextAction{Description: "The command pre-approval ledger gave no verdict; the command did not run."}},
	"risk_denied":                       {"the risk assessor refused it", utils.NextAction{Description: "The workspace risk policy refuses this command; the same command is refused the same way."}},
	"risk_unavailable":                  {"the risk assessor was unavailable", utils.NextAction{Description: "The risk assessor gave no verdict; the command did not run."}},
	"approval_policy_denied":            {"an approval policy refused it, or no one but the requester could decide it", utils.NextAction{Description: "The approval policy needs an approver other than the requester, or refuses the command outright."}},
	RejectionCauseApprovalRejected:      {"an approver rejected it", utils.NextAction{Description: "Ask the approver why; the decision is in the Alpacon web console."}},
	RejectionCauseApprovalExpired:       {"its approval request expired with no decision", utils.NextAction{Description: "Ask an approver why the request went undecided."}},
	RejectionCauseApprovalRuleChanged:   {"the approval rule changed while it waited", utils.NextAction{Description: "Sending the command again applies the rule that holds now."}},
	utils.ApprovalCancelled:             {"the requester cancelled its approval request", utils.NextAction{Description: "Ask the requester why the approval request was withdrawn."}},
	rejectionCauseWorkSessionTerminated: {"its work session ended while it was held", utils.NextAction{Command: workSessionCurrent, Description: "the work session it was held under has ended; this shows the one in use now"}},
	"account_bound_to_other_person":     {"the account it would run as was linked to another person before it was delivered", utils.NextAction{Description: "Only the person the account is linked to can run commands as it."}},
	"unsigned_file":                     {"the file command reached the agent without a signature", utils.NextAction{Description: "The file needs a signature; the agent runs only signed files."}},
	RejectionCauseSignatureInvalid:      {"the agent could not verify the file's signature", utils.NextAction{Description: "The file's signature has to verify; the agent refuses one that does not."}},
}

// denialCodeRejectedByParser marks a command the Command ACL could not parse.
const denialCodeRejectedByParser = "command_rejected_by_parser"

// denialTexts answers a denial_code that says more than the cause it comes with.
// It is read ahead of the cause, on a rejected or a denied command alike.
var denialTexts = map[string]rejectionText{
	denialCodeRejectedByParser: {"the command ACL couldn't read this command's shell syntax", utils.NextAction{Description: "Rewrite the command as the reason suggests, or run it as a script a rule allows by name."}},
}

// gateTexts answers a cause this CLI does not know yet from the gate that
// refused the command.
var gateTexts = map[string]rejectionText{
	"command_acl":  {"the command ACL refused it", utils.NextAction{Description: "The command needs a pre-approved command entry in this workspace."}},
	"risk":         {"the risk assessor refused it", utils.NextAction{Description: "The workspace risk policy refuses this command."}},
	"approval":     {"the approval step refused it", utils.NextAction{Description: "Check the approval request in the Alpacon console (web)."}},
	"work_session": {"its work session refused it", utils.NextAction{Command: workSessionCurrent, Description: "shows the work session in use now"}},
}

var (
	unknownCauseText = rejectionText{"the server refused it", utils.NextAction{Description: "This CLI does not know the cause yet; the command did not run."}}
	notRecordedText  = rejectionText{"the server did not record why", utils.NextAction{Description: "Check the command in the Alpacon console (web); the cause was not recorded."}}
)

// CommandRejection carries the server's two rejection fields, each null when the
// command was not rejected and absent on an older server.
type CommandRejection struct {
	RejectionCause types.SentString `json:"rejection_cause,omitzero"`
	RejectionGate  types.SentString `json:"rejection_gate,omitzero"`
}

// IsRejected says the command reached a terminal refusal, including a denied
// command and a completed command whose file signature failed.
func (d EventDetails) IsRejected() bool {
	return IsRejectedStatus(d.Status) || IsDeniedStatus(d.Status) ||
		(IsCompletedStatus(d.Status) && d.RejectionCause.Value == RejectionCauseSignatureInvalid)
}

// skipRefusalOutput keeps a coded command ACL reason in the refusal diagnostic.
// Rejected rows without a denial code retain their historical output path.
func (d EventDetails) skipRefusalOutput() bool {
	return IsDeniedStatus(d.Status) ||
		(IsRejectedStatus(d.Status) && d.RejectionCause.Value == rejectionCauseCommandACLDenied && d.DenialCode.Value != "")
}

// Reported says either key was sent, which an older server never does.
func (r CommandRejection) Reported() bool {
	return r.RejectionCause.Sent || r.RejectionGate.Sent
}

// Label is the short cell a list row shows in place of its status.
func (r CommandRejection) Label() string {
	if r.RejectionCause.Value == "" {
		return "rejected: cause not recorded"
	}
	label := "rejected: " + utils.SanitizeTerminalText(r.RejectionCause.Value)
	if r.RejectionGate.Value != "" {
		label += ", gate " + utils.SanitizeTerminalText(r.RejectionGate.Value)
	}
	return label
}

// ExitCode is ExitCodeNotApproved for denied commands and legacy rejections.
// A completed command with a signature refusal keeps its historical exit 1.
func (e *CommandRejectedError) ExitCode() int {
	if !e.Denied && e.Cause == RejectionCauseSignatureInvalid {
		return utils.ExitCodeGeneralError
	}
	return utils.ExitCodeNotApproved
}

// Rejection returns the typed error for a terminal command refusal.
func (d EventDetails) Rejection() *CommandRejectedError {
	denied := IsDeniedStatus(d.Status)
	e := &CommandRejectedError{
		Username:          d.Username,
		ConsoleURL:        d.ConsoleURL,
		WorkSessionID:     d.WorkSessionID(),
		CommandID:         d.ID,
		Denied:            denied,
		DenialCode:        d.DenialCode,
		Cause:             d.RejectionCause.Value,
		Gate:              d.RejectionGate.Value,
		Reported:          d.Reported(),
		WorkSessionPaused: d.WorkSessionPaused,
	}
	switch {
	case e.isCodedACLRefusal() || e.DenialCode.Value == denialCodeRejectedByParser:
		e.Result, e.resultTruncated = utils.SanitizeServerHintWithTruncation(d.Result)
	case denied:
		e.Result = d.Result
	}
	if d.RejectionNote != nil {
		e.Note = *d.RejectionNote
	}
	return e
}

func (e *CommandRejectedError) Error() string {
	switch {
	case e.Denied:
		return e.denialError()
	case e.Cause == RejectionCauseUseFileExecution:
		return e.subject() + " was refused because its command line carries a script body (" + RejectionCauseUseFileExecution + ")"
	case e.Cause == "" && e.endedEarly() && e.SudoGrantReason == utils.ApprovalCancelled:
		// On a grant this code also covers a request that a stricter retry replaced.
		return e.subject() + " was not approved: its approval request was cancelled or replaced by a newer one"
	case e.Cause == "" && e.endedEarly():
		return e.subject() + " was not approved: " + causeTexts[e.SudoGrantReason].what
	case e.Cause == "" && e.Expired:
		return e.subject() + " was not approved before the approval request expired"
	case e.Cause == "" && e.SudoGrant:
		return e.subject() + " was rejected by a reviewer"
	}
	return e.detailError(e.subject())
}

// endedEarly says the grant reads expired because something ended it before its
// deadline, not because nobody decided in time.
func (e *CommandRejectedError) endedEarly() bool {
	return e.Expired && (e.SudoGrantReason == utils.ApprovalCancelled || e.SudoGrantReason == rejectionCauseWorkSessionTerminated)
}

func (e *CommandRejectedError) subject() string {
	if e.CommandID == "" {
		return "command"
	}
	return "command " + utils.SanitizeTerminalText(e.CommandID)
}

// ErrorCode returns the denial code before the legacy rejection cause.
// An expired grant without either reports why it ended, approval_expired by default.
func (e *CommandRejectedError) ErrorCode() string {
	if e.DenialCode.Value != "" {
		return e.DenialCode.Value
	}
	if e.Cause != "" {
		return e.Cause
	}
	if e.endedEarly() {
		return e.SudoGrantReason
	}
	if e.Expired {
		return RejectionCauseApprovalExpired
	}
	return ""
}

// ErrorSource completes the coded error the envelope reads; a rejection names
// no source.
func (*CommandRejectedError) ErrorSource() string { return "" }

// WantsFileExecution says the refusal is a script-body one with guidance of its own;
// a denied command never gets it, whatever its rejection_cause.
func (e *CommandRejectedError) WantsFileExecution() bool {
	return !e.Denied && e.Cause == RejectionCauseUseFileExecution
}

// SubmittedCommandDenied keeps a denied command out of the WorkSession gate diagnostic.
func (e *CommandRejectedError) SubmittedCommandDenied() bool { return e.Denied }

// denialText returns the text for a denial_code this CLI has words for.
func (e *CommandRejectedError) denialText() (rejectionText, bool) {
	t, ok := denialTexts[e.DenialCode.Value]
	return t, ok
}

func (e *CommandRejectedError) isCodedACLRefusal() bool {
	return e.Cause == rejectionCauseCommandACLDenied && e.DenialCode.Value != ""
}

func (e *CommandRejectedError) text() rejectionText {
	if t, ok := e.denialText(); ok {
		return t
	}
	if e.Cause == "" {
		return notRecordedText
	}
	if t, ok := causeTexts[e.Cause]; ok {
		return t
	}
	if t, ok := gateTexts[e.Gate]; ok {
		return t
	}
	return unknownCauseText
}

func (e *CommandRejectedError) detailError(subject string) string {
	_, coded := e.denialText()
	if e.Cause == "" && !coded {
		return subject + " was rejected; " + notRecordedText.what
	}
	var detail []string
	if coded {
		detail = append(detail, "denial_code: "+utils.SanitizeTerminalText(e.DenialCode.Value))
	}
	if e.Cause != "" {
		detail = append(detail, "rejection_cause: "+utils.SanitizeTerminalText(e.Cause))
	}
	if e.Gate != "" {
		detail = append(detail, "rejection_gate: "+utils.SanitizeTerminalText(e.Gate))
	}
	message := fmt.Sprintf("%s was rejected: %s (%s)", subject, e.text().what, strings.Join(detail, ", "))
	if reason := e.codedReason(); reason != "" {
		message += ". " + reason
	}
	return message
}

// codedReason is the server's result as the last sentence of a message the
// caller ends with its own period.
func (e *CommandRejectedError) codedReason() string {
	return strings.TrimRight(e.Result, ".")
}

func (e *CommandRejectedError) denialError() string {
	subject := e.subject()
	detail := ""
	if e.DenialCode.Value != "" {
		detail = "denial_code: " + utils.SanitizeTerminalText(e.DenialCode.Value)
	} else if e.Cause != "" {
		detail = "rejection_cause: " + utils.SanitizeTerminalText(e.Cause)
	}
	_, coded := e.denialText()
	var reason string
	switch {
	case coded:
		// This message takes a next step, whose caller adds the closing period.
		reason = e.codedReason()
	case e.isCodedACLRefusal():
		if aclReason := e.codedReason(); aclReason != "" {
			reason = e.text().what + ". " + aclReason
		}
	default:
		reason = utils.SanitizeTerminalOneLine(e.Result)
	}
	if reason == "" {
		if e.DenialCode.Value == "account_not_resolved" {
			reason = "The execution account could not be resolved."
		}
	}
	if reason == "" && (e.Cause != "" || coded) {
		reason = e.text().what
	}
	message := subject + " was denied; the command did not run"
	if detail != "" {
		message += " (" + detail + ")"
	}
	if reason != "" {
		message += ". " + reason
	}
	return message
}

// NextActions returns guidance for a known denial code, a denied command with a
// command ACL reason, or a legacy rejection.
func (e *CommandRejectedError) NextActions() []utils.NextAction {
	if t, ok := e.denialText(); ok {
		if e.DenialCode.Value == denialCodeRejectedByParser && (e.codedReason() == "" || e.resultTruncated) {
			t.next.Description = "Run the command as a script a rule allows by name."
		}
		return []utils.NextAction{t.next}
	}
	if e.Denied && e.isCodedACLRefusal() && e.codedReason() != "" {
		return []utils.NextAction{e.text().next}
	}
	if e.Denied || e.Cause == RejectionCauseUseFileExecution || (e.Cause == "" && (e.SudoGrant || e.Expired)) {
		return nil
	}
	if note := utils.SanitizeTerminalOneLine(e.Note); e.Cause == RejectionCauseApprovalRejected && note != "" {
		return []utils.NextAction{{Description: `The approver wrote: "` + note + `"`}}
	}
	return []utils.NextAction{e.text().next}
}

// TriggeredPause reports that this denial paused its work session.
func (e *CommandRejectedError) TriggeredPause() bool { return e.WorkSessionPaused }

// ErrorFields keeps command context and the refusal fields the server sent.
// Denied results can hold the only recorded reason; reported fields preserve nulls.
func (e *CommandRejectedError) ErrorFields() map[string]any {
	fields := make(map[string]any)
	if e.ConsoleURL != "" {
		fields["console_url"] = e.ConsoleURL
	}
	if e.WorkSessionID != "" {
		fields["work_session_id"] = e.WorkSessionID
	}
	if e.DenialCode.Sent {
		fields["denial_code"] = nullIfEmpty(e.DenialCode.Value)
	}
	if e.Reported {
		fields["rejection_cause"] = nullIfEmpty(e.Cause)
		fields["rejection_gate"] = nullIfEmpty(e.Gate)
	}
	if e.Result != "" {
		fields["result"] = e.Result
	}
	if e.Note != "" {
		fields["rejection_note"] = e.Note
	}
	if e.WorkSessionPaused {
		fields["work_session_paused"] = true
	}
	if len(fields) == 0 {
		return nil
	}
	return fields
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
