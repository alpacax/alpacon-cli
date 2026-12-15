package utils

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHandleCommonErrors_UsernameRequired(t *testing.T) {
	t.Parallel()
	refusal := codedTestError{code: UsernameRequired}
	promptFailure := errors.New("username prompt failed")
	tests := []struct {
		name        string
		prompt      bool
		promptErr   error
		retryErr    error
		retry       bool
		wantErr     error
		wantRetries int
		wantPrompts int
	}{
		{name: "no prompt preserves the refusal", retry: true, wantErr: refusal},
		{name: "prompt failure prevents retry", prompt: true, promptErr: promptFailure, wantPrompts: 1, retry: true, wantErr: promptFailure},
		{name: "prompt alone completes recovery", prompt: true, wantPrompts: 1},
		{name: "prompt then retry completes recovery", prompt: true, retry: true, wantRetries: 1, wantPrompts: 1},
		{name: "repeat refusal does not prompt again", prompt: true, retry: true, retryErr: MarkSubmission(refusal), wantErr: refusal, wantRetries: 1, wantPrompts: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			prompts, retries := 0, 0
			callbacks := ErrorHandlerCallbacks{}
			if tt.prompt {
				callbacks.OnUsernameRequired = func() error { prompts++; return tt.promptErr }
			}
			if tt.retry {
				callbacks.RetryOperation = func() error { retries++; return tt.retryErr }
			}

			result := HandleCommonErrors(MarkSubmission(refusal), "server1", callbacks)

			assert.Equal(t, tt.wantErr, result)
			assert.Equal(t, tt.wantRetries, retries)
			assert.Equal(t, tt.wantPrompts, prompts)
		})
	}
}

func TestHandleCommonErrors_MFA_NoCallback(t *testing.T) {
	t.Parallel()
	err := typedMFARefusal()
	result := HandleCommonErrors(MarkSubmission(err), "server1", ErrorHandlerCallbacks{})
	assert.Equal(t, err, result)
}

const mfaRefusal = `{"code": "auth_mfa_required", "source": "command"}`

// codedTestError is a refusal as the API client returns it: the code is a typed
// field, not text to be parsed.
type codedTestError struct{ code string }

func (e codedTestError) Error() string       { return "refused: " + e.code }
func (e codedTestError) ErrorCode() string   { return e.code }
func (e codedTestError) ErrorSource() string { return "" }

// typedMFARefusal is the refusal a retried attempt gets while MFA is pending.
func typedMFARefusal() error { return codedTestError{code: AuthMFARequired} }

func TestHandleCommonErrors_MFA_RetriesUntilTheRequestPasses(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const server = "server1"
		refusal := MarkSubmission(typedMFARefusal())
		var prompted []string
		var attempts int

		result := HandleCommonErrors(refusal, server, ErrorHandlerCallbacks{
			OnMFARequired: func(name string) error { prompted = append(prompted, name); return nil },
			RetryOperation: func() error {
				attempts++
				if attempts < 3 {
					return refusal
				}
				return nil
			},
		})

		require.NoError(t, result)
		assert.Equal(t, []string{server}, prompted)
		assert.Equal(t, 3, attempts)
	})
}

func TestHandleCommonErrors_MFA_TimesOutWhileStillRefused(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var attempts int

		result := HandleCommonErrors(MarkSubmission(typedMFARefusal()), "server1", ErrorHandlerCallbacks{
			OnMFARequired: func(string) error { return nil },
			RetryOperation: func() error {
				attempts++
				return MarkSubmission(typedMFARefusal())
			},
		})

		require.ErrorContains(t, result, "MFA authentication timed out")
		assert.Equal(t, int(maxRetryDuration/retryInterval), attempts, "one attempt per interval until the deadline")
		assert.Equal(t, maxRetryDuration, time.Since(start))
	})
}

func TestHandleCommonErrors_MFA_NoRetryReturnsTheRefusal(t *testing.T) {
	t.Parallel()
	err := typedMFARefusal()
	prompted := false

	result := HandleCommonErrors(MarkSubmission(err), "server1", ErrorHandlerCallbacks{
		OnMFARequired: func(string) error { prompted = true; return nil },
	})

	assert.Equal(t, err, result)
	assert.True(t, prompted, "the link is still worth showing")
}

