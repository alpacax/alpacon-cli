package utils

import (
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"
)

// ExitError is a failure a RunE command returns: cmd.Execute prints it with PrintExitError and exits
// with Code. Build it with a constructor; NewSilentExitError is the one that prints nothing.
type ExitError struct {
	Code      int
	outputErr error
	silent    bool
	usage     bool
	footer    bool
	envelope  bool // built by NewEnvelopeExitError: json mode classifies cause under operation
	operation string
	errorCode string       // the json error_code when the failure names one instead of classifying it
	sessionID string       // a work session the failure left behind, named in the json context
	next      []NextAction // follow-ups printed after the refusal's own next actions
	created   []CreatedStep
	cause     error
	msg       string
	args      []any
	print     func(w io.Writer, s *IOStreams, printed *ExitError) // its own layout; printed is the instance printed, a KeepCreatedSteps copy included
	followUps bool                                                // print renders next too
}

func withOutputError(message string, err error) string {
	if err == nil {
		return message
	}
	return message + " (" + SanitizeTerminalText(err.Error()) + ")"
}

func (e *ExitError) Error() string {
	if e.msg == "" {
		return fmt.Sprintf("exit status %d", e.Code)
	}
	return fmt.Sprintf(e.msg, e.args...)
}

// Unwrap returns the errors among the message's arguments, so a caller can still inspect the cause.
func (e *ExitError) Unwrap() []error {
	var causes []error
	if e.outputErr != nil {
		causes = append(causes, e.outputErr)
	}
	if e.cause != nil {
		causes = append(causes, e.cause)
	}
	for _, arg := range e.args {
		if err, ok := arg.(error); ok && err != nil {
			causes = append(causes, err)
		}
	}
	return causes
}

// AppendFollowUps appends actions for both output formats.
// It returns false for usage, silent, or custom-rendered errors whose layout has no place for them.
func (e *ExitError) AppendFollowUps(next []NextAction) bool {
	if e.usage || e.silent || (e.print != nil && !e.followUps) {
		return false
	}
	e.next = append(e.next, next...)
	return true
}

// KeepCreatedSteps returns e naming the created steps err records, for a caller that
// returns the ExitError it found inside err rather than err itself.
func (e *ExitError) KeepCreatedSteps(err error) *ExitError {
	steps := CreatedSteps(err)
	if len(steps) == 0 {
		return e
	}
	kept := *e
	kept.created = steps
	return &kept
}

// NewExitError is the failure CliErrorWithExit reports: exit 1 with the issue footer, or 2 when an
// argument is a usage error.
func NewExitError(msg string, args ...any) error {
	return newExitError(ExitCodeGeneralError, true, msg, args)
}

// NewExitErrorWithCode returns a failure with the given exit code and no footer, for an expected
// refusal scripts branch on.
func NewExitErrorWithCode(code int, msg string, args ...any) error {
	return newExitError(code, false, msg, args)
}

// NewExitErrorWithErrorCode names the json error_code (an ErrorCode* constant); table mode follows the
// exit code, so only exit 1 keeps the report footer.
func NewExitErrorWithErrorCode(exitCode int, errorCode, msg string, args ...any) error {
	e := newExitError(exitCode, exitCode == ExitCodeGeneralError, msg, args)
	e.errorCode = errorCode
	return e
}

// NewSilentExitError returns a failure with the given exit code that prints nothing, for a command
// that wrote its own failure line.
func NewSilentExitError(code int) error {
	return &ExitError{Code: code, silent: true}
}

// NewFailureExitError prints f's envelope under --output json or calls table when non-nil.
func NewFailureExitError(f Failure, table func(w io.Writer, s *IOStreams)) error {
	return NewFailureExitErrorFunc(f.ExitCode, func() Failure { return f }, table)
}

// NewFailureExitErrorFunc is NewFailureExitError for an envelope worth building only under --output json.
func NewFailureExitErrorFunc(code int, failure func() Failure, table func(w io.Writer, s *IOStreams), causes ...error) error {
	return &ExitError{Code: code, cause: errors.Join(causes...), print: func(w io.Writer, s *IOStreams, printed *ExitError) {
		if s.IsJSON() {
			f := failure()
			f.ExitCode = code
			f.Message = withOutputError(f.Message, printed.outputErr)
			if len(f.Created) == 0 {
				f.Created = printed.created
			}
			s.FprintFailureJSON(w, f)
		} else if table != nil {
			table(w, s)
		}
	}}
}

// NewUsageExitError is the failure CliUsageErrorWithExit reports: exit 2 with error_code usage_error.
func NewUsageExitError(msg string, args ...any) error {
	return newUsageExitError("", msg, args)
}

// NewEnvelopeExitError is the failure CliErrorEnvelopeWithExit reports: exit 1 with the footer, or 2
// when err or an argument is a usage error; json mode classifies err under operation.
func NewEnvelopeExitError(operation string, err error, msg string, args ...any) error {
	return newEnvelopeExitError(ExitCodeGeneralError, true, operation, err, msg, args)
}

// NewEnvelopeExitErrorWithCode is the failure CliErrorEnvelopeWithExitCode reports: the given exit and no
// footer, or exit 2 when code is 1 and err or an argument is a usage error.
func NewEnvelopeExitErrorWithCode(code int, operation string, err error, msg string, args ...any) error {
	return newEnvelopeExitError(code, false, operation, err, msg, args)
}

// NewSessionEnvelopeExitError is NewEnvelopeExitError for a failure that leaves the session sessionID behind:
// the json context names it and next follows the refusal's own next actions, both dropped for a usage error.
func NewSessionEnvelopeExitError(operation, sessionID string, next []NextAction, err error, msg string, args ...any) error {
	e := newEnvelopeExitError(ExitCodeGeneralError, true, operation, err, msg, args)
	if !e.usage {
		e.sessionID, e.next = sessionID, next
	}
	return e
}

