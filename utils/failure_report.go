package utils

import (
	"io"
	"time"
)

// Failure describes a non-zero exit whose table-mode output the caller keeps; only the
// --output json envelope is built here. An empty ErrorCode is classified from Err.
type Failure struct {
	ExitCode       int
	ErrorCode      string
	Err            error
	Message        string
	Operation      string
	CommandID      string
	CommandStatus  string
	WorkSessionID  string
	RemoteExitCode *int
	Partial        *PartialInfo
	NextActions    []NextAction
	FollowUps      []NextAction  // appended after whichever next actions the envelope keeps
	Created        []CreatedStep // used when Err records none: the steps an ExitError kept
	HTTPStatus     int
	RetryAfter     time.Duration
	Server         map[string]any
	SudoGrant      *SudoGrant
}

func (f Failure) envelope() JSONErrorEnvelope[cliErrorCtx] {
	env := newFailureEnvelope(f.ExitCode, f.ErrorCode, f.Operation, f.Err, f.Message)
	env.Context.CommandID = f.CommandID
	env.Context.CommandStatus = f.CommandStatus
	env.Context.WorkSessionID = f.WorkSessionID
	if len(env.Context.Created) == 0 {
		env.Context.Created = f.Created
	}
	env.RemoteExitCode = f.RemoteExitCode
	env.Partial = f.Partial
	if f.NextActions != nil && !HasExecutableRefusalStep(f.Err) {
		env.NextActions = f.NextActions
	}
	env.NextActions = append(env.NextActions, f.FollowUps...)
	if f.HTTPStatus != 0 {
		env.HTTPStatus = f.HTTPStatus
	}
	if f.RetryAfter > 0 {
		env.RetryAfter = retryAfterSeconds(f.RetryAfter)
	}
	if f.Server != nil {
		env.Server = f.Server
	}
	if f.SudoGrant != nil {
		env.setSudoGrant(f.SudoGrant)
	}
	return env
}

// ExitWithFailureJSON writes the envelope to stderr and exits with f.ExitCode under --output
// json; in table mode it returns so the caller's own message and exit stay as they were.
func ExitWithFailureJSON(f Failure) {
	if OutputFormat != OutputFormatJSON {
		return
	}
	SignalPaused(f.Err)
	FprintFailureJSON(TrackedStderr(), f)
	Exit(f.ExitCode)
}

// FprintFailureJSON writes f's envelope to w whatever the output format, for a caller that has
// checked for --output json and returns the exit rather than taking it.
func FprintFailureJSON(w io.Writer, f Failure) {
	Stdio.FprintFailureJSON(w, f)
}

// FprintFailureJSON writes the failure and preserves an explicit JSON output flag in its action.
func (s *IOStreams) FprintFailureJSON(w io.Writer, f Failure) {
	// Some refusals print here before returning a silent exit.
	if out, ok := s.Out.(*OutputWriter); ok && out.err != nil && !out.reported {
		f.Message = withOutputError(f.Message, out.err)
		out.reported = true
	}
	envelope := f.envelope()
	if s.outputFlag && s.IsJSON() {
		if outcome := refusalOutcome(f.Err); outcome.executable() {
			envelope.NextActions = append([]NextAction{outcome.action(true)}, f.FollowUps...)
		}
	}
	PrintJSONError(w, envelope)
}