type statusError int

func (e statusError) Error() string       { return fmt.Sprintf("HTTP %d", int(e)) }
func (e statusError) HTTPStatusCode() int { return int(e) }

func TestHandleCommonErrors_MFA_ResetsFailuresAndDelayAfterARefusal(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		refusal := MarkSubmission(typedMFARefusal())
		outage := MarkSubmission(retryAfterTestError{statusError(http.StatusServiceUnavailable), 5 * time.Second})
		var attempts []time.Time

		result := HandleCommonErrors(refusal, "server1", ErrorHandlerCallbacks{
			OnMFARequired: func(string) error { return nil },
			RetryOperation: func() error {
				attempts = append(attempts, time.Now())
				switch len(attempts) {
				case MaxConsecutivePollFailures:
					return refusal
				case 2 * MaxConsecutivePollFailures:
					return nil
				default:
					return outage
				}
			},
		})

		require.NoError(t, result)
		require.Len(t, attempts, 2*MaxConsecutivePollFailures)
		lastOutage := attempts[MaxConsecutivePollFailures-2]
		refused := attempts[MaxConsecutivePollFailures-1]
		afterRefusal := attempts[MaxConsecutivePollFailures]
		assert.Equal(t, 5*time.Second, refused.Sub(lastOutage))
		assert.Equal(t, retryInterval, afterRefusal.Sub(refused))
	})
}

func TestHandleCommonErrors_MFA_EndsAfterConsecutiveUnprocessedAttempts(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		refusal := MarkSubmission(typedMFARefusal())
		throttled := statusError(http.StatusTooManyRequests)
		var attempts int

		result := HandleCommonErrors(refusal, "server1", ErrorHandlerCallbacks{
			OnMFARequired: func(string) error { return nil },
			RetryOperation: func() error {
				attempts++
				return MarkSubmission(throttled)
			},
		})

		assert.Equal(t, throttled, result)
		assert.Equal(t, MaxConsecutivePollFailures, attempts)
	})
}

func TestIsUnprocessedRequestError(t *testing.T) {
	t.Parallel()
	dial := &url.Error{Op: "Post", URL: "https://x", Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}}
	read := &url.Error{Op: "Post", URL: "https://x", Err: &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset")}}

	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"dial failure", MarkSubmission(dial), true},
		{"wrapped dial failure", MarkSubmission(fmt.Errorf("submit: %w", dial)), true},
		{"read failure after sending", MarkSubmission(read), false},
		{"429", MarkSubmission(statusError(http.StatusTooManyRequests)), true},
		{"503", MarkSubmission(statusError(http.StatusServiceUnavailable)), true},
		{"502", MarkSubmission(statusError(http.StatusBadGateway)), false},
		{"504", MarkSubmission(statusError(http.StatusGatewayTimeout)), false},
		{"403", MarkSubmission(statusError(http.StatusForbidden)), false},
		{"plain error", MarkSubmission(errors.New("boom")), false},
		// Without the tag an error is a later request's: the operation already
		// took effect, whatever the status or dial failure says.
		{"untagged 503", statusError(http.StatusServiceUnavailable), false},
		{"untagged dial failure", dial, false},
		{"tag hidden by wrapping", fmt.Errorf("read output: %w", MarkSubmission(statusError(http.StatusServiceUnavailable))), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, IsUnprocessedRequestError(tc.err))
		})
	}
}

func TestHandleCommonErrors_UnhandledRefusalRunsNoCallback(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
	}{
		{name: "typed refusal with no recovery", err: codedTestError{code: WorkspaceSudoWithMFAStepUpUnavailable}},
		{name: "MFA code in message text", err: errors.New(mfaRefusal)},
		{name: "username code in message text", err: errors.New(`agent report: {"code":"user_username_required"}`)},
		{name: "WorkSession code in message text", err: errors.New(`{"code":"work_session_required"}`)},
		{name: "MFA code on a throttle response", err: &fakeAPIError{code: AuthMFARequired, status: http.StatusTooManyRequests}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			refusal := MarkSubmission(tt.err)
			callbacks := ErrorHandlerCallbacks{
				OnMFARequired:        func(string) error { t.Error("unexpected MFA prompt"); return nil },
				OnUsernameRequired:   func() error { t.Error("unexpected username prompt"); return nil },
				OnWorkSessionRefused: func(string, error) (bool, error) { t.Error("unexpected WorkSession offer"); return false, nil },
				RetryOperation:       func() error { t.Error("unexpected retry"); return nil },
			}

			result := HandleCommonErrors(refusal, "server1", callbacks)

			assert.Equal(t, tt.err, result)
		})
	}
}

