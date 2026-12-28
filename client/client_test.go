package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alpacax/alpacon-cli/config"
	"github.com/alpacax/alpacon-cli/pkg/localsignal"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type rawRoundTripFunc func(*http.Request) (*http.Response, error)

func newTestClient(baseURL string) *AlpaconClient {
	return &AlpaconClient{
		HTTPClient: &http.Client{Transport: &http.Transport{}}, // own transport: httptest's Close() resets DefaultTransport
		BaseURL:    baseURL,
		Token:      "test-token",
	}
}

func TestSendRequest_401SurfacesServerDetail(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"detail": "invalid token"}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.ErrorContains(t, err, "invalid token")
	assert.ErrorContains(t, err, "alpacon login")
}

func TestSendRequest_401WithoutBodyFallsBackToLoginHint(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	assert.ErrorContains(t, err, "authentication failed")
}

func TestSendRequest_401EmptyJSONFallsBackToLoginHint(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.ErrorContains(t, err, "authentication failed")
	assert.NotContains(t, err.Error(), "{}")
}

func TestSendRequest_404ExposesStatusCode(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"detail": "not found"}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.Error(t, err)
	assert.Equal(t, http.StatusNotFound, utils.HTTPStatusCode(err))
}

func TestSendRequest_404EmptyBodyExposesStatusCode(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.Error(t, err)
	assert.Equal(t, http.StatusNotFound, utils.HTTPStatusCode(err))
}

func TestSendRequest_404HTMLBodyExposesStatusCode(t *testing.T) {
	t.Parallel()
	// An old server/proxy without the endpoint may answer 404 with an HTML page;
	// the status must still reach callers so the whoami legacy fallback triggers.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`<html><body>404 Not Found</body></html>`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.Error(t, err)
	assert.Equal(t, http.StatusNotFound, utils.HTTPStatusCode(err))
}

func TestSendRequest_TruncatedBodyKeepsStatusCode(t *testing.T) {
	t.Parallel()
	// A connection cut mid-body through a proxy: the headers already named the
	// status, so a caller can still tell an unreadable answer from a request that
	// never went out.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "64")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"detail":`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.Error(t, err)
	assert.Equal(t, http.StatusOK, utils.HTTPStatusCode(err))
	assert.ErrorIs(t, err, io.ErrUnexpectedEOF)
}

func TestSendRequest_401ExposesStatusCode(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"detail": "invalid token"}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.Error(t, err)
	assert.Equal(t, http.StatusUnauthorized, utils.HTTPStatusCode(err))
}

func TestHTTPStatusCode_NonAPIErrorIsZero(t *testing.T) {
	t.Parallel()
	assert.Equal(t, 0, utils.HTTPStatusCode(errors.New("boom")))
	assert.Equal(t, 0, utils.HTTPStatusCode(nil))
}

func TestSendRequest_429ExposesRetryAfter(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		retryAfter string
		want       time.Duration
	}{
		{name: "delta-seconds", retryAfter: "29", want: 29 * time.Second},
		{name: "padded delta-seconds", retryAfter: " 29 ", want: 29 * time.Second},
		{name: "no header", retryAfter: "", want: 0},
		{name: "zero is no hint", retryAfter: "0", want: 0},
		{name: "past HTTP-date is no hint", retryAfter: "Wed, 21 Oct 2015 07:28:00 GMT", want: 0},
		// Parses fine, but seconds*time.Second would wrap past a Duration's range.
		{name: "too large for a Duration", retryAfter: "99999999999", want: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if tt.retryAfter != "" {
					w.Header().Set("Retry-After", tt.retryAfter)
				}
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"detail": "Request was throttled."}`))
			}))
			defer ts.Close()

			ac := newTestClient(ts.URL)
			_, err := ac.SendGetRequest("/api/test/")
			require.Error(t, err)
			assert.Equal(t, http.StatusTooManyRequests, utils.HTTPStatusCode(err))
			assert.Equal(t, tt.want, utils.RetryAfter(err))
		})
	}
}

// A proxy-level throttle answers with its own HTML, which readJSONResponse rejects
// before the status check ever runs. The hint has to survive that path too.
func TestSendRequest_429WithNonJSONBodyExposesRetryAfter(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Retry-After", "29")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte("<html>rate limited</html>"))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.Error(t, err)
	assert.Equal(t, http.StatusTooManyRequests, utils.HTTPStatusCode(err))
	assert.Equal(t, 29*time.Second, utils.RetryAfter(err))
}

// Upload shares the throttle, so it must tag the hint the same way sendRequest does.
func TestRetryAfter_ErrorWithoutHintIsZero(t *testing.T) {
	t.Parallel()
	assert.Equal(t, time.Duration(0), utils.RetryAfter(errors.New("boom")))
	assert.Equal(t, time.Duration(0), utils.RetryAfter(nil))
}

func TestSendRequest_403SurfacesServerDetail(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"detail": "missing scope: sudo"}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	assert.ErrorContains(t, err, "missing scope: sudo")
}

func TestSendRequest_403PreservesWorkSessionCodeAndSource(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{
			"code": "work_session_required",
			"source": "command",
			"detail": "WorkSession required"
		}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.ErrorContains(t, err, "WorkSession required")

	code, source := utils.ParseErrorResponse(err)
	assert.Equal(t, utils.WorkSessionRequired, code)
	assert.Equal(t, "command", source)
}

func TestSendRequest_403WithoutBodyFallsBackToGenericMessage(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	assert.ErrorContains(t, err, "permission denied")
}

func TestSendRequest_403EmptyDetailFallsBackToGenericMessage(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"detail": ""}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.ErrorContains(t, err, "permission denied")
	assert.NotContains(t, err.Error(), "detail:")
}

func TestSendRequest_403CodeWithoutDetailKeepsCodeSource(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code": "work_session_required", "source": "command"}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	// Detail-less denial: generic message, but code/source must survive for exit-3 routing.
	require.ErrorContains(t, err, "permission denied")
	assert.NotContains(t, err.Error(), "work_session_required")
	code, source := utils.ParseErrorResponse(err)
	assert.Equal(t, utils.WorkSessionRequired, code)
	assert.Equal(t, "command", source)
}

func TestSendRequest_403SudoWithMFAStepUpUnavailableExplainsServerAdmin(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code": "workspace_sudo_with_mfa_step_up_unavailable", "gate": "presence"}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.Error(t, err)
	assert.Equal(t, "this setting cannot be changed on this server because MFA sign-in is not available; a server administrator has to change it", err.Error())
	assert.NotContains(t, err.Error(), "workspace_sudo_with_mfa_step_up_unavailable")
	code, _ := utils.ParseErrorResponse(err)
	assert.Equal(t, "workspace_sudo_with_mfa_step_up_unavailable", code)
}

func TestSendRequest_403ConsoleOnlyCodesNameTheConsole(t *testing.T) {
	t.Parallel()
	tests := []struct{ code, want string }{
		{"workspace_execution_control_console_only", "this change loosens execution control and can only be made from the web console"},
		{"approval_policy_console_only", "approval policies can only be created, changed or deleted from the web console"},
		{"sudo_policy_console_only", "sudo policies are created or widened from the web console only; to request approval to run a command with sudo in a Work Session, use 'alpacon work-session update <ID> --sudo \"<command without sudo>\"'"},
		{"work_session_sudo_bypass_console_only", "this workspace adds session-authorized sudo to a work session from the web console only; open the session in the console and add Sudo there, or use your standing sudo access"},
		{"work_session_session_authorized_sudo_console_only", "this workspace adds session-authorized sudo to a work session from the web console only; open the session in the console and add Sudo there, or use your standing sudo access"},
	}
	for _, tt := range tests {
		t.Run(tt.code, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"code": "` + tt.code + `"}`))
			}))
			defer ts.Close()

			ac := newTestClient(ts.URL)
			_, err := ac.SendPatchRequest("/api/test/", map[string]any{})
			require.Error(t, err)
			assert.Equal(t, tt.want, err.Error())
			code, _ := utils.ParseErrorResponse(err)
			assert.Equal(t, tt.code, code)
		})
	}
}

func TestSendRequest_403SudoVerifyCredentialCannotProveMFAPointsToLogin(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code": "sudo_verify_credential_cannot_prove_mfa", "gate": "presence"}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.Error(t, err)
	assert.Equal(t, "this credential cannot complete sudo MFA—sign in with 'alpacon login' to complete sudo MFA", err.Error())
	assert.NotContains(t, err.Error(), "sudo_verify_credential_cannot_prove_mfa")
	code, _ := utils.ParseErrorResponse(err)
	assert.Equal(t, "sudo_verify_credential_cannot_prove_mfa", code)
}

func TestSendRequest_403InteractiveChannelRefusalPointsToLogin(t *testing.T) {
	t.Parallel()
	// An older server sends this refusal as api_token_acl_not_allowed, whose
	// message points at ACL rules that cannot lift it.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code": "auth_interactive_channel_requires_presence"}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.Error(t, err)
	assert.Equal(t, "a token cannot open an interactive session—sign in with 'alpacon login' without -t (on a machine without a browser, open the printed URL on another device)", err.Error())
	assert.NotContains(t, err.Error(), "alpacon token acl")
	code, _ := utils.ParseErrorResponse(err)
	assert.Equal(t, "auth_interactive_channel_requires_presence", code)
}

func TestSendRequest_403MFAPresenceRefusalPointsToLogin(t *testing.T) {
	t.Parallel()
	// Completing MFA under the token cannot lift this refusal, so the message must
	// not read as the auth_mfa_required step-up prompt.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code": "auth_mfa_requires_human_principal"}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.Error(t, err)
	assert.Equal(t, "this action requires a person to complete MFA, which a token cannot do—sign in with 'alpacon login' without -t (on a machine without a browser, open the printed URL on another device) and run it as yourself; if your workspace added it to its MFA required actions, an admin can remove it there instead", err.Error())
	assert.NotContains(t, err.Error(), "complete MFA to continue")
	code, _ := utils.ParseErrorResponse(err)
	assert.Equal(t, "auth_mfa_requires_human_principal", code)
}

func TestSendRequest_403FieldErrorsRenderMessage(t *testing.T) {
	t.Parallel()
	// A code-only envelope with field_errors and no "detail" must still surface
	// the field error message rather than falling back to the generic floor.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code":"permission_denied","field_errors":{"non_field_errors":[{"code":"permission_denied","message":"You cannot edit this server."}]}}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.ErrorContains(t, err, "You cannot edit this server.")

	code, _ := utils.ParseErrorResponse(err)
	assert.Equal(t, "permission_denied", code)
}

func TestSendRequest_403ACLDeniedExplainsTokenAccessControl(t *testing.T) {
	t.Parallel()
	// An ACL refusal (exec, websh, cp) arrives as a bare {"code": ...} 403. Without a mapping the
	// user reads the generic privileges message and never learns a token rule caused it.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code": "api_token_acl_not_allowed"}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.ErrorContains(t, err, "token access control")
	require.ErrorContains(t, err, "alpacon token acl")
	// The no-raw-code contract: callers read the code via ErrorCode(), not the message.
	assert.NotContains(t, err.Error(), "api_token_acl_not_allowed")
	// A token missing a rule is not a stale session—never suggest re-login.
	assert.NotContains(t, err.Error(), "alpacon login")

	code, _ := utils.ParseErrorResponse(err)
	assert.Equal(t, utils.APITokenACLNotAllowed, code)
}

func TestSendRequest_400ACLDeniedKeepsCodeWithoutAuthStatusMessage(t *testing.T) {
	t.Parallel()
	// A server may still answer an ACL denial with 400, which checkAuthStatus never sees; the code
	// must still survive for callers that route on it.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code": "api_token_acl_not_allowed"}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	code, _ := utils.ParseErrorResponse(err)
	assert.Equal(t, utils.APITokenACLNotAllowed, code)
	// The actionable message is the 403 mapping's job; a 400 must not borrow it,
	// or widening the status condition would go unnoticed.
	assert.NotContains(t, err.Error(), "token access control")
}

func TestSendRequest_CodeOnlyBodyRendersReadableMessage(t *testing.T) {
	t.Parallel()
	// Each code is paired with the status the server actually sends it on.
	tests := []struct {
		name       string
		statusCode int
		code       string
		wantText   string
	}{
		{"api_not_found on 404", http.StatusNotFound, "api_not_found", "not found"},
		{"api_rate_limited on 429", http.StatusTooManyRequests, "api_rate_limited", "too many requests"},
		{"api_not_acceptable on 406", http.StatusNotAcceptable, "api_not_acceptable", "cannot produce a response"},
		{"api_unsupported_media_type on 415", http.StatusUnsupportedMediaType, "api_unsupported_media_type", "content type"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.statusCode)
				_, _ = w.Write([]byte(`{"code": "` + tt.code + `"}`))
			}))
			defer ts.Close()

			ac := newTestClient(ts.URL)
			_, err := ac.SendGetRequest("/api/test/")
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantText)
			assert.NotContains(t, err.Error(), "code: "+tt.code)

			code, _ := utils.ParseErrorResponse(err)
			assert.Equal(t, tt.code, code)
		})
	}
}

func TestParseAPIError_CodeOnlyUnsupportedCommandPattern(t *testing.T) {
	t.Parallel()
	message, code, _, _, _, _, _ := parseAPIErrorPayload([]byte(`{"code":"acl_command_unsupported_syntax"}`), http.StatusBadRequest)
	assert.Equal(t, "This pattern can't be saved because of its shell syntax.", message)
	assert.Equal(t, "acl_command_unsupported_syntax", code)
}

