package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/alpacax/alpacon-cli/api/auth0"
	"github.com/alpacax/alpacon-cli/config"
	"github.com/alpacax/alpacon-cli/pkg/aiagent"
	"github.com/alpacax/alpacon-cli/pkg/httpclient"
	"github.com/alpacax/alpacon-cli/pkg/localsignal"
	"github.com/alpacax/alpacon-cli/utils"
)

const (
	currentUserURL = "/api/iam/users/-/"

	// bearerPrefix is the scheme setHTTPHeader signs an access token with; the stale-token retry
	// reads it back to learn which token the server rejected.
	bearerPrefix = "Bearer "

	// ClientCapabilitiesHeader carries the optional behaviors a WebSocket
	// connection supports, as a comma-separated list.
	ClientCapabilitiesHeader = "X-Alpacon-Client-Capabilities"

	// CapabilityWebsocketReconnect says the client re-dials a new channel and
	// resumes the session when the connection drops, so closing the connection
	// for a transient reason does not take the session with it.
	CapabilityWebsocketReconnect = "websocket-reconnect"

	// CapabilityIdleWarning says the client handles idle warnings without printing raw frames.
	CapabilityIdleWarning = "idle-warning"

	// CapabilityRefusalFrame says the client reads a refusal sent as a text frame
	// apart from terminal output or tunnel data, so the server may send one.
	CapabilityRefusalFrame = "refusal-frame"

	// serverGateTokenScope is the "gate" of a token-scope refusal, the only gate whose "missing" is
	// a scope string rather than a permission or role.
	serverGateTokenScope = "token_scope"

	// reauthenticateMessage covers a detail-less 401 that is uncoded or coded
	// auth_token_missing/auth_authentication_failed.
	reauthenticateMessage = "authentication failed: please run 'alpacon login' again"

	// signInMFAMessage covers a 401 coded auth_token_mfa_missing: a refresh keeps
	// the token's MFA state, so only a new login, which runs MFA, can lift it.
	signInMFAMessage = "multi-factor authentication required at sign-in: please run 'alpacon login' again"

	// axisServer is the one axis with an extra remedy: a host that hit the server cap may be a
	// re-registration of a deleted entry not yet freed.
	axisServer = "server"

	talkToUsURL             = "https://www.alpacax.com/alpacon/pricing"
	consoleBillingURLFormat = "https://alpacon.io/%s/settings/billing"
	selfHostedBillingWords  = "Settings → Billing in your Alpacon console"

	countCapRemedy           = "Remove one you no longer use, or upgrade the plan."
	serverAxisReregisterHint = "If this host was registered before, delete the old server entry first, then retry."
	featureLockSentence      = "This action needs a higher plan."

	// genericFieldMessage is the message the server sends when it names only a code.
	genericFieldMessage = "Invalid input."
)

// legacyPlanLimitAxis maps a 402's "code" to its axis for a server that predates the "gate"/"axis"
// envelope. It omits workspace_free_limit_exceeded: that gate-less 402 can also be a
// Free-workspace refusal, not a plan limit.
var legacyPlanLimitAxis = map[string]string{
	"server_limit_exceeded":      "server",
	"user_limit_exceeded":        "user",
	"application_limit_exceeded": "application",
	"websh_limit_exceeded":       "websh",
	"webftp_limit_exceeded":      "webftp",
	"websh_share_limit_exceeded": "websh-share",
}

var axisDisplayNames = map[string]string{
	"server":      "servers",
	"user":        "users (pending invitations count)",
	"application": "applications",
	"websh":       "Websh hours this month",
	"webftp":      "WebFTP transfer volume this month",
	"websh-share": "Websh session sharing",
	"workspace":   "Free workspaces",
}

// refreshAccessToken is a test seam so a unit test can drive the stale-token
// retry without real Auth0 I/O.
var refreshAccessToken = (*AlpaconClient).refreshLocked

var commandRulePath = regexp.MustCompile(`^((entries\.[0-9]+\.)?command_pattern|(items\.[0-9]+\.)?command)$`)

type apiError struct {
	origin  localsignal.ConsoleOrigin
	message string
	code    string
	source  string
	// gate and missing are the optional fields a coded 402/403/405/429 sends beside "code": which
	// gate refused and what it was missing, since these refusals carry no "detail". missing is a
	// slice whether the server sent one scope string or a list.
	gate    string
	missing []string
	// axis is the 402 plan-limit field; next is the path a refusal says its state
	// can be read at.
	axis string
	next string
	// nextUnderAPIToken records that the refused request carried an API token.
	nextUnderAPIToken bool
	// hint is the server's sanitized next-step sentence a coded 402/403/405/429 may carry; when it
	// is set, the message only identifies the refusal.
	hint string
	// retryAfter is the parsed Retry-After delay, stored by withRetryAfter so planLimitMessage can
	// say "resets in N days" without re-parsing the header.
	retryAfter time.Duration
	statusCode int
	// apiPayload records that the body was a JSON object, as every server error is. Only the
	// negative holds—anything in front of the server can emit JSON too—so the stale-token retry
	// uses it to drop gateway refusals, and nothing may read it as proof of who wrote the body.
	apiPayload bool
	body       []byte
	outcome    utils.RefusalOutcome
	// Absolute-URL requests carry external service fields through the JSON envelope.
	preserveRefusalFields bool
}

// retryAfterError carries the server's Retry-After hint so a retrying caller
// (the exec/websh poll loop) waits as long as it asked instead of guessing.
type retryAfterError struct {
	err        error
	retryAfter time.Duration
}

func (e *retryAfterError) Error() string             { return e.err.Error() }
func (e *retryAfterError) Unwrap() error             { return e.err }
func (e *retryAfterError) RetryAfter() time.Duration { return e.retryAfter }

func NewAlpaconAPIClient() (*AlpaconClient, error) {
	validConfig, err := config.LoadConfig()
	if err != nil {
		return nil, fmt.Errorf("configuration file not found or invalid: %w. Please run 'alpacon login' to configure your connection", err)
	}

	httpClient := httpclient.New(validConfig.Insecure)

	client := &AlpaconClient{
		HTTPClient:    httpClient,
		login:         &validConfig,
		BaseURL:       validConfig.WorkspaceURL,
		WorkspaceName: validConfig.WorkspaceIdentity(),
		BaseDomain:    validConfig.BaseDomain,
		Token:         validConfig.Token,
		UserAgent:     utils.GetUserAgent(),
		Insecure:      validConfig.Insecure,
	}
	client.SetAccessToken(validConfig.AccessToken)

	if isAccessTokenExpired(validConfig) {
		if validConfig.RefreshToken == "" {
			return nil, fmt.Errorf("authentication session expired. Please run 'alpacon login' again")
		}
		spinner := utils.NewSpinner("Refreshing access token...")
		spinner.Start()
		tokenRes, err := auth0.RefreshAccessToken(validConfig.WorkspaceURL, httpClient, validConfig)
		spinner.Stop()
		if err != nil {
			if auth0.IsRefreshTokenRejected(err) {
				return nil, fmt.Errorf("authentication session expired. Please run 'alpacon login' again: %w", err)
			}
			return nil, fmt.Errorf("could not complete access token refresh. Please retry: %w", err)
		}

		client.SetAccessToken(tokenRes.AccessToken)
	}

	return client, nil
}

// UsesAPIToken reports whether requests carry an API token rather than a login's access token.
func (ac *AlpaconClient) UsesAPIToken() bool {
	return ac.AccessToken() == "" && ac.Token != ""
}

func (ac *AlpaconClient) LoadCurrentUser() error {
	ac.loadOnce.Do(func() {
		body, err := ac.SendGetRequest(currentUserURL)
		if err != nil {
			ac.loadErr = err
			return
		}
		var resp CurrentUserResponse
		if err := json.Unmarshal(body, &resp); err != nil {
			ac.loadErr = err
			return
		}
		ac.Privileges = getUserPrivileges(resp.IsStaff, resp.IsSuperuser)
		ac.Username = strings.TrimSpace(resp.Username)
	})
	return ac.loadErr
}

func getUserPrivileges(isStaff, isSuperuser bool) string {
	if isSuperuser {
		return "superuser"
	}
	if isStaff {
		return "staff"
	}
	return "general"
}

// checkAuthStatus turns a 401/403 into an error, preferring the server-provided reason; see
// authStatusMessage for when it suggests re-login. The error code is always kept on the returned
// error so the MFA flow and the WorkSession gate can route on it.
func checkAuthStatus(statusCode int, body []byte) error {
	if statusCode != http.StatusUnauthorized && statusCode != http.StatusForbidden {
		return nil
	}
	detail, code, source, gate, missing, hasDetail := parseAuthStatusErrorPayload(body, statusCode)
	hint := utils.ParseRefusalHint(body, statusCode)
	return &apiError{
		message:    authStatusMessage(statusCode, code, detail, hasDetail, gate, missing, hint != ""),
		code:       code,
		source:     source,
		gate:       gate,
		missing:    missing,
		next:       utils.ParseRefusalNext(body, statusCode),
		hint:       hint,
		apiPayload: isJSONObject(body),
		body:       body,
	}
}