func TestHandleCommonErrors_MFA_StopsAtANonRetryableAnswer(t *testing.T) {
	t.Parallel()
	gateway := statusError(http.StatusBadGateway)
	textOnly := errors.New(mfaRefusal)
	unavailable := statusError(http.StatusServiceUnavailable)
	untaggedMFA := typedMFARefusal()
	hiddenTag := fmt.Errorf("read output: %w", MarkSubmission(statusError(http.StatusServiceUnavailable)))
	tests := []struct {
		name   string
		answer error
		want   error
	}{
		{name: "tagged gateway error", answer: MarkSubmission(gateway), want: gateway},
		{name: "tagged MFA code in message text", answer: MarkSubmission(textOnly), want: textOnly},
		{name: "untagged unavailable response", answer: unavailable, want: unavailable},
		{name: "untagged typed MFA refusal", answer: untaggedMFA, want: untaggedMFA},
		{name: "tag hidden by a wrapper", answer: hiddenTag, want: hiddenTag},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var attempts int

				result := HandleCommonErrors(MarkSubmission(typedMFARefusal()), "server1", ErrorHandlerCallbacks{
					OnMFARequired: func(string) error { return nil },
					RetryOperation: func() error {
						attempts++
						return tt.answer
					},
				})

				assert.Equal(t, tt.want, result)
				assert.Equal(t, 1, attempts)
			})
		})
	}
}

func TestHandleCommonErrors_AgentMFAKeepsOrSuppliesGuidance(t *testing.T) {
	original := Stdio
	t.Cleanup(func() { Stdio = original })
	Stdio, _, _ = TestIOStreams()
	Stdio.SetOutputDefaults("", true)

	const serverHint = "Complete MFA on the workspace."
	tests := []struct {
		name     string
		err      error
		wantHint string
	}{
		{name: "no guidance gets local hint", err: typedMFARefusal(), wantHint: "Ask a person to run the command with --output table and complete MFA in a browser."},
		{name: "server hint is kept", err: &hintedError{code: AuthMFARequired, hint: serverHint}, wantHint: serverHint},
		{name: "issued step needs no hint", err: outcomeTestError(AuthMFARequired, http.StatusForbidden)},
		{name: "unrelated refusal needs no hint", err: codedTestError{code: UsernameRequired}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			refusal := MarkSubmission(tt.err)
			callbacks := ErrorHandlerCallbacks{
				OnMFARequired:  func(string) error { t.Error("agent unexpectedly prompted for MFA"); return nil },
				RetryOperation: func() error { t.Error("unexpected retry"); return nil },
			}

			result := HandleCommonErrors(refusal, "server1", callbacks)

			require.ErrorIs(t, result, tt.err)
			assert.Equal(t, tt.wantHint, RefusalHint(result))
			assert.False(t, IsSubmissionError(result), "the handler returned a submission tag")
		})
	}
}

