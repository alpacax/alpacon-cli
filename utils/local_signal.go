package utils

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/alpacax/alpacon-cli/pkg/localsignal"
	"golang.org/x/term"
)

// The MCP client mirrors this command-denial gate allowlist.
const commandDenialGates = "server_reach,command_preapproval,command_acl,file_acl,risk,approval,sudo,work_session,block"

const (
	ApprovalExpired     = "approval_expired"
	ApprovalCancelled   = "approval_cancelled"
	ApprovalRuleChanged = "approval_rule_changed"
	SessionPaused       = "session_paused"
	SupersededByPause   = "superseded_by_pause"
)

// The command layer supplies config access without making utils import config.
var LocalSignalConsoleOrigin = func() (workspaceURL, baseDomain string) { return "", "" }

var deliverLocalSignal = func(kind localsignal.Kind, fields localsignal.Fields) {
	red := func(s string) string {
		if term.IsTerminal(int(os.Stderr.Fd())) {
			return Red(s)
		}
		return s
	}
	emitter := localsignal.New(TrackedStderr(), red, nil)
	emitter.WorkspaceURL, emitter.BaseDomain = signalOrigin(fields.Origin)
	emitter.JSON = OutputFormat == OutputFormatJSON
	emitter.Emit(kind, fields)
}

// signalOrigin returns origin's console, or the saved login's when origin is nil.
func signalOrigin(origin *localsignal.ConsoleOrigin) (workspaceURL, baseDomain string) {
	if origin != nil {
		return origin.WorkspaceURL, origin.BaseDomain
	}
	return LocalSignalConsoleOrigin()
}

type signalError struct {
	error
	fields           localsignal.Fields
	approvalSignaled bool
	pauseSignaled    bool // every pause the error carries was announced
	triggerHandled   bool // its pause marker is historical; an explicit pause code still signals
}

func (e *signalError) Unwrap() error { return e.error }

type SignalOriginSource interface {
	LocalSignalOrigin() localsignal.ConsoleOrigin
}

func withSignalOrigin(fields localsignal.Fields, sources []SignalOriginSource) localsignal.Fields {
	if len(sources) != 0 {
		origin := sources[0].LocalSignalOrigin()
		fields.Origin = &origin
	}
	return fields
}

func WithSignalFields(err error, fields localsignal.Fields, sources ...SignalOriginSource) error {
	if err == nil {
		return nil
	}
	if fields.Origin == nil {
		fields.Origin = SignalFields(err).Origin
	}
	return &signalError{error: err, fields: withSignalOrigin(fields, sources)}
}

func SignalFields(err error) localsignal.Fields {
	var fields localsignal.Fields
	var context *signalError
	if errors.As(err, &context) {
		fields = context.fields
	}
	if fields.Origin == nil {
		var source SignalOriginSource
		if errors.As(err, &source) {
			fields = withSignalOrigin(fields, []SignalOriginSource{source})
		}
	}
	return fields
}

// MarkTriggerHandled records that err's pause marker no longer describes the session, so only a pause code signals.
func MarkTriggerHandled(err error) error {
	if err == nil {
		return nil
	}
	return &signalError{error: err, fields: SignalFields(err), triggerHandled: true}
}

// MarkPauseSignaled records that the caller already announced err's session pause, so signaling err skips it.
func MarkPauseSignaled(err error) error {
	if err == nil {
		return nil
	}
	return &signalError{error: err, fields: SignalFields(err), pauseSignaled: true}
}

func MarkApprovalSignaled(err error) error {
	if err == nil {
		return nil
	}
	return &signalError{error: err, fields: SignalFields(err), approvalSignaled: true}
}

func SignalApprovalPending(err error, fields localsignal.Fields) {
	for e := range errorChain(err) {
		if context, ok := e.(*signalError); ok && context.approvalSignaled {
			return
		}
	}
	fields = responseSignalFields(err, fields)
	fields.Command = true
	EmitLocalSignal(localsignal.ApprovalPending, fields)
	// A held command exits without passing an error sink, so its pause is reported here,
	// unless the session is known to be active or ended by now.
	status := ""
	for e := range errorChain(err) {
		if state, ok := e.(interface{ CurrentWorkSessionStatus() string }); ok && status == "" {
			status = state.CurrentWorkSessionStatus()
		}
	}
	if status != "" && status != "paused" {
		return
	}
	for e := range errorChain(err) {
		if pauseTriggered(e) {
			EmitLocalSignal(localsignal.Paused, localsignal.Fields{Session: fields.Session, ConsoleURL: fields.ConsoleURL, Origin: fields.Origin, Held: true, Unconfirmed: status == ""})
			return
		}
	}
}