// isJSONObject reports whether body is a JSON object. The server renders
// every error as one, so anything else on a 401—an HTML page, a bare string,
// nothing at all—came from a proxy, a WAF or an mTLS gate ahead of it. Only
// that direction holds: a JSON object clears the test whoever wrote it.
func isJSONObject(body []byte) bool {
	var parsed map[string]any
	return json.Unmarshal(body, &parsed) == nil && parsed != nil
}

// authStatusMessage renders the user-facing message for a 401/403. It prefers
// the server's human detail; absent that, a known structured code maps to a
// clear message. Re-login is suggested only for a code-less 401 or one coded
// auth_token_missing/auth_authentication_failed/auth_token_mfa_missing—a user
// who merely needs step-up MFA, or who hit a policy denial, must not be told
// to log in again.
//
// serverHint says the response carried the server's own guidance, which the
// error output prints under this message: the per-code sentence would say the
// same thing a second time, so the message then only identifies the refusal.
func authStatusMessage(statusCode int, code, detail string, hasDetail bool, gate string, missing []string, serverHint bool) string {
	if hasDetail {
		if statusCode == http.StatusUnauthorized {
			switch code {
			case "":
				return fmt.Sprintf("%s (run 'alpacon login' if your session has expired)", detail)
			case utils.AuthTokenMissing, utils.AuthAuthenticationFailed, utils.AuthTokenMFAMissing:
				return fmt.Sprintf("%s (run 'alpacon login' again)", detail)
			}
		}
		return detail
	}
	if !serverHint {
		if msg, ok := authStatusCodeMessage(statusCode, code); ok {
			return msg
		}
	}
	if statusCode == http.StatusUnauthorized {
		if code == "" {
			return reauthenticateMessage
		}
		// A coded 401 is a deliberate server decision, not a stale token, so no re-login hint. The
		// raw code stays out of the message (callers read it via ErrorCode()), as
		// TestSendRequest_403CodeWithoutDetailKeepsCodeSource pins.
		return "request denied by server"
	}
	if gate == serverGateTokenScope && len(missing) > 0 {
		return fmt.Sprintf("permission denied: missing scope %s", strings.Join(missing, ", "))
	}
	if gate != "" || isCommandTokenACLCode(code) {
		return refusalMessage(statusCode, code, gate, missing)
	}
	if len(missing) > 0 {
		return fmt.Sprintf("permission denied: missing %s", strings.Join(missing, ", "))
	}
	if serverHint {
		return refusalMessage(statusCode, code, "", nil)
	}
	return "permission denied: you do not have the required privileges for this action"
}

func isCommandTokenACLCode(code string) bool {
	switch code {
	case utils.APITokenServerACLNotAllowed, utils.APITokenDependencyACLNotAllowed, utils.APITokenUpstreamCommandACLNotAllowed:
		return true
	}
	return false
}

// refusalMessage is the one line for a refusal the CLI has no sentence for:
// status, code, gate and missing, never a bare code or a field dump.
func refusalMessage(statusCode int, code, gate string, missing []string) string {
	label := "request refused"
	if statusCode == http.StatusForbidden {
		label = "permission denied"
	}
	if gate != "" {
		label += " by the " + utils.SanitizeTerminalText(gate) + " gate"
	}
	status := fmt.Sprintf("HTTP %d", statusCode)
	if code != "" {
		status += ", code: " + utils.SanitizeTerminalText(code)
	}
	label += " (" + status + ")"
	if len(missing) == 0 {
		return label
	}
	cleaned := make([]string, len(missing))
	for i, m := range missing {
		cleaned[i] = utils.SanitizeTerminalText(m)
	}
	return label + ": missing " + strings.Join(cleaned, ", ")
}

// authStatusCodeMessage maps structured server codes that arrive on a 401/403
// without a human detail to a clear, actionable message. The login hints for
// auth_token_missing/auth_authentication_failed/auth_token_mfa_missing are
// 401-only; a 403 carrying any of them falls through to the generic
// permission-denied floor.
func authStatusCodeMessage(statusCode int, code string) (string, bool) {
	switch code {
	case utils.AuthMFARequired:
		return "multi-factor authentication required—complete MFA to continue", true
	case utils.APITokenACLNotAllowed:
		return "denied by token access control—this token may not perform that action; review its rules with 'alpacon token acl'", true
	case utils.AuthInteractiveChannelRequiresPresence:
		return "a token cannot open an interactive session—sign in with " + utils.LoginWithoutTokenHint, true
	case utils.AuthMFARequiresHumanPrincipal:
		return "this action requires a person to complete MFA, which a token cannot do—sign in with " + utils.LoginWithoutTokenHint + " and run it as yourself; if your workspace added it to its MFA required actions, an admin can remove it there instead", true
	case utils.WorkspaceSudoWithMFAStepUpUnavailable:
		return "this setting cannot be changed on this server because MFA sign-in is not available; a server administrator has to change it", true
	case utils.WorkspaceExecutionControlConsoleOnly:
		return "this change loosens execution control and can only be made from the web console", true
	case utils.ApprovalPolicyConsoleOnly:
		return "approval policies can only be created, changed or deleted from the web console", true
	case utils.SudoPolicyConsoleOnly:
		return "sudo policies are created or widened from the web console only; to request approval to run a command with sudo in a Work Session, use 'alpacon work-session update <ID> --sudo \"<command without sudo>\"'", true
	case utils.WorkSessionSudoBypassConsoleOnly, utils.WorkSessionSessionAuthorizedSudoConsoleOnly:
		return "this workspace adds session-authorized sudo to a work session from the web console only; open the session in the console and add Sudo there, or use your standing sudo access", true
	case utils.SudoVerifyCredentialCannotProveMFA:
		return "this credential cannot complete sudo MFA—sign in with 'alpacon login' to complete sudo MFA", true
	case utils.SudoPolicyBypassAgentSessionNeedsPresence, utils.SudoPolicySessionAuthorizedAgentSessionNeedsPresence:
		return "an AI agent session cannot be given session-authorized sudo (--sudo) unless a person is present, which the server infers from a recent sign-in with MFA—run 'alpacon login' again from your own terminal, completing MFA, then retry right away", true
	case utils.SudoPolicyBypassAgentSessionNeedsApproval, utils.SudoPolicySessionAuthorizedAgentSessionNeedsApproval:
		return "session-authorized sudo cannot be bound to an AI agent session directly—request it on the work session with 'alpacon work-session update <ID> --sudo \"<command without sudo>\"', and a person approves the change", true
	case utils.AuthTokenMissing, utils.AuthAuthenticationFailed:
		if statusCode == http.StatusUnauthorized {
			return reauthenticateMessage, true
		}
	case utils.AuthTokenMFAMissing:
		if statusCode == http.StatusUnauthorized {
			return signInMFAMessage, true
		}
	}
	return "", false
}

// parseAuthStatusErrorPayload returns ok=true with a "detail" message or with
// rendered field_errors messages; code/source/gate/missing are returned
// regardless so the WorkSession gate can route to exit 3 and a coded refusal
// without either still carries what it can.
func parseAuthStatusErrorPayload(body []byte, statusCode int) (message string, code string, source string, gate string, missing []string, ok bool) {
	// axis is a 402 field and never rides on a 401/403, so it is ignored here.
	message, code, source, gate, _, missing, ok = parseAPIErrorPayload(body, statusCode)
	if !ok || message == "" {
		return "", code, source, gate, missing, false
	}
	parsed, decoded := utils.DecodeErrorObject(body)
	if !decoded {
		return "", code, source, gate, missing, false
	}
	if stringField(parsed, "detail") != "" {
		return message, code, source, gate, missing, true
	}
	if len(fieldErrorMessages(parsed["field_errors"])) > 0 {
		return message, code, source, gate, missing, true
	}
	return "", code, source, gate, missing, false
}

// SetWebsocketHeader builds the header for a WebSocket dial, declaring a detected AI agent as every
// HTTP request does. gorilla sends no User-Agent of its own, so a client whose UserAgent is empty
// falls back to the HTTP requests' string.
func (ac *AlpaconClient) SetWebsocketHeader() http.Header {
	userAgent := ac.UserAgent
	if userAgent == "" {
		userAgent = utils.GetUserAgent()
	}

	headers := http.Header{}
	headers.Set("Origin", ac.BaseURL)
	headers.Set("User-Agent", userAgent)
	aiagent.FromEnvironment().SetHeaders(headers)

	return headers
}

// SetWebsocketHeaderWithCapabilities is SetWebsocketHeader plus the capabilities
// this connection supports, so the server can tell a client that re-dials a
// dropped connection from one that ends the session on it. Only a caller that
// actually implements a capability may advertise it; a server that does not read
// the header is unaffected either way.
func (ac *AlpaconClient) SetWebsocketHeaderWithCapabilities(capabilities ...string) http.Header {
	headers := ac.SetWebsocketHeader()
	if len(capabilities) > 0 {
		headers.Set(ClientCapabilitiesHeader, strings.Join(capabilities, ", "))
	}

	return headers
}

// setHTTPHeader signs req and declares a detected AI agent. Every request the
// client sends passes through here, the stale-token replay included.
func (ac *AlpaconClient) setHTTPHeader(req *http.Request) *http.Request {
	req.Header.Set("User-Agent", ac.UserAgent)
	aiagent.FromEnvironment().SetHeaders(req.Header)
	if accessToken := ac.AccessToken(); accessToken != "" {
		req.Header.Set("Authorization", bearerPrefix+accessToken)
	} else if ac.Token != "" {
		req.Header.Set("Authorization", fmt.Sprintf("token=\"%s\"", ac.Token))
	}

	return req
}

