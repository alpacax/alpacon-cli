package utils

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
)

const (
	gitIssueURL = "https://github.com/alpacax/alpacon-cli/issues"

	// DebugEnvVar turns on diagnostic output that would be noise in normal use.
	// Any value other than "0" or "false" enables it, matching how the other
	// ALPACON_* switches are read.
	DebugEnvVar = "ALPACON_DEBUG"
)

func reportCLIError(args ...any) {
	printIssueFooter(TrackedStderr(), args...)
}

func printIssueFooter(w io.Writer, args ...any) {
	for _, arg := range args {
		if err, ok := arg.(error); ok {
			status := HTTPStatusCode(err)
			if status >= 400 && status < 500 && StructuredErrorCode(err) != "" {
				return
			}
		}
	}
	_, _ = fmt.Fprintln(w, "For issues, check the latest version or report on", gitIssueURL)
}

// cliMessage sanitizes because the server's error detail reaches every Cli* helper through %s. \n and
// \t survive, \r does not, and a value colored before it gets here comes out plain.
func cliMessage(msg string, args ...any) string {
	return SanitizeTerminalBlockKeepingTabs(fmt.Sprintf(msg, args...))
}

// WarnTerminalTextAltered takes a writer and an indent because its callers
// print outside the Cli* helpers and line the warning up with the value it is
// about.
func WarnTerminalTextAltered(w io.Writer, indent string) { Stdio.WarnTerminalTextAltered(w, indent) }

// WarnTerminalTextAltered is the package-level WarnTerminalTextAltered in s's color.
func (s *IOStreams) WarnTerminalTextAltered(w io.Writer, indent string) {
	_, _ = fmt.Fprintf(w, "%s%s: control characters from the server were removed from the text below.\n",
		indent, s.Yellow("Warning"))
}

// CliError handles all error messages in the CLI.
func CliError(msg string, args ...any) {
	printCliError(refusalErrorIn(args), msg, args...)
	reportCLIError(args...)
}

// CliErrorWithExit handles all error messages in the CLI and exits 1, or 2 when an argument is a usage
// error. Under --output json it prints one envelope instead, classified from the first error in args, and no footer.
func CliErrorWithExit(msg string, args ...any) {
	exitWithError(newExitError(ExitCodeGeneralError, true, msg, args))
}

// CliUsageErrorWithExit reports a flag or argument the command rejected and exits 2 with error_code usage_error.
func CliUsageErrorWithExit(msg string, args ...any) {
	CliUsageErrorEnvelopeWithExit("", msg, args...)
}

// CliParseErrorWithExit reports a command line cmd could not parse and exits 2 in format, the --output
// value its caller found before the parse stopped; table mode points to cmd's help.
func CliParseErrorWithExit(cmd *cobra.Command, format, msg string) {
	exitWithError(newParseExitError(cmd, format, msg))
}

// NewParseExitError is the failure CliParseErrorWithExit reports. It applies format, as that does.
func NewParseExitError(cmd *cobra.Command, format, msg string) error {
	return Stdio.NewParseExitError(cmd, format, msg)
}

// NewParseExitError is the package-level NewParseExitError, applying format to s.
func (s *IOStreams) NewParseExitError(cmd *cobra.Command, format, msg string) error {
	return s.newParseExitError(cmd, format, msg)
}

func newParseExitError(cmd *cobra.Command, format, msg string) *ExitError {
	return Stdio.newParseExitError(cmd, format, msg)
}

func (s *IOStreams) newParseExitError(cmd *cobra.Command, format, msg string) *ExitError {
	if format != "" {
		_ = s.SetOutputFormat(format) // an invalid value keeps the current format
	}
	if s.IsJSON() {
		return newUsageExitError("", "%s", []any{msg})
	}
	return newUsageExitError("", "%s\nRun '%s --help' for usage.", []any{msg, cmd.CommandPath()})
}

// envelopeFailure classifies the envelope from the first error in args.
func envelopeFailure(exitCode int, errorCode, msg string, args []any) Failure {
	var cause error
	for _, arg := range args {
		if e, ok := arg.(error); ok && e != nil {
			cause = e
			break
		}
	}
	return Failure{ExitCode: exitCode, ErrorCode: errorCode, Err: cause, Message: fmt.Sprintf(msg, args...)}
}

// printCliError writes the red Error line and, under it, the server's guidance
// for the refusal err carries (RefusalNextActions). The error helpers find err
// among their own arguments, so every call site that formats a server error
// into its message prints the server's hint without naming it.
func printCliError(err error, msg string, args ...any) {
	signalCliError(err, args)
	Stdio.printCliErrorTo(TrackedStderr(), err, msg, args...)
}

// signalCliError signals the refusal an error line reports, as printCliError does before printing it.
func signalCliError(err error, args []any) {
	if err != nil {
		SignalPaused(err)
	} else {
		signalErrorsIn(args)
	}
}