// PausedRefusalFrame reads a session_paused refusal sent as one text frame on
// an established socket, and returns the session it names.
func PausedRefusalFrame(message []byte) (localsignal.Fields, bool) {
	var frame struct {
		Type          string `json:"type"`
		Code          string `json:"code"`
		WorkSessionID string `json:"work_session_id"`
		ConsoleURL    string `json:"console_url"`
	}
	if json.Unmarshal(message, &frame) != nil || frame.Type != "refusal" || frame.Code != SessionPaused {
		return localsignal.Fields{}, false
	}
	return localsignal.Fields{Session: frame.WorkSessionID, ConsoleURL: frame.ConsoleURL}, true
}

// PausedRefusalNotice is the paused signal's text for a session_paused
// refusal frame, for a terminal that shows it in line rather than as a banner.
func PausedRefusalNotice(message []byte) (string, bool) {
	fields, ok := PausedRefusalFrame(message)
	if !ok {
		return "", false
	}
	_, body := localsignal.Format(localsignal.Paused, localsignal.Fields{Session: fields.Session}, 0)
	return body, true
}

func EmitLocalSignal(kind localsignal.Kind, fields localsignal.Fields, sources ...SignalOriginSource) {
	deliverLocalSignal(kind, withSignalOrigin(fields, sources))
}

type responseRefusal struct {
	Code    string
	Gate    string
	payload map[string]any
}

func (e responseRefusal) Error() string               { return e.Code }
func (e responseRefusal) ErrorCode() string           { return e.Code }
func (e responseRefusal) ErrorSource() string         { return "" }
func (e responseRefusal) ErrorGate() string           { return e.Gate }
func (e responseRefusal) ErrorMissing() []string      { return nil }
func (e responseRefusal) ErrorFields() map[string]any { return e.payload }

// SignalResponse handles a pause on raw responses without classifying raw API calls as commands.
func SignalResponse(status int, body []byte, sources ...SignalOriginSource) {
	if !IsRefusalStatus(status) {
		return
	}
	var payload map[string]any
	if json.Unmarshal(body, &payload) != nil {
		return
	}
	code, _ := payload["code"].(string)
	SignalPaused(WithSignalFields(responseRefusal{Code: code, payload: payload}, localsignal.Fields{}, sources...))
}

// SignalRefusal is called only by command execution and file transfer paths.
// Error sinks own pause signals so one pause never increments the folded count twice.
func SignalRefusal(err error) { signalRefusal(err, true) }

// SignalPaused applies to any operation, using only the structured pause code.
func SignalPaused(err error) { signalRefusal(err, false) }