// NewUsageEnvelopeExitError is the failure CliUsageErrorEnvelopeWithExit reports.
func NewUsageEnvelopeExitError(operation, msg string, args ...any) error {
	return newUsageExitError(operation, msg, args)
}

func newEnvelopeExitError(code int, footer bool, operation string, err error, msg string, args []any) *ExitError {
	if code == ExitCodeGeneralError && (IsUsageError(err) || usageErrorIn(args)) {
		return newUsageExitError(operation, msg, args)
	}
	return &ExitError{Code: code, footer: footer, envelope: true, operation: operation, cause: err, msg: msg, args: args}
}

func newExitError(code int, footer bool, msg string, args []any) *ExitError {
	if code == ExitCodeGeneralError && usageErrorIn(args) {
		return newUsageExitError("", msg, args)
	}
	return &ExitError{Code: code, footer: footer, msg: msg, args: args}
}

func newUsageExitError(operation, msg string, args []any) *ExitError {
	return &ExitError{Code: ExitCodeUsageError, usage: true, operation: operation, msg: msg, args: args}
}

// CommandExitError converts a Cobra failure after the invocation's format has been resolved.
func (s *IOStreams) CommandExitError(cmd *cobra.Command, args []string, err error) *ExitError {
	if exitErr, ok := errors.AsType[*ExitError](err); ok {
		return exitErr
	}
	if !IsHookError(err) {
		format, _, _ := OutputFormatIn(cmd, args)
		return s.newParseExitError(cmd, format, err.Error())
	}
	if IsUsageError(err) {
		return newUsageExitError("", "%s", []any{err})
	}
	return newExitError(ExitCodeGeneralError, true, "While executing the command: %s", []any{err})
}

// PrintExitError writes e to stderr: the error line, the server's hint and the footer, or one
// envelope under --output json.
func PrintExitError(e *ExitError) {
	signalExitError(e)
	Stdio.PrintExitError(e)
}

// PrintExitError writes e to s.ErrOut in s's format, as cmd.Execute prints a failure.
func (s *IOStreams) PrintExitError(e *ExitError) { s.FprintExitError(s.ErrOut, e) }

// FprintExitError writes e to w in s's format.
func (s *IOStreams) FprintExitError(w io.Writer, e *ExitError) {
	if e.outputErr != nil && !s.IsJSON() {
		s.printCliErrorTo(w, nil, "%s", e.outputErr)
	}
	if e.silent {
		if e.outputErr != nil && s.IsJSON() {
			s.FprintFailureJSON(w, Failure{ExitCode: e.Code, Message: e.outputErr.Error(), Created: e.created})
		}
		return
	}
	if e.print != nil {
		e.print(w, s, e)
		return
	}
	guidance, next := refusalGuidance(e.cause, e.args), e.next
	if IsAgentBlocked(guidance) {
		next = nil // the refusal says to stop
	}
	if s.IsJSON() {
		failure := envelopeFailure(e.Code, e.errorCode, e.msg, e.args)
		switch {
		case e.usage:
			failure.ErrorCode, failure.Operation, failure.Err = ErrorCodeUsage, e.operation, nil
		case e.envelope:
			failure = Failure{ExitCode: e.Code, Operation: e.operation, WorkSessionID: e.sessionID, Err: e.cause, Message: failure.Message, NextActions: RefusalNextActions(guidance), FollowUps: next}
		default:
			failure.FollowUps = next
		}
		failure.Message = withOutputError(failure.Message, e.outputErr)
		failure.Created = e.created
		s.FprintFailureJSON(w, failure)
		return
	}
	s.printCliErrorTo(w, guidance, e.msg, e.args...)
	s.printFollowUps(w, guidance, next)
	if e.footer {
		printIssueFooter(w, append([]any{e.cause}, e.args...)...)
	}
}

func (s *IOStreams) printFollowUps(w io.Writer, refusal error, next []NextAction) {
	if len(next) == 0 {
		return
	}
	if HasExecutableRefusalStep(refusal) {
		for _, action := range next {
			_, _ = fmt.Fprintf(w, "%s %s\n", s.Yellow("Next:"), action.PlainText())
		}
		return
	}
	_, _ = fmt.Fprintln(w, "Next:")
	for _, action := range next {
		_, _ = fmt.Fprintf(w, "  %s\n", action.PlainText())
	}
}

// signalExitError signals what the legacy helpers signaled on the same failure: the first error under
// --output json, unless it is a usage error, and the refusal the error line reports otherwise.
func signalExitError(e *ExitError) {
	if e.silent || e.print != nil {
		return
	}
	if Stdio.IsJSON() {
		if e.envelope && e.cause != nil {
			SignalPaused(e.cause)
		} else if !e.usage {
			SignalPaused(envelopeFailure(e.Code, "", e.msg, e.args).Err)
		}
		return
	}
	signalCliError(refusalGuidance(e.cause, e.args), e.args)
}

// FprintExitError writes what PrintExitError writes to w.
func FprintExitError(w io.Writer, e *ExitError) { Stdio.FprintExitError(w, e) }

func exitWithError(e *ExitError) {
	PrintExitError(e)
	Exit(e.Code)
}

// WithExitError wraps a RunE that returns ExitError. Cobra prints nothing for an ExitError, which
// cmd.Execute prints, but keeps its error line and usage for a flag or pre-run error.
func WithExitError(run func(*cobra.Command, []string) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		err := run(cmd, args)
		if _, ok := errors.AsType[*ExitError](err); ok {
			cmd.SilenceErrors, cmd.SilenceUsage = true, true
		}
		return err
	}
}