func (s *IOStreams) printCliErrorTo(w io.Writer, err error, msg string, args ...any) {
	_, _ = fmt.Fprintf(w, "%s: %s\n", s.Red("Error"), cliMessage(msg, args...))
	s.printRefusalNextActions(w, err)
}

// DebugEnabled reports whether diagnostic output is turned on.
func DebugEnabled() bool {
	value, ok := os.LookupEnv(DebugEnvVar)
	if !ok {
		return false
	}
	value = strings.TrimSpace(value)
	return value != "" && !strings.EqualFold(value, "0") && !strings.EqualFold(value, "false")
}

// CliDebug prints a diagnostic message to stderr when DebugEnvVar is set. Use it for a rare branch
// with no visible symptom, such as a degrade that succeeds and so looks exactly like the path it
// replaced. It takes the same break off a spinner line as CliWarning, since the refresh-token
// degrade logs inside the "Refreshing access token..." spinner.
func CliDebug(msg string, args ...any) {
	if !DebugEnabled() {
		return
	}
	_, _ = fmt.Fprintf(TrackedStderr(), "%s%s: %s\n", spinnerLineBreak(), Yellow("Debug"), cliMessage(msg, args...))
}

// CliInfo handles all informational messages in the CLI.
func CliInfo(msg string, args ...any) { Stdio.Info(msg, args...) }

// Info writes an informational message to s.ErrOut.
func (s *IOStreams) Info(msg string, args ...any) {
	_, _ = fmt.Fprintf(s.ErrOut, "%s: %s\n", s.Blue("Info"), cliMessage(msg, args...))
}

// ListenerReady reports the bound address on stderr once the listener is available.
func (s *IOStreams) ListenerReady(local, remote, message string) {
	if !s.AgentMode() {
		s.Info("%s", message)
		return
	}
	_ = json.NewEncoder(s.ErrOut).Encode(map[string]string{
		"status": "ready", "local_address": local, "remote_address": remote,
	})
}

// Progress reports intermediate activity to a human caller.
func (s *IOStreams) Progress(msg string, args ...any) {
	if !s.AgentMode() {
		s.Info(msg, args...)
	}
}

// CliWarning handles all warning messages in the CLI.
//
// A warning can land while a Spinner is animating stderr (SaveStreamAtomic
// warns from inside a download), and the spinner leaves the cursor mid-line.
// The break and the text go out as one write so a spinner frame cannot wedge
// itself between them.
func CliWarning(msg string, args ...any) { Stdio.Warning(msg, args...) }

// Warning writes a warning to s.ErrOut, with the server's hint for a refusal among args.
func (s *IOStreams) Warning(msg string, args ...any) { s.FprintWarning(s.ErrOut, msg, args...) }

// FprintWarning is Warning to w.
func (s *IOStreams) FprintWarning(w io.Writer, msg string, args ...any) {
	_, _ = fmt.Fprintf(w, "%s%s: %s\n", spinnerLineBreak(), s.Yellow("Warning"), cliMessage(msg, args...))
	s.printRefusalNextActions(w, refusalErrorIn(args))
}

// Hint writes a line of guidance to s.ErrOut, safe under a running spinner.
func (s *IOStreams) Hint(text string) {
	_, _ = fmt.Fprintf(s.ErrOut, "%s%s %s\n", spinnerLineBreak(), s.Yellow("Hint:"), text)
}

// spinnerLineBreak returns the newline that moves a message off a line a spinner is animating, or
// "" when none is. A newline, not an erase escape: stdout and stderr share a cursor, so erasing the
// line would take unfinished streamed output with it; the last frame stays and the spinner redraws
// below. Spinner.StopWriter is not enough: it covers only call sites that opt in, while this backs
// every CliWarning, CliDebug and Hint site. Gated on a running spinner, not on a terminal: off a TTY the
// static progress line already ends in a newline.
//
// Only CliWarning, CliDebug and Hint take it, as the helpers that print inside a call a spinner wraps
// (SaveStreamAtomic's warning, the refresh degrade, a held command's hint). CliInfo, CliSuccess and CliError print from
// the cmd layer or a prompt, after the api call owning the spinner returned. If one needs it, look
// at its new call site under a spinner first.
func spinnerLineBreak() string {
	if activeSpinners.Load() == 0 {
		return ""
	}
	return "\n"
}

// CliSuccess handles all success messages in the CLI.
func CliSuccess(msg string, args ...any) { Stdio.Success(msg, args...) }

// Success writes a success message to s.ErrOut.
func (s *IOStreams) Success(msg string, args ...any) {
	_ = s.WriteSuccess(msg, args...)
}

// WriteSuccess reports failure to deliver a success message that carries a result.
func (s *IOStreams) WriteSuccess(msg string, args ...any) error {
	return s.WriteResultNotice(fmt.Sprintf("%s: %s\n", s.Green("Success"), cliMessage(msg, args...)))
}