func (ac *AlpaconClient) createRequest(method, url string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequest(method, ac.BaseURL+url, body)
	if err != nil {
		return nil, err
	}

	req = ac.setHTTPHeader(req)
	if method == http.MethodPost || method == http.MethodPatch || method == http.MethodPut {
		req.Header.Add("Content-Type", "application/json")
	}

	return req, nil
}

// readJSONResponse reads the body and surfaces 401/403 with server detail.
// A framing or content-type error returns the bytes read for refusal detection.
func readJSONResponse(resp *http.Response, trace *writeTrace) ([]byte, error) {
	body, readErr := io.ReadAll(resp.Body)
	if err := checkAuthStatus(resp.StatusCode, body); err != nil {
		return nil, withRetryAfter(withStatus(err, resp.StatusCode), resp.Header)
	}
	if readErr != nil {
		// The headers already carried a status; dropping it here would leave a
		// body cut mid-read indistinguishable from a request that never went out.
		readErr = withStatus(readErr, resp.StatusCode)
		if resp.StatusCode == http.StatusTooManyRequests {
			readErr = withRetryAfter(readErr, resp.Header)
		}
		return body, trace.markLost(readErr, resp)
	}

	// Empty content type is allowed for responses without content (e.g. PATCH).
	if ct := resp.Header.Get("Content-Type"); ct != "" && !strings.Contains(ct, "application/json") {
		err := fmt.Errorf("unexpected response from server (HTTP %d, Content-Type: %s)", resp.StatusCode, ct)
		return body, withRetryAfter(withStatus(err, resp.StatusCode), resp.Header)
	}
	return body, nil
}

// sendRequest sends req and, when the server reports the access token stale,
// renews it and sends the request once more.
//
// The renewal belongs here rather than in each polling loop because only the
// process-wide credential is stale, not the request: the server rejects a
// stale token before the request is handled, so the rejected request changed
// nothing and the replay is the same request rather than a second one. After a
// redirect the rejected request is the last hop, so that hop is what replays. A
// client built at startup and held for a half-hour approval wait would
// otherwise never re-enter the refresh that NewAlpaconAPIClient runs once.
func (ac *AlpaconClient) sendRequest(req *http.Request) ([]byte, error) {
	body, _, err := ac.sendRequestFor(req, true)
	return body, err
}

// sendRequestWithStatus is sendRequest plus the response's HTTP status code; see roundTripWithStatus.
func (ac *AlpaconClient) sendRequestWithStatus(req *http.Request) ([]byte, int, error) {
	return ac.sendRequestFor(req, true)
}

func (ac *AlpaconClient) sendRequestFor(req *http.Request, workspace bool) ([]byte, int, error) {
	if !workspace || !endsOnBlock(req) {
		return ac.sendRenewing(req, workspace)
	}
	ctx, cancel := ac.UntilAgentBlocked(req.Context())
	defer cancel()
	body, status, err := ac.sendRenewing(req.WithContext(ctx), workspace)
	if blocked := ac.AgentBlock(); err != nil && ctx.Err() != nil && blocked != nil {
		return nil, http.StatusForbidden, blocked
	}
	return body, status, err
}

type endOnBlockKey struct{}

// EndOnAgentBlock returns a context whose write ends like a read once the client's AI agent is blocked.
// It is for a write that means nothing by then, since the write may still have reached the server.
func EndOnAgentBlock(ctx context.Context) context.Context {
	return context.WithValue(ctx, endOnBlockKey{}, true)
}

// endsOnBlock reports whether a block met by another request ends req in flight: a read, or a write marked
// with EndOnAgentBlock. Any other write is waited for, since only its answer tells whether it took effect.
func endsOnBlock(req *http.Request) bool {
	return (isSafeMethod(req.Method) && !isKnownWrite(req)) || req.Context().Value(endOnBlockKey{}) != nil
}

// sendRenewing is sendRequestFor without the block.
func (ac *AlpaconClient) sendRenewing(req *http.Request, workspace bool) ([]byte, int, error) {
	body, status, rejected, err := ac.roundTripWithStatus(req, workspace)
	retry, ok := ac.renewedRequest(rejected, err)
	if !ok {
		return body, status, err
	}
	NotifyRenewal(retry.Context())
	mayHaveLanded := utils.IsOutcomeUnknown(err)
	body, status, _, err = ac.roundTripWithStatus(retry, workspace)
	if mayHaveLanded {
		err = markUnansweredResponse(err, status, true) // the replay answers the redirect hop, not the write before it
	}
	return body, status, err
}

type renewalNoticeKey struct{}

// WithRenewalNotice returns a context carrying notice. The client calls notice before it resends the
// request the server rejected—after a redirect, the last hop—with a renewed access token.
func WithRenewalNotice(ctx context.Context, notice func()) context.Context {
	return context.WithValue(ctx, renewalNoticeKey{}, notice)
}

// NotifyRenewal calls the notice ctx carries, if any.
func NotifyRenewal(ctx context.Context) {
	if notice, ok := ctx.Value(renewalNoticeKey{}).(func()); ok {
		notice()
	}
}

// renewedRequest reports whether err, the server's answer to req, is a renewable stale-token rejection
// and, if the renewal succeeds, returns req ready to replay.
func (ac *AlpaconClient) renewedRequest(req *http.Request, err error) (*http.Request, bool) {
	if ac.noRenewal || !isStaleCredential(err) {
		return nil, false
	}
	sent, ok := strings.CutPrefix(req.Header.Get("Authorization"), bearerPrefix)
	if !ok {
		// A legacy API key or a service token: no refresh-token grant stands
		// behind it, so a renewal would spend an Auth0 round trip to fail.
		return nil, false
	}
	if !ac.renewAccessTokenWithin(req.Context(), sent) {
		return nil, false
	}
	retry, ok := replayableClone(req)
	if !ok {
		return nil, false
	}
	return ac.setHTTPHeader(retry), true
}

// renewAccessTokenWithin is renewAccessToken bounded by ctx: once ctx ends it reports false, and
// the renewal finishes in the background, where its token lands and a save warning may print later.
func (ac *AlpaconClient) renewAccessTokenWithin(ctx context.Context, sent string) bool {
	if ctx.Done() == nil {
		return ac.renewAccessToken(sent)
	}
	renewed := make(chan bool, 1)
	finish := utils.BeginTokenRefresh()
	go func() { defer finish(); renewed <- ac.renewAccessToken(sent) }()
	select {
	case ok := <-renewed:
		return ok
	case <-ctx.Done():
		return false
	}
}

// renewAccessToken installs a fresh access token, reporting whether one is now in hand. sent is the
// token the rejected request carried: a different current token means another request already
// renewed it, so this reuses it rather than spend a second grant. A request that waited while
// another's grant failed shares that failure; one rejected later runs its own grant.
func (ac *AlpaconClient) renewAccessToken(sent string) bool {
	return ac.renewAccessTokenSince(sent, ac.failedGrants.Load())
}

// renewAccessTokenSince is renewAccessToken for a request that saw failed grants fail before it waited.
func (ac *AlpaconClient) renewAccessTokenSince(sent string, failed int64) bool {
	ac.refreshMu.Lock()
	defer ac.refreshMu.Unlock()
	if ac.AccessToken() != sent {
		return true
	}
	if ac.failedGrants.Load() != failed {
		return false
	}
	if err := refreshAccessToken(ac); err != nil {
		ac.failedGrants.Add(1)
		// The caller surfaces the server's 401, which never says why the renewal failed; without
		// this line a long wait that dies on a rejected refresh token leaves no trace of it.
		utils.CliDebug("access token renewal failed: %v", utils.RedactURLError(err))
		return false
	}
	return true
}

// isStaleCredential reports whether err is a 401 a fresh access token could plausibly move: a
// code-less one, or one coded auth_token_missing. Other bearer rejections (a workspace mismatch,
// MFA, an uninvited user) also land there and cost one renewal and one replay; a coded refusal
// names what it wants, and a new token is not it.
func isStaleCredential(err error) bool {
	if utils.HTTPStatusCode(err) != http.StatusUnauthorized {
		return false
	}
	var ae *apiError
	if !errors.As(err, &ae) || !ae.apiPayload {
		// Not a JSON object, so possibly a gateway's refusal, which no token this process can
		// obtain changes; renewal is spent only on a body the server could have written.
		return false
	}
	code, _ := utils.ParseErrorResponse(err)
	return code == "" || code == utils.AuthTokenMissing
}

// replayableClone clones req with a rewound body, reporting false when the body
// cannot be rewound. Such a body carries no GetBody—a streamed upload that is
// not a file—and replaying it would send a truncated one.
func replayableClone(req *http.Request) (*http.Request, bool) {
	if req.GetBody == nil {
		if req.Body != nil {
			return nil, false
		}
		return req.Clone(req.Context()), true
	}
	body, err := req.GetBody()
	if err != nil {
		return nil, false
	}
	clone := req.Clone(req.Context())
	clone.Body = body
	return clone, true
}

