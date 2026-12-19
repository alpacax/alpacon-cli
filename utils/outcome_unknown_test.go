package utils

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/url"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLostWriteFailureShowsOutcomeUnknownAndTheCheckInEachFormat(t *testing.T) {
	t.Parallel()
	lost := MarkOutcomeUnknown(&url.Error{Op: "Post", URL: "https://example.com/api/events/commands/", Err: context.DeadlineExceeded})
	checked := OutcomeCheck(lost, NextAction{Command: "alpacon exec ls", Description: "Check the command list before retrying"})
	tests := []struct {
		name   string
		format string
		err    error
	}{
		{name: "json_marks_the_outcome_and_lists_the_check", format: OutputFormatJSON, err: NewEnvelopeExitError("command", checked, "failed to execute command on 'my-server' server: %v", checked)},
		{name: "table_warns_and_shows_the_check_as_a_hint", format: OutputFormatTable, err: NewExitError("%s", checked)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ios, _, _ := TestIOStreams()
			require.NoError(t, ios.SetOutputFormat(tt.format))
			exitErr := asExitError(t, tt.err)
			var buf bytes.Buffer

			ios.FprintExitError(&buf, exitErr)

			assert.Equal(t, ExitCodeGeneralError, exitErr.Code)
			if tt.format == OutputFormatJSON {
				assert.JSONEq(t, `{
					"ok": false,
					"exit_code": 1,
					"error_code": "network_error",
					"outcome_unknown": true,
					"message": "failed to execute command on 'my-server' server: Post \"https://example.com/api/events/commands/\": context deadline exceeded; the request was not resent: the server may already have acted on it",
					"context": {"operation": "command"},
					"next_actions": [
						{"command": "alpacon exec ls", "description": "Check the command list before retrying"}
					]
				}`, buf.String())
			} else {
				assert.Contains(t, buf.String(), "the server may already have acted on it")
				assert.Contains(t, buf.String(), "Hint: alpacon exec ls")
			}
		})
	}
}

func TestFailureEnvelopeLeavesOutcomeUnknownOutForAnUnmarkedError(t *testing.T) {
	t.Parallel()
	ios, _, _ := TestIOStreams()
	require.NoError(t, ios.SetOutputFormat(OutputFormatJSON))
	refused := OutcomeCheck(errors.New("dial tcp 127.0.0.1:1: connect: connection refused"), NextAction{Command: "alpacon exec ls"})
	var buf bytes.Buffer

	ios.FprintExitError(&buf, asExitError(t, NewExitError("%s", refused)))

	assert.NotContains(t, buf.String(), "outcome_unknown")
	assert.NotContains(t, buf.String(), "next_actions")
}

func TestLostSubmissionIsNeverTakenForAnUnprocessedOneEvenOverAFailedDial(t *testing.T) {
	t.Parallel()
	dialAfterRedirect := MarkSubmission(MarkOutcomeUnknown(&url.Error{Op: "Post", URL: "https://example.com/api/events/commands/",
		Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}}))

	unprocessed := IsUnprocessedRequestError(dialAfterRedirect)

	assert.False(t, unprocessed)
}

func TestLostSubmissionCarryingARefusalCodeIsNotResentAfterRecovery(t *testing.T) {
	t.Parallel()
	refusedAfterRedirect := MarkSubmission(MarkOutcomeUnknown(typedMFARefusal()))
	prompts, sends := 0, 0

	result := HandleCommonErrors(refusedAfterRedirect, "my-server", ErrorHandlerCallbacks{
		OnMFARequired:  func(string) error { prompts++; return nil },
		RetryOperation: func() error { sends++; return nil },
	})

	require.Error(t, result)
	assert.True(t, IsOutcomeUnknown(result))
	assert.Equal(t, 0, prompts)
	assert.Equal(t, 0, sends)
}

func TestMFAWaitStopsAtARetriedSubmissionThatMayHaveLanded(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		refusedAfterRedirect := MarkSubmission(MarkOutcomeUnknown(typedMFARefusal()))
		sends := 0

		result := HandleCommonErrors(MarkSubmission(typedMFARefusal()), "my-server", ErrorHandlerCallbacks{
			OnMFARequired:  func(string) error { return nil },
			RetryOperation: func() error { sends++; return refusedAfterRedirect },
		})

		require.Error(t, result)
		assert.True(t, IsOutcomeUnknown(result))
		assert.Equal(t, 1, sends)
	})
}

func TestAgentMFAResendThatMayHaveLandedGetsNoHintToRunAgain(t *testing.T) {
	useAgentStdio(t)
	refusedAfterRedirect := MarkSubmission(MarkOutcomeUnknown(typedMFARefusal()))
	sends := 0

	result := HandleCommonErrors(MarkSubmission(typedMFARefusal()), "my-server", ErrorHandlerCallbacks{
		MFALink:        func(string) (string, error) { return "", nil },
		RetryOperation: func() error { sends++; return refusedAfterRedirect },
	})

	require.Error(t, result)
	assert.True(t, IsOutcomeUnknown(result))
	assert.Equal(t, 1, sends)
	assert.Empty(t, RefusalHint(result))
	assert.Empty(t, RefusalNextActions(result))
}

func asExitError(t *testing.T, err error) *ExitError {
	t.Helper()
	require.Error(t, err)
	var exitErr *ExitError
	require.ErrorAs(t, err, &exitErr)
	return exitErr
}
