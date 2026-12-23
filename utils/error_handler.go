package utils

import (
	"fmt"
	"net/http"
	"time"
)

const (
	// MFALinkDescription describes a next action whose URL is an MFA step-up link.
	MFALinkDescription = "Ask a person to complete MFA at this link"
	// MFAFreshDescription is the next action for a refusal whose MFA the server already holds as fresh.
	MFAFreshDescription = mfaFreshPrefix + "run the command again"
	mfaFreshPrefix      = "MFA is already complete: "
	mfaWaitMessage      = "Waiting for MFA authentication..."
)

var maxRetryDuration = 3 * time.Minute

var retryInterval = 1 * time.Second

// ErrorHandlerCallbacks defines callback functions for handling different error types.
type ErrorHandlerCallbacks struct {
	OnMFARequired func(serverName string) error

	// MFALink fetches the step-up link without prompting, for an agent to hand a person.
	// An empty link with no error means the server holds this client's MFA as already fresh.
	MFALink func(serverName string) (string, error)

	// MFARecoveryRun names what a person runs with --output table to complete MFA when an agent gets no
	// link; empty names the failed command.
	MFARecoveryRun string

	OnUsernameRequired func() error

	// OnWorkSessionRefused settles a WorkSession gate refusal, at most once. resend runs RetryOperation again;
	// failure replaces the refusal, and neither leaves the refusal as the result.
	OnWorkSessionRefused func(serverName string, err error) (resend bool, failure error)

	// RetryOperation re-runs the failed operation. After an MFA prompt it runs until it stops
	// failing with auth_mfa_required, so its refusal is what tells the wait MFA is not done yet.
	RetryOperation func() error
}

type mfaStepUp struct {
	error
	link string
}

func (e mfaStepUp) Unwrap() error { return e.error }

func (e mfaStepUp) ErrorNextAction() NextAction {
	return NextAction{URL: e.link, Description: MFALinkDescription}
}

// WithMFALink returns err with link as the MFA step-up a person completes. It sends nothing again,
// so it also fits an outcome-unknown err.
func WithMFALink(err error, link string) error {
	if err == nil {
		return nil
	}
	return mfaStepUp{error: err, link: link}
}

// mfaFresh is a refusal whose MFA the server already holds as fresh, so running again is the step.
type mfaFresh struct{ error }

func (e mfaFresh) Unwrap() error { return e.error }

func (e mfaFresh) ErrorNextAction() NextAction {
	return MFAFreshAction(e.error, RetryAfter(e.error))
}

// rerunError names how to run a command again when running it as typed would repeat a step that
// already took effect.
type rerunError struct {
	error
	step string
}

func (e *rerunError) Unwrap() error { return e.error }

// WithRerun returns err naming step as the way to run its command again once MFA is fresh.
func WithRerun(err error, step string) error {
	if err == nil {
		return nil
	}
	return &rerunError{error: err, step: step}
}

// MFAFreshAction is the next action for a refusal whose MFA is already fresh: run again, as err's
// WithRerun step says when it has one, and after wait when it is positive.
func MFAFreshAction(err error, wait time.Duration) NextAction {
	description := MFAFreshDescription
	for cause := range errorChain(err) {
		if rerun, ok := cause.(*rerunError); ok {
			description = mfaFreshPrefix + rerun.step
			break
		}
	}
	if wait > 0 {
		description = fmt.Sprintf("%s after %ds", description, retryAfterSeconds(wait))
	}
	return NextAction{Description: description}
}

// mfaRecoveryRequired carries a local action while preserving the typed refusal.
type mfaRecoveryRequired struct {
	error
	run string
}

func (e mfaRecoveryRequired) Unwrap() error { return e.error }

func (e mfaRecoveryRequired) ErrorHint() string {
	run := e.run
	if run == "" {
		run = "the command"
	}
	return "Ask a person to run " + run + " with --output table and complete MFA in a browser."
}

// HandleCommonErrors settles a tagged submission refusal (MarkSubmission) through callbacks and retries, returning nil on success.
// An untagged or outcome-unknown error is returned without a retry; the returned error carries no tag.
func HandleCommonErrors(err error, serverName string, callbacks ErrorHandlerCallbacks) error {
	if !IsSubmissionError(err) {
		return err
	}
	result := endSubmission(handleSubmissionError(err, serverName, callbacks, nil))
	if Stdio.AgentMode() && !IsOutcomeUnknown(result) && StructuredErrorCode(result) == AuthMFARequired && !HasIssuedRefusalStep(result) {
		return agentMFARecovery(result, serverName, callbacks)
	}
	return result
}