// roundTripWithStatus returns the response body, the HTTP status, kept on a failure when a response came back,
// and the request that response answers (see httpclient.RecordingLastHop), or req when Do failed.
func (ac *AlpaconClient) roundTripWithStatus(req *http.Request, workspace bool) ([]byte, int, *http.Request, error) {
	if err := ac.AgentBlock(); err != nil {
		return nil, http.StatusForbidden, req, err
	}
	traced, trace := traceWrites(req)
	hop := traced
	resp, err := httpclient.RecordingLastHop(trace.clientFor(ac.HTTPClient), &hop).Do(traced)
	if err != nil {
		err = trace.markLost(utils.RedactURLError(err), resp) // marked after redaction, which rebuilds err
		return nil, redirectRefusedStatus(resp), req, utils.WithRedirectStatus(err, resp)
	}
	defer func() { _ = resp.Body.Close() }()
	warnWorkSessionRequiredSoon(resp.Header)
	if path := trace.stoppedBefore(resp); path != "" {
		return nil, resp.StatusCode, hop, withStatus(fmt.Errorf("redirect to %s not followed: it would start an upload", utils.SanitizeTerminalText(path)), resp.StatusCode)
	}

	respBody, err := readJSONResponse(resp, trace)
	// Only a 409 needs its body to tell whether it is a refusal; every other status answers alone.
	var fields map[string]any
	if resp.StatusCode == http.StatusConflict {
		fields, _ = utils.DecodeErrorObject(respBody)
	}
	workspaceRefusal := workspace && utils.IsRefusalResponse(resp.StatusCode, fields) && ac.IsWorkspaceResponse(resp)
	refused := func(err error) error {
		err = ac.withRefusalNextFor(err, workspaceRefusal)
		if workspaceRefusal && utils.IsAgentBlocked(err) {
			if ac.agentBlock.CompareAndSwap(nil, &err) {
				ac.blockContext()
				ac.endUntilBlocked()
			}
		}
		return trace.markUnanswered(err, resp)
	}
	if err != nil && (!workspaceRefusal || !hasIssuedRefusalBody(respBody, resp.StatusCode)) {
		return nil, resp.StatusCode, hop, refused(err)
	}

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		apiErr := withRetryAfter(withStatus(parseAPIError(respBody, resp.StatusCode), resp.StatusCode), resp.Header)
		if resp.StatusCode == http.StatusPaymentRequired {
			apiErr = ac.rewritePlanLimitMessage(apiErr)
		}
		return nil, resp.StatusCode, hop, refused(apiErr)
	}

	return respBody, resp.StatusCode, hop, nil
}

// AgentBlock returns the refusal that told this client its AI agent is blocked, or nil.
func (ac *AlpaconClient) AgentBlock() error {
	if ac == nil {
		return nil
	}
	if err := ac.agentBlock.Load(); err != nil {
		return *err
	}
	return nil
}

// AgentBlocked is closed once a refusal told this client its AI agent is blocked. A loop that outlives
// one request selects on it, so a block met by any other request of the client ends the loop too.
func (ac *AlpaconClient) AgentBlocked() <-chan struct{} {
	if ac == nil {
		return nil
	}
	return ac.blockContext().Done()
}

// UntilAgentBlocked returns a copy of ctx that also ends once AgentBlocked closes. The caller calls cancel when done.
func (ac *AlpaconClient) UntilAgentBlocked(ctx context.Context) (_ context.Context, cancel context.CancelFunc) {
	ctx, end := context.WithCancel(ctx)
	if ac == nil {
		return ctx, end
	}
	stop := context.AfterFunc(ac.blockContext(), end)
	return ctx, func() { stop(); end() }
}

func (ac *AlpaconClient) blockContext() context.Context {
	ac.untilBlockedOnce.Do(func() { ac.untilBlocked, ac.endUntilBlocked = context.WithCancel(context.Background()) })
	return ac.untilBlocked
}

// AgentBlockOr returns the refusal that told this client its AI agent is blocked, or err. A failure
// that sends a further request for its own wording passes through it.
func (ac *AlpaconClient) AgentBlockOr(err error) error {
	if blocked := ac.AgentBlock(); blocked != nil {
		return blocked
	}
	return err
}

func hasIssuedRefusalBody(body []byte, status int) bool {
	fields, ok := utils.DecodeErrorObject(body)
	return ok && utils.ParseRefusalOutcome(fields, status).HasStep()
}

// withRefusalNextFor fits err's "next" to this client: dropped on a host `alpacon api`
// does not reach, marked text only when the request carried an API token.
func (ac *AlpaconClient) withRefusalNextFor(err error, workspace bool) error {
	var ae *apiError
	if !errors.As(err, &ae) {
		return err
	}
	if ac.dropsRefusalNext {
		ae.next = ""
	}
	ae.origin = ac.LocalSignalOrigin()
	ae.nextUnderAPIToken = ac.UsesAPIToken()
	if workspace {
		fields, _ := utils.DecodeErrorObject(ae.body)
		ae.outcome = utils.ParseRefusalOutcome(fields, ae.statusCode)
	}
	return err
}

// IsWorkspaceResponse reports whether resp came from this client's workspace origin.
func (ac *AlpaconClient) IsWorkspaceResponse(resp *http.Response) bool {
	return !ac.dropsRefusalNext && httpclient.IsWorkspaceOrigin(ac.BaseURL, resp.Request)
}

// rewritePlanLimitMessage replaces err's message with planLimitMessage's
// rendering when the 402 it carries classifies as a plan limit or a
// feature lock (client classification rules 1–3); rule 4 (any other 402)
// leaves the generic message parseAPIError already built untouched.
func (ac *AlpaconClient) rewritePlanLimitMessage(err error) error {
	var ae *apiError
	if !errors.As(err, &ae) {
		return err
	}
	if message, ok := planLimitMessage(ae.axis, ae.code, ae.gate, ae.retryAfter, ac.BaseURL, ae.hint != ""); ok {
		ae.message = message
	}
	return err
}

// planLimitMessage implements the client classification and the CLI/MCP/alpamon
// message template for a 402 from the server:
//
//  1. gate=="plan" with axis present: a plan limit on axis.
//  2. gate absent and code is one of the six legacy *_limit_exceeded codes: a
//     plan limit, axis from legacyPlanLimitAxis (an older server, or an agent
//     talking to one, that predates "gate"/"axis").
//  3. gate=="plan" with no axis: a feature lock, not a limit.
//  4. Anything else: not a plan-limit response at all; ok is false and the
//     caller leaves today's message alone.
//
// With serverHint the server's hint, printed under this message, is the
// guidance, so the remedy sentences and the feature-lock sentence are left
// out. What the hint cannot carry stays: the limit reached, the reset day and
// where to upgrade.
func planLimitMessage(axis, code, gate string, retryAfter time.Duration, workspaceURL string, serverHint bool) (string, bool) {
	switch {
	case gate == utils.GatePlan && axis != "":
		// rule 1: axis already carried by the modern envelope.
	case gate == "":
		mapped, known := legacyPlanLimitAxis[code]
		if !known {
			return "", false // rule 4
		}
		axis = mapped // rule 2
	case gate == utils.GatePlan:
		// rule 3: a feature lock—no axis to name a limit on.
		lock := featureLockSentence
		if serverHint {
			lock = refusalMessage(http.StatusPaymentRequired, code, "", nil) + "."
		}
		return fmt.Sprintf("%s Upgrade: %s. Talk to us: %s", lock, billingLocation(workspaceURL), talkToUsURL), true
	default:
		return "", false // rule 4: some other gate, e.g. role or token_scope
	}

	remedy := planLimitRemedy(axis, retryAfter)
	if serverHint {
		remedy = ""
		if retryAfter > 0 {
			remedy = monthlyRemedy(retryAfter)
		}
	}
	if remedy != "" {
		remedy += " "
	}
	message := fmt.Sprintf("plan limit reached: %s. %sUpgrade: %s. Talk to us: %s",
		axisDisplayName(axis), remedy, billingLocation(workspaceURL), talkToUsURL)
	return message, true
}

// axisDisplayName renders axis for a human reader, falling back to the raw
// value for an axis this CLI does not yet know (a future server addition).
func axisDisplayName(axis string) string {
	if name, ok := axisDisplayNames[axis]; ok {
		return name
	}
	return axis
}

// planLimitRemedy picks the count-cap or monthly-reset remedy sentence: Retry-After is only sent
// on a monthly axis with a limit above zero, so its presence alone decides. axisServer also gets
// the re-registration hint.
func planLimitRemedy(axis string, retryAfter time.Duration) string {
	remedy := countCapRemedy
	if retryAfter > 0 {
		remedy = monthlyRemedy(retryAfter)
	}
	if axis == axisServer {
		remedy += " " + serverAxisReregisterHint
	}
	return remedy
}

// monthlyRemedy renders "resets in N days" from the Retry-After delay,
// rounded to the nearest day and floored at one so a delay under twelve hours
// never reads as "0 days".
func monthlyRemedy(retryAfter time.Duration) string {
	days := max(int(retryAfter.Round(24*time.Hour)/(24*time.Hour)), 1)
	return fmt.Sprintf("Resets in %d days.", days)
}

