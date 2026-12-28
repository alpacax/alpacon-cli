package utils

import (
	"encoding/json"
	"io"
)

// SudoGrant is a command's sudo approval state for the --output json objects. Status, Reason and
// Held are the server's own bytes, null included; nil leaves the key out.
type SudoGrant struct {
	Status   json.RawMessage
	Reason   json.RawMessage
	Held     json.RawMessage
	Category string
}

// SudoDenial names a denial's category only, never the assessor's score or reasoning.
type SudoDenial struct {
	Category string `json:"category"`
}

type sudoGrantFields struct {
	SudoGrantStatus json.RawMessage `json:"sudo_grant_status,omitempty"`
	SudoGrantReason json.RawMessage `json:"sudo_grant_reason,omitempty"`
	Held            json.RawMessage `json:"held,omitempty"`
	SudoDenial      *SudoDenial     `json:"sudo_denial,omitempty"`
}

type sudoGrantError struct {
	error
	grant *SudoGrant
}

type sudoGrantNotice struct {
	OK       bool        `json:"ok"`
	ExitCode int         `json:"exit_code"`
	Context  cliErrorCtx `json:"context"`
	sudoGrantFields
}

// WithSudoGrant attaches grant to err, so the failure envelope built from err carries it.
func WithSudoGrant(err error, grant *SudoGrant) error {
	if err == nil || grant == nil {
		return err
	}
	return &sudoGrantError{error: err, grant: grant}
}

// FprintSudoGrantNotice writes grant as one JSON line for a command that exited 0, since no failure
// envelope will carry it; nil writes nothing.
func FprintSudoGrantNotice(w io.Writer, grant *SudoGrant) {
	if grant == nil {
		return
	}
	notice := sudoGrantNotice{OK: true, Context: cliErrorCtx{Operation: "command"}, sudoGrantFields: grant.fields()}
	if line, err := encodeJSON(notice, ""); err == nil {
		_, _ = w.Write(append(line, '\n'))
	}
}

func (g *SudoGrant) fields() sudoGrantFields {
	if g == nil {
		return sudoGrantFields{}
	}
	fields := sudoGrantFields{SudoGrantStatus: g.Status, SudoGrantReason: g.Reason, Held: g.Held}
	if g.Category != "" {
		fields.SudoDenial = &SudoDenial{Category: g.Category}
	}
	return fields
}

func (e *sudoGrantError) Unwrap() error { return e.error }

func sudoGrantOf(err error) *SudoGrant {
	for e := range errorChain(err) {
		if carrier, ok := e.(*sudoGrantError); ok {
			return carrier.grant
		}
	}
	return nil
}
