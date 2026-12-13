package utils

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
)

const (
	waitForCommand = "wait_for_command"
	amendPurpose   = "amend_purpose"
	askHuman       = "ask_human"

	maxCommandRefusalHintRunes = 512
)

var (
	refusalIdentifier = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	refusalUUID       = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// RefusalOutcome holds the validated parts of an issued reason and next step.
type RefusalOutcome struct {
	reasonClass string
	kind        string
	commandID   string
}

// HasStep reports whether the workspace supplied a paired step or a valid command wait.
func (o RefusalOutcome) HasStep() bool {
	return o.commandID != "" || o.reasonClass != "" && o.kind != ""
}

func (o RefusalOutcome) executable() bool { return o.reasonClass != "" && o.commandID != "" }

func (o RefusalOutcome) action(explicitJSON bool) NextAction {
	argv := []string{"alpacon"}
	if explicitJSON {
		argv = append(argv, "--output", "json")
	}
	argv = append(argv, "exec", "logs", o.commandID)
	return NextAction{Command: strings.Join(argv, " "), Argv: argv}
}

// ProjectFields replaces the outcome fields in a refusal with their allowlisted values.
func (o RefusalOutcome) ProjectFields(fields map[string]any, status int) {
	if fields == nil || !IsRefusalStatus(status) {
		return
	}
	delete(fields, "reason_class")
	delete(fields, "next_step")
	if o.reasonClass != "" {
		fields["reason_class"] = o.reasonClass
	}
	if o.kind != "" {
		step := map[string]any{"kind": o.kind}
		if o.commandID != "" {
			step["command"] = o.commandID
			step["status_path"] = commandStatusPath(o.commandID)
		}
		fields["next_step"] = step
	}
}

// DecodeErrorObject reads a complete JSON object while preserving numbers as sent.
func DecodeErrorObject(body []byte) (map[string]any, bool) {
	var fields map[string]any
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if decoder.Decode(&fields) != nil || fields == nil || decoder.Decode(&struct{}{}) != io.EOF {
		return nil, false
	}
	return fields, true
}

// ParseRefusalOutcome reads a workspace refusal. A validated wait handle is an
// issued step even when the response lacks a usable code or reason.
func ParseRefusalOutcome(fields map[string]any, status int) RefusalOutcome {
	if !IsRefusalStatus(status) {
		return RefusalOutcome{}
	}
	var outcome RefusalOutcome
	step, _ := fields["next_step"].(map[string]any)
	kind, _ := step["kind"].(string)
	if kind == waitForCommand {
		id, _ := step["command"].(string)
		path, _ := step["status_path"].(string)
		if refusalUUID.MatchString(id) && path == commandStatusPath(id) {
			outcome.commandID = id
		}
	}
	code, _ := fields["code"].(string)
	if !IsServerErrorCode(code) {
		return outcome
	}
	reason, _ := fields["reason_class"].(string)
	if refusalIdentifier.MatchString(reason) {
		outcome.reasonClass = reason
	}
	if refusalIdentifier.MatchString(kind) {
		outcome.kind = kind
	}
	return outcome
}

func commandStatusPath(id string) string { return "/api/events/commands/" + id + "/" }

func refusalOutcome(err error) RefusalOutcome {
	for e := range codeChain(err) {
		if carrier, ok := e.(interface{ ErrorRefusalOutcome() RefusalOutcome }); ok {
			return carrier.ErrorRefusalOutcome()
		}
	}
	return RefusalOutcome{}
}

// HasIssuedRefusalStep reports whether a workspace refusal supplies a step that stops decision recovery.
func HasIssuedRefusalStep(err error) bool {
	return refusalOutcome(err).HasStep()
}

// HasRefusalOutcome reports whether the refusal has a displayable reason or step.
func HasRefusalOutcome(err error) bool {
	outcome := refusalOutcome(err)
	return outcome.reasonClass != "" || outcome.kind != ""
}

// HasExecutableRefusalStep reports whether the refusal supplies a supported, complete action.
func HasExecutableRefusalStep(err error) bool { return refusalOutcome(err).executable() }

func (s *IOStreams) refusalOutcomeLines(w io.Writer, outcome RefusalOutcome, newline string) {
	if outcome.reasonClass != "" {
		_, _ = fmt.Fprintf(w, "%s %s%s", s.Yellow("Reason:"), outcome.reasonClass, newline)
	}
	if outcome.executable() {
		_, _ = fmt.Fprintf(w, "%s %s%s", s.Yellow("Next:"), outcome.action(false).Command, newline)
	} else if outcome.kind != "" {
		_, _ = fmt.Fprintf(w, "%s %s%s", s.Yellow("Next step:"), outcome.kind, newline)
	}
}

// CommandRefusalFields reads optional outcome fields without making a command
// record unreadable when a server sends an unknown or malformed outcome.
type CommandRefusalFields struct {
	Decision    json.RawMessage `json:"decision,omitempty"`
	ReasonClass json.RawMessage `json:"reason_class,omitempty"`
	NextStep    json.RawMessage `json:"next_step,omitempty"`
	Hint        json.RawMessage `json:"hint,omitempty"`
}

// ReadOnlyRefusal returns the validated guidance for an off-purpose denial.
func (f CommandRefusalFields) ReadOnlyRefusal() CommandRefusal {
	var decision, reason, hint string
	if json.Unmarshal(f.Decision, &decision) != nil || decision != "denied" ||
		json.Unmarshal(f.ReasonClass, &reason) != nil || reason != "off_purpose" ||
		json.Unmarshal(f.Hint, &hint) != nil {
		return CommandRefusal{}
	}
	hint = sanitizeCommandRefusalHint(hint)
	if hint == "" {
		return CommandRefusal{}
	}

	step, ok := parseCommandRefusalStep(f.NextStep)
	if !ok {
		return CommandRefusal{}
	}
	return CommandRefusal{ReasonClass: reason, NextStep: step, Hint: hint}
}

func sanitizeCommandRefusalHint(hint string) string {
	clean := cleanServerHint(hint)
	count := 0
	for i := range clean {
		if count == maxCommandRefusalHintRunes {
			return strings.TrimSpace(clean[:i])
		}
		count++
	}
	return clean
}

// CommandRefusal carries an off-purpose denial's validated guidance.
type CommandRefusal struct {
	ReasonClass string              `json:"reason_class,omitempty"`
	NextStep    *CommandRefusalStep `json:"next_step,omitempty"`
	Hint        string              `json:"hint,omitempty"`
}

// Amendment returns a template with the fields the server named. Callers
// publish it as text because the person or agent has to fill in the values.
func (o CommandRefusal) Amendment() string {
	if o.NextStep == nil || o.NextStep.Kind != amendPurpose {
		return ""
	}
	step := o.NextStep
	command := "alpacon work-session update " + step.SessionID
	switch {
	case step.Scope != "":
		return command + ` --scope "<all scopes>" (include ` + step.Scope + ` and every scope to keep)`
	case step.TargetID != "":
		return command + ` --server "<all server names>" (include the server with ID ` + step.TargetID + ` and every server to keep)`
	}
	for _, field := range step.PurposeFields {
		command += " --" + field + ` "<new purpose>"`
	}
	return command
}

// Guidance returns the hint and any template together for a table cell.
func (o CommandRefusal) Guidance() string {
	if template := o.Amendment(); template != "" {
		return o.Hint + " " + template
	}
	return o.Hint
}

// CommandRefusalStep names the field to amend or shows what a person must address.
type CommandRefusalStep struct {
	Kind          string   `json:"kind"`
	SessionID     string   `json:"session_id,omitempty"`
	PurposeFields []string `json:"purpose_fields,omitempty"`
	Scope         string   `json:"scope,omitempty"`
	TargetID      string   `json:"target_id,omitempty"`
}

func parseCommandRefusalStep(raw json.RawMessage) (*CommandRefusalStep, bool) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, true
	}
	fields, validObject := DecodeErrorObject(raw)
	kind, hasKind := fields["kind"].(string)
	if !validObject || !hasKind || kind == "" {
		return nil, false
	}
	if kind != askHuman && kind != amendPurpose {
		return nil, true
	}
	var step CommandRefusalStep
	if json.Unmarshal(raw, &step) != nil || step.Kind != kind {
		return nil, false
	}
	_, hasPurpose := fields["purpose_fields"]
	_, hasScope := fields["scope"]
	_, hasTarget := fields["target_id"]
	if kind == askHuman {
		return &step, len(fields) == 2 && hasPurpose && validAmendmentFields(step.PurposeFields)
	}
	if len(fields) != 3 || fields["session_id"] != step.SessionID || !refusalUUID.MatchString(step.SessionID) {
		return nil, false
	}
	return &step, hasPurpose && validAmendmentFields(step.PurposeFields) ||
		hasScope && refusalIdentifier.MatchString(step.Scope) ||
		hasTarget && refusalUUID.MatchString(step.TargetID)
}

func validAmendmentFields(fields []string) bool {
	return len(fields) > 0 && len(fields) <= 2 &&
		!slices.ContainsFunc(fields, func(field string) bool { return field != "title" && field != "description" }) &&
		(len(fields) == 1 || fields[0] != fields[1])
}