func TestSendRequest_UnknownCodeOnlyBodyNamesTheCodeInAFallback(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code": "some_future_code"}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "request failed")
	assert.Contains(t, err.Error(), "some_future_code")

	code, _ := utils.ParseErrorResponse(err)
	assert.Equal(t, "some_future_code", code)
}

func TestSendRequest_400DetailWinsOverCode(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code": "api_not_found", "detail": "server-provided detail"}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.Error(t, err)
	assert.Equal(t, "server-provided detail", err.Error())
}

func TestSendRequest_FieldErrorsUnaffectedByCodeMapping(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"username": ["This field is required."], "non_field_errors": ["Invalid combination."]}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "username: This field is required.")
	assert.Contains(t, err.Error(), "Invalid combination.")
}

func TestSendRequest_CodeWithFieldErrorsKeepsFieldMessagesVisible(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code": "validation_error", "username": ["This field is required."]}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "username: This field is required.")
	assert.NotContains(t, err.Error(), "validation_error")

	code, _ := utils.ParseErrorResponse(err)
	assert.Equal(t, "validation_error", code)
}

func TestSendRequest_ValidationBodyWithSourceFieldKeepsItsMessage(t *testing.T) {
	t.Parallel()
	// "source" is also a real request field name, so this is field errors, not the envelope.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"source": ["This field is required."], "name": ["This field is required."]}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "source: This field is required.")
	assert.Contains(t, err.Error(), "name: This field is required.")
}

func TestSendRequest_ValidationBodyWithCodeAndSourceFieldKeepsItsMessage(t *testing.T) {
	t.Parallel()
	// "source" is a real request field here too; a "code" alongside it must
	// not make isEnvelopeOnly mistake the field error for the refusal envelope.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code": "validation_error", "source": ["This field is required."]}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "source: This field is required.")
}

func TestSendRequest_RefusalBodyWithGateAndMissingIsEnvelopeOnly(t *testing.T) {
	t.Parallel()
	// gate/missing ride only on refusals; 402 keeps this off checkAuthStatus's 401/403 path.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = w.Write([]byte(`{"code": "x", "gate": "g", "missing": ["a"]}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.Error(t, err)
	assert.Equal(t, "request refused by the g gate (HTTP 402, code: x): missing a", err.Error())
}

func TestSendRequest_RefusalBodyWithMissingButNoGateIsEnvelopeOnly(t *testing.T) {
	t.Parallel()
	// An unknown gate is dropped server-side, so "missing" can arrive alone.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = w.Write([]byte(`{"code": "x", "missing": ["a"]}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.Error(t, err)
	assert.Equal(t, "request refused (HTTP 402, code: x): missing a", err.Error())
}

func TestSendRequest_RefusalBodyWithStringMissingIsEnvelopeOnly(t *testing.T) {
	t.Parallel()
	// "missing" may arrive as a single scope string rather than a list.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"code": "api_rate_limited", "gate": "token_scope", "missing": "scope:server:create"}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.Error(t, err)
	assert.Equal(t, "too many requests—please try again later", err.Error())

	var apiErr interface{ ErrorMissing() []string }
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, []string{"scope:server:create"}, apiErr.ErrorMissing())
}

func TestSendRequest_FieldErrorsRenderSortedMessages(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code": "required", "field_errors": {"username": [{"code": "required", "message": "This field is required."}], "non_field_errors": [{"code": "invalid", "message": "Invalid combination."}], "websh_preferences.scrollback": [{"code":"max_value","message":"Ensure this value is less than or equal to 10000."}]}}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.Error(t, err)
	assert.Equal(t, "Invalid combination.; username: This field is required.; websh_preferences.scrollback: Ensure this value is less than or equal to 10000.", err.Error())

	code, _ := utils.ParseErrorResponse(err)
	assert.Equal(t, "required", code)
}

func TestSendRequest_MalformedFieldErrorsFallBackToCodeOnlyMessage(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code": "required", "field_errors": {"username": ["not an object"], "empty": [{"code": "required", "message": ""}]}}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.Error(t, err)
	assert.Equal(t, "request failed (code: required)", err.Error())
}

func TestSendRequest_DetailWinsOverFieldErrors(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"detail": "Custom message.", "code": "required", "field_errors": {"username": [{"code": "required", "message": "This field is required."}]}}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.Error(t, err)
	assert.Equal(t, "Custom message.", err.Error())
}

func TestSendRequest_StringCodeFieldRendersAsFlatField(t *testing.T) {
	t.Parallel()
	// A legacy/direct view can send a flat field literally named "code".
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code": ["This field is required."]}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.Error(t, err)
	assert.Equal(t, "code: This field is required.", err.Error())
}

func TestSendRequest_401OtherCodedDenialGetsGenericMessage(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"code": "some_other_denial"}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.Error(t, err)
	assert.Equal(t, "request denied by server", err.Error())

	code, _ := utils.ParseErrorResponse(err)
	assert.Equal(t, "some_other_denial", code)
}

func TestSendRequest_401MissingOrFailedAuthCodeShowsLoginAgain(t *testing.T) {
	t.Parallel()
	for _, code := range []string{utils.AuthTokenMissing, utils.AuthAuthenticationFailed} {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"code": "` + code + `"}`))
			}))
			defer ts.Close()

			ac := newTestClient(ts.URL)
			_, err := ac.SendGetRequest("/api/test/")
			require.Error(t, err)
			assert.Equal(t, "authentication failed: please run 'alpacon login' again", err.Error())

			gotCode, _ := utils.ParseErrorResponse(err)
			assert.Equal(t, code, gotCode)
		})
	}
}

func TestSendRequest_401LoginCodeWithDetailKeepsLoginHint(t *testing.T) {
	t.Parallel()
	for _, code := range []string{utils.AuthTokenMissing, utils.AuthAuthenticationFailed, utils.AuthTokenMFAMissing} {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"code": "` + code + `", "detail": "Sign-in rejected."}`))
			}))
			defer ts.Close()

			ac := newTestClient(ts.URL)
			_, err := ac.SendGetRequest("/api/test/")

			require.Error(t, err)
			assert.Equal(t, http.StatusUnauthorized, utils.HTTPStatusCode(err))
			assert.Equal(t, "Sign-in rejected. (run 'alpacon login' again)", err.Error())
			gotCode, _ := utils.ParseErrorResponse(err)
			assert.Equal(t, code, gotCode)
		})
	}
}

// TestSendRequest_401TokenMFAMissingAsksForLoginWithoutRenewal covers a token
// issued without sign-in MFA, which stays refused however often it is renewed.
func TestSendRequest_401TokenMFAMissingAsksForLoginWithoutRenewal(t *testing.T) {
	renewals := stubTokenRenewal(t, "fresh")

	requests := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"code": "auth_token_mfa_missing"}`))
	}))
	defer ts.Close()

	ac := newBearerTestClient(ts.URL, "stale")
	_, err := ac.SendGetRequest("/api/test/")

	require.Error(t, err)
	assert.Equal(t, http.StatusUnauthorized, utils.HTTPStatusCode(err))
	assert.Equal(t, "multi-factor authentication required at sign-in: please run 'alpacon login' again", err.Error())
	assert.Equal(t, 0, *renewals)
	assert.Equal(t, 1, requests)
	code, _ := utils.ParseErrorResponse(err)
	assert.Equal(t, utils.AuthTokenMFAMissing, code)
}

func TestSendRequest_403AuthTokenMissingCodeGetsGenericMessage(t *testing.T) {
	t.Parallel()
	for _, code := range []string{utils.AuthTokenMissing, utils.AuthAuthenticationFailed, utils.AuthTokenMFAMissing} {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"code": "` + code + `"}`))
			}))
			defer ts.Close()

			ac := newTestClient(ts.URL)
			_, err := ac.SendGetRequest("/api/test/")
			require.Error(t, err)
			assert.Equal(t, http.StatusForbidden, utils.HTTPStatusCode(err))
			assert.Equal(t, "permission denied: you do not have the required privileges for this action", err.Error())
			assert.NotContains(t, err.Error(), "alpacon login")

			gotCode, _ := utils.ParseErrorResponse(err)
			assert.Equal(t, code, gotCode)
		})
	}
}

func TestSendRequest_EmptyBodyUnaffectedByCodeMapping(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "empty error response")
}

func TestSendRequest_NonJSONBodyUnaffectedByCodeMapping(t *testing.T) {
	t.Parallel()
	// A non-JSON body on an error status is rejected by its Content-Type before
	// parseAPIErrorPayload ever runs, so the code mapping cannot apply here.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`<html>not json</html>`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "HTTP 400")
	assert.NotContains(t, err.Error(), "code:")
}

func TestSendRequest_401MFARequiredCodeNoReLoginHint(t *testing.T) {
	t.Parallel()
	// Root or a system account needs MFA: the server answers 401 {"code": "auth_mfa_required"} with
	// no detail. The user is authenticated, so no re-login hint; the code must survive for the MFA
	// flow.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"code": "auth_mfa_required", "source": "websh"}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.ErrorContains(t, err, "multi-factor authentication")
	assert.NotContains(t, err.Error(), "authentication failed")
	assert.NotContains(t, err.Error(), "alpacon login")

	code, source := utils.ParseErrorResponse(err)
	assert.Equal(t, utils.AuthMFARequired, code)
	assert.Equal(t, "websh", source)
}

func TestSendRequest_401MFARequiredPrefersServerDetail(t *testing.T) {
	t.Parallel()
	// When the server also provides a human detail, surface it—still without a
	// re-login hint, since a coded 401 is not a stale token.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"code": "auth_mfa_required", "source": "websh", "detail": "MFA required to access root"}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.ErrorContains(t, err, "MFA required to access root")
	assert.NotContains(t, err.Error(), "alpacon login")

	code, _ := utils.ParseErrorResponse(err)
	assert.Equal(t, utils.AuthMFARequired, code)
}

func TestSendRequest_401CodedDenialNotMislabeledAsAuthFailure(t *testing.T) {
	t.Parallel()
	// Any coded 401 without a detail must not become "authentication failed" /
	// re-login; the code is preserved for downstream handling.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"code": "some_policy_denial", "source": "command"}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	assert.NotContains(t, err.Error(), "authentication failed")
	assert.NotContains(t, err.Error(), "alpacon login")

	code, source := utils.ParseErrorResponse(err)
	assert.Equal(t, "some_policy_denial", code)
	assert.Equal(t, "command", source)
}

// The role and token-scope gates answer a refusal with one of these codes and no detail, so
// checkAuthStatus must keep "gate"/"missing" on the error and name the missing scopes in the
// generic message.
func TestSendRequest_403CodedRefusalsPreserveGateAndMissing(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		body        string
		wantCode    string
		wantGate    string
		wantMissing []string
		wantMessage string
	}{
		{
			// The role gate's "missing" names a permission/role, not a scope, so the
			// fallback must not claim a "scope" is missing.
			name:        "role permission required names the single missing value without calling it a scope",
			body:        `{"code": "rbac_permission_required", "gate": "role", "missing": "role"}`,
			wantCode:    "rbac_permission_required",
			wantGate:    "role",
			wantMissing: []string{"role"},
			wantMessage: "permission denied by the role gate (HTTP 403, code: rbac_permission_required): missing role",
		},
		{
			name:        "role object permission required without missing still names the gate",
			body:        `{"code": "rbac_object_permission_required", "gate": "role"}`,
			wantCode:    "rbac_object_permission_required",
			wantGate:    "role",
			wantMissing: nil,
			wantMessage: "permission denied by the role gate (HTTP 403, code: rbac_object_permission_required)",
		},
		{
			name:        "token scope missing joins a list-form missing",
			body:        `{"code": "api_token_scope_missing", "gate": "token_scope", "missing": ["scope:server:create", "scope:server:read"]}`,
			wantCode:    "api_token_scope_missing",
			wantGate:    "token_scope",
			wantMissing: []string{"scope:server:create", "scope:server:read"},
			wantMessage: "permission denied: missing scope scope:server:create, scope:server:read",
		},
		{
			name:        "token scope action unresolved without missing still names the gate",
			body:        `{"code": "api_token_scope_action_unresolved", "gate": "token_scope"}`,
			wantCode:    "api_token_scope_action_unresolved",
			wantGate:    "token_scope",
			wantMissing: nil,
			wantMessage: "permission denied by the token_scope gate (HTTP 403, code: api_token_scope_action_unresolved)",
		},
		{
			// No "gate" at all—an unknown future code with a "missing" this CLI
			// cannot classify—must default to neutral wording, not scope wording.
			name:        "missing without a gate stays neutral",
			body:        `{"code": "some_future_code", "missing": "widget:create"}`,
			wantCode:    "some_future_code",
			wantGate:    "",
			wantMissing: []string{"widget:create"},
			wantMessage: "permission denied: missing widget:create",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer ts.Close()

			ac := newTestClient(ts.URL)
			_, err := ac.SendGetRequest("/api/test/")
			require.Error(t, err)
			assert.Equal(t, tt.wantMessage, err.Error())

			code, _ := utils.ParseErrorResponse(err)
			assert.Equal(t, tt.wantCode, code)

			gate, missing := utils.ParseErrorGateAndMissing(err)
			assert.Equal(t, tt.wantGate, gate)
			assert.Equal(t, tt.wantMissing, missing)
		})
	}
}

// If one of these codes ever carries a "detail", the server's text still wins over the rendered
// "missing".
func TestSendRequest_403DetailStillWinsOverMissing(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code": "api_token_scope_missing", "gate": "token_scope", "missing": "scope:server:create", "detail": "custom detail"}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.ErrorContains(t, err, "custom detail")
	assert.NotContains(t, err.Error(), "missing scope")

	code, _ := utils.ParseErrorResponse(err)
	assert.Equal(t, "api_token_scope_missing", code)
	gate, missing := utils.ParseErrorGateAndMissing(err)
	assert.Equal(t, "token_scope", gate)
	assert.Equal(t, []string{"scope:server:create"}, missing)
}