// billingLocation is the console billing page for a workspace whose host is
// <label>.<region>.alpacon.io, or the words pointing there for any other host
// (self-hosted): a public repo never prints an internal or unverified URL.
func billingLocation(workspaceURL string) string {
	label, ok := consoleLabel(workspaceURL)
	if !ok {
		return selfHostedBillingWords
	}
	return fmt.Sprintf(consoleBillingURLFormat, label)
}

// consoleLabel extracts the workspace label from a canonical Alpacon Cloud host. It mirrors
// cmd/login.go's isCloudWorkspaceURL, since client cannot import cmd: the URL must round-trip,
// case-insensitively, to exactly https://<label>.<region>.alpacon.io, so a self-hosted host that
// merely resembles the pattern never gets a cloud billing link.
func consoleLabel(workspaceURL string) (string, bool) {
	raw := strings.TrimSpace(workspaceURL)
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", false
	}
	parts := strings.Split(parsed.Hostname(), ".")
	if len(parts) != 4 || parts[0] == "" || parts[1] == "" {
		return "", false
	}
	if !strings.EqualFold(strings.Join(parts[2:], "."), "alpacon.io") {
		return "", false
	}
	canonical := fmt.Sprintf("https://%s.%s.alpacon.io", parts[0], parts[1])
	if !strings.EqualFold(strings.TrimSuffix(raw, "/"), canonical) {
		return "", false
	}
	return parts[0], true
}

// SendRawRequest sends a workspace request. A 429 with a body read error returns
// the received status, headers, and available bytes alongside the error.
func (ac *AlpaconClient) SendRawRequest(method, path string, body io.Reader, header http.Header) (*RawResponse, error) {
	base, err := url.Parse(ac.BaseURL)
	if err != nil || base.Host == "" {
		return nil, fmt.Errorf("invalid workspace URL")
	}
	path, err = NormalizeRawEndpoint(path)
	if err != nil {
		return nil, err
	}
	req, err := ac.createRequest(method, path, body)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(req.URL.Host, base.Host) || !strings.EqualFold(req.URL.Scheme, base.Scheme) {
		return nil, fmt.Errorf("endpoint must be a path on the current workspace")
	}
	if err := ValidateRawRequestHeaders(req.Method, header); err != nil {
		return nil, err
	}
	for name, values := range header {
		setHeaderValues(req.Header, name, values)
	}
	// A caller-supplied header does not replace the declaration: an agent could
	// otherwise send itself as a person through a raw request.
	aiagent.FromEnvironment().SetHeaders(req.Header)
	return ac.sendRawRequest(req, header)
}

// sendRawRequest sends req and, when the server reports the access token stale,
// renews it and sends the request once more, mirroring sendRequest for the raw path.
func (ac *AlpaconClient) sendRawRequest(req *http.Request, header http.Header) (*RawResponse, error) {
	response, rejected, err := ac.rawRoundTrip(req)
	if err != nil {
		return response, err
	}
	// A caller-supplied Authorization is never renewed: replaying would swap in the CLI's own token.
	if hasHeader(header, "Authorization") {
		return response, nil
	}
	var authErr error
	if response.StatusCode == http.StatusUnauthorized {
		authErr = withStatus(checkAuthStatus(response.StatusCode, response.Body), response.StatusCode)
	}
	retry, ok := ac.renewedRequest(rejected, authErr)
	if !ok {
		return response, nil
	}
	for name, values := range header {
		if !strings.EqualFold(name, "User-Agent") {
			continue
		}
		setHeaderValues(retry.Header, name, values)
	}
	mayHaveLanded := response.OutcomeUnknown
	response, _, err = ac.rawRoundTrip(retry)
	if !mayHaveLanded {
		return response, err
	}
	if response != nil && (response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices) {
		response.OutcomeUnknown = true // the replay answers the redirect hop, not the write before it
	}
	return response, utils.MarkOutcomeUnknown(err)
}

func hasHeader(header http.Header, name string) bool {
	for candidate := range header {
		if strings.EqualFold(candidate, name) {
			return true
		}
	}
	return false
}

func setHeaderValues(h http.Header, name string, values []string) {
	h.Del(name)
	for _, value := range values {
		h.Add(name, value)
	}
}

// ValidateRawRequestHeaders checks special headers that net/http does not send from Request.Header.
func ValidateRawRequestHeaders(method string, header http.Header) error {
	for name := range header {
		if strings.EqualFold(name, "Host") || strings.EqualFold(name, "Transfer-Encoding") || strings.EqualFold(name, "Trailer") || strings.EqualFold(name, "Content-Length") {
			return fmt.Errorf("unsupported request header: %s", name)
		}
	}
	return nil
}

func NormalizeRawEndpoint(path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("endpoint must be a path on the current workspace")
	}
	parsed, err := url.Parse(path)
	// url.Parse accepts a raw '#' (even an empty fragment) and a raw space or bad
	// %-escape in the query, all of which reach http.NewRequest unencoded and malform the wire.
	if err != nil || parsed.IsAbs() || parsed.Host != "" || strings.HasPrefix(path, "//") || strings.Contains(path, "#") || hasRawSpaceOrBadEscape(parsed.RawQuery) {
		return "", fmt.Errorf("endpoint must be a path on the current workspace")
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return path, nil
}

// hasRawSpaceOrBadEscape rejects what would reach the wire unencoded: a literal
// space, or a '%' not followed by two hex digits. '+', ';', and '&' are untouched.
func hasRawSpaceOrBadEscape(query string) bool {
	isHex := func(c byte) bool {
		return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
	}
	for i := 0; i < len(query); i++ {
		switch query[i] {
		case ' ':
			return true
		case '%':
			if i+2 >= len(query) || !isHex(query[i+1]) || !isHex(query[i+2]) {
				return true
			}
			i += 2
		}
	}
	return false
}

// rawRoundTrip sends req and returns the response with the request it answers (see httpclient.RecordingLastHop), or req when Do failed.
func (ac *AlpaconClient) rawRoundTrip(req *http.Request) (*RawResponse, *http.Request, error) {
	traced, trace := traceWrites(req)
	hop := traced
	resp, err := httpclient.RecordingLastHop(trace.clientFor(httpclient.StopAtCrossOrigin(ac.HTTPClient)), &hop).Do(traced)
	if err != nil {
		return nil, req, utils.WithRedirectStatus(trace.markLost(utils.RedactURLError(err), resp), resp)
	}
	defer func() { _ = resp.Body.Close() }()
	warnWorkSessionRequiredSoon(resp.Header)
	respBody, err := io.ReadAll(resp.Body)
	if err != nil && resp.StatusCode != http.StatusTooManyRequests {
		return nil, hop, trace.markLost(err, resp)
	}
	response := &RawResponse{
		Status: resp.Status, StatusCode: resp.StatusCode, Proto: resp.Proto, Header: resp.Header.Clone(), Body: respBody,
		WriteRequest: trace.changesState, OutcomeUnknown: trace.leftUnanswered(resp),
	}
	return response, hop, withRetryAfter(withStatus(err, resp.StatusCode), resp.Header)
}

// SendGetRequest sends a GET request to the workspace.
func (ac *AlpaconClient) SendGetRequest(url string) ([]byte, error) {
	return ac.SendGetRequestWithContext(context.Background(), url)
}

// SendGetRequestWithContext is SendGetRequest bounded by ctx, a token renewal it
// runs included: a renewal that outlasts ctx leaves the request's 401 as its result.
func (ac *AlpaconClient) SendGetRequestWithContext(ctx context.Context, url string) ([]byte, error) {
	req, err := ac.createRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	return ac.sendRequest(req.WithContext(ctx))
}

// SendPostRequest sends body as JSON in a POST request to the workspace.
func (ac *AlpaconClient) SendPostRequest(url string, body any) ([]byte, error) {
	return ac.SendPostRequestWithContext(context.Background(), url, body)
}

// SendPostRequestWithContext is SendPostRequest bounded by ctx, as SendGetRequestWithContext is.
func (ac *AlpaconClient) SendPostRequestWithContext(ctx context.Context, url string, body any) ([]byte, error) {
	jsonValue, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}

	req, err := ac.createRequest(http.MethodPost, url, bytes.NewBuffer(jsonValue))
	if err != nil {
		return nil, err
	}
	return ac.sendRequest(req.WithContext(ctx))
}

// SendPostRequestWithStatus is SendPostRequest plus the response's HTTP status code. Use it only
// where the status carries meaning the body cannot be trusted to (e.g. work-session extend's 200 vs
// 202, whose body may carry a field from before the status existed); every other caller wants
// SendPostRequest.
func (ac *AlpaconClient) SendPostRequestWithStatus(url string, body any) ([]byte, int, error) {
	jsonValue, err := json.Marshal(body)
	if err != nil {
		return nil, 0, err
	}

	req, err := ac.createRequest(http.MethodPost, url, bytes.NewBuffer(jsonValue))
	if err != nil {
		return nil, 0, err
	}
	return ac.sendRequestWithStatus(req)
}

func (ac *AlpaconClient) SendDeleteRequest(url string) ([]byte, error) {
	return ac.SendDeleteRequestWithContext(context.Background(), url)
}

// SendDeleteRequestWithContext is SendDeleteRequest bounded by ctx, a token renewal it
// runs included: a renewal that outlasts ctx leaves the request's 401 as its result.
func (ac *AlpaconClient) SendDeleteRequestWithContext(ctx context.Context, url string) ([]byte, error) {
	req, err := ac.createRequest(http.MethodDelete, url, nil)
	if err != nil {
		return nil, err
	}
	return ac.sendRequest(req.WithContext(ctx))
}

