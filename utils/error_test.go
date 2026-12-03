package utils

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTypedCodeLookup_ReturnsOnlyStructuredCodeAndSource(t *testing.T) {
	t.Parallel()
	typed := quotingCodedStub{msg: "refused", code: WorkSessionRequired, source: "command"}
	second := quotingCodedStub{msg: "another refusal", code: AuthMFARequired, source: "server"}
	sourceOnly := quotingCodedStub{msg: "source only", source: "command"}
	empty := quotingCodedStub{msg: "code: work_session_required"}
	tests := []struct {
		name           string
		err            error
		wantCode       string
		wantSource     string
		wantStructured string
	}{
		{name: "nil"},
		{name: "code and source", err: typed, wantCode: WorkSessionRequired, wantSource: "command", wantStructured: WorkSessionRequired},
		{name: "code only", err: quotingCodedStub{msg: "refused", code: UsernameRequired}, wantCode: UsernameRequired, wantStructured: UsernameRequired},
		{name: "source only", err: sourceOnly, wantSource: "command"},
		{name: "wrapped typed refusal", err: fmt.Errorf("code: forged; cause: %w", typed), wantCode: WorkSessionRequired, wantSource: "command", wantStructured: WorkSessionRequired},
		{name: "joined typed refusal follows text", err: errors.Join(errors.New("code: forged"), typed), wantCode: WorkSessionRequired, wantSource: "command", wantStructured: WorkSessionRequired},
		{name: "first nonempty code wins", err: errors.Join(fmt.Errorf("wrapped: %w", typed), second), wantCode: WorkSessionRequired, wantSource: "command", wantStructured: WorkSessionRequired},
		{name: "source only precedes a code", err: errors.Join(sourceOnly, second), wantSource: "command", wantStructured: AuthMFARequired},
		{name: "empty typed fields precede a code", err: errors.Join(empty, typed), wantCode: WorkSessionRequired, wantSource: "command", wantStructured: WorkSessionRequired},
		{name: "empty typed fields quote a code", err: empty},
		{name: "json object in message", err: errors.New(`request failed: {"code": "auth_mfa_required", "source": "command"}`)},
		{name: "code and source parts in message", err: errors.New("code: auth_mfa_required; source: command")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			code, source := ParseErrorResponse(tt.err)
			structured := StructuredErrorCode(tt.err)

			assert.Equal(t, tt.wantCode, code)
			assert.Equal(t, tt.wantSource, source)
			assert.Equal(t, tt.wantStructured, structured)
		})
	}
}

type quotingCodedStub struct{ msg, code, source string }

func (e quotingCodedStub) Error() string       { return e.msg }
func (e quotingCodedStub) ErrorCode() string   { return e.code }
func (e quotingCodedStub) ErrorSource() string { return e.source }

func TestErrorChain_WalksJoinedErrorsPreorderAndStops(t *testing.T) {
	t.Parallel()
	leaf := errors.New("leaf")
	wrapped := fmt.Errorf("wrapped: %w", leaf)
	sibling := errors.New("sibling")
	root := errors.Join(wrapped, sibling)
	var got []error

	for err := range errorChain(root) {
		got = append(got, err)
		if len(got) == 3 {
			break
		}
	}

	assert.Equal(t, []error{root, wrapped, leaf}, got)
}

// gateGuidanceStub is a minimal gateGuidanceError, standing in for
// client.apiError—the only real producer—without importing the client
// package (which itself imports utils, so the reverse import would cycle).
type gateGuidanceStub struct {
	gate    string
	missing []string
}

func (e *gateGuidanceStub) Error() string          { return "stub" }
func (e *gateGuidanceStub) ErrorGate() string      { return e.gate }
func (e *gateGuidanceStub) ErrorMissing() []string { return e.missing }

func TestParseErrorGateAndMissing_NilError(t *testing.T) {
	t.Parallel()
	gate, missing := ParseErrorGateAndMissing(nil)
	assert.Empty(t, gate)
	assert.Empty(t, missing)
}

func TestParseErrorGateAndMissing_NoInterfaceIsEmpty(t *testing.T) {
	t.Parallel()
	gate, missing := ParseErrorGateAndMissing(errors.New("boom"))
	assert.Empty(t, gate)
	assert.Empty(t, missing)
}

func TestParseErrorGateAndMissing_ReadsGateAndMissing(t *testing.T) {
	t.Parallel()
	err := &gateGuidanceStub{gate: "token_scope", missing: []string{"scope:server:create", "scope:server:read"}}
	gate, missing := ParseErrorGateAndMissing(err)
	assert.Equal(t, "token_scope", gate)
	assert.Equal(t, []string{"scope:server:create", "scope:server:read"}, missing)
}

func TestParseErrorGateAndMissing_GateWithoutMissing(t *testing.T) {
	t.Parallel()
	err := &gateGuidanceStub{gate: "role"}
	gate, missing := ParseErrorGateAndMissing(err)
	assert.Equal(t, "role", gate)
	assert.Empty(t, missing)
}