// A 405/429 never reaches checkAuthStatus, so parseAPIError must keep gate/missing for them.
func TestSendRequest_429KeepsGateAndMissing(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"code": "api_token_scope_missing", "gate": "token_scope", "missing": ["scope:server:create"]}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.Error(t, err)
	assert.Equal(t, http.StatusTooManyRequests, utils.HTTPStatusCode(err))

	gate, missing := utils.ParseErrorGateAndMissing(err)
	assert.Equal(t, "token_scope", gate)
	assert.Equal(t, []string{"scope:server:create"}, missing)
}

func TestLoadCurrentUser_PopulatesFieldsAndCaches(t *testing.T) {
	t.Parallel()
	callCount := 0
	var requestedPath string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount++
		requestedPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(CurrentUserResponse{
			Username:    " alice ",
			IsStaff:     true,
			IsSuperuser: false,
		})
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)

	err := ac.LoadCurrentUser()
	require.NoError(t, err)
	assert.Equal(t, "alice", ac.Username)
	assert.Equal(t, "staff", ac.Privileges)

	// Without the trailing slash the server answers a 301 redirect and the
	// client pays a second round trip.
	assert.Equal(t, "/api/iam/users/-/", requestedPath)

	_ = ac.LoadCurrentUser()
	assert.Equal(t, 1, callCount, "LoadCurrentUser must hit the server exactly once")
}

func TestLoadCurrentUser_SuperuserPrivileges(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(CurrentUserResponse{
			Username:    "bob",
			IsStaff:     true,
			IsSuperuser: true,
		})
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	require.NoError(t, ac.LoadCurrentUser())
	assert.Equal(t, "superuser", ac.Privileges)
}

func TestLoadCurrentUser_GeneralPrivileges(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(CurrentUserResponse{
			Username:    "carol",
			IsStaff:     false,
			IsSuperuser: false,
		})
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	require.NoError(t, ac.LoadCurrentUser())
	assert.Equal(t, "general", ac.Privileges)
}

func TestLoadCurrentUser_401SurfacesServerDetail(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"detail": "invalid token"}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	err := ac.LoadCurrentUser()
	require.ErrorContains(t, err, "invalid token")
	require.ErrorContains(t, err, "alpacon login")
	assert.Empty(t, ac.Username)
	assert.Empty(t, ac.Privileges)
}

func TestLoadCurrentUser_403ReturnsForbiddenError(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	err := ac.LoadCurrentUser()
	require.ErrorContains(t, err, "permission denied")
	assert.Empty(t, ac.Username)
	assert.Empty(t, ac.Privileges)
}

func TestLoadCurrentUser_InvalidJSONReturnsError(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`not valid json`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	err := ac.LoadCurrentUser()
	require.Error(t, err)
	assert.Empty(t, ac.Username)
	assert.Empty(t, ac.Privileges)
}

func TestSendPostRequest_204IsSuccess(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	body, err := ac.SendPostRequest("/api/test/", struct{}{})
	require.NoError(t, err)
	assert.Empty(t, body)
}

func TestSendDeleteRequest_200IsSuccess(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodDelete, r.Method)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	body, err := ac.SendDeleteRequest("/api/test/")
	require.NoError(t, err)
	assert.Equal(t, []byte(`{}`), body)
}

func TestLoadCurrentUser_ErrorIsCachedOnFailure(t *testing.T) {
	t.Parallel()
	callCount := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"detail": "invalid token"}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	err1 := ac.LoadCurrentUser()
	err2 := ac.LoadCurrentUser()

	require.ErrorContains(t, err1, "invalid token")
	require.ErrorContains(t, err2, "invalid token")
	assert.Equal(t, 1, callCount, "LoadCurrentUser must hit the server exactly once even on failure")
}

// newBearerTestClient builds a client authenticated the way an Auth0 login
// leaves it: an access token, no legacy API key.
func newBearerTestClient(baseURL, accessToken string) *AlpaconClient {
	ac := &AlpaconClient{
		HTTPClient: &http.Client{Transport: &http.Transport{}},
		BaseURL:    baseURL,
	}
	ac.SetAccessToken(accessToken)
	return ac
}

// swapTokenRenewal points the refresh seam at renew for the rest of the test.
// The restore lives here so no test can leak a stub into the next one.
func swapTokenRenewal(t *testing.T, renew func(*AlpaconClient) error) {
	t.Helper()
	orig := refreshAccessToken
	t.Cleanup(func() { refreshAccessToken = orig })
	refreshAccessToken = renew
}

// stubTokenRenewal swaps the refresh seam for one that installs newToken and
// counts its runs. The seam runs with refreshMu held, so it installs the token
// through SetAccessToken the way refreshLocked does.
func stubTokenRenewal(t *testing.T, newToken string) *int {
	t.Helper()
	calls := 0
	swapTokenRenewal(t, func(ac *AlpaconClient) error {
		calls++
		ac.SetAccessToken(newToken)
		return nil
	})
	return &calls
}

// staleTokenHandler answers the code-less 401 the server sends once an
// access token expires: the body carries a detail and no code.
func staleTokenHandler(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write([]byte(`{"detail": "Authentication credentials were not provided."}`))
}

// An access token that expires mid-command is deterministic, not transient: a
// wait long enough to outlive it fails every time. A separate invocation
// refreshes at construction and succeeds, so a request in flight must renew too.
func TestSendGetRequest_RenewsAStaleTokenAndRetries(t *testing.T) {
	renewals := stubTokenRenewal(t, "fresh")

	var sent []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent = append(sent, r.Header.Get("Authorization"))
		if len(sent) == 1 {
			staleTokenHandler(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status": "approved"}`))
	}))
	defer ts.Close()

	ac := newBearerTestClient(ts.URL, "stale")
	body, err := ac.SendGetRequest("/api/test/")

	require.NoError(t, err)
	assert.JSONEq(t, `{"status": "approved"}`, string(body))
	assert.Equal(t, 1, *renewals)
	assert.Equal(t, []string{"Bearer stale", "Bearer fresh"}, sent, "the retry must carry the renewed token")
}

func TestSendGetRequestWithContext_NotifiesTheRenewalBeforeTheRetry(t *testing.T) {
	stubTokenRenewal(t, "fresh")
	var sent []string
	var noticedAt int
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent = append(sent, r.Header.Get("Authorization"))
		if len(sent) == 1 {
			staleTokenHandler(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer ts.Close()
	ac := newBearerTestClient(ts.URL, "stale")
	ctx := WithRenewalNotice(context.Background(), func() { noticedAt = len(sent) })

	_, err := ac.SendGetRequestWithContext(ctx, "/api/test/")

	require.NoError(t, err)
	assert.Equal(t, 1, noticedAt, "the notice comes after the rejected send and before the retry")
	assert.Len(t, sent, 2)
}

func TestSendGetRequestWithContext_StopsWaitingOnARenewalPastTheDeadline(t *testing.T) {
	release, finished := make(chan struct{}), make(chan struct{})
	swapTokenRenewal(t, func(*AlpaconClient) error {
		select {
		case <-release:
		case <-time.After(5 * time.Second): // a request that waits on the grant fails the elapsed check, not the run
		}
		close(finished)
		return nil
	})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		staleTokenHandler(w)
	}))
	defer ts.Close()
	ac := newBearerTestClient(ts.URL, "stale")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := ac.SendGetRequestWithContext(ctx, "/api/test/")

	elapsed := time.Since(start)
	close(release)
	<-finished // the renewal goroutine reads the seam, so it ends before the seam is restored

	assert.Less(t, elapsed, 2*time.Second)
	assert.Equal(t, http.StatusUnauthorized, utils.HTTPStatusCode(err))
}

func TestSendGetRequestWithContext_RetriesWithARenewalInsideTheDeadline(t *testing.T) {
	renewals := stubTokenRenewal(t, "fresh")
	var sent []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent = append(sent, r.Header.Get("Authorization"))
		if len(sent) == 1 {
			staleTokenHandler(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status": "approved"}`))
	}))
	defer ts.Close()
	ac := newBearerTestClient(ts.URL, "stale")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	body, err := ac.SendGetRequestWithContext(ctx, "/api/test/")

	require.NoError(t, err)
	assert.JSONEq(t, `{"status": "approved"}`, string(body))
	assert.Equal(t, 1, *renewals)
	assert.Equal(t, []string{"Bearer stale", "Bearer fresh"}, sent)
}

// The server rejects a stale token before handling the request, so the first attempt changed
// nothing—but only a replayed body makes the retry the same request.
func TestSendPostRequest_ReplaysTheBodyAfterRenewal(t *testing.T) {
	stubTokenRenewal(t, "fresh")

	var bodies []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(raw))
		if len(bodies) == 1 {
			staleTokenHandler(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer ts.Close()

	ac := newBearerTestClient(ts.URL, "stale")
	_, err := ac.SendPostRequest("/api/test/", map[string]string{"purpose": "deploy"})

	require.NoError(t, err)
	require.Len(t, bodies, 2)
	assert.JSONEq(t, `{"purpose": "deploy"}`, bodies[1], "the replay must carry the original body")
}

// A coded 401 (MFA required, IP not allowed, token ACL) names what it wants,
// and a new token is not it. Renewing would retry a refusal unchanged.
func TestSendRequest_CodedUnauthorizedIsNotRenewed(t *testing.T) {
	renewals := stubTokenRenewal(t, "fresh")

	requests := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"code": "auth_mfa_required"}`))
	}))
	defer ts.Close()

	ac := newBearerTestClient(ts.URL, "stale")
	_, err := ac.SendGetRequest("/api/test/")

	require.Error(t, err)
	assert.Equal(t, 0, *renewals, "a coded 401 is the server's decision, not a stale credential")
	assert.Equal(t, 1, requests)
	code, _ := utils.ParseErrorResponse(err)
	assert.Equal(t, utils.AuthMFARequired, code, "the code must still reach the MFA handler")
}

// auth_ip_not_allowed is a deliberate refusal; unlike newTestClient's legacy path, a bearer client
// reaches isStaleCredential, so this proves it does not renew there either.
func TestSendRequest_CodedIPNotAllowedIsNotRenewed(t *testing.T) {
	renewals := stubTokenRenewal(t, "fresh")

	requests := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"code": "auth_ip_not_allowed"}`))
	}))
	defer ts.Close()

	ac := newBearerTestClient(ts.URL, "stale")
	_, err := ac.SendGetRequest("/api/test/")

	require.Error(t, err)
	assert.Equal(t, 0, *renewals, "a coded 401 is the server's decision, not a stale credential")
	assert.Equal(t, 1, requests)
}

// TestSendGetRequest_RenewsACodedStaleTokenAndRetries covers auth_token_missing,
// which the server sends on the same 401. A fresh token may clear it just as
// it may the code-less 401.
func TestSendGetRequest_RenewsACodedStaleTokenAndRetries(t *testing.T) {
	renewals := stubTokenRenewal(t, "fresh")

	var sent []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent = append(sent, r.Header.Get("Authorization"))
		if len(sent) == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"code": "auth_token_missing"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status": "approved"}`))
	}))
	defer ts.Close()

	ac := newBearerTestClient(ts.URL, "stale")
	body, err := ac.SendGetRequest("/api/test/")

	require.NoError(t, err)
	assert.JSONEq(t, `{"status": "approved"}`, string(body))
	assert.Equal(t, 1, *renewals)
	assert.Equal(t, []string{"Bearer stale", "Bearer fresh"}, sent, "the retry must carry the renewed token")
}

// TestSendRequest_CodedAuthenticationFailedIsNotRenewed covers a deliberate Auth0
// rejection. A new token will not move it, yet re-login is the user's only remedy.
func TestSendRequest_CodedAuthenticationFailedIsNotRenewed(t *testing.T) {
	renewals := stubTokenRenewal(t, "fresh")

	requests := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"code": "auth_authentication_failed"}`))
	}))
	defer ts.Close()

	ac := newBearerTestClient(ts.URL, "stale")
	_, err := ac.SendGetRequest("/api/test/")

	require.Error(t, err)
	assert.Equal(t, "authentication failed: please run 'alpacon login' again", err.Error())
	assert.Equal(t, 0, *renewals, "an explicit refusal is not a stale credential a new token would move")
	assert.Equal(t, 1, requests)
}

// TestSendRequest_AuthTokenMissingOnLegacyTokenIsNotRenewed pins the renewal to
// renewedRequest's bearer-only check, since isStaleCredential accepts the code.
func TestSendRequest_AuthTokenMissingOnLegacyTokenIsNotRenewed(t *testing.T) {
	renewals := stubTokenRenewal(t, "fresh")

	requests := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"code": "auth_token_missing"}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")

	require.Error(t, err)
	assert.Equal(t, 0, *renewals)
	assert.Equal(t, 1, requests)
}

func TestSendGetRequest_StillCodedAfterRenewalDoesNotLoop(t *testing.T) {
	renewals := stubTokenRenewal(t, "fresh")

	requests := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"code": "auth_token_missing"}`))
	}))
	defer ts.Close()

	ac := newBearerTestClient(ts.URL, "stale")
	_, err := ac.SendGetRequest("/api/test/")

	require.Error(t, err)
	assert.Equal(t, "authentication failed: please run 'alpacon login' again", err.Error())
	assert.Equal(t, 1, *renewals, "one replay only, even though the replay is coded stale too")
	assert.Equal(t, 2, requests)
}

type recordedHop struct{ method, path, token, body string }