// SendDeleteRequestWithBody sends a DELETE carrying a JSON body: an endpoint wanting a
// justification takes it there rather than in a query parameter, so it stays out of access
// logs, proxy logs and shell history. createRequest sets the content type only for methods
// that always carry a body, so this sets it here.
//
// A DELETE entity-body is legal but unusual: an intermediary that strips one still
// leaves a 204 and an audit row with an empty reason, undetectable from here.
func (ac *AlpaconClient) SendDeleteRequestWithBody(url string, body any) ([]byte, error) {
	jsonValue, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}

	req, err := ac.createRequest(http.MethodDelete, url, bytes.NewBuffer(jsonValue))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	return ac.sendRequest(req)
}

func (ac *AlpaconClient) SendPatchRequest(url string, body any) ([]byte, error) {
	return ac.SendPatchRequestWithContext(context.Background(), url, body)
}

// SendPatchRequestWithContext is SendPatchRequest bounded by ctx, as SendGetRequestWithContext is.
func (ac *AlpaconClient) SendPatchRequestWithContext(ctx context.Context, url string, body any) ([]byte, error) {
	response, _, err := ac.sendPatchRequest(ctx, url, body)
	return response, err
}

// SendPatchRequestWithStatus exposes the difference between an applied and a queued change.
func (ac *AlpaconClient) SendPatchRequestWithStatus(url string, body any) ([]byte, int, error) {
	return ac.sendPatchRequest(context.Background(), url, body)
}

func (ac *AlpaconClient) sendPatchRequest(ctx context.Context, url string, body any) ([]byte, int, error) {
	jsonValue, err := json.Marshal(body)
	if err != nil {
		return nil, 0, err
	}

	req, err := ac.createRequest(http.MethodPatch, url, bytes.NewBuffer(jsonValue))
	if err != nil {
		return nil, 0, err
	}
	return ac.sendRequestWithStatus(req.WithContext(ctx))
}

// SendGetRequestToURL sends a GET request to an absolute URL (e.g., an external service)
// using the client's authentication headers.
func (ac *AlpaconClient) SendGetRequestToURL(absoluteURL string) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, absoluteURL, nil)
	if err != nil {
		return nil, err
	}
	req = ac.setHTTPHeader(req)
	body, _, err := ac.sendRequestFor(req, false)
	if refusal, ok := errors.AsType[*apiError](err); ok {
		refusal.preserveRefusalFields = true
		// A path on this service cannot direct a request against the workspace.
		refusal.next = ""
	}
	return body, err
}

func (ac *AlpaconClient) IsUsingHTTPS() (bool, error) {
	parsedURL, err := url.Parse(ac.BaseURL)
	if err != nil {
		return false, err
	}

	if parsedURL.Scheme == "https" {
		return true, nil
	}

	return false, nil
}

// RefreshToken refreshes the access token using the stored refresh token.
// Uses ac.BaseURL (not config's WorkspaceURL) to stay consistent with the client's target.
func (ac *AlpaconClient) RefreshToken() error {
	sent := ac.AccessToken()
	ac.refreshMu.Lock()
	defer ac.refreshMu.Unlock()
	if ac.AccessToken() != sent {
		return nil
	}
	return ac.refreshLocked()
}

// AccessToken returns the token a request should carry. It locks because
// sendRequest can swap the token mid-flight.
func (ac *AlpaconClient) AccessToken() string {
	ac.tokenMu.Lock()
	defer ac.tokenMu.Unlock()
	return ac.accessToken
}

// IsBearerAuth reports whether requests carry an Auth0 bearer token rather than a
// legacy API key. Some endpoints refuse the API key outright, and their refusal arrives
// with no error code, so a caller rewriting it has to know which credential it sent.
func (ac *AlpaconClient) IsBearerAuth() bool {
	return ac.AccessToken() != ""
}

// SetAccessToken installs the token every later request carries. It is exported
// so tests in other packages can build an authenticated client without writing
// the field directly and skipping tokenMu.
func (ac *AlpaconClient) SetAccessToken(token string) {
	ac.tokenMu.Lock()
	defer ac.tokenMu.Unlock()
	ac.accessToken = token
}

// refreshLocked runs the refresh-token grant and installs the new access token.
// The caller holds refreshMu; auth0.RefreshAccessToken uses the bare HTTP
// client, so it cannot re-enter sendRequest and deadlock on it.
func (ac *AlpaconClient) refreshLocked() error {
	cfg, err := config.LoadConfig()
	if err != nil {
		return err
	}
	if ac.login != nil && !cfg.SameLogin(*ac.login) {
		return config.ErrLoginChanged
	}
	if cfg.WorkspaceURL == ac.BaseURL && cfg.AccessToken != ac.AccessToken() && cfg.AccessToken != "" && !isAccessTokenExpired(cfg) {
		ac.SetAccessToken(cfg.AccessToken)
		return nil
	}
	if cfg.RefreshToken == "" {
		return errors.New("no refresh token stored; run 'alpacon login' to authenticate again")
	}
	cfg.WorkspaceURL = ac.BaseURL
	tokenRes, err := auth0.RefreshAccessToken(ac.BaseURL, ac.HTTPClient, cfg)
	if err != nil {
		return err
	}
	ac.SetAccessToken(tokenRes.AccessToken)
	return nil
}

func isAccessTokenExpired(cfg config.Config) bool {
	if cfg.AccessToken == "" {
		return false
	}

	if cfg.AccessTokenExpiresAt == "" {
		return true
	}

	expireTime, err := time.Parse(time.RFC3339, cfg.AccessTokenExpiresAt)
	if err != nil {
		return true
	}

	return time.Now().After(expireTime.Add(-10 * time.Second))
}

func (e *apiError) Error() string {
	return e.message
}

func (e *apiError) ErrorCode() string {
	return e.code
}

func (e *apiError) ErrorSource() string {
	return e.source
}

func (e *apiError) ErrorGate() string {
	return e.gate
}

func (e *apiError) ErrorMissing() []string {
	return e.missing
}

func (e *apiError) ErrorHint() string {
	return e.hint
}

func (e *apiError) ErrorNext() string {
	return e.next
}

func (e *apiError) ErrorNextUnderAPIToken() bool {
	return e.nextUnderAPIToken
}

func (e *apiError) ErrorRefusalOutcome() utils.RefusalOutcome { return e.outcome }

func (e *apiError) HTTPStatusCode() int {
	return e.statusCode
}

func newAPIError(message, code, source, gate, axis, next string, missing []string) *apiError {
	return &apiError{message: message, code: code, source: source, gate: gate, axis: axis, next: next, missing: missing}
}

func redirectRefusedStatus(resp *http.Response) int {
	if resp == nil {
		return 0
	}
	return resp.StatusCode
}

// withStatus tags err with its HTTP status so callers can tell 404 from 401,
// wrapping non-*apiError errors so the status survives the error chain.
func withStatus(err error, statusCode int) error {
	if err == nil {
		return nil
	}
	var ae *apiError
	if errors.As(err, &ae) {
		ae.statusCode = statusCode
		return err
	}
	return utils.WithHTTPStatus(err, statusCode)
}

// withRetryAfter tags err with the Retry-After delay, read as delta-seconds or an HTTP-date by
// utils.RetryAfterFromHeader. An *apiError in err also stores the delay for planLimitMessage;
// other callers read it off the returned *retryAfterError.
func withRetryAfter(err error, header http.Header) error {
	if err == nil {
		return nil
	}
	retryAfter := utils.RetryAfterFromHeader(header)
	if retryAfter == 0 {
		return err
	}
	var ae *apiError
	if errors.As(err, &ae) {
		ae.retryAfter = retryAfter
	}
	return &retryAfterError{err: err, retryAfter: retryAfter}
}

// parseAPIError extracts a human-readable error message from a JSON API error response.
// Handles common formats: {"detail": "..."}, {"field": ["error", ...]}, {"non_field_errors": ["..."]},
// {"field_errors": {"path": [{"code", "message"}, ...]}}
// statusCode gates whether "axis" (402) and "next" (any refusal status) are
// read as the envelope (isEnvelopeOnly) rather than as ordinary validation fields.
func parseAPIError(body []byte, statusCode int) error {
	message, code, source, gate, axis, missing, _ := parseAPIErrorPayload(body, statusCode)
	err := newAPIError(message, code, source, gate, axis, utils.ParseRefusalNext(body, statusCode), missing)
	err.hint = utils.ParseRefusalHint(body, statusCode)
	err.body = body
	// codeOnlyMessage's sentence gives way to the server's hint, and its bare
	// default to a refusal that names its gate or what it was missing.
	fields, _ := utils.DecodeErrorObject(body)
	if code != "" && utils.IsRefusalResponse(statusCode, fields) && message == codeOnlyMessage(code) {
		_, known := codeSentence(code)
		if err.hint != "" || (!known && (gate != "" || len(missing) > 0)) {
			err.message = refusalMessage(statusCode, code, gate, missing)
		}
	}
	// Appended last, so the comparison above still sees the message as parsed.
	if isEnvRefusal(code) {
		if parsed, ok := utils.DecodeErrorObject(body); ok {
			err.message = nameRefusedKeys(err.message, refusedKeys(parsed, statusCode))
		}
	}
	return err
}