// agentMFARecovery hands an agent's MFA refusal the step-up link beside any server hint. When MFA
// is already fresh it resends the refused request once, or on a 429 or with no retry says to run again.
func agentMFARecovery(err error, serverName string, callbacks ErrorHandlerCallbacks) error {
	if callbacks.MFALink == nil {
		return withoutMFALink(err, callbacks.MFARecoveryRun)
	}
	link, fetchErr := callbacks.MFALink(serverName)
	switch {
	case link != "":
		return WithMFALink(err, link)
	case IsAgentBlocked(fetchErr):
		return fetchErr
	case fetchErr != nil:
		return withoutMFALink(err, callbacks.MFARecoveryRun)
	case HTTPStatusCode(err) == http.StatusTooManyRequests || callbacks.RetryOperation == nil:
		return mfaFresh{err}
	}
	retried := endSubmission(handleSubmissionError(callbacks.RetryOperation(), serverName, callbacks, nil))
	if !IsOutcomeUnknown(retried) && StructuredErrorCode(retried) == AuthMFARequired && !HasIssuedRefusalStep(retried) {
		return withoutMFALink(retried, callbacks.MFARecoveryRun) // fresh by the probe yet refused again: no second resend
	}
	return retried
}

func withoutMFALink(err error, run string) error {
	if RefusalHint(err) != "" {
		return err
	}
	return mfaRecoveryRequired{err, run}
}

func handleSubmissionError(err error, serverName string, callbacks ErrorHandlerCallbacks, restoreMFA func(string) error) error {
	if !IsSubmissionError(err) || IsOutcomeUnknown(err) || HasIssuedRefusalStep(err) || HTTPStatusCode(err) == http.StatusTooManyRequests {
		return err
	}
	if isWorkSessionCode(StructuredErrorCode(err)) {
		if callbacks.OnWorkSessionRefused == nil || callbacks.RetryOperation == nil {
			return err
		}
		resend, failure := callbacks.OnWorkSessionRefused(serverName, err)
		if failure != nil {
			return failure
		}
		if !resend {
			return err
		}
		callbacks.OnWorkSessionRefused = nil
		if callbacks.OnMFARequired == nil {
			callbacks.OnMFARequired = restoreMFA
		}
		return handleSubmissionError(callbacks.RetryOperation(), serverName, callbacks, nil)
	}
	code, _ := ParseErrorResponse(err)

	switch code {
	case AuthMFARequired:
		if Stdio.AgentMode() || callbacks.OnMFARequired == nil {
			return err
		}

		if err := callbacks.OnMFARequired(serverName); IsAgentBlocked(err) {
			return err
		} else if err != nil {
			return NewExitError("MFA authentication failed: %s", err)
		}

		if callbacks.RetryOperation == nil {
			return err
		}
		next := retryUntilMFAAccepted(callbacks.RetryOperation)
		mfa := callbacks.OnMFARequired
		callbacks.OnMFARequired = nil
		return handleSubmissionError(next, serverName, callbacks, mfa)

	case UsernameRequired:
		if callbacks.OnUsernameRequired == nil {
			return err
		}

		if err := callbacks.OnUsernameRequired(); err != nil {
			return err
		}

		if callbacks.RetryOperation != nil {
			callbacks.OnUsernameRequired = nil
			return handleSubmissionError(callbacks.RetryOperation(), serverName, callbacks, restoreMFA)
		}
		return nil

	default:
		return err
	}
}

// retryUntilMFAAccepted re-runs retry once per retryInterval until the server stops refusing it for
// MFA. The step-up link names this client, so the next attempt passes with the same access token
// once MFA completes; no completion probe or token refresh is needed.
//
// Only the retried request's own tagged error (MarkSubmission) can keep the wait going: a typed
// auth_mfa_required, or an unprocessed attempt (IsUnprocessedRequestError) up to
// MaxConsecutivePollFailures in a row, its Retry-After setting the next gap within the poll backoff
// cap; unprocessed attempts are ridden through so a brief outage while the user is in the browser
// does not end the wait. Any other answer ends the wait, an outcome-unknown one included whatever
// its code, as does a gap that would pass the deadline.
func retryUntilMFAAccepted(retry func() error) error {
	spinner := NewSpinner(mfaWaitMessage)
	spinner.Start()
	defer spinner.Stop()

	startTime := time.Now()
	failures := 0
	delay := retryInterval
	for {
		// An attempt that would start past the deadline is never sent: the wait
		// ends instead, without sitting out a gap nothing follows.
		if remaining := maxRetryDuration - time.Since(startTime); delay > remaining {
			return fmt.Errorf("MFA authentication timed out after %v", maxRetryDuration)
		}

		time.Sleep(delay)

		// Any attempt may stream the command's output to stdout, which clearing the spinner's line
		// would erase, so the spinner is off during attempts and returns only after a refusal.
		spinner.Stop()
		err := retry()
		if err == nil {
			CliSuccess("MFA authentication completed")
			return nil
		}
		switch {
		case !IsSubmissionError(err) || IsOutcomeUnknown(err):
			return err
		case HTTPStatusCode(err) != http.StatusTooManyRequests && !HasIssuedRefusalStep(err) && StructuredErrorCode(err) == AuthMFARequired:
			failures = 0
			delay = retryInterval
		case IsUnprocessedRequestError(err):
			failures++
			if failures >= MaxConsecutivePollFailures {
				return err
			}
			delay = max(retryInterval, NextPollBackoff(retryInterval, 0, RetryAfter(err)))
		default:
			return err
		}
		// Off a TTY Start prints a static line rather than animating, and once
		// is enough for a log.
		if spinner.enabled {
			spinner.Start()
		}
	}
}
