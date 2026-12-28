package utils

import (
	"errors"
	"fmt"
	"io"
	"syscall"
)

// ErrOutput distinguishes a failed write from a failure to prepare the result.
var ErrOutput = errors.New("could not write output to stdout")

// OutputWriter keeps the first stdout failure across a command's writes. Once
// output is incomplete, a fallback object or a later chunk would corrupt it.
type OutputWriter struct {
	dst      io.Writer
	err      error
	reported bool
	closed   bool
	status   string
}

// TrackOutput wraps dst once so nested writers share the first error.
func TrackOutput(dst io.Writer) *OutputWriter {
	if out, ok := dst.(*OutputWriter); ok {
		return out
	}
	return &OutputWriter{dst: dst}
}

func (w *OutputWriter) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	n, err := w.dst.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	if errors.Is(err, syscall.EPIPE) {
		// A reader such as head chose to stop. Go normally delivers SIGPIPE.
		w.closed = true
		w.dst = io.Discard
		return len(p), nil
	}
	if err != nil {
		w.err = err
		if !errors.Is(err, ErrOutput) {
			w.err = fmt.Errorf("%w: %w", ErrOutput, err)
		}
	}
	return n, w.err
}

// Err returns the first failure, including a short write with no error.
func (w *OutputWriter) Err() error { return w.err }

// Closed reports whether the downstream reader closed its pipe.
func (w *OutputWriter) Closed() bool { return w.closed }

// Finish reports a dropped write error once, alongside any command failure.
func (w *OutputWriter) Finish(result error) error {
	if w.err == nil || w.reported {
		return result
	}
	w.reported = true
	if w.status != "" {
		return WithOutputError(result, fmt.Errorf("%s (%w)", w.status, w.err))
	}
	return WithOutputError(result, w.err)
}

// PrintOpenStatus preserves a pending decision's message if its JSON cannot reach stdout.
// A minimal status can replace an encoding failure, but cannot repair a partial write.
func (s *IOStreams) PrintOpenStatus(value any, status, message string) {
	rendered, err := FormatJSON(value)
	if err != nil {
		rendered = fmt.Sprintf(`{"ok":false,"status":%q}`, status)
	}
	if _, err := fmt.Fprintln(s.Out, rendered); err != nil {
		if out, ok := s.Out.(*OutputWriter); ok {
			out.status = message
		}
	}
}

// WithOutputError keeps the command's exit code and diagnostic when writing its result also failed.
func WithOutputError(result, writeErr error) error {
	if writeErr == nil || errors.Is(writeErr, syscall.EPIPE) || errors.Is(result, writeErr) {
		return result
	}
	if exit, ok := errors.AsType[*ExitError](result); ok {
		combined := *exit
		combined.outputErr = writeErr
		return &combined
	}
	return NewExitErrorWithCode(ExitCodeGeneralError, "%s", writeErr)
}

// PagedOutput checks both direct writes and the final pager flush.
func (s *IOStreams) PagedOutput() (io.Writer, func() error) {
	writer, flush := s.PagerWithError()
	out := TrackOutput(writer)
	return out, func() error {
		if err := flush(); err != nil && !errors.Is(err, syscall.EPIPE) {
			return NewExitErrorWithCode(ExitCodeGeneralError, "%s: %s", ErrOutput, err)
		}
		return out.Finish(nil)
	}
}

func (s *IOStreams) processStdout() bool {
	dst := s.Out
	if out, ok := dst.(*OutputWriter); ok {
		dst = out.dst
	}
	_, ok := dst.(stdoutWriter)
	return ok
}