func isEnvRefusal(code string) bool {
	return code == "command_dangerous_env" || code == "command_invalid_env"
}

const (
	maxRefusedKeys      = 64
	maxRefusedKeyLength = 128
)

var variableName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// refusedKeys returns the variable names an environment refusal lists in "refused_keys",
// or nil unless the whole list is names, so that a value is never shown.
func refusedKeys(parsed map[string]any, statusCode int) []string {
	entries, _ := parsed["refused_keys"].([]any)
	if statusCode != http.StatusBadRequest || len(entries) == 0 || len(entries) > maxRefusedKeys {
		return nil
	}
	keys := make([]string, 0, len(entries))
	for _, entry := range entries {
		key, ok := entry.(string)
		if !ok || len(key) > maxRefusedKeyLength || !variableName.MatchString(key) {
			return nil
		}
		keys = append(keys, key)
	}
	return keys
}

// nameRefusedKeys adds to message the refused variables it does not already name.
// The server names one in backticks; the same letters elsewhere are an ordinary word.
func nameRefusedKeys(message string, keys []string) string {
	label := "Refused variables"
	var missing []string
	for _, key := range keys {
		if strings.Contains(message, "`"+key+"`") {
			label = "Also refused"
		} else if !slices.Contains(missing, key) {
			missing = append(missing, key)
		}
	}
	if len(missing) == 0 {
		return message
	}
	if !strings.HasSuffix(message, ".") {
		message += "."
	}
	return fmt.Sprintf("%s %s: %s.", message, label, strings.Join(missing, ", "))
}

func (e *apiError) ErrorFields() map[string]any {
	parsed, ok := utils.DecodeErrorObject(e.body)
	if !ok {
		return nil
	}
	// Keep environment values out of the JSON error's server fields as well.
	if code := stringField(parsed, "code"); isEnvRefusal(code) {
		fields, _ := parsed["field_errors"].(map[string]any)
		clean := make(map[string]any)
		if message := strings.TrimSpace(stringField(parsed, "message")); message != "" && message != genericFieldMessage {
			clean["message"] = message
		}
		if messages := fieldErrorMessages(map[string]any{"non_field_errors": fields["non_field_errors"]}); len(messages) > 0 {
			entries := make([]map[string]string, 0, len(messages))
			for _, message := range messages {
				if message == "" || message == genericFieldMessage {
					continue
				}
				entries = append(entries, map[string]string{"code": code, "message": message})
			}
			if len(entries) > 0 {
				clean["field_errors"] = map[string]any{"non_field_errors": entries}
			}
		}
		if keys := refusedKeys(parsed, e.statusCode); keys != nil {
			clean["refused_keys"] = keys
		}
		parsed = clean
	}
	if !e.preserveRefusalFields {
		e.outcome.ProjectFields(parsed, e.statusCode)
	}
	if _, isEnvelopeCode := parsed["code"].(string); isEnvelopeCode {
		delete(parsed, "code")
	}
	if len(parsed) == 0 {
		return nil
	}
	return parsed
}

func parseAPIErrorPayload(body []byte, statusCode int) (message string, code string, source string, gate string, axis string, missing []string, ok bool) {
	raw := string(body)

	if strings.TrimSpace(raw) == "" {
		return "server returned an empty error response", "", "", "", "", nil, false
	}

	parsed, decoded := utils.DecodeErrorObject(body)
	if !decoded {
		if utils.IsRefusalStatus(statusCode) {
			var detail string
			if json.Unmarshal(body, &detail) == nil {
				if detail := utils.SanitizeTerminalOneLine(detail); detail != "" {
					return truncateBody(detail), "", "", "", "", nil, false
				}
			}
			return fmt.Sprintf("HTTP %d", statusCode), "", "", "", "", nil, false
		}
		return truncateBody(raw), "", "", "", "", nil, false
	}

	code = stringField(parsed, "code")
	source = stringField(parsed, "source")
	gate, missing = parseGateAndMissing(parsed)
	axis = stringField(parsed, "axis")
	refusal := utils.IsRefusalResponse(statusCode, parsed)
	if text := utils.WebFTPMessage(code); text != "" {
		return text, code, source, gate, axis, missing, true
	}

	// Environment refusals name keys and reasons in these messages. Do not render
	// other validation fields, which may contain environment values.
	if isEnvRefusal(code) {
		if message := strings.TrimSpace(stringField(parsed, "message")); message != "" && message != genericFieldMessage {
			return message, code, source, gate, axis, missing, true
		}
		if fields, ok := parsed["field_errors"].(map[string]any); ok {
			if messages := fieldErrorMessages(map[string]any{"non_field_errors": fields["non_field_errors"]}); len(messages) > 0 {
				var meaningful []string
				for _, message := range messages {
					if message != "" && message != genericFieldMessage {
						meaningful = append(meaningful, message)
					}
				}
				if len(meaningful) > 0 {
					return strings.Join(meaningful, "; "), code, source, gate, axis, missing, true
				}
			}
		}
		return codeOnlyMessage(code), code, source, gate, axis, missing, true
	}

	if statusCode == http.StatusBadRequest {
		if code == utils.ApplicationSystemUserNotFound {
			return codeOnlyMessage(code), code, source, gate, axis, missing, true
		}
		fieldErrors, _ := parsed["field_errors"].(map[string]any)
		if applyCommandSyntaxHints(fieldErrors) {
			sentences, rest := explainGenericFieldErrors(fieldErrors)
			messages := append(sentences, fieldErrorMessages(rest)...)
			return strings.Join(messages, "; "), code, source, gate, axis, missing, true
		}
		for _, field := range []string{"username", "groupname"} {
			entries, _ := fieldErrors[field].([]any)
			for _, entry := range entries {
				item, _ := entry.(map[string]any)
				if stringField(item, "code") == utils.ServiceTokenAccountNotOwn {
					return strings.Join(fieldErrorMessages(fieldErrors), "; "), code, source, gate, axis, missing, true
				}
			}
		}
	}

	if detail := strings.TrimSpace(stringField(parsed, "detail")); detail != "" {
		if sentence, known := codeSentence(code); known && detail == genericFieldMessage {
			messages := []string{sentence}
			fieldSentences, rest := explainGenericFieldErrors(parsed["field_errors"])
			for _, s := range fieldSentences {
				if s != sentence {
					messages = append(messages, s)
				}
			}
			messages = append(messages, fieldErrorMessages(rest)...)
			return strings.Join(messages, "; "), code, source, gate, axis, missing, true
		}
		return detail, code, source, gate, axis, missing, true
	}

	// A refusal envelope carries no field errors; gate/axis/next/missing are not validation messages.
	if code != "" && isEnvelopeOnly(parsed, statusCode) {
		return codeOnlyMessage(code), code, source, gate, axis, missing, true
	}

	sentences, rest := explainGenericFieldErrors(parsed["field_errors"])
	if messages := append(sentences, fieldErrorMessages(rest)...); len(messages) > 0 {
		return strings.Join(messages, "; "), code, source, gate, axis, missing, true
	}

	// Field validation errors {"field": ["msg", ...]}. A string "code" is the envelope's and stays
	// out; a list "code" is a real request field and renders like any other.
	fields := make([]string, 0, len(parsed))
	for field := range parsed {
		if field == "field_errors" {
			continue
		}
		if field == "code" {
			if _, isString := parsed[field].(string); isString {
				continue
			}
		}
		if refusal && (field == "decision" || field == "reason_class" || field == "next_step") {
			continue
		}
		// A refusal's string "hint" reaches the output sanitized through ErrorHint; rendering it
		// here would print it a second time, raw.
		if (field == "hint" || field == "console_url") && refusal {
			if _, isString := parsed[field].(string); isString {
				continue
			}
		}
		fields = append(fields, field)
	}
	sort.Strings(fields)

	var messages []string
	for _, field := range fields {
		switch v := parsed[field].(type) {
		case []any:
			for _, item := range v {
				if s, ok := item.(string); ok {
					if field == "non_field_errors" {
						messages = append(messages, s)
					} else {
						messages = append(messages, fmt.Sprintf("%s: %s", field, s))
					}
				}
			}
		case string:
			messages = append(messages, fmt.Sprintf("%s: %s", field, v))
		}
	}

	if len(messages) > 0 {
		return strings.Join(messages, "; "), code, source, gate, axis, missing, true
	}

	if code != "" {
		return codeOnlyMessage(code), code, source, gate, axis, missing, true
	}

	if refusal {
		_, hasDecision := parsed["decision"]
		_, hasReason := parsed["reason_class"]
		_, hasStep := parsed["next_step"]
		if hasDecision || hasReason || hasStep {
			return fmt.Sprintf("HTTP %d", statusCode), code, source, gate, axis, missing, true
		}
	}
	return truncateBody(raw), code, source, gate, axis, missing, true
}

