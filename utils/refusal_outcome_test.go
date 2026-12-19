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
	for _, kind := range []string{waitForCommand, "stop", "ask_human", "future_step"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				attempts := 1
				err := outcomeTestError(AuthMFARequired, http.StatusForbidden)
				if kind != waitForCommand {
					err.outcome = RefusalOutcome{reasonClass: "presence_needed", kind: kind}
				}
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

func TestMFAWriteRetryHonorsRetryAfterRegardlessOfStep(t *testing.T) {
	const retryAfter = 7 * time.Second
	const rateCode = "api_rate_limited"
	const id = "5f0c6c1e-8f4a-4d7e-9a51-2b7c1d3e4f60"
	for _, tc := range []struct {
		name, body string
		step       bool
	}{
		{"no outcome", `{"code":"` + rateCode + `"}`, false},
		{"stop", `{"code":"` + rateCode + `","reason_class":"rate","next_step":{"kind":"stop"}}`, true},
		{"ask human", `{"code":"` + rateCode + `","reason_class":"presence_needed","next_step":{"kind":"ask_human"}}`, true},
		{"unknown step", `{"code":"` + rateCode + `","reason_class":"rate","next_step":{"kind":"future_step"}}`, true},
		{"validated command wait", `{"code":"` + rateCode + `","reason_class":"execution_order","next_step":{"kind":"wait_for_command","command":"` + id + `","status_path":"` + commandStatusPath(id) + `"}}`, true},
		{"MFA code on 429", `{"code":"auth_mfa_required"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fields, ok := DecodeErrorObject([]byte(tc.body))
			require.True(t, ok, "invalid fixture: %s", tc.body)
			throttled := &issuedRefusalError{
				refusedError: refusedError{retryAfter: retryAfter},
				code:         fields["code"].(string),
				status:       http.StatusTooManyRequests,
				outcome:      ParseRefusalOutcome(fields, http.StatusTooManyRequests),
			}
			require.Equal(t, tc.step, HasIssuedRefusalStep(throttled))
			synctest.Test(t, func(t *testing.T) {
				var attempts []time.Time
				result := HandleCommonErrors(MarkSubmission(typedMFARefusal()), "my-server", ErrorHandlerCallbacks{
					OnMFARequired: func(string) error { return nil },
					RetryOperation: func() error {
						attempts = append(attempts, time.Now())
						if len(attempts) == 1 {
							return MarkSubmission(throttled)
						}
						return nil
					},
				})

				require.NoError(t, result)
				require.Len(t, attempts, 2)
				assert.Equal(t, retryAfter, attempts[1].Sub(attempts[0]))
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

func TestRedirectHopRefusalOffersNoStepForAWriteWhoseOutcomeIsUnknown(t *testing.T) {
	t.Parallel()
	fields, ok := DecodeErrorObject([]byte(`{"code":"refused","reason_class":"rate","next_step":{"kind":"stop"}}`))
	require.True(t, ok)
	refused := &issuedRefusalError{code: "refused", status: http.StatusForbidden, outcome: ParseRefusalOutcome(fields, http.StatusForbidden)}
	require.True(t, HasIssuedRefusalStep(refused))

	marked := MarkOutcomeUnknown(refused)

	assert.False(t, HasIssuedRefusalStep(marked))
	assert.Empty(t, RefusalNextActions(marked))
}

func TestThrottledRedirectHopOffersNoRetryForAWriteWhoseOutcomeIsUnknown(t *testing.T) {
	t.Parallel()
	throttled := &refusedError{gate: "risk", retryAfter: 30 * time.Second}
	require.NotEmpty(t, RefusalNextActions(throttled))

	marked := MarkOutcomeUnknown(throttled)

	assert.Empty(t, RefusalNextActions(marked))
}
