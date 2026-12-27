package utils

import (
	"errors"
	"fmt"
	"io"
	"syscall"
)

// MutationOutputError reports a confirmed change when writing its result failed.
// Supply only safe identifiers and follow-ups, never the response or its secrets.
func MutationOutputError(writeErr error, result Failure) error {
	if writeErr == nil {
		return nil
	}
	cause := WithCreatedSteps(writeErr, result.Created...)
	exit := newEnvelopeExitError(ExitCodeGeneralError, false, result.Operation, cause,
		"%s, but Alpacon %s.", []any{SanitizeTerminalText(result.Message), writeErr})
	exit.sessionID, exit.next = result.WorkSessionID, result.NextActions
	return exit.KeepCreatedSteps(cause)
}

// PrintChangedJSON prints a server response after a successful edit.
func (s *IOStreams) PrintChangedJSON(body []byte, change string, args ...any) error {
	err := s.PrintJSON(body)
	if !errors.Is(err, ErrOutput) {
		return err
	}
	return MutationOutputError(err, Failure{Message: fmt.Sprintf(change, args...)})
}

// WriteResultNotice checks the write when a table-mode notice is the only
// record of what was created. Ordinary progress messages remain best effort.
func (s *IOStreams) WriteResultNotice(line string) error {
	n, err := io.WriteString(s.ErrOut, line)
	if err == nil && n != len(line) {
		err = io.ErrShortWrite
	}
	if err == nil || errors.Is(err, syscall.EPIPE) {
		return nil
	}
	return fmt.Errorf("could not write output to stderr: %w", err)
}