func TestHandleCommonErrors_AgentMFAHandsOnTheLink(t *testing.T) {
	original := Stdio
	t.Cleanup(func() { Stdio = original })
	Stdio, _, _ = TestIOStreams()
	Stdio.SetOutputDefaults("", true)

	const link = "https://auth.example.com/mfa?ticket=t1"
	localHint := []NextAction{{Description: "Ask a person to run the command with --output table and complete MFA in a browser."}}
	tests := []struct {
		name        string
		refusal     error // typedMFARefusal when nil
		link        string
		fetchErr    error
		retry       func() error
		wantNext    []NextAction
		wantNil     bool
		wantRetries int
	}{
		{name: "returned link", link: link, retry: func() error { return nil }, wantNext: []NextAction{{URL: link, Description: MFALinkDescription}}},
		{name: "failed link fetch", fetchErr: errors.New("link unavailable"), retry: func() error { return nil }, wantNext: localHint},
		{name: "fresh MFA resends the request once", retry: func() error { return nil }, wantNil: true, wantRetries: 1},
		{name: "fresh MFA refused again keeps the local hint", retry: func() error { return MarkSubmission(typedMFARefusal()) }, wantNext: localHint, wantRetries: 1},
		{name: "fresh MFA with nothing to resend says to run again", wantNext: []NextAction{{Description: MFAFreshDescription}}},
		{
			name:     "fresh MFA on a throttled refusal waits out Retry-After instead of resending",
			refusal:  &fakeAPIError{code: AuthMFARequired, status: http.StatusTooManyRequests, retry: 30 * time.Second},
			retry:    func() error { return nil },
			wantNext: []NextAction{{Description: MFAFreshDescription + " after 30s"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var fetchedFor []string
			retries := 0
			callbacks := ErrorHandlerCallbacks{
				OnMFARequired: func(string) error { t.Error("agent unexpectedly prompted for MFA"); return nil },
				MFALink: func(serverName string) (string, error) {
					fetchedFor = append(fetchedFor, serverName)
					return tt.link, tt.fetchErr
				},
			}
			if tt.retry != nil {
				callbacks.RetryOperation = func() error { retries++; return tt.retry() }
			}

			refusal := tt.refusal
			if refusal == nil {
				refusal = typedMFARefusal()
			}

			result := HandleCommonErrors(MarkSubmission(refusal), "server1", callbacks)

			if tt.wantNil {
				require.NoError(t, result)
			} else {
				assert.Equal(t, AuthMFARequired, StructuredErrorCode(result))
				assert.False(t, IsSubmissionError(result), "the handler returned a submission tag")
			}
			assert.Equal(t, tt.wantNext, RefusalNextActions(result))
			assert.Equal(t, []string{"server1"}, fetchedFor)
			assert.Equal(t, tt.wantRetries, retries)
		})
	}
}

func TestHandleCommonErrors_AgentMFAResendSettlesAUsernameRefusal(t *testing.T) {
	original := Stdio
	t.Cleanup(func() { Stdio = original })
	Stdio, _, _ = TestIOStreams()
	Stdio.SetOutputDefaults("", true)
	answers := []error{MarkSubmission(codedTestError{code: UsernameRequired}), nil}
	sent, prompts := 0, 0
	callbacks := ErrorHandlerCallbacks{
		MFALink:            func(string) (string, error) { return "", nil },
		OnUsernameRequired: func() error { prompts++; return nil },
		RetryOperation:     func() error { sent++; return answers[sent-1] },
	}

	result := HandleCommonErrors(MarkSubmission(typedMFARefusal()), "server1", callbacks)

	require.NoError(t, result)
	assert.Equal(t, 1, prompts, "the resend's username refusal goes through the username callback")
	assert.Equal(t, 2, sent)
}

// A bulk transfer joins its files' failures: one file's MFA link must not be reworded away by
// the advice another file's failure fits.
func TestCarriesNextAction(t *testing.T) {
	t.Parallel()
	link := mfaStepUp{error: typedMFARefusal(), link: "https://auth.example.com/mfa"}
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "a link beside a missing file", err: errors.Join(errors.New("a.txt: no such file or directory"), link), want: true},
		{name: "a wrapped link beside a permission error", err: errors.Join(errors.New("a.txt: permission denied"), fmt.Errorf("b.txt: %w", link)), want: true},
		{name: "no step", err: errors.Join(errors.New("a.txt: no such file or directory"), errors.New("b.txt: permission denied"))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, CarriesNextAction(tt.err))
		})
	}
}