// staleAfterRedirectServer answers each path's first request 401 auth_token_missing, except that /api/trigger/
// redirects to /api/status/ with status redirect when it is nonzero; the returned func lists every hop received.
func staleAfterRedirectServer(t *testing.T, redirect int) (*httptest.Server, func() []recordedHop) {
	t.Helper()
	var mu sync.Mutex
	var hops []recordedHop
	hits := map[string]int{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		hops = append(hops, recordedHop{r.Method, r.URL.Path, r.Header.Get("Authorization"), string(body)})
		hits[r.URL.Path]++
		first := hits[r.URL.Path] == 1
		mu.Unlock()
		switch {
		case r.URL.Path == "/api/trigger/" && redirect != 0:
			http.Redirect(w, r, "/api/status/", redirect)
			return
		case first:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"code": "auth_token_missing"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status": "done"}`))
	}))
	t.Cleanup(ts.Close)
	return ts, func() []recordedHop {
		mu.Lock()
		defer mu.Unlock()
		return append([]recordedHop(nil), hops...)
	}
}

// The server may have acted on a trigger it answered with a redirect, so a 401 on the target replays only
// that hop; a 401 on the trigger itself replays the trigger.
func TestSendRequest_RenewalReplaysOnlyTheHopTheServerRejected(t *testing.T) {
	tests := []struct {
		name     string
		redirect int
		want     []recordedHop
	}{
		{
			name:     "see other then a stale status",
			redirect: http.StatusSeeOther,
			want: []recordedHop{
				{http.MethodPost, "/api/trigger/", "Bearer stale", `{"a":1}`},
				{http.MethodGet, "/api/status/", "Bearer stale", ""},
				{http.MethodGet, "/api/status/", "Bearer fresh", ""},
			},
		},
		{
			name:     "temporary redirect then a stale target",
			redirect: http.StatusTemporaryRedirect,
			want: []recordedHop{
				{http.MethodPost, "/api/trigger/", "Bearer stale", `{"a":1}`},
				{http.MethodPost, "/api/status/", "Bearer stale", `{"a":1}`},
				{http.MethodPost, "/api/status/", "Bearer fresh", `{"a":1}`},
			},
		},
		{
			name: "stale trigger",
			want: []recordedHop{
				{http.MethodPost, "/api/trigger/", "Bearer stale", `{"a":1}`},
				{http.MethodPost, "/api/trigger/", "Bearer fresh", `{"a":1}`},
			},
		},
	}
	sends := map[string]func(*AlpaconClient) (int, []byte, error){
		"json": func(ac *AlpaconClient) (int, []byte, error) {
			body, status, err := ac.SendPostRequestWithStatus("/api/trigger/", map[string]int{"a": 1})
			return status, body, err
		},
		"raw": func(ac *AlpaconClient) (int, []byte, error) {
			resp, err := ac.SendRawRequest(http.MethodPost, "/api/trigger/", strings.NewReader(`{"a":1}`), nil)
			if err != nil {
				return 0, nil, err
			}
			return resp.StatusCode, resp.Body, nil
		},
	}
	for _, tt := range tests {
		for kind, send := range sends {
			t.Run(tt.name+" "+kind, func(t *testing.T) {
				renewals := stubTokenRenewal(t, "fresh")
				ts, hops := staleAfterRedirectServer(t, tt.redirect)
				ac := newBearerTestClient(ts.URL, "stale")

				status, body, err := send(ac)

				require.NoError(t, err)
				assert.Equal(t, http.StatusOK, status)
				assert.JSONEq(t, `{"status": "done"}`, string(body))
				assert.Equal(t, 1, *renewals)
				assert.Equal(t, tt.want, hops())
			})
		}
	}
}

// A transport need not fill Response.Request, so the replayed hop must not depend on it.
func TestSendRequest_RenewalReplaysTheRedirectHopWhenTheTransportRecordsNone(t *testing.T) {
	sends := map[string]func(*AlpaconClient) error{
		"json": func(ac *AlpaconClient) error {
			_, err := ac.SendPostRequest("/api/trigger/", map[string]int{"a": 1})
			return err
		},
		"raw": func(ac *AlpaconClient) error {
			_, err := ac.SendRawRequest(http.MethodPost, "/api/trigger/", strings.NewReader(`{"a":1}`), nil)
			return err
		},
	}
	for kind, send := range sends {
		t.Run(kind, func(t *testing.T) {
			renewals := stubTokenRenewal(t, "fresh")
			var hops []recordedHop
			ac := newBearerTestClient("https://workspace.example", "stale")
			ac.HTTPClient.Transport = rawRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				hops = append(hops, recordedHop{method: r.Method, path: r.URL.Path, token: r.Header.Get("Authorization")})
				switch {
				case r.URL.Path == "/api/trigger/":
					resp := rawTestResponse(http.StatusSeeOther, "application/json", `{}`)
					resp.Header.Set("Location", "/api/status/")
					return resp, nil
				case r.Header.Get("Authorization") == "Bearer stale":
					return rawTestResponse(http.StatusUnauthorized, "application/json", `{"code": "auth_token_missing"}`), nil
				}
				return rawTestResponse(http.StatusOK, "application/json", `{"status": "done"}`), nil
			})

			err := send(ac)

			require.NoError(t, err)
			assert.Equal(t, 1, *renewals)
			assert.Equal(t, []recordedHop{
				{method: http.MethodPost, path: "/api/trigger/", token: "Bearer stale"},
				{method: http.MethodGet, path: "/api/status/", token: "Bearer stale"},
				{method: http.MethodGet, path: "/api/status/", token: "Bearer fresh"},
			}, hops)
		})
	}
}

// A service token or a legacy API key has no refresh token behind it, so a
// renewal would spend an Auth0 round trip to fail.
func TestSendRequest_LegacyTokenIsNotRenewed(t *testing.T) {
	renewals := stubTokenRenewal(t, "fresh")

	requests := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		staleTokenHandler(w)
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")

	require.Error(t, err)
	assert.Equal(t, 0, *renewals)
	assert.Equal(t, 1, requests)
}

// The server could not check the credential, so renewing a token it never
// judged would only add an Auth0 round trip to an outage.
func TestSendRequest_AuthVerificationUnavailableExplainsRetryWithoutRenewal(t *testing.T) {
	renewals := stubTokenRenewal(t, "fresh")

	requests := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"code": "auth_verification_unavailable"}`))
	}))
	defer ts.Close()

	ac := newBearerTestClient(ts.URL, "valid")
	_, err := ac.SendGetRequest("/api/test/")

	require.Error(t, err)
	assert.Equal(t, "the server could not verify your credential right now—it was not rejected, so try again in a moment", err.Error())
	assert.Equal(t, http.StatusServiceUnavailable, utils.HTTPStatusCode(err))
	code, _ := utils.ParseErrorResponse(err)
	assert.Equal(t, utils.AuthVerificationUnavailable, code)
	assert.Equal(t, 0, *renewals)
	assert.Equal(t, 1, requests)
}

// A proxy, WAF or mTLS gate can answer 401 before the server sees the request, with a body that is
// not the JSON every server error carries; no new token moves that answer.
func TestSendRequest_GatewayUnauthorizedIsNotRenewed(t *testing.T) {
	tests := []struct {
		name        string
		contentType string
		body        string
	}{
		{name: "html error page", contentType: "text/html", body: "<html><body>401 Authorization Required</body></html>"},
		{name: "plain text", contentType: "text/plain", body: "client certificate required"},
		{name: "no body", contentType: "", body: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			renewals := stubTokenRenewal(t, "fresh")

			requests := 0
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				if tt.contentType != "" {
					w.Header().Set("Content-Type", tt.contentType)
				}
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer ts.Close()

			ac := newBearerTestClient(ts.URL, "stale")
			_, err := ac.SendGetRequest("/api/test/")

			require.Error(t, err)
			assert.Equal(t, 0, *renewals, "a 401 the server did not write is not a stale credential")
			assert.Equal(t, 1, requests, "a gateway refusal must not be replayed")
		})
	}
}

// A renewal this process cannot complete leaves it nothing better to send, so
// the caller reads the server's own rejection rather than the renewal's.
func TestSendRequest_RenewalFailureSurfacesTheOriginal401(t *testing.T) {
	swapTokenRenewal(t, func(*AlpaconClient) error { return errors.New("refresh token rejected") })

	requests := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		staleTokenHandler(w)
	}))
	defer ts.Close()

	ac := newBearerTestClient(ts.URL, "stale")
	_, err := ac.SendGetRequest("/api/test/")

	require.Error(t, err)
	require.ErrorContains(t, err, "Authentication credentials were not provided.")
	assert.Equal(t, 1, requests, "a failed renewal must not replay the request")
}

// A token the server keeps rejecting is not a token this process can fix, so the
// retry happens once—never a loop against a 401 that will not move.
func TestSendRequest_RenewsAtMostOncePerRequest(t *testing.T) {
	renewals := stubTokenRenewal(t, "fresh")

	requests := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		staleTokenHandler(w)
	}))
	defer ts.Close()

	ac := newBearerTestClient(ts.URL, "stale")
	_, err := ac.SendGetRequest("/api/test/")

	require.Error(t, err)
	assert.Equal(t, 1, *renewals)
	assert.Equal(t, 2, requests)
}

// Two requests in flight share one expiry. The second must retry with what the
// first fetched instead of spending a second refresh-token grant on it.
func TestSendRequest_ConcurrentStaleRequestsRenewOnce(t *testing.T) {
	renewals := stubTokenRenewal(t, "fresh")

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer stale" {
			staleTokenHandler(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer ts.Close()

	ac := newBearerTestClient(ts.URL, "stale")

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Go(func() {
			_, errs[i] = ac.SendGetRequest("/api/test/")
		})
	}
	wg.Wait()

	assert.NoError(t, errs[0])
	assert.NoError(t, errs[1])
	assert.Equal(t, 1, *renewals, "the second request must reuse the token the first fetched")
}

// renewalsWaiting counts the goroutines blocked on refreshMu in renewAccessToken. A mutex does not
// report its waiters, so it reads their stacks.
func renewalsWaiting() int {
	buf := make([]byte, 1<<20)
	waiting := 0
	for stack := range strings.SplitSeq(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
		if strings.Contains(stack, "sync.(*Mutex).Lock") && strings.Contains(stack, ".renewAccessToken(") {
			waiting++
		}
	}
	return waiting
}

func TestRenewAccessToken_WaitersShareAFailedGrant(t *testing.T) {
	const waiters = 3
	entered := make(chan struct{}, waiters+2) // room for every grant a broken renewal would run
	release := make(chan struct{})
	swapTokenRenewal(t, func(*AlpaconClient) error {
		entered <- struct{}{}
		<-release
		return errors.New("refresh token rejected")
	})
	ac := newBearerTestClient("https://example.com", "stale")

	results := make(chan bool, waiters+1)
	go func() { results <- ac.renewAccessToken("stale") }()
	<-entered
	for range waiters {
		go func() { results <- ac.renewAccessToken("stale") }()
	}
	require.Eventually(t, func() bool { return renewalsWaiting() == waiters }, 10*time.Second, time.Millisecond)
	close(release)

	for range waiters + 1 {
		assert.False(t, <-results)
	}
	assert.Empty(t, entered, "a request that waited must not run its own grant")

	assert.False(t, ac.renewAccessToken("stale"))
	assert.Len(t, entered, 1, "a request rejected after the failure runs its own grant")
}

// A download bypasses sendRequest to hand the caller an open body, so it needs
// the same renewal rather than reporting a stale token as a download failure.
// A download's 403 is a refusal, not a stale credential: it must reach the
// caller unretried, and carry its status the way every other API error does.
// A streamed upload that is not a file cannot be rewound, so the renewal must
// stop rather than replay a truncated body.
// The refresh-token grant is unbounded network I/O—no HTTP client on that path sets a timeout—so
// it must not hold the lock every request takes to read the token; a background goroutine sharing
// the client (api/event's sudo listener) would otherwise stall the whole session on one slow Auth0
// call.
func TestRenewAccessToken_DoesNotBlockTokenReads(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	swapTokenRenewal(t, func(ac *AlpaconClient) error {
		close(entered)
		<-release
		ac.SetAccessToken("fresh")
		return nil
	})

	ac := newBearerTestClient("https://example.com", "stale")
	renewed := make(chan bool, 1)
	go func() { renewed <- ac.renewAccessToken("stale") }()
	<-entered

	read := make(chan string, 1)
	go func() { read <- ac.AccessToken() }()
	select {
	case token := <-read:
		assert.Equal(t, "stale", token, "a read during the grant sees the token still in force")
	case <-time.After(2 * time.Second):
		t.Fatal("a token read blocked on an in-flight refresh")
	}

	close(release)
	assert.True(t, <-renewed, "the stubbed grant installs a token: %q", "fresh")
}

func TestSendDeleteRequestWithContext_SendsADelete(t *testing.T) {
	t.Parallel()
	var method, path string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ts.Close()
	ac := &AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	_, err := ac.SendDeleteRequestWithContext(t.Context(), "/api/test/1/")

	require.NoError(t, err)
	assert.Equal(t, http.MethodDelete, method)
	assert.Equal(t, "/api/test/1/", path)
}

// The event session close in api/event depends on this: a server that never answers
// must not hold the caller past its deadline.
func TestSendDeleteRequestWithContext_GivesUpAtTheDeadline(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second): // a request sent without the deadline fails the elapsed check, not the run
		}
	}))
	defer ts.Close()
	ac := &AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := ac.SendDeleteRequestWithContext(ctx, "/api/test/1/")

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), 2*time.Second)
}

func TestNewAlpaconAPIClient_RefreshFailureGuidance(t *testing.T) {
	tests := []struct {
		name      string
		tokenCode int
		tokenBody string
		envCode   int
		dropToken bool
		wantLogin bool
		cause     string
	}{
		{name: "Invalid grant requires login", tokenCode: http.StatusBadRequest, tokenBody: `{"error":"invalid_grant"}`, wantLogin: true, cause: "invalid_grant"},
		{name: "Unauthorized client requires login", tokenCode: http.StatusUnauthorized, tokenBody: `{"error":"unauthorized_client"}`, wantLogin: true, cause: "unauthorized_client"},
		{name: "Invalid request requires login", tokenCode: http.StatusBadRequest, tokenBody: `{"error":"invalid_request"}`, wantLogin: true, cause: "invalid_request"},
		{name: "Invalid client requires login", tokenCode: http.StatusUnauthorized, tokenBody: `{"error":"invalid_client"}`, wantLogin: true, cause: "invalid_client"},
		{name: "Access denied requires login", tokenCode: http.StatusForbidden, tokenBody: `{"error":"access_denied"}`, wantLogin: true, cause: "access_denied"},
		{name: "Rate-limited access denied asks to retry", tokenCode: http.StatusForbidden, tokenBody: `{"error":"access_denied","error_description":"Global limit has been reached"}`, cause: "access_denied"},
		{name: "Transport failure asks to retry", dropToken: true},
		{name: "Non-JSON client failure asks to retry", tokenCode: http.StatusBadRequest, tokenBody: `<html>request refused</html>`},
		{name: "Client failure without OAuth code asks to retry", tokenCode: http.StatusBadRequest, tokenBody: `{}`, cause: "400"},
		{name: "Client failure with a token asks to retry", tokenCode: http.StatusBadRequest, tokenBody: `{"access_token":"unexpected-token"}`, cause: "400"},
		{name: "Empty access token asks to retry", tokenCode: http.StatusOK, tokenBody: `{"access_token":"","expires_in":3600}`, cause: "empty access token"},
		{name: "Missing access token asks to retry", tokenCode: http.StatusOK, tokenBody: `{"expires_in":3600}`, cause: "empty access token"},
		{name: "OAuth error with success status asks to retry", tokenCode: http.StatusOK, tokenBody: `{"error":"invalid_grant"}`, cause: "invalid_grant"},
		{name: "Server error asks to retry", tokenCode: http.StatusInternalServerError, tokenBody: `{"error":"server_error"}`, cause: "server_error"},
		{name: "Server denial asks to retry", tokenCode: http.StatusInternalServerError, tokenBody: `{"error":"access_denied"}`, cause: "access_denied"},
		{name: "Server failure without OAuth code asks to retry", tokenCode: http.StatusInternalServerError, tokenBody: `{}`, cause: "500"},
		{name: "Env fetch failure asks to retry", envCode: http.StatusBadGateway, cause: "502"},
		{name: "Description alone does not require login", tokenCode: http.StatusBadRequest, tokenBody: `{"error":"server_error","error_description":"invalid_grant"}`, cause: "invalid_grant"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			mux := http.NewServeMux()
			ts := httptest.NewTLSServer(mux)
			t.Cleanup(ts.Close)
			mux.HandleFunc("/api/auth/env/", func(w http.ResponseWriter, r *http.Request) {
				if tt.envCode != 0 {
					w.WriteHeader(tt.envCode)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"auth0":{"client_id":"cli","domain":"`+strings.TrimPrefix(ts.URL, "https://")+`","schema_name":"my-workspace"}}`)
			})
			mux.HandleFunc("/oauth/token/", func(w http.ResponseWriter, r *http.Request) {
				if tt.dropToken {
					conn, _, err := w.(http.Hijacker).Hijack()
					if assert.NoError(t, err) {
						_ = conn.Close()
					}
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.tokenCode)
				_, _ = io.WriteString(w, tt.tokenBody)
			})
			require.NoError(t, config.CreateConfig(
				ts.URL, "my-workspace", "", "", "stale", "refresh-token", "alpacon.io", 0, true,
			))

			ac, err := NewAlpaconAPIClient()

			require.Error(t, err)
			assert.Nil(t, ac)
			if tt.cause != "" {
				assert.Contains(t, err.Error(), tt.cause)
			}
			if tt.wantLogin {
				assert.Contains(t, err.Error(), "authentication session expired. Please run 'alpacon login' again")
				assert.Equal(t, 1, strings.Count(err.Error(), "alpacon login"))
				assert.NotContains(t, err.Error(), "Please retry")
			} else {
				assert.Contains(t, err.Error(), "could not complete access token refresh. Please retry")
				assert.NotContains(t, err.Error(), "alpacon login")
				assert.NotContains(t, err.Error(), "session expired")
			}
			storedConfig, err := config.LoadConfig()
			require.NoError(t, err)
			assert.Equal(t, "stale", storedConfig.AccessToken)
		})
	}
}

