package utils

import (
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type issuedRefusalError struct {
	refusedError
	outcome RefusalOutcome
	code    string
	status  int
}

func (e *issuedRefusalError) ErrorRefusalOutcome() RefusalOutcome { return e.outcome }
func (e *issuedRefusalError) ErrorCode() string                   { return e.code }
func (e *issuedRefusalError) HTTPStatusCode() int                 { return e.status }

func TestIssuedStepWinsOverLegacyGuidance(t *testing.T) {
	t.Parallel()
	const commandID = "5f0c6c1e-8f4a-4d7e-9a51-2b7c1d3e4f60"
	err := Reword(&issuedRefusalError{
		refusedError: refusedError{hint: sampleHint, next: "/api/approvals/7/", gate: "rate", retryAfter: 30 * time.Second},
		outcome:      RefusalOutcome{reasonClass: "execution_order", kind: waitForCommand, commandID: commandID},
		code:         "future_denied",
		status:       http.StatusTooManyRequests,
	}, "the request was refused")
	for _, tc := range []struct{ name, flag, wantCommand, wantArgv string }{
		{"resolved JSON", "", "alpacon exec logs " + commandID, `["alpacon","exec","logs","` + commandID + `"]`},
		{"explicit JSON", "json", "alpacon --output json exec logs " + commandID, `["alpacon","--output","json","exec","logs","` + commandID + `"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ios, _, stderr := TestIOStreams()
			if tc.flag == "" {
				require.NoError(t, ios.SetOutputFormat(OutputFormatJSON))
			} else {
				require.NoError(t, ios.SetExplicitOutputFormat(tc.flag))
			}
			ios.FprintFailureJSON(stderr, Failure{ExitCode: 1, Operation: "exec", Err: err, Message: err.Error(), NextActions: []NextAction{{Command: "alpacon exec my-server id"}}})
			assert.JSONEq(t, `{"ok":false,"exit_code":1,"error_code":"future_denied","message":"the request was refused","context":{"operation":"exec"},"http_status":429,"retry_after":30,"next_actions":[{"command":"`+tc.wantCommand+`","argv":`+tc.wantArgv+`}]}`, stderr.String())
		})
	}
}

func TestIssuedRefusalStopsSubmissionRecovery(t *testing.T) {
	t.Parallel()
	for _, code := range []string{AuthMFARequired, UsernameRequired, WorkSessionRequired} {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			err := outcomeTestError(code, http.StatusForbidden)
			result := HandleCommonErrors(MarkSubmission(fmt.Errorf("submit: %w", err)), "my-server", ErrorHandlerCallbacks{
				OnMFARequired:        func(string) error { t.Error("unexpected MFA step-up"); return nil },
				OnUsernameRequired:   func() error { t.Error("unexpected username prompt"); return nil },
				OnWorkSessionRefused: func(string, error) (bool, error) { t.Error("unexpected WorkSession offer"); return true, nil },
				RetryOperation:       func() error { t.Error("unexpected resubmission"); return nil },
			})
			require.ErrorIs(t, result, err)
			assert.False(t, IsSubmissionError(result))
		})
	}
}

func TestIssuedRefusalEndsMFAWriteRetry(t *testing.T) {
	for _, tc := range []struct {
		code   string
		status int
	}{{AuthMFARequired, http.StatusForbidden}, {"api_rate_limited", http.StatusTooManyRequests}} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				attempts := 1
				err := outcomeTestError(tc.code, tc.status)
				assert.False(t, IsUnprocessedRequestError(MarkSubmission(err)))
				result := HandleCommonErrors(MarkSubmission(&fakeAPIError{code: AuthMFARequired, status: 401}), "my-server", ErrorHandlerCallbacks{
					OnMFARequired: func(string) error { return nil },
					RetryOperation: func() error {
						attempts++
						if attempts > 2 {
							t.Error("unexpected resubmission after the issued refusal")
							return nil
						}
						return MarkSubmission(err)
					},
				})
				require.ErrorIs(t, result, err)
				assert.Equal(t, 2, attempts)
			})
		})
	}
}

func outcomeTestError(code string, status int) *issuedRefusalError {
	const commandID = "5f0c6c1e-8f4a-4d7e-9a51-2b7c1d3e4f60"
	return &issuedRefusalError{
		outcome: ParseRefusalOutcome(map[string]any{
			"code": code,
			"next_step": map[string]any{
				"kind":        "wait_for_command",
				"command":     commandID,
				"status_path": "/api/events/commands/" + commandID + "/",
			},
		}, status),
		code:   code,
		status: status,
	}
}