func signalRefusal(err error, command bool) {
	pauseAnnounced, triggerHandled := false, false
	for e := range errorChain(err) {
		if context, ok := e.(*signalError); ok {
			pauseAnnounced = pauseAnnounced || context.pauseSignaled
			triggerHandled = triggerHandled || context.triggerHandled
		}
	}
	seen := map[struct {
		workspace string
		session   string
		kind      localsignal.Kind
	}]bool{}
	signalOne := func(e error, fields localsignal.Fields) {
		fields.Gate = ""
		if carrier, ok := e.(interface{ ErrorGate() string }); ok {
			fields.Gate = carrier.ErrorGate()
		}
		code := ""
		if carrier, ok := e.(interface{ ErrorCode() string }); ok {
			code = carrier.ErrorCode()
		}
		kind := localsignal.Denied
		if isPauseCode(code) || (!command && pauseTriggered(e)) {
			if command {
				return
			}
			if pauseAnnounced || (triggerHandled && !isPauseCode(code)) {
				return
			}
			kind = localsignal.Paused
		} else {
			if !command {
				return
			}
			if IsApprovalLapse(code) {
				return
			}
			if carrier, ok := e.(interface{ ErrorFields() map[string]any }); ok {
				payload := carrier.ErrorFields()
				for _, field := range []string{"code", "error_code"} {
					value, _ := payload[field].(string)
					if IsApprovalLapse(value) {
						return
					}
				}
			}
			rejected, _ := e.(interface{ RejectedCommand() bool })
			if rejected == nil || !rejected.RejectedCommand() {
				status, ok := e.(interface{ HTTPStatusCode() int })
				if !ok || status.HTTPStatusCode() != http.StatusForbidden {
					return
				}
				if !commandDenial(code, fields.Gate) {
					return
				}
				if fields.Gate == "" {
					fields.Gate = "work_session"
				}
			}
		}
		fields = responseSignalFields(e, fields)
		workspace := ""
		if fields.Origin != nil {
			if origin, err := url.Parse(fields.Origin.WorkspaceURL); err == nil {
				workspace = strings.ToLower(origin.Host)
			}
		}
		key := struct {
			workspace string
			session   string
			kind      localsignal.Kind
		}{workspace, fields.Session, kind}
		if seen[key] {
			return
		}
		seen[key] = true
		EmitLocalSignal(kind, fields)
	}

	var walk func(error, localsignal.Fields)
	walk = func(e error, fields localsignal.Fields) {
		if e == nil || isOutcomeMark(e) { // a redirect hop's refusal does not mean the write was refused
			return
		}
		if context, ok := e.(*signalError); ok && context.fields != (localsignal.Fields{}) {
			fields = context.fields
		}
		signalOne(e, fields)
		switch wrapped := e.(type) {
		case interface{ Unwrap() []error }:
			for _, child := range wrapped.Unwrap() {
				walk(child, fields)
			}
		case interface{ Unwrap() error }:
			walk(wrapped.Unwrap(), fields)
		}
	}
	walk(err, localsignal.Fields{})
}

func commandDenial(code, gate string) bool {
	if gate == "" && isWorkSessionCode(code) {
		gate = "work_session"
	}
	return slices.Contains(strings.Split(commandDenialGates, ","), gate)
}

// isPauseCode reports a refusal or closure caused by a paused work session.
func isPauseCode(code string) bool {
	return code == SessionPaused || code == SupersededByPause
}

// pauseTriggered reports the response whose own denial or hold paused its
// work session; that response keeps its outcome and also reports the pause.
func pauseTriggered(e error) bool {
	carrier, ok := e.(interface{ TriggeredPause() bool })
	return ok && carrier.TriggeredPause()
}

// IsApprovalLapse reports an approval that ended without a denial.
func IsApprovalLapse(code string) bool {
	return code == ApprovalExpired || code == ApprovalCancelled || code == ApprovalRuleChanged
}

func responseSignalFields(err error, fields localsignal.Fields) localsignal.Fields {
	if fields.Origin == nil {
		fields.Origin = SignalFields(err).Origin
	}
	for e := range errorChain(err) {
		if carrier, ok := e.(interface{ LocalSignalAccount() string }); ok && carrier.LocalSignalAccount() != "" {
			fields.Account = carrier.LocalSignalAccount()
		}
		if carrier, ok := e.(interface{ LocalSignalAssignee() bool }); ok && carrier.LocalSignalAssignee() {
			fields.Assignee = true
		}
		if carrier, ok := e.(interface{ ErrorFields() map[string]any }); ok {
			payload := carrier.ErrorFields()
			if account, ok := payload["username"].(string); ok && account != "" {
				fields.Account = account
			}
			if link, ok := payload["console_url"].(string); ok && link != "" {
				fields.ConsoleURL = link
			}
			for _, key := range []string{"work_session_id", "work_session", "session"} {
				if id, ok := payload[key].(string); ok && id != "" {
					fields.Session = id
					break
				}
				if session, ok := payload[key].(map[string]any); ok {
					if id, ok := session["id"].(string); ok && id != "" {
						fields.Session = id
						break
					}
				}
			}
		}
	}
	return fields
}

func signalErrorsIn(args []any) {
	for _, arg := range args {
		if err, ok := arg.(error); ok {
			SignalPaused(err)
			return
		}
	}
}
