package utils

import "errors"

type (
	outcomeUnknownError struct{ err error }

	outcomeCheckError struct {
		error

		check NextAction
	}
)

// MarkOutcomeUnknown marks the error of a sent write that may have taken effect without an answer of its own.
func MarkOutcomeUnknown(err error) error {
	if err == nil || IsOutcomeUnknown(err) {
		return err
	}
	return &outcomeUnknownError{err: err}
}

// OutcomeCheck attaches check, a read that shows whether the write landed, to an outcome-unknown err only.
func OutcomeCheck(err error, check NextAction) error {
	if !IsOutcomeUnknown(err) {
		return err
	}
	return &outcomeCheckError{error: err, check: check}
}

// IsOutcomeUnknown reports whether err carries the MarkOutcomeUnknown mark, even through wrapping.
func IsOutcomeUnknown(err error) bool {
	_, ok := errors.AsType[*outcomeUnknownError](err)
	return ok
}

func (e *outcomeUnknownError) Error() string {
	return e.err.Error() + "; the request was not resent: the server may already have acted on it"
}

func (e *outcomeUnknownError) Unwrap() error { return e.err }

func (e *outcomeCheckError) Unwrap() error { return e.error }

func (e *outcomeCheckError) ErrorNextAction() NextAction { return e.check }
