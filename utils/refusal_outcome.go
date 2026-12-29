package utils

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
)

const waitForCommand = "wait_for_command"

var (
	refusalIdentifier = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	refusalCommandID  = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// RefusalOutcome holds the validated parts of an issued decision, reason and next step.
type RefusalOutcome struct {
	decision    string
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
	if fields == nil || !IsRefusalResponse(status, fields) {
		return
	}
	delete(fields, "decision")
	delete(fields, "reason_class")
	delete(fields, "next_step")
	if o.decision != "" {
		fields["decision"] = o.decision
	}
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
	if !IsRefusalResponse(status, fields) {
		return RefusalOutcome{}
	}
	var outcome RefusalOutcome
	step, _ := fields["next_step"].(map[string]any)
	kind, _ := step["kind"].(string)
	if kind == waitForCommand {
		id, _ := step["command"].(string)
		path, _ := step["status_path"].(string)
		if refusalCommandID.MatchString(id) && path == commandStatusPath(id) {
			outcome.commandID = id
		}
	}
	code, _ := fields["code"].(string)
	if !IsServerErrorCode(code) {
		return outcome
	}
	if decision, _ := fields["decision"].(string); refusalIdentifier.MatchString(decision) {
		outcome.decision = decision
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
	for e := range walkErrors(err, func(e error) bool { return isBatch(e) || isOutcomeMark(e) }) {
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

// HeldStep is what a held answer names: its decision and reason, and the command to wait for.
type HeldStep struct {
	Decision    string
	ReasonClass string
	CommandID   string
}

// HeldStepWait returns the step a 409 refusal names when its decision is held and it carries a
// validated wait_for_command step: the answer to a command sent while the previous step of its
// execution plan had not finished. It reports false for any other error, a wait step on another
// status included, which keeps its own handling.
func HeldStepWait(err error) (HeldStep, bool) {
	if HTTPStatusCode(err) != http.StatusConflict {
		return HeldStep{}, false
	}
	outcome := refusalOutcome(err)
	if outcome.decision != "held" || !outcome.executable() {
		return HeldStep{}, false
	}
	return HeldStep{Decision: outcome.decision, ReasonClass: outcome.reasonClass, CommandID: outcome.commandID}, true
}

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