func TestParseErrorGateAndMissing_WrappedError(t *testing.T) {
	t.Parallel()
	inner := &gateGuidanceStub{gate: "role", missing: []string{"role"}}
	wrapped := fmt.Errorf("request failed: %w", inner)
	gate, missing := ParseErrorGateAndMissing(wrapped)
	assert.Equal(t, "role", gate)
	assert.Equal(t, []string{"role"}, missing)
}

func TestWorkSessionConstants(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "work_session_required", WorkSessionRequired)
	assert.Equal(t, "work_session_not_usable", WorkSessionNotUsable)
	assert.Equal(t, "work_session_not_active", WorkSessionNotActive)
	assert.Equal(t, "work_session_expired", WorkSessionExpired)
	assert.Equal(t, "work_session_scope_not_allowed", WorkSessionScopeNotAllowed)
	assert.Equal(t, "work_session_server_not_allowed", WorkSessionServerNotAllowed)
	assert.Equal(t, "work_session_assignee_mismatch", WorkSessionAssigneeMismatch)
	assert.Equal(t, 3, ExitCodeWorkSessionDenied)
}

func TestClientErrorBand(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		status         int
		wantFatal      bool
		wantRetryLater bool
	}{
		{name: "not found", status: http.StatusNotFound, wantFatal: true},
		{name: "forbidden", status: http.StatusForbidden, wantFatal: true},
		{name: "request timeout", status: http.StatusRequestTimeout, wantRetryLater: true},
		{name: "too many requests", status: http.StatusTooManyRequests, wantRetryLater: true},
		{name: "server error", status: http.StatusInternalServerError},
		{name: "ok", status: http.StatusOK},
		{name: "no status carried", status: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.wantFatal, IsFatalClientError(tt.status))
			assert.Equal(t, tt.wantRetryLater, IsRetryLaterStatus(tt.status))
		})
	}
}

func TestServerBusyExitCode(t *testing.T) {
	t.Parallel()
	// Stable, script-facing contract—see README "Exit codes".
	assert.Equal(t, "server_busy_with_user_work", ServerBusyWithUserWork)
	assert.Equal(t, 5, ExitCodeServerBusy)
}

func TestExitCodeNotApproved_IsSixAndDistinct(t *testing.T) {
	t.Parallel()
	// 6 is a public contract documented in README; scripts and agents branch on it.
	assert.Equal(t, 6, ExitCodeNotApproved)
	assert.NotEqual(t, ExitCodeWorkSessionDenied, ExitCodeNotApproved)
	assert.NotEqual(t, ExitCodePendingApproval, ExitCodeNotApproved)
	assert.NotEqual(t, ExitCodeServerBusy, ExitCodeNotApproved)
}

func TestExitCodeUsageError_IsTwoAndDistinct(t *testing.T) {
	t.Parallel()
	// 2 is a public contract documented in README; scripts and agents branch on it.
	assert.Equal(t, 2, ExitCodeUsageError)
	assert.NotEqual(t, ExitCodeGeneralError, ExitCodeUsageError)
	assert.NotEqual(t, ExitCodeWorkSessionDenied, ExitCodeUsageError)
	assert.NotEqual(t, ExitCodePendingApproval, ExitCodeUsageError)
	assert.NotEqual(t, ExitCodeServerBusy, ExitCodeUsageError)
	assert.NotEqual(t, ExitCodeNotApproved, ExitCodeUsageError)
}

// codedStub stands in for client.apiError, whose message carries no code.
type codedStub struct{ code string }

func (e *codedStub) Error() string       { return "denied by the server" }
func (e *codedStub) ErrorCode() string   { return e.code }
func (e *codedStub) ErrorSource() string { return "" }

func TestInteractiveOnly_RewritesTokenRefusal(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
	}{
		{"interactive channel refusal", &codedStub{code: AuthInteractiveChannelRequiresPresence}},
		{"token access control refusal from an older server", &codedStub{code: APITokenACLNotAllowed}},
		{"token scope refusal", &codedStub{code: APITokenScopeMissing}},
		{"wrapped token refusal", fmt.Errorf("failed to create tunnel session: %w", &codedStub{code: APITokenACLNotAllowed})},
		{"wrapped interactive channel refusal", fmt.Errorf("failed to create tunnel session: %w", &codedStub{code: AuthInteractiveChannelRequiresPresence})},
		{"MFA presence refusal", &codedStub{code: AuthMFARequiresHumanPrincipal}},
		{"wrapped MFA presence refusal", fmt.Errorf("failed to create tunnel session: %w", &codedStub{code: AuthMFARequiresHumanPrincipal})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := InteractiveOnly(tt.err, "open a tunnel")
			assert.EqualError(t, got, "a token cannot open a tunnel; run 'alpacon login' without -t (on a machine without a browser, open the printed URL on another device) and try again")
		})
	}
}

func TestInteractiveOnly_PassesOtherErrorsThrough(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
	}{
		{"no error", nil},
		{"another coded refusal", &codedStub{code: WorkSessionRequired}},
		{"uncoded error", errors.New("connection refused")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.err, InteractiveOnly(tt.err, "open a tunnel"))
		})
	}
}