// isEnvelopeOnly reports whether parsed holds only refusal-envelope values. "axis" and "next"
// count only on the responses that send them; elsewhere a field of that name is a request field.
func isEnvelopeOnly(parsed map[string]any, statusCode int) bool {
	refusal := utils.IsRefusalResponse(statusCode, parsed)
	for key, value := range parsed {
		switch key {
		case "code", "source", "gate", "detail":
			if _, ok := value.(string); !ok {
				return false
			}
		case "decision", "hint", "console_url", "reason_class":
			if !refusal {
				return false
			}
			if _, ok := value.(string); !ok {
				return false
			}
		case "axis":
			if statusCode != http.StatusPaymentRequired {
				return false
			}
			if _, ok := value.(string); !ok {
				return false
			}
		case "next":
			if !refusal {
				return false
			}
			if _, ok := value.(string); !ok {
				return false
			}
		case "next_step":
			if !refusal {
				return false
			}
			if _, ok := value.(map[string]any); !ok {
				return false
			}
		case "missing":
			if _, ok := value.(string); ok {
				continue
			}
			if !isStringList(value) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// isStringList reports whether v is a JSON array of strings, "missing"'s
// list shape in the envelope.
func isStringList(v any) bool {
	list, ok := v.([]any)
	if !ok {
		return false
	}
	for _, item := range list {
		if _, ok := item.(string); !ok {
			return false
		}
	}
	return true
}

// A generic detail would otherwise hide the hints for individual rows.
func applyCommandSyntaxHints(fieldErrors map[string]any) bool {
	found := false
	for path, raw := range fieldErrors {
		if !commandRulePath.MatchString(path) {
			continue
		}
		entries, _ := raw.([]any)
		seen := make(map[string]bool)
		kept := entries[:0]
		for _, entry := range entries {
			item, _ := entry.(map[string]any)
			if hint := commandSyntaxHint(path, item); hint != "" {
				if seen[hint] {
					continue
				}
				seen[hint] = true
				item["message"] = hint
				found = true
			}
			kept = append(kept, entry)
		}
		if len(kept) < len(entries) {
			fieldErrors[path] = kept
		}
	}
	return found
}

func commandSyntaxHint(path string, item map[string]any) string {
	code := stringField(item, "code")
	if code == "acl_command_unsupported_syntax" || code == "acl_command_not_allowed" ||
		(code == "invalid" && strings.HasSuffix(path, "command_pattern")) {
		return utils.SanitizeServerHint(stringField(item, "syntax_hint"))
	}
	return ""
}

// explainGenericFieldErrors takes out each field error whose message is genericFieldMessage and whose
// code has a codeSentence, returning those sentences deduplicated and sorted, and the field errors left.
func explainGenericFieldErrors(raw any) (sentences []string, rest any) {
	fieldErrors, ok := raw.(map[string]any)
	if !ok {
		return nil, raw
	}
	seen := make(map[string]bool)
	remaining := make(map[string]any, len(fieldErrors))
	for path, value := range fieldErrors {
		entries, ok := value.([]any)
		if !ok {
			remaining[path] = value
			continue
		}
		var kept []any
		for _, entry := range entries {
			fields, _ := entry.(map[string]any)
			sentence, known := codeSentence(stringField(fields, "code"))
			if !known || stringField(fields, "message") != genericFieldMessage {
				kept = append(kept, entry)
				continue
			}
			if !seen[sentence] {
				seen[sentence] = true
				sentences = append(sentences, sentence)
			}
		}
		if len(kept) > 0 {
			remaining[path] = kept
		}
	}
	sort.Strings(sentences)
	return sentences, remaining
}

// fieldErrorMessages renders a "field_errors" object—{"path": [{"code",
// "message"}, ...]}—into sorted "path: message" strings, "non_field_errors"
// bare. A malformed entry contributes nothing.
func fieldErrorMessages(raw any) []string {
	fieldErrors, ok := raw.(map[string]any)
	if !ok {
		return nil
	}

	paths := make([]string, 0, len(fieldErrors))
	for path := range fieldErrors {
		paths = append(paths, path)
	}
	sort.Strings(paths)

	var messages []string
	for _, path := range paths {
		entries, ok := fieldErrors[path].([]any)
		if !ok {
			continue
		}
		for _, entry := range entries {
			fields, ok := entry.(map[string]any)
			if !ok {
				continue
			}
			message := stringField(fields, "message")
			if (path == "username" || path == "groupname") && stringField(fields, "code") == utils.ServiceTokenAccountNotOwn {
				message = utils.ServiceTokenAccountMessage(path)
			}
			if message == "" {
				continue
			}
			if path == "non_field_errors" {
				messages = append(messages, message)
			} else {
				messages = append(messages, fmt.Sprintf("%s: %s", path, message))
			}
		}
	}
	return messages
}

// codeOnlyMessage renders a code sent with no detail or field errors.
func codeOnlyMessage(code string) string {
	if sentence, known := codeSentence(code); known {
		return sentence
	}
	return fmt.Sprintf("request failed (code: %s)", code)
}

// codeSentence is the CLI's own sentence for code, naming the remedy where the
// bare code would not; known is false for a code it has none for.
func codeSentence(code string) (sentence string, known bool) {
	switch code {
	case "command_dangerous_env":
		return "The server refused environment variables that can change which program runs. Remove them, or set them inside the command (env NAME=value cmd).", true
	case "command_invalid_env":
		return "The server refused the command's environment: names must use letters, digits and underscores, values must be strings of at most 4096 characters, and at most 64 variables are allowed.", true
	case utils.ApplicationSystemUserNotFound:
		return "the service token's application cannot run as that account on that server—run as an account bound to the application or as its own account, and check that it is provisioned there", true
	case "home_purge_removed":
		return "Deleting a home directory is no longer supported. Delete the user, optionally archiving the home directory.", true
	case "system_home_conflict":
		return "The home directory belongs to a different UID. Ask a server administrator to resolve its ownership before retrying.", true
	case utils.ServerUsernameGroupnameInvalid:
		return "the server account or group is not valid on this server, or you may not use it—name one with -u USERNAME or -g GROUPNAME where the command takes them, or use a work session that names an account", true
	case utils.WebFTPNameTooLong:
		return "the file or folder name is too long—a file name may be up to 128 characters, and a folder downloaded as an archive up to 124; rename it and try again", true
	case utils.WebFTPInvalidPath:
		return "the files are in different folders—transfer files from one folder at a time", true
	case utils.APINotFound:
		return "the requested resource was not found", true
	case utils.APIRateLimited:
		return "too many requests—please try again later", true
	case utils.APINotAcceptable:
		return "the server cannot produce a response in the format requested", true
	case utils.APIUnsupportedMediaType:
		return "the server does not support the request's content type", true
	case utils.AuthVerificationUnavailable:
		return "the server could not verify your credential right now—it was not rejected, so try again in a moment", true
	case utils.APICursorExpired:
		return "the search snapshot for this page expired—restart the search from the beginning", true
	case utils.APIInvalidCursor:
		return "the server rejected this page's cursor—restart the search from the beginning", true
	case utils.APISearchUnavailable:
		return "the search backend can't run this query right now—try again in a moment", true
	case utils.ServerPAMInstallUnsupported:
		return "alpamon-pam cannot be installed on this server—its operating system or package manager has no alpamon-pam package", true
	case utils.ServerPAMInstallRequiresSudoWithMFA:
		return "alpamon-pam needs sudo with MFA—turn on \"Use sudo with MFA\" in the workspace security settings and try again; a deployment that cannot complete the MFA step-up cannot install it from Alpacon", true
	case utils.ServerPAMInstallInProgress:
		return "an alpamon-pam install is already pending on this server—wait for it to finish", true
	case utils.WorkSessionTargetAccountAbsent:
		return "the account does not exist on at least one target server and will not be created there—drop that server or name a different account with --account", true
	case utils.WorkSessionTargetAccountNotReachable:
		return "on at least one target server, your roles don't allow you to use that account for this Work Session—ask for a group role on that server, or use --account to specify an account your roles allow you to use", true
	case utils.TargetAccountOtherPerson:
		return "that account belongs to another person on at least one target server, and no session may run as it—name your own account or a shared one with --account", true
	case utils.WorkSessionAgentSessionRequired:
		return "this CLI runs under an AI agent, and the work session is a user session—create an agent session with 'alpacon work-session create' and pass its ID with --work-session", true
	case "acl_command_unsupported_syntax":
		return "This pattern can't be saved because of its shell syntax.", true
	case utils.CommandACLMoved:
		return "command ACLs are now managed on the command pre-approval ledger, which this CLI cannot change yet—a Command ACL admin issues or revokes the entry under Pre-approved commands on the service token's page in the web console; a personal API token has no command list on the ledger", true
	}
	return "", false
}

// parseGateAndMissing reads the optional "gate" and "missing" a coded refusal carries beside
// "code"; cmd/iam's RBAC guidance reads them. "missing" may be one scope string or a list; either
// way it comes back as a slice, trimmed, with empty entries dropped.
func parseGateAndMissing(parsed map[string]any) (gate string, missing []string) {
	gate = stringField(parsed, "gate")
	switch v := parsed["missing"].(type) {
	case string:
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			missing = []string{trimmed}
		}
	case []any:
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				continue
			}
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				missing = append(missing, trimmed)
			}
		}
	}
	return gate, missing
}

func stringField(values map[string]any, field string) string {
	value, _ := values[field].(string)
	return strings.TrimSpace(value)
}

func truncateBody(s string) string {
	const maxLen = 200
	if len(s) > maxLen {
		return s[:maxLen] + "... (truncated)"
	}
	return s
}