func TestNewAlpaconAPIClient_EmptyRefreshTokenRequiresLoginWithoutARequest(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var mu sync.Mutex
	requests := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		http.Error(w, "unexpected request", http.StatusInternalServerError)
	}))
	t.Cleanup(ts.Close)
	require.NoError(t, config.CreateConfig(
		ts.URL, "my-workspace", "", "", "stale", "", "alpacon.io", 0, false,
	))

	ac, err := NewAlpaconAPIClient()

	require.EqualError(t, err, "authentication session expired. Please run 'alpacon login' again")
	assert.Nil(t, ac)
	mu.Lock()
	defer mu.Unlock()
	assert.Zero(t, requests)
}

func TestNewAlpaconAPIClient_RefusedFallbackRequiresLogin(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var mu sync.Mutex
	var scopes []string
	mux := http.NewServeMux()
	ts := httptest.NewTLSServer(mux)
	t.Cleanup(ts.Close)
	mux.HandleFunc("/api/auth/env/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"auth0":{"client_id":"cli","domain":"`+strings.TrimPrefix(ts.URL, "https://")+`","schema_name":"my-workspace"}}`)
	})
	mux.HandleFunc("/oauth/token/", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Scope string `json:"scope"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); !assert.NoError(t, err) {
			http.Error(w, "invalid token request", http.StatusInternalServerError)
			return
		}
		mu.Lock()
		scopes = append(scopes, request.Scope)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		if strings.Contains(request.Scope, "device:") {
			_, _ = io.WriteString(w, `{"error":"invalid_scope"}`)
			return
		}
		_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
	})
	require.NoError(t, config.CreateConfig(
		ts.URL, "my-workspace", "", "", "stale", "refresh-token", "alpacon.io", 0, true,
	))
	deviceID, err := config.GetOrCreateDeviceID()
	require.NoError(t, err)
	require.NotEmpty(t, deviceID)

	ac, err := NewAlpaconAPIClient()

	require.Error(t, err)
	assert.Nil(t, ac)
	assert.Contains(t, err.Error(), "authentication session expired. Please run 'alpacon login' again")
	assert.Contains(t, err.Error(), "invalid_grant")
	assert.NotContains(t, err.Error(), "invalid_scope")
	assert.NotContains(t, err.Error(), "Please retry")
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{"cli org:my-workspace device:" + deviceID, "cli org:my-workspace"}, scopes)
}

// Everything below cmd/ reads the workspace off the client, so dropping either
// field here leaves every MFA link the process builds naming no workspace.
func TestNewAlpaconAPIClient_PinsWorkspaceIdentityFromConfig(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	require.NoError(t, config.CreateConfig(
		"https://my-workspace.alpacon.io", "my-workspace", "alpat-token",
		"", "", "", "alpacon.io", 0, false,
	))

	ac, err := NewAlpaconAPIClient()

	require.NoError(t, err)
	assert.Equal(t, "https://my-workspace.alpacon.io", ac.BaseURL)
	assert.Equal(t, "my-workspace", ac.WorkspaceName)
}

// A credential the CLI writes for another client (a kubeconfig) reads the
// workspace's TLS choice off the client, so it must survive construction.
func TestNewAlpaconAPIClient_CarriesInsecureFromConfig(t *testing.T) {
	tests := []struct {
		name     string
		insecure bool
	}{
		{name: "verifying", insecure: false},
		{name: "insecure", insecure: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			require.NoError(t, config.CreateConfig(
				"https://my-workspace.alpacon.io", "my-workspace", "alpat-token",
				"", "", "", "alpacon.io", 0, tt.insecure,
			))

			ac, err := NewAlpaconAPIClient()

			require.NoError(t, err)
			assert.Equal(t, tt.insecure, ac.Insecure)
		})
	}
}

// A workspace's URL slug can be renamed while its schema_name stays fixed, so a
// login through the new URL leaves a host label that the server never calls the
// workspace. The client must carry the schema_name, because that is what MFA
// links and the usage lookup name the workspace by.
func TestNewAlpaconAPIClient_MissingConfigIsNotLoggedIn(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	_, err := NewAlpaconAPIClient()

	require.Error(t, err)
	assert.Equal(t, utils.ErrorCodeNotLoggedIn, utils.ClassifyError(err))
	assert.Contains(t, err.Error(), "Please run 'alpacon login'")
}

func TestNewAlpaconAPIClient_PinsSchemaNameWhenSlugWasRenamed(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeConfigJSON(t, home, `{
		"workspace_url": "https://new-slug.us1.alpacon.io",
		"workspace_name": "new-slug",
		"schema_name": "frozen-schema",
		"token": "alpat-token",
		"base_domain": "alpacon.io"
	}`)

	ac, err := NewAlpaconAPIClient()

	require.NoError(t, err)
	assert.Equal(t, "https://new-slug.us1.alpacon.io", ac.BaseURL)
	assert.Equal(t, "frozen-schema", ac.WorkspaceName)
	writeConfigJSON(t, home, `{"workspace_url":"https://other.example","base_domain":"example","token":"alpat-other"}`)
	origin := ac.LocalSignalOrigin()
	assert.Equal(t, "https://new-slug.us1.alpacon.io", origin.WorkspaceURL)
	assert.Equal(t, "alpacon.io", origin.BaseDomain)
	err = ac.withRefusalNextFor(&apiError{code: "session_paused"}, true)
	fields := utils.SignalFields(utils.WithSignalFields(err, localsignal.Fields{Server: "my-server"}))
	require.NotNil(t, fields.Origin)
	assert.Equal(t, origin, *fields.Origin)
}

// A config written before schema_name existed holds only the host label, which
// keeps serving as the identity until the next login refreshes the file.
func TestNewAlpaconAPIClient_LegacyConfigFallsBackToHostLabel(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeConfigJSON(t, home, `{
		"workspace_url": "https://my-workspace.us1.alpacon.io",
		"workspace_name": "my-workspace",
		"token": "alpat-token"
	}`)

	ac, err := NewAlpaconAPIClient()

	require.NoError(t, err)
	assert.Equal(t, "my-workspace", ac.WorkspaceName)
}

func writeConfigJSON(t *testing.T, home, body string) {
	t.Helper()
	dir := filepath.Join(home, config.ConfigFileDir)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, config.ConfigFileName), []byte(body), 0o600))
}

// gorilla sends no User-Agent of its own and copies the header it is handed
// verbatim, so whatever these two build is exactly what reaches the server.
func TestSetWebsocketHeader_CarriesTheUserAgent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		userAgent string
		want      string
	}{
		{
			name:      "the client's own",
			userAgent: "alpacon-cli/9.9.9",
			want:      "alpacon-cli/9.9.9",
		},
		{
			// Every client assembled outside NewAlpaconAPIClient, which is the only
			// place that fills the field in.
			name: "the default when the client carries none",
			want: utils.GetUserAgent(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ac := &AlpaconClient{BaseURL: "https://my-workspace.alpacon.io", UserAgent: tt.userAgent}

			header := ac.SetWebsocketHeader()

			assert.Equal(t, tt.want, header.Get("User-Agent"))
			assert.Equal(t, "https://my-workspace.alpacon.io", header.Get("Origin"))
			assert.Empty(t, header.Get(ClientCapabilitiesHeader), "a plain dial claims no capability")
		})
	}
}

func TestSetWebsocketHeaderWithCapabilities(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		capabilities []string
		want         string
	}{
		{
			name:         "one capability",
			capabilities: []string{CapabilityWebsocketReconnect},
			want:         CapabilityWebsocketReconnect,
		},
		{
			name:         "several are comma-separated",
			capabilities: []string{CapabilityWebsocketReconnect, "some-later-capability"},
			want:         CapabilityWebsocketReconnect + ", some-later-capability",
		},
		{
			// A caller with nothing to advertise must not send an empty header,
			// which a server could read as a claim of no capabilities at all.
			name: "none sends no header",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ac := &AlpaconClient{BaseURL: "https://my-workspace.alpacon.io", UserAgent: "alpacon-cli/9.9.9"}

			header := ac.SetWebsocketHeaderWithCapabilities(tt.capabilities...)

			assert.Equal(t, tt.want, header.Get(ClientCapabilitiesHeader))
			// The capabilities ride alongside what a plain dial already sends.
			assert.Equal(t, "alpacon-cli/9.9.9", header.Get("User-Agent"))
			assert.Equal(t, "https://my-workspace.alpacon.io", header.Get("Origin"))
		})
	}
}

// The token is written on one goroutine while others read it for the Authorization header. Nothing
// is stubbed, so the real grant runs. Serial because t.Setenv panics alongside t.Parallel().
func TestRefreshTokenRacesConcurrentRequests(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	mux := http.NewServeMux()
	ts := httptest.NewTLSServer(mux)
	defer ts.Close()

	mux.HandleFunc("/api/auth/env/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"auth0":{"method":"auth0","client_id":"cli","domain":"` + strings.TrimPrefix(ts.URL, "https://") + `"}}`))
	})
	mux.HandleFunc("/oauth/token/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"fresh","expires_in":3600,"token_type":"Bearer"}`))
	})
	mux.HandleFunc("/api/test/", func(w http.ResponseWriter, r *http.Request) {
		// Without this the torn header only shows up under -race.
		if got := r.Header.Get("Authorization"); got != "Bearer stale" && got != "Bearer fresh" {
			t.Errorf("Authorization header was torn: %q", got)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	})

	require.NoError(t, config.CreateConfig(
		ts.URL, "ws", "", "", "stale", "r1", "alpacon.io", 0, false,
	))

	// A stalled round trip must fail the test, not hang it until the go test deadline.
	httpClient := ts.Client()
	httpClient.Timeout = 10 * time.Second

	ac := &AlpaconClient{HTTPClient: httpClient, BaseURL: ts.URL}
	ac.SetAccessToken("stale")

	const readers, reads, refreshes = 8, 50, 20
	errs := make(chan error, readers*reads+refreshes)

	var wg sync.WaitGroup
	for range readers {
		wg.Go(func() {
			for range reads {
				_, err := ac.SendGetRequest("/api/test/")
				errs <- err
			}
		})
	}
	wg.Go(func() {
		for range refreshes {
			errs <- ac.RefreshToken()
		}
	})
	wg.Wait()
	close(errs)

	// A deadlock surfaces as an unanswered request, not as a race report.
	for err := range errs {
		require.NoError(t, err)
	}
}