// A server hint says what to do but carries no page, so an agent still gets the link beside it.
func TestHandleCommonErrors_AgentMFAWithAServerHintStillFetchesTheLink(t *testing.T) {
	original := Stdio
	t.Cleanup(func() { Stdio = original })
	Stdio, _, _ = TestIOStreams()
	Stdio.SetOutputDefaults("", true)
	const serverHint = "Complete MFA on the workspace."
	const link = "https://auth.example.com/mfa?ticket=t1"
	tests := []struct {
		name        string
		link        string
		fetchErr    error
		wantNext    []NextAction
		wantNil     bool
		wantRetries int
	}{
		{name: "link beside the hint", link: link, wantNext: []NextAction{{Description: serverHint}, {URL: link, Description: MFALinkDescription}}},
		{name: "failed link fetch keeps the hint alone", fetchErr: errors.New("link unavailable"), wantNext: []NextAction{{Description: serverHint}}},
		{name: "fresh MFA resends the request once", wantNil: true, wantRetries: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fetches, retries := 0, 0

			result := HandleCommonErrors(MarkSubmission(&hintedError{code: AuthMFARequired, hint: serverHint}), "server1", ErrorHandlerCallbacks{
				MFALink:        func(string) (string, error) { fetches++; return tt.link, tt.fetchErr },
				RetryOperation: func() error { retries++; return nil },
			})

			if tt.wantNil {
				require.NoError(t, result)
			}
			assert.Equal(t, tt.wantNext, RefusalNextActions(result))
			assert.Equal(t, 1, fetches)
			assert.Equal(t, tt.wantRetries, retries)
		})
	}
}

// The error HandleCommonErrors returns carries no tag, so an enclosing retry
// loop cannot take it for a refused request.
func TestHandleCommonErrors_ReturnsNoTag(t *testing.T) {
	t.Parallel()
	inner := statusError(http.StatusServiceUnavailable)

	result := HandleCommonErrors(MarkSubmission(inner), "server1", ErrorHandlerCallbacks{})

	assert.Equal(t, inner, result)
	assert.False(t, IsSubmissionError(result))
}

type retryAfterTestError struct {
	statusError
	after time.Duration
}

func (e retryAfterTestError) RetryAfter() time.Duration { return e.after }

func TestHandleCommonErrors_MFA_HonorsRetryAfter(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		after   time.Duration
		wantGap time.Duration
	}{
		{"short", 5 * time.Second, 5 * time.Second},
		{"capped", time.Hour, time.Duration(PollMaxBackoffTick) * time.Second},
		{"none", 0, time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var attempts []time.Time
				result := HandleCommonErrors(MarkSubmission(typedMFARefusal()), "server1", ErrorHandlerCallbacks{
					OnMFARequired: func(string) error { return nil },
					RetryOperation: func() error {
						attempts = append(attempts, time.Now())
						if len(attempts) == 1 {
							return MarkSubmission(retryAfterTestError{statusError(http.StatusTooManyRequests), tc.after})
						}
						return nil
					},
				})

				require.NoError(t, result)
				require.Len(t, attempts, 2)
				assert.Equal(t, tc.wantGap, attempts[1].Sub(attempts[0]))
			})
		})
	}
}

func TestHandleCommonErrors_MFA_SendsNoAttemptPastTheDeadline(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var last time.Time
		var attempts int
		result := HandleCommonErrors(MarkSubmission(typedMFARefusal()), "server1", ErrorHandlerCallbacks{
			OnMFARequired: func(string) error { return nil },
			RetryOperation: func() error {
				attempts++
				last = time.Now()
				if time.Since(start) >= maxRetryDuration-30*time.Second {
					return MarkSubmission(retryAfterTestError{statusError(http.StatusTooManyRequests), time.Minute})
				}
				return MarkSubmission(typedMFARefusal())
			},
		})

		require.ErrorContains(t, result, "MFA authentication timed out")
		assert.Equal(t, maxRetryDuration-30*time.Second, last.Sub(start))
		assert.Equal(t, 150, attempts)
		assert.Equal(t, last, time.Now(), "the wait ends without sitting out a gap nothing follows")
	})
}

func TestWorkSessionHookOnlyResendsSubmissionOnce(t *testing.T) {
	t.Parallel()
	for _, tagged := range []bool{false, true} {
		t.Run(fmt.Sprint(tagged), func(t *testing.T) {
			gate := &codedTestError{code: WorkSessionRequired}
			var err error = gate
			if tagged {
				err = MarkSubmission(err)
			}
			offers, sends := 0, 0
			result := HandleCommonErrors(err, "server", ErrorHandlerCallbacks{
				OnWorkSessionRefused: func(string, error) (bool, error) { offers++; return true, nil },
				RetryOperation:       func() error { sends++; return MarkSubmission(gate) },
			})
			assert.Same(t, gate, result)
			if tagged {
				assert.Equal(t, 1, offers)
				assert.Equal(t, 1, sends)
			} else {
				assert.Zero(t, offers)
				assert.Zero(t, sends)
			}
			assert.False(t, IsSubmissionError(result))
		})
	}
}