// TestPlanLimitMessage covers the 402 classification and message template. It calls
// planLimitMessage directly: an httptest URL is always self-hosted-shaped, so the
// acme.us1.alpacon.io billing link is unreachable through a round trip.
func TestPlanLimitMessage(t *testing.T) {
	t.Parallel()

	const wantServerLimitMessage = "plan limit reached: servers. Remove one you no longer use, or upgrade the plan. " +
		"If this host was registered before, delete the old server entry first, then retry. " +
		"Upgrade: https://alpacon.io/acme/settings/billing. Talk to us: https://www.alpacax.com/alpacon/pricing"

	tests := []struct {
		name         string
		axis         string
		code         string
		gate         string
		retryAfter   time.Duration
		workspaceURL string
		wantOK       bool
		wantMessage  string
	}{
		{
			name:         "full envelope renders the billing link",
			axis:         "server",
			code:         "server_limit_exceeded",
			gate:         "plan",
			workspaceURL: "https://acme.us1.alpacon.io",
			wantOK:       true,
			wantMessage:  wantServerLimitMessage,
		},
		{
			// rule 2: an older server (or an agent talking to one) sends no
			// "gate"/"axis" at all—only the legacy code.
			name:         "gate-less legacy code renders the same message",
			code:         "server_limit_exceeded",
			workspaceURL: "https://acme.us1.alpacon.io",
			wantOK:       true,
			wantMessage:  wantServerLimitMessage,
		},
		{
			name:         "self-hosted host prints words instead of a URL",
			axis:         "server",
			code:         "server_limit_exceeded",
			gate:         "plan",
			workspaceURL: "https://alpacon.mycompany.internal",
			wantOK:       true,
			wantMessage: "plan limit reached: servers. Remove one you no longer use, or upgrade the plan. " +
				"If this host was registered before, delete the old server entry first, then retry. " +
				"Upgrade: Settings → Billing in your Alpacon console. Talk to us: https://www.alpacax.com/alpacon/pricing",
		},
		{
			name:         "monthly axis with Retry-After renders the reset day count",
			axis:         "websh",
			code:         "websh_limit_exceeded",
			gate:         "plan",
			retryAfter:   864000 * time.Second,
			workspaceURL: "https://acme.us1.alpacon.io",
			wantOK:       true,
			wantMessage: "plan limit reached: Websh hours this month. Resets in 10 days. " +
				"Upgrade: https://alpacon.io/acme/settings/billing. Talk to us: https://www.alpacax.com/alpacon/pricing",
		},
		{
			// rule 3: gate "plan" with no axis is a feature lock, not a limit—no
			// axis name in the opening sentence.
			name:         "feature lock has no axis to name",
			code:         "workspace_plan_update_required",
			gate:         "plan",
			workspaceURL: "https://acme.us1.alpacon.io",
			wantOK:       true,
			wantMessage: "This action needs a higher plan. Upgrade: https://alpacon.io/acme/settings/billing. " +
				"Talk to us: https://www.alpacax.com/alpacon/pricing",
		},
		{
			// rule 4: some other gate (here, an RBAC role gate) is not a plan
			// refusal at all—today's generic message stays.
			name:         "an unrelated gate is rule 4, unmatched",
			code:         "rbac_permission_required",
			gate:         "role",
			workspaceURL: "https://acme.us1.alpacon.io",
			wantOK:       false,
		},
		{
			name:         "a gate-less unknown code is rule 4, unmatched",
			code:         "something_else",
			workspaceURL: "https://acme.us1.alpacon.io",
			wantOK:       false,
		},
		{
			// workspace_free_limit_exceeded is deliberately absent from
			// legacyPlanLimitAxis: a gate-less 402 with this code may be a
			// Free-workspace refusal, not a plan limit.
			name:         "workspace axis is excluded from the legacy code map",
			code:         "workspace_free_limit_exceeded",
			workspaceURL: "https://acme.us1.alpacon.io",
			wantOK:       false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			message, ok := planLimitMessage(tt.axis, tt.code, tt.gate, tt.retryAfter, tt.workspaceURL, false)
			assert.Equal(t, tt.wantOK, ok)
			if tt.wantOK {
				assert.Equal(t, tt.wantMessage, message)
			}
		})
	}
}

// TestConsoleLabel mirrors cmd/login.go's TestIsCloudWorkspaceURL cases:
// consoleLabel repeats that function's canonical-form definition (client
// cannot import cmd), so a host it accepts or rejects must match.
func TestConsoleLabel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		workspaceURL string
		wantLabel    string
		wantOK       bool
	}{
		{
			name:         "canonical cloud URL",
			workspaceURL: "https://acme.us1.alpacon.io",
			wantLabel:    "acme",
			wantOK:       true,
		},
		{
			name:         "mixed-case base domain is still canonical",
			workspaceURL: "https://acme.us1.Alpacon.io",
			wantLabel:    "acme",
			wantOK:       true,
		},
		{
			name:         "mixed-case scheme is still canonical",
			workspaceURL: "HTTPS://acme.us1.alpacon.io",
			wantLabel:    "acme",
			wantOK:       true,
		},
		{
			name:         "cloud host without a scheme normalizes to canonical",
			workspaceURL: "acme.us1.alpacon.io",
			wantLabel:    "acme",
			wantOK:       true,
		},
		{
			name:         "self-hosted URL is not cloud",
			workspaceURL: "https://alpacon.example.com",
			wantOK:       false,
		},
		{
			name:         "http cloud-shaped URL is non-canonical",
			workspaceURL: "http://acme.us1.alpacon.io",
			wantOK:       false,
		},
		{
			// A self-hosted endpoint whose hostname merely resembles the cloud
			// pattern (e.g. a proxy or tunnel on a nonstandard port) must not
			// receive an unverified cloud billing link.
			name:         "cloud-shaped URL with a port is non-canonical",
			workspaceURL: "https://acme.us1.alpacon.io:8443",
			wantOK:       false,
		},
		{
			name:         "cloud-shaped URL with a path is non-canonical",
			workspaceURL: "https://acme.us1.alpacon.io/foo",
			wantOK:       false,
		},
		{
			name:         "bare base domain has no workspace label",
			workspaceURL: "https://us1.alpacon.io",
			wantOK:       false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			label, ok := consoleLabel(tt.workspaceURL)
			assert.Equal(t, tt.wantOK, ok)
			if tt.wantOK {
				assert.Equal(t, tt.wantLabel, label)
			}
		})
	}
}

// TestSendRequest_PlanLimitEnvelopeRendersReadableMessage guards against isEnvelopeOnly rejecting
// a 402 body on sight of "axis", which rendered it as "axis: server; gate: plan; next: ...".
func TestSendRequest_PlanLimitEnvelopeRendersReadableMessage(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = w.Write([]byte(`{"code": "server_limit_exceeded", "gate": "plan", "axis": "server", "next": "/api/workspaces/workspaces/abc/entitlements/"}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "axis:")
	assert.NotContains(t, err.Error(), "gate:")
	assert.NotContains(t, err.Error(), "next:")
	assert.Contains(t, err.Error(), "plan limit reached: servers.")
	// ts.URL is never <label>.<region>.alpacon.io, so this exercises the
	// self-hosted words branch through the full round trip.
	assert.Contains(t, err.Error(), "Settings → Billing in your Alpacon console")
	assert.Equal(t, http.StatusPaymentRequired, utils.HTTPStatusCode(err))

	code, _ := utils.ParseErrorResponse(err)
	assert.Equal(t, "server_limit_exceeded", code)
}

func TestSendRequest_PlanLimitGatelessLegacyCodeSameClassification(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = w.Write([]byte(`{"code": "server_limit_exceeded"}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "plan limit reached: servers.")
}

func TestSendRequest_PlanLimitFeatureLockRendersNeedsHigherPlan(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = w.Write([]byte(`{"code": "workspace_plan_update_required", "gate": "plan"}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.Error(t, err)
	assert.Equal(t,
		"This action needs a higher plan. Upgrade: Settings → Billing in your Alpacon console. "+
			"Talk to us: https://www.alpacax.com/alpacon/pricing",
		err.Error())
}

func TestSendRequest_PlanLimitMonthlyAxisRendersResetDays(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "864000")
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = w.Write([]byte(`{"code": "websh_limit_exceeded", "gate": "plan", "axis": "websh"}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Resets in 10 days.")
	// The rewrite must not disturb the Retry-After hint the poll loops read.
	assert.Equal(t, 864000*time.Second, utils.RetryAfter(err))
}

func TestSendRequest_PlanLimitGatelessWorkspaceAxisCodeNotReclassified(t *testing.T) {
	t.Parallel()
	// workspace_free_limit_exceeded is deliberately excluded from the legacy
	// axis map (see TestPlanLimitMessage); a gate-less 402 with this code keeps
	// today's generic rendering rather than being repainted as a plan limit.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = w.Write([]byte(`{"code": "workspace_free_limit_exceeded"}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.Error(t, err)
	assert.Equal(t, "request failed (code: workspace_free_limit_exceeded)", err.Error())
}

// TestSendRequest_NonPlanLimitStatusKeepsAxisAndNextAsFieldErrors guards
// isEnvelopeOnly's statusCode gate: axis is a 402 field and next a refusal one,
// so a validation response carrying same-named fields still renders them.
func TestSendRequest_NonPlanLimitStatusKeepsAxisAndNextAsFieldErrors(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code": "validation_error", "axis": "This field is required.", "next": "Must be a valid choice."}`))
	}))
	defer ts.Close()

	ac := newTestClient(ts.URL)
	_, err := ac.SendGetRequest("/api/test/")
	require.Error(t, err)
	assert.Equal(t, "axis: This field is required.; next: Must be a valid choice.", err.Error())
}

func (f rawRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func rawTestResponse(status int, contentType, body string) *http.Response {
	return &http.Response{Status: http.StatusText(status), StatusCode: status, Proto: "HTTP/1.1", Header: http.Header{"Content-Type": []string{contentType}}, Body: io.NopCloser(bytes.NewBufferString(body))}
}

func TestSendRawRequest_PreservesResponse(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		status int
		ct     string
		body   string
	}{
		{"json success", http.StatusOK, "application/json", `{"ok":true}`},
		{"json refusal", http.StatusNotFound, "application/json", `{"detail":"missing"}`},
		{"html error", http.StatusInternalServerError, "text/html", `<h1>error</h1>`},
		{"csv success", http.StatusOK, "text/csv", "a,b\n1,2\n"},
		{"empty success", http.StatusNoContent, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ac := newTestClient("https://workspace.example")
			ac.HTTPClient.Transport = rawRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				return rawTestResponse(tc.status, tc.ct, tc.body), nil
			})

			resp, err := ac.SendRawRequest(http.MethodGet, "/api/test", nil, nil)

			require.NoError(t, err)
			assert.Equal(t, tc.status, resp.StatusCode)
			assert.Equal(t, tc.ct, resp.Header.Get("Content-Type"))
			assert.Equal(t, tc.body, string(resp.Body))
		})
	}
}

func TestSendRawRequest_RenewsAndReplaysBody(t *testing.T) {
	renewals := stubTokenRenewal(t, "fresh")
	var bodies, tokens []string
	ac := newBearerTestClient("https://workspace.example", "stale")
	ac.HTTPClient.Transport = rawRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(body))
		tokens = append(tokens, r.Header.Get("Authorization"))
		if len(bodies) == 1 {
			return rawTestResponse(http.StatusUnauthorized, "application/json", `{"detail":"expired"}`), nil
		}
		return rawTestResponse(http.StatusCreated, "application/json", `{"ok":true}`), nil
	})

	resp, err := ac.SendRawRequest(http.MethodPost, "/api/test", bytes.NewReader([]byte(`{"a":1}`)), nil)

	require.NoError(t, err)
	assert.Equal(t, http.StatusCreated, resp.StatusCode)
	assert.Equal(t, 1, *renewals)
	assert.Equal(t, []string{`{"a":1}`, `{"a":1}`}, bodies)
	assert.Equal(t, []string{"Bearer stale", "Bearer fresh"}, tokens)
}

func TestValidateRawRequestHeaders_ContentLengthAlwaysRejected(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		method string
		value  string
	}{
		{"matching value", http.MethodPost, "5"},
		{"zero with no body", http.MethodGet, "0"},
		{"post zero", http.MethodPost, "0"},
		{"mismatched value", http.MethodPost, "4"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			header := make(http.Header)
			header.Set("Content-Length", tc.value)

			err := ValidateRawRequestHeaders(tc.method, header)

			require.ErrorContains(t, err, "Content-Length")
		})
	}
}

func TestSendRawRequest_RejectsContentLengthOverride(t *testing.T) {
	t.Parallel()
	requests := 0
	ac := newTestClient("https://workspace.example")
	ac.HTTPClient.Transport = rawRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		return rawTestResponse(http.StatusNoContent, "", ""), nil
	})
	header := make(http.Header)
	header.Set("Content-Length", "5")

	_, err := ac.SendRawRequest(http.MethodPost, "/x", strings.NewReader("hello"), header)

	require.ErrorContains(t, err, "Content-Length")
	assert.Equal(t, 0, requests)
}

func TestSendRawRequest_CodedUnauthorizedDoesNotRenew(t *testing.T) {
	renewals := stubTokenRenewal(t, "fresh")
	requests := 0
	ac := newBearerTestClient("https://workspace.example", "stale")
	ac.HTTPClient.Transport = rawRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		return rawTestResponse(http.StatusUnauthorized, "application/json", `{"code":"auth_mfa_required"}`), nil
	})

	resp, err := ac.SendRawRequest(http.MethodGet, "/api/test", nil, nil)

	require.NoError(t, err)
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.JSONEq(t, `{"code":"auth_mfa_required"}`, string(resp.Body))
	assert.Equal(t, 0, *renewals)
	assert.Equal(t, 1, requests)
}

func TestSendRawRequest_DoesNotFollowRedirectOffWorkspaceHost(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		baseURL      string
		location     string
		wantFollowed bool
	}{
		{name: "redirects straight off-host", location: "https://evil.example/x"},
		{name: "same host scheme downgrade", location: "http://workspace.example/y"},
		{name: "same host port change", baseURL: "https://workspace.example:8443", location: "https://workspace.example:9443/y"},
		{name: "same host uppercase is followed", location: "https://WORKSPACE.example/y", wantFollowed: true},
		{name: "explicit default port is followed", location: "https://workspace.example:443/y", wantFollowed: true},
		{name: "http to https on the same host is followed", baseURL: "http://workspace.example", location: "https://workspace.example/y", wantFollowed: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			baseURL := tc.baseURL
			if baseURL == "" {
				baseURL = "https://workspace.example"
			}
			base, err := url.Parse(baseURL)
			require.NoError(t, err)
			otherRequests := 0
			redirected := false
			ac := newBearerTestClient(baseURL, "secret")
			ac.HTTPClient.Transport = rawRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				offOrigin := !strings.EqualFold(r.URL.Hostname(), base.Hostname())
				if !tc.wantFollowed {
					offOrigin = offOrigin || !strings.EqualFold(r.URL.Host, base.Host) || !strings.EqualFold(r.URL.Scheme, base.Scheme)
				}
				if offOrigin {
					otherRequests++
					return rawTestResponse(http.StatusOK, "text/plain", "external"), nil
				}
				if redirected {
					return rawTestResponse(http.StatusOK, "text/plain", "followed"), nil
				}
				redirected = true
				response := rawTestResponse(http.StatusFound, "text/plain", "redirect")
				response.Header.Set("Location", tc.location)
				return response, nil
			})

			response, err := ac.SendRawRequest(http.MethodGet, "/x", nil, nil)

			require.NoError(t, err)
			assert.Zero(t, otherRequests)
			if tc.wantFollowed {
				assert.Equal(t, http.StatusOK, response.StatusCode)
			} else {
				assert.Equal(t, http.StatusFound, response.StatusCode)
			}
		})
	}
}

func TestSendRawRequest_RedirectLoopKeepsStatus(t *testing.T) {
	t.Parallel()
	ac := newBearerTestClient("https://workspace.example", "secret")
	ac.HTTPClient.Transport = rawRoundTripFunc(func(*http.Request) (*http.Response, error) {
		response := rawTestResponse(http.StatusFound, "text/plain", "redirect")
		response.Header.Set("Location", "/x")
		return response, nil
	})

	_, err := ac.SendRawRequest(http.MethodGet, "/x", nil, nil)

	require.Error(t, err)
	assert.Equal(t, http.StatusFound, utils.HTTPStatusCode(err))
	assert.Equal(t, "http_302", utils.ClassifyError(err))
}

func TestNormalizeRawEndpoint_RestrictsToWorkspacePath(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		path string
		want string
		bad  bool
	}{
		{"relative", "api/v1/x", "/api/v1/x", false},
		{"absolute path", "/api/v1/x?foo=1", "/api/v1/x?foo=1", false},
		{"url", "https://evil.example/x", "", true},
		{"network path", "//evil.example/x", "", true},
		{"scheme path", "http:/x", "", true},
		{"query value with scheme is not a scheme", "/api/hooks?callback=https://example.com/result", "/api/hooks?callback=https://example.com/result", false},
		{"fragment", "/x#frag", "", true},
		{"empty fragment", "/x#", "", true},
		{"fragment after query", "/x?a=1#", "", true},
		{"encoded hash in path", "/x%23frag", "/x%23frag", false},
		{"encoded hash in query value", "/x?a=b%23c", "/x?a=b%23c", false},
		{"raw space in query", "/x?a=1 b", "", true},
		{"bad percent-escape in query", "/x?a=%zz", "", true},
		{"encoded space in query", "/x?a=1%20b", "/x?a=1%20b", false},
		{"plus in query", "/x?a=1+b", "/x?a=1+b", false},
		{"semicolon in query", "/x?a=1;b=2", "/x?a=1;b=2", false},
		{"raw space in path is left for http.NewRequest to encode", "/x y", "/x y", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := NormalizeRawEndpoint(tc.path)

			if tc.bad {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestSendRawRequest_AcceptsCallbackQueryWithSchemeAndKeepsWorkspaceHost(t *testing.T) {
	t.Parallel()
	var gotHost, gotQuery string
	ac := newTestClient("https://workspace.example")
	ac.HTTPClient.Transport = rawRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotHost = r.URL.Host
		gotQuery = r.URL.RawQuery
		return rawTestResponse(http.StatusOK, "application/json", `{}`), nil
	})

	_, err := ac.SendRawRequest(http.MethodGet, "/api/hooks?callback=https://example.com/result", nil, nil)

	require.NoError(t, err)
	assert.Equal(t, "workspace.example", gotHost)
	assert.Equal(t, "callback=https://example.com/result", gotQuery)
}

func TestSendRawRequest_EncodedOrBackslashSlashesDoNotChangeRequestHost(t *testing.T) {
	t.Parallel()
	for _, endpoint := range []string{"/api/x%2F%2Fevil", `/api/x\\evil`, `/api\evil.example/x`} {
		t.Run(endpoint, func(t *testing.T) {
			t.Parallel()
			var gotHost string
			ac := newTestClient("https://workspace.example")
			ac.HTTPClient.Transport = rawRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				gotHost = r.URL.Host
				return rawTestResponse(http.StatusOK, "application/json", `{}`), nil
			})

			_, err := ac.SendRawRequest(http.MethodGet, endpoint, nil, nil)

			require.NoError(t, err)
			assert.Equal(t, "workspace.example", gotHost)
		})
	}
}

func TestSendRawRequest_CustomAuthorizationDoesNotReplayWithManagedToken(t *testing.T) {
	renewals := stubTokenRenewal(t, "fresh-managed")
	var tokens, bodies []string
	ac := newBearerTestClient("https://workspace.example", "managed")
	ac.HTTPClient.Transport = rawRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		tokens = append(tokens, r.Header.Get("Authorization"))
		body, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(body))
		if len(tokens) == 1 {
			return rawTestResponse(http.StatusUnauthorized, "application/json", `{"detail":"expired"}`), nil
		}
		return rawTestResponse(http.StatusOK, "application/json", `{"unexpected":true}`), nil
	})

	response, err := ac.SendRawRequest(http.MethodPost, "/x", bytes.NewReader([]byte(`{"value":1}`)), http.Header{"Authorization": []string{"Bearer custom-token"}})

	require.NoError(t, err)
	assert.Equal(t, http.StatusUnauthorized, response.StatusCode)
	assert.Equal(t, []string{"Bearer custom-token"}, tokens)
	assert.Equal(t, []string{`{"value":1}`}, bodies)
	assert.Equal(t, 0, *renewals)
}

func TestSendRawRequest_RenewalPreservesCustomUserAgent(t *testing.T) {
	stubTokenRenewal(t, "fresh")
	var agents []string
	ac := newBearerTestClient("https://workspace.example", "stale")
	ac.UserAgent = "default-agent"
	ac.HTTPClient.Transport = rawRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		agents = append(agents, r.Header.Get("User-Agent"))
		if len(agents) == 1 {
			return rawTestResponse(http.StatusUnauthorized, "application/json", `{"detail":"expired"}`), nil
		}
		return rawTestResponse(http.StatusOK, "application/json", `{}`), nil
	})

	response, err := ac.SendRawRequest(http.MethodGet, "/x", nil, http.Header{"User-Agent": []string{"custom-agent"}})

	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, response.StatusCode)
	assert.Equal(t, []string{"custom-agent", "custom-agent"}, agents)
}

// The install_pam refusals arrive with no detail, so each message names the
// remedy rather than echoing the code.
func TestSendRequest_PAMInstallCodesExplainTheRemedy(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		status int
		code   string
		want   string
	}{
		{
			name:   "unsupported host",
			status: http.StatusBadRequest,
			code:   utils.ServerPAMInstallUnsupported,
			want:   "alpamon-pam cannot be installed on this server—its operating system or package manager has no alpamon-pam package",
		},
		{
			name:   "sudo with MFA off",
			status: http.StatusBadRequest,
			code:   utils.ServerPAMInstallRequiresSudoWithMFA,
			want:   "alpamon-pam needs sudo with MFA—turn on \"Use sudo with MFA\" in the workspace security settings and try again; a deployment that cannot complete the MFA step-up cannot install it from Alpacon",
		},
		{
			name:   "install already pending",
			status: http.StatusConflict,
			code:   utils.ServerPAMInstallInProgress,
			want:   "an alpamon-pam install is already pending on this server—wait for it to finish",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				_, _ = fmt.Fprintf(w, `{"code":%q}`, tt.code)
			}))
			defer ts.Close()

			_, err := newTestClient(ts.URL).SendPostRequest("/api/servers/servers/my-server-id/actions/", map[string]string{"action": "install_pam"})

			require.Error(t, err)
			assert.Equal(t, tt.want, err.Error())
			code, _ := utils.ParseErrorResponse(err)
			assert.Equal(t, tt.code, code)
			assert.Equal(t, tt.status, utils.HTTPStatusCode(err))
		})
	}
}

// A command-ACL write answered 405 command_acl_moved names where the change is
// made now, and the raw code stays readable for callers.
func TestSendRequest_405CommandACLMovedNamesTheConsole(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = w.Write([]byte(`{"code":"command_acl_moved"}`))
	}))
	defer ts.Close()

	_, err := newTestClient(ts.URL).SendPostRequest("/api/security/command-acl/", map[string]string{"command": "ls"})

	require.Error(t, err)
	assert.Equal(t, "command ACLs are now managed on the command pre-approval ledger, which this CLI cannot change yet—a Command ACL admin issues or revokes the entry under Pre-approved commands on the service token's page in the web console; a personal API token has no command list on the ledger", err.Error())
	code, _ := utils.ParseErrorResponse(err)
	assert.Equal(t, "command_acl_moved", code)
	assert.Equal(t, http.StatusMethodNotAllowed, utils.HTTPStatusCode(err))
}

// The cursor-paginator codes reach a user only after api.FetchCursorPages has spent
// its restarts, so the message has to name the remedy rather than echo the code.
func TestSendRequest_CursorPaginationCodesExplainTheRemedy(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		status int
		code   string
		want   string
	}{
		{
			name:   "expired snapshot",
			status: http.StatusBadRequest,
			code:   utils.APICursorExpired,
			want:   "the search snapshot for this page expired—restart the search from the beginning",
		},
		{
			name:   "refused cursor",
			status: http.StatusBadRequest,
			code:   utils.APIInvalidCursor,
			want:   "the server rejected this page's cursor—restart the search from the beginning",
		},
		{
			name:   "refused search",
			status: http.StatusServiceUnavailable,
			code:   utils.APISearchUnavailable,
			want:   "the search backend can't run this query right now—try again in a moment",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				_, _ = fmt.Fprintf(w, `{"code":%q}`, tt.code)
			}))
			defer ts.Close()

			_, err := newTestClient(ts.URL).SendGetRequest("/api/history/logs/")

			require.Error(t, err)
			assert.Equal(t, tt.want, err.Error())
			code, _ := utils.ParseErrorResponse(err)
			assert.Equal(t, tt.code, code)
			assert.Equal(t, tt.status, utils.HTTPStatusCode(err))
		})
	}
}