func TestWorkSessionHookPreservesDeclineAndFailure(t *testing.T) {
	t.Parallel()
	for _, failure := range []error{nil, errors.New("wait stopped")} {
		t.Run(fmt.Sprint(failure), func(t *testing.T) {
			gate := &codedTestError{code: WorkSessionRequired}
			result := HandleCommonErrors(MarkSubmission(gate), "server", ErrorHandlerCallbacks{
				OnWorkSessionRefused: func(string, error) (bool, error) { return false, failure },
				RetryOperation:       func() error { t.Error("declined offer resent"); return nil },
			})
			if failure != nil {
				assert.Same(t, failure, result)
			} else {
				assert.Same(t, gate, result)
			}
		})
	}
}

func TestWorkSessionHookHandlesUsernameInEitherOrder(t *testing.T) {
	t.Parallel()
	for _, gateFirst := range []bool{false, true} {
		t.Run(fmt.Sprint(gateFirst), func(t *testing.T) {
			gate := MarkSubmission(&codedTestError{code: WorkSessionRequired})
			username := MarkSubmission(&codedTestError{code: UsernameRequired})
			first, second := username, gate
			if gateFirst {
				first, second = gate, username
			}
			offers, prompts, sends := 0, 0, 0
			result := HandleCommonErrors(first, "server", ErrorHandlerCallbacks{
				OnWorkSessionRefused: func(string, error) (bool, error) { offers++; return true, nil },
				OnUsernameRequired:   func() error { prompts++; return nil },
				RetryOperation: func() error {
					sends++
					if sends == 1 {
						return second
					}
					return nil
				},
			})
			require.NoError(t, result)
			assert.Equal(t, 1, offers)
			assert.Equal(t, 1, prompts)
			assert.Equal(t, 2, sends)
		})
	}
}

func TestWorkSessionHookHandlesMFAInEitherOrder(t *testing.T) {
	t.Parallel()
	for _, gateFirst := range []bool{false, true} {
		t.Run(fmt.Sprint(gateFirst), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				gate := MarkSubmission(&codedTestError{code: WorkSessionRequired})
				mfa := MarkSubmission(&codedTestError{code: AuthMFARequired})
				first, second := mfa, gate
				if gateFirst {
					first, second = gate, mfa
				}
				offers, prompts, sends := 0, 0, 0
				result := HandleCommonErrors(first, "server", ErrorHandlerCallbacks{
					OnWorkSessionRefused: func(string, error) (bool, error) { offers++; return true, nil },
					OnMFARequired:        func(string) error { prompts++; return nil },
					RetryOperation: func() error {
						sends++
						if sends == 1 {
							return second
						}
						return nil
					},
				})
				require.NoError(t, result)
				assert.Equal(t, 1, offers)
				assert.Equal(t, 1, prompts)
				assert.Equal(t, 2, sends)
			})
		})
	}
}

func TestWorkSessionHookRestoresMFAAfterSettlingTheGate(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		mfa := MarkSubmission(&codedTestError{code: AuthMFARequired})
		gate := MarkSubmission(&codedTestError{code: WorkSessionRequired})
		results := []error{gate, mfa, nil}
		offers, prompts, sends := 0, 0, 0

		result := HandleCommonErrors(mfa, "server", ErrorHandlerCallbacks{
			OnWorkSessionRefused: func(string, error) (bool, error) { offers++; return true, nil },
			OnMFARequired:        func(string) error { prompts++; return nil },
			RetryOperation: func() error {
				result := results[sends]
				sends++
				return result
			},
		})

		require.NoError(t, result)
		assert.Equal(t, 1, offers)
		assert.Equal(t, 2, prompts)
		assert.Equal(t, 3, sends)
	})
}

func TestWorkSessionHookIsNotOfferedWithoutRetry(t *testing.T) {
	t.Parallel()
	gate := &codedTestError{code: WorkSessionRequired}
	result := HandleCommonErrors(MarkSubmission(gate), "server", ErrorHandlerCallbacks{
		OnWorkSessionRefused: func(string, error) (bool, error) { t.Error("offered with nothing to resend"); return true, nil },
	})
	assert.Same(t, gate, result)
}