func TestSendRequest_403SessionAuthorizedAgentSessionRefusalsNameTheNextStep(t *testing.T) {
	t.Parallel()
	tests := []struct{ code, want string }{
		{utils.SudoPolicyBypassAgentSessionNeedsPresence, "an AI agent session cannot be given session-authorized sudo (--sudo) unless a person is present, which the server infers from a recent sign-in with MFA—run 'alpacon login' again from your own terminal, completing MFA, then retry right away"},
		{"sudo_policy_session_authorized_agent_session_needs_presence", "an AI agent session cannot be given session-authorized sudo (--sudo) unless a person is present, which the server infers from a recent sign-in with MFA—run 'alpacon login' again from your own terminal, completing MFA, then retry right away"},
		{utils.SudoPolicyBypassAgentSessionNeedsApproval, "session-authorized sudo cannot be bound to an AI agent session directly—request it on the work session with 'alpacon work-session update <ID> --sudo \"<command without sudo>\"', and a person approves the change"},
		{"sudo_policy_session_authorized_agent_session_needs_approval", "session-authorized sudo cannot be bound to an AI agent session directly—request it on the work session with 'alpacon work-session update <ID> --sudo \"<command without sudo>\"', and a person approves the change"},
	}
	for _, tt := range tests {
		t.Run(tt.code, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"code": "` + tt.code + `"}`))
			}))
			defer ts.Close()

			ac := newTestClient(ts.URL)
			// Create and update both reach the server through these two verbs.
			for name, send := range map[string]func() error{
				"create": func() error { _, err := ac.SendPostRequest("/api/test/", map[string]any{}); return err },
				"update": func() error { _, err := ac.SendPatchRequest("/api/test/", map[string]any{}); return err },
			} {
				err := send()
				require.Error(t, err, name)
				assert.Equal(t, tt.want, err.Error(), name)
				code, _ := utils.ParseErrorResponse(err)
				assert.Equal(t, tt.code, code, name)
			}
		})
	}
}

func TestAPIErrorFieldsKeepEveryKeyButTheEnvelopeCode(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		body string
		want map[string]any
	}{
		{
			name: "every key but code",
			body: `{"code":"plan_limit","gate":"plan","axis":"servers","next":"/api/x/","missing":["a"],"field_errors":{"n":[{"code":"required"}]}}`,
			want: map[string]any{
				"gate": "plan", "axis": "servers", "next": "/api/x/", "missing": []any{"a"},
				"field_errors": map[string]any{"n": []any{map[string]any{"code": "required"}}},
			},
		},
		{name: "code only", body: `{"code":"x"}`},
		{name: "field error on a code field", body: `{"code":["This field is required."]}`, want: map[string]any{"code": []any{"This field is required."}}},
		{name: "html body", body: `<html>502</html>`},
		{name: "empty body", body: ``},
		{name: "json array", body: `["a"]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := parseAPIError([]byte(tt.body), 400)

			var carrier interface{ ErrorFields() map[string]any }
			require.ErrorAs(t, err, &carrier)
			got := carrier.ErrorFields()
			assert.Equal(t, tt.want, got)
			if got != nil {
				got["mutated"] = true
				assert.NotContains(t, carrier.ErrorFields(), "mutated")
			}
		})
	}
}

func TestCodeOnlyMessage_TargetAccountRefusals(t *testing.T) {
	cases := map[string]string{
		utils.WorkSessionTargetAccountAbsent:       "the account does not exist on at least one target server and will not be created there—drop that server or name a different account with --account",
		utils.WorkSessionTargetAccountNotReachable: "on at least one target server, your roles don't allow you to use that account for this Work Session—ask for a group role on that server, or use --account to specify an account your roles allow you to use",
		utils.TargetAccountOtherPerson:             "that account belongs to another person on at least one target server, and no session may run as it—name your own account or a shared one with --account",
	}
	for code, want := range cases {
		assert.Equal(t, want, codeOnlyMessage(code), code)
	}
	assert.Equal(t, "work_session_target_account_absent", utils.WorkSessionTargetAccountAbsent)
	assert.Equal(t, "work_session_target_account_not_reachable", utils.WorkSessionTargetAccountNotReachable)
	assert.Equal(t, "target_account_other_person", utils.TargetAccountOtherPerson)
	assert.Equal(t, "work_session_account_not_approved", utils.WorkSessionAccountNotApproved)
}

func TestCheckAuthStatusKeepsExtraFields(t *testing.T) {
	t.Parallel()
	err := checkAuthStatus(http.StatusForbidden, []byte(`{"code":"rbac_permission_required","gate":"role"}`))

	var apiErr *apiError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, map[string]any{"gate": "role"}, apiErr.ErrorFields())
}

func TestAPIErrorFieldsIgnoreABodyWithTrailingData(t *testing.T) {
	t.Parallel()
	err := parseAPIError([]byte(`{"code":"x","detail":"d"}<html>`), http.StatusBadGateway)

	var apiErr *apiError
	require.ErrorAs(t, err, &apiErr)
	assert.Nil(t, apiErr.ErrorFields())
}

func TestAPIErrorFieldsKeepLargeIntegersVerbatim(t *testing.T) {
	t.Parallel()
	err := parseAPIError([]byte(`{"code":"x","detail":"d","sequence":9007199254740993}`), http.StatusConflict)

	var apiErr *apiError
	require.ErrorAs(t, err, &apiErr)
	encoded, marshalErr := json.Marshal(apiErr.ErrorFields())

	require.NoError(t, marshalErr)
	assert.JSONEq(t, `{"detail":"d","sequence":9007199254740993}`, string(encoded))
	assert.Contains(t, string(encoded), "9007199254740993")
}

func TestRenewAccessTokenReusesTokenDifferentFromSent(t *testing.T) {
	renewals := stubTokenRenewal(t, "unexpected")
	ac := newBearerTestClient("https://myws.example.com", "already-renewed")
	assert.True(t, ac.renewAccessToken("stale"), "a token different from the rejected request is reusable")
	assert.Equal(t, "already-renewed", ac.AccessToken())
	assert.Zero(t, *renewals)
}

// Serial: sets HOME and reads the pinned login through the production constructor.
func TestRefreshLockedHonorsPinnedLoginAndWorkspace(t *testing.T) {
	for _, tc := range []struct {
		name                                 string
		switchWorkspace, newLogin, newerDisk bool
	}{
		{name: "same login workspace switch", switchWorkspace: true},
		{name: "another login", newLogin: true},
		{name: "newer unexpired disk token", newerDisk: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			grants := 0
			mux := http.NewServeMux()
			ts := httptest.NewTLSServer(mux)
			defer ts.Close()
			mux.HandleFunc("/api/auth/env/", func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, `{"auth0":{"client_id":"cli","domain":"`+strings.TrimPrefix(ts.URL, "https://")+`","schema_name":"first"}}`)
			})
			mux.HandleFunc("/oauth/token/", func(w http.ResponseWriter, r *http.Request) {
				grants++
				_, _ = io.WriteString(w, `{"access_token":"first-renewed","refresh_token":"rotated-refresh","expires_in":3600}`)
			})
			require.NoError(t, config.CreateConfig(ts.URL, "first", "", "", "first-access", "old-refresh", "", 3600, true))
			started, err := config.LoadConfig()
			require.NoError(t, err)
			ac, err := NewAlpaconAPIClient()
			require.NoError(t, err)
			require.NotNil(t, ac.login)
			assert.True(t, ac.login.SameLogin(started), "the constructor pins the login identity")
			ac.HTTPClient = ts.Client()
			if tc.switchWorkspace {
				require.NoError(t, config.SwitchWorkspace(started, "https://second.example.com", "second", false, &config.RenewedToken{AccessToken: "second-access", ExpiresIn: 3600}))
			}
			if tc.newLogin {
				require.NoError(t, config.CreateConfig(ts.URL, "first", "", "", "another-access", "another-refresh", "", 3600, true))
			}
			if tc.newerDisk {
				require.NoError(t, config.SwitchWorkspace(started, ts.URL, "first", true, &config.RenewedToken{AccessToken: "newer-access", ExpiresIn: 3600}))
			}
			err = ac.refreshLocked()
			saved, readErr := config.LoadConfig()
			require.NoError(t, readErr)
			switch {
			case tc.newLogin:
				require.ErrorIs(t, err, config.ErrLoginChanged)
				require.ErrorContains(t, err, "You signed in again in another terminal; run the command again.")
				assert.Equal(t, "another-access", saved.AccessToken)
				assert.Zero(t, grants)
			case tc.newerDisk:
				require.NoError(t, err)
				assert.Equal(t, "newer-access", ac.AccessToken())
				assert.Zero(t, grants)
			default:
				require.NoError(t, err)
				assert.Equal(t, "first-renewed", ac.AccessToken())
				assert.Equal(t, "https://second.example.com", saved.WorkspaceURL)
				assert.Equal(t, "second-access", saved.AccessToken)
				assert.Equal(t, "rotated-refresh", saved.RefreshToken)
				assert.Equal(t, 1, grants)
			}
		})
	}
}

func TestParseAPIError_GenericFieldErrorTakesTheCodesSentence(t *testing.T) {
	t.Parallel()
	const (
		tooLong      = "the file or folder name is too long—a file name may be up to 128 characters, and a folder downloaded as an archive up to 124; rename it and try again"
		otherFolders = "the files are in different folders—transfer files from one folder at a time"
		badAccount   = "the server account or group is not valid on this server, or you may not use it—name one with -u USERNAME or -g GROUPNAME where the command takes them, or use a work session that names an account"
	)
	tests := []struct {
		name     string
		body     string
		wantCode string
		want     string
	}{
		{
			name:     "non field error",
			body:     `{"code":"webftp_name_too_long","field_errors":{"non_field_errors":[{"code":"webftp_name_too_long","message":"Invalid input."}]}}`,
			wantCode: "webftp_name_too_long",
			want:     tooLong,
		},
		{
			name:     "field error drops the field name",
			body:     `{"code":"webftp_invalid_path","field_errors":{"path":[{"code":"webftp_invalid_path","message":"Invalid input."}]}}`,
			wantCode: "webftp_invalid_path",
			want:     otherFolders,
		},
		{
			name:     "same code on two fields prints once",
			body:     `{"code":"server_username_groupname_invalid","field_errors":{"username":[{"code":"server_username_groupname_invalid","message":"Invalid input."}],"groupname":[{"code":"server_username_groupname_invalid","message":"Invalid input."}]}}`,
			wantCode: "server_username_groupname_invalid",
			want:     badAccount,
		},
		{
			name:     "code without field errors",
			body:     `{"code":"webftp_invalid_path"}`,
			wantCode: "webftp_invalid_path",
			want:     otherFolders,
		},
		{
			name:     "other field errors stay beside the sentence",
			body:     `{"code":"webftp_invalid_path","field_errors":{"path":[{"code":"webftp_invalid_path","message":"Invalid input."}],"name":[{"code":"required","message":"This field is required."}]}}`,
			wantCode: "webftp_invalid_path",
			want:     otherFolders + "; name: This field is required.",
		},
		{
			name: "command rules and accounts",
			body: `{"field_errors":{
				"entries.0.command_pattern":[{"code":"invalid","message":"Invalid input.","syntax_hint":"Use one command."}],
				"entries.1.username":[{"code":"server_username_groupname_invalid","message":"Invalid input."}]}}`,
			want: badAccount + "; entries.0.command_pattern: Use one command.",
		},
		{
			name:     "same field keeps the entry with its own message",
			body:     `{"code":"webftp_invalid_path","field_errors":{"path":[{"code":"webftp_invalid_path","message":"Invalid input."},{"code":"invalid","message":"Not a valid path."}]}}`,
			wantCode: "webftp_invalid_path",
			want:     otherFolders + "; path: Not a valid path.",
		},
		{
			name:     "two known codes give two sorted sentences",
			body:     `{"code":"webftp_name_too_long","field_errors":{"non_field_errors":[{"code":"webftp_name_too_long","message":"Invalid input."}],"path":[{"code":"webftp_invalid_path","message":"Invalid input."}]}}`,
			wantCode: "webftp_name_too_long",
			want:     tooLong + "; " + otherFolders,
		},
		{
			name:     "generic detail takes the codes sentence",
			body:     `{"code":"webftp_invalid_path","detail":"Invalid input."}`,
			wantCode: "webftp_invalid_path",
			want:     otherFolders,
		},
		{
			name:     "generic detail keeps the field errors beside it",
			body:     `{"code":"webftp_invalid_path","detail":"Invalid input.","field_errors":{"name":[{"code":"required","message":"This field is required."}]}}`,
			wantCode: "webftp_invalid_path",
			want:     otherFolders + "; name: This field is required.",
		},
		{
			name:     "generic detail and field error of one code print once",
			body:     `{"code":"webftp_invalid_path","detail":"Invalid input.","field_errors":{"path":[{"code":"webftp_invalid_path","message":"Invalid input."}],"non_field_errors":[{"code":"webftp_name_too_long","message":"Invalid input."}]}}`,
			wantCode: "webftp_invalid_path",
			want:     otherFolders + "; " + tooLong,
		},
		{
			name:     "server written detail wins",
			body:     `{"code":"webftp_invalid_path","detail":"Paths must share one folder."}`,
			wantCode: "webftp_invalid_path",
			want:     "Paths must share one folder.",
		},
		{
			name:     "server written message wins",
			body:     `{"code":"webftp_invalid_path","field_errors":{"path":[{"code":"webftp_invalid_path","message":"Paths must share one folder."}]}}`,
			wantCode: "webftp_invalid_path",
			want:     "path: Paths must share one folder.",
		},
		{
			name:     "unknown code keeps the generic message",
			body:     `{"code":"webftp_something_else","field_errors":{"path":[{"code":"webftp_something_else","message":"Invalid input."}]}}`,
			wantCode: "webftp_something_else",
			want:     "path: Invalid input.",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := parseAPIError([]byte(tt.body), http.StatusBadRequest)

			require.Error(t, err)
			assert.Equal(t, tt.want, err.Error())
			assert.Equal(t, tt.wantCode, utils.StructuredErrorCode(err))
		})
	}
}
