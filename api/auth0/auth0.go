package auth0

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/alpacax/alpacon-cli/config"
	"github.com/alpacax/alpacon-cli/pkg/httpclient"
	"github.com/alpacax/alpacon-cli/utils"
)

// rfc8628PollIntervalSeconds is both the default interval and the slow_down
// increment of RFC 8628 §3.5.
const rfc8628PollIntervalSeconds = 5

// maxDeviceCodeLifetimeSeconds keeps interval+slow_down and the seconds-to-Duration
// conversion from overflowing, including on 32-bit int.
const maxDeviceCodeLifetimeSeconds = math.MaxInt32 / 2

// maxRevokeErrorBody bounds the failed revoke's body read so a large body is never pulled into memory.
const maxRevokeErrorBody = 8 << 10

const (
	envPath        = "/api/auth/env"
	deviceCodePath = "/oauth/device/code"
	tokenPath      = "/oauth/token"
	revokePath     = "/oauth/revoke"
)

var (
	requestAccessTokenFunc = requestAccessToken

	// deviceTokenClient carries every device-code poll of one login and always verifies TLS.
	deviceTokenClient = httpclient.New(false)
)

// oauthError is the only refresh failure safe to retry with another scope; any other may have
// consumed the token. An HTTPStatusCode method would make callers read it as the workspace's answer.
type oauthError struct {
	Code       string
	Desc       string
	statusCode int
	retryAfter time.Duration
}

func (e *oauthError) Error() string {
	return fmt.Sprintf("error response from authentication server: %s - %s", e.Code, e.Desc)
}

// statusError is an answer without an OAuth code that names how long to wait before the next poll.
type statusError struct {
	error
	retryAfter time.Duration
}

func (e *statusError) Unwrap() error { return e.error }

// rateLimited reports a refusal that only waiting clears. Auth0 also sends its rate limit as
// access_denied, told apart from a denial by the description alone.
func (e *oauthError) rateLimited() bool {
	return e.statusCode == http.StatusTooManyRequests ||
		e.Code == "access_denied" && strings.Contains(strings.ToLower(e.Desc), "global limit has been reached")
}

// IsRefreshTokenRejected reports an OAuth refusal that requires a new login.
func IsRefreshTokenRejected(err error) bool {
	var oauthErr *oauthError
	if !errors.As(err, &oauthErr) || oauthErr.statusCode < http.StatusBadRequest || oauthErr.statusCode >= http.StatusInternalServerError {
		return false
	}
	if oauthErr.rateLimited() { // a new login cannot resolve it
		return false
	}
	switch oauthErr.Code {
	case "invalid_grant", "unauthorized_client", "invalid_request", "invalid_client", "access_denied":
		return true
	default:
		return false
	}
}

func FetchAuthEnv(workspaceURL string, httpClient *http.Client) (*AuthEnvResponse, error) {
	return fetchAuthEnv(context.Background(), workspaceURL, httpClient)
}

func fetchAuthEnv(ctx context.Context, workspaceURL string, httpClient *http.Client) (*AuthEnvResponse, error) {
	apiURL, err := utils.BuildURL(workspaceURL, envPath, map[string]string{"client": "cli"})
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", utils.GetUserAgent())

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, utils.WithRedirectStatus(err, resp)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < http.StatusOK || resp.StatusCode > http.StatusFound {
		return nil, utils.WithHTTPStatus(fmt.Errorf("response status: %s", resp.Status), resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var env AuthEnvResponse
	err = json.Unmarshal(body, &env)
	if err != nil {
		return nil, err
	}

	return &env, nil
}

// resolveOrgName returns the Auth0 organization name for the org scope: the server's schema
// name, which survives a workspace URL rename, or fallback when an older server omits it.
func resolveOrgName(envInfo *AuthEnvResponse, fallback string) string {
	if envInfo != nil && envInfo.Auth0.SchemaName != "" {
		return envInfo.Auth0.SchemaName
	}
	return fallback
}

// appendDeviceScope appends a `device:<id>` scope so the server can bind an MFA presence proof
// to this installation instead of an IP-based fingerprint that installations behind one egress IP
// would share. It travels as a scope because /oauth/device/code accepts only client_id, scope
// and audience.
//
// A malformed or empty identifier is dropped: the server ignores one failing
// config.IsValidDeviceID, and a value carrying a space would inject a second scope. Existing
// scopes are never reordered or rewritten.
func appendDeviceScope(scope, deviceID string) string {
	if !config.IsValidDeviceID(deviceID) {
		return scope
	}
	return scope + " device:" + deviceID
}

func deviceCodeScope(orgName, deviceID string) string {
	return appendDeviceScope(fmt.Sprintf("openid profile email offline_access cli org:%s", orgName), deviceID)
}

// refreshScope composes the scope for the refresh-token grant. Auth0 re-runs post-login actions
// on a refresh, so the device identifier must be sent there too.
func refreshScope(orgName, deviceID string) string {
	return appendDeviceScope(fmt.Sprintf("cli org:%s", orgName), deviceID)
}

// currentDeviceID returns this installation's device identifier, or "" when it
// cannot be read or created. The identifier is an optional hardening signal, so
// a failure here degrades to the server-side fingerprint fallback instead of
// blocking the login.
func currentDeviceID() string {
	deviceID, err := config.GetOrCreateDeviceID()
	if err != nil {
		return ""
	}
	return deviceID
}

func RequestDeviceCode(workspaceName string, httpClient *http.Client, envInfo *AuthEnvResponse) (*DeviceCodeResponse, error) {
	scope := deviceCodeScope(resolveOrgName(envInfo, workspaceName), currentDeviceID())
	return requestDeviceCode(httpClient, envInfo, scope, envInfo.Auth0.Audience)
}

// RequestSignerDeviceCode authorizes the signer's audience with the login's org
// scope but no offline_access: the signer's API grants no refresh token.
func RequestSignerDeviceCode(workspaceName string, httpClient *http.Client, envInfo *AuthEnvResponse, audience string) (*DeviceCodeResponse, error) {
	scope := signerDeviceCodeScope(resolveOrgName(envInfo, workspaceName), currentDeviceID())
	return requestDeviceCode(httpClient, envInfo, scope, audience)
}

// signerDeviceCodeScope is deviceCodeScope without offline_access.
func signerDeviceCodeScope(orgName, deviceID string) string {
	return appendDeviceScope(fmt.Sprintf("openid profile email cli org:%s", orgName), deviceID)
}

// sendToSignInService sends req and always verifies the certificate: --insecure covers the
// workspace, not the service that issues and receives login credentials.
func sendToSignInService(httpClient *http.Client, req *http.Request) (*http.Response, error) {
	resp, err := httpclient.Verifying(httpClient).Do(req)
	if opErr, ok := errors.AsType[*net.OpError](err); ok && opErr.Op == "proxyconnect" {
		return resp, err // the proxy's certificate failed, not the service's
	}
	if certErr, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return resp, fmt.Errorf("could not verify the certificate of the sign-in service %s, which --insecure does not cover: %w", req.URL.Host, certErr)
	}
	return resp, err
}

func requestDeviceCode(httpClient *http.Client, envInfo *AuthEnvResponse, scope, audience string) (*DeviceCodeResponse, error) {
	data := map[string]string{
		"client_id": envInfo.Auth0.ClientID,
		"scope":     scope,
		"audience":  audience,
	}

	jsonData, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}

	apiURL, err := utils.BuildURL("https://"+envInfo.Auth0.Domain, deviceCodePath, nil)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodPost, apiURL, bytes.NewBuffer(jsonData))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := sendToSignInService(httpClient, req)
	if err != nil {
		return nil, utils.WithRedirectStatus(err, resp)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("server returned error: %v", resp.StatusCode)
	}

	var deviceCode DeviceCodeResponse
	err = json.NewDecoder(resp.Body).Decode(&deviceCode)
	if err != nil {
		return nil, err
	}

	return &deviceCode, nil
}

func evaluatePollResponse(err error, interval int) (int, bool) {
	var oauthErr *oauthError
	if !errors.As(err, &oauthErr) {
		return 0, false
	}
	switch oauthErr.Code {
	case "authorization_pending":
		return interval, true
	case "slow_down":
		return interval + rfc8628PollIntervalSeconds, true
	default:
		return 0, false
	}
}

// isTransientPollFailure reports whether a device-code poll got no answer to the grant: a failed
// connection other than a rejected certificate, a rate limit or a server error.
func isTransientPollFailure(err error) bool {
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return false
	}
	status := utils.HTTPStatusCode(err)
	if oauthErr, ok := errors.AsType[*oauthError](err); ok {
		if oauthErr.rateLimited() {
			return true
		}
		status = oauthErr.statusCode
	}
	if status == 0 {
		_, transport := errors.AsType[*url.Error](err)
		return transport
	}
	return status >= http.StatusInternalServerError
}

func devicePollInterval(interval int) int {
	if interval <= 0 {
		return rfc8628PollIntervalSeconds
	}
	return interval
}

func PollForToken(deviceCodeRes *DeviceCodeResponse, envInfo *AuthEnvResponse) (*TokenResponse, error) {
	startTime := time.Now()
	lifetime := min(max(deviceCodeRes.ExpiresIn, 0), maxDeviceCodeLifetimeSeconds)
	interval := min(devicePollInterval(deviceCodeRes.Interval), lifetime+1)
	timeoutErr := ErrDeviceCodeTimedOut
	// Ends a request still in flight when the code expires; the loop checks only between polls.
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(lifetime)*time.Second)
	defer cancel()

	spinner := utils.NewSpinner("Waiting for authentication...")
	spinner.Start()
	defer spinner.Stop()

	failures := 0
	for {
		if time.Since(startTime).Seconds() > float64(lifetime) {
			return nil, timeoutErr
		}

		tokenResponse, err := requestAccessTokenFunc(ctx, deviceCodeRes.DeviceCode, envInfo)
		if err != nil {
			if ctx.Err() != nil {
				return nil, timeoutErr
			}
			var retryAfter time.Duration
			oauthErr, ok := errors.AsType[*oauthError](err)
			if ok {
				retryAfter = oauthErr.retryAfter
			} else if statusErr, ok := errors.AsType[*statusError](err); ok {
				retryAfter = statusErr.retryAfter
			}
			if next, retry := evaluatePollResponse(err, interval); retry {
				interval = next
				failures = 0
				tick := time.Duration(interval) * time.Second
				wait := max(tick, utils.NextPollBackoff(tick, 0, retryAfter)) // Retry-After never shortens the interval
				if time.Since(startTime)+wait > time.Duration(lifetime)*time.Second {
					if oauthErr.rateLimited() {
						return nil, mapAuth0Error(err)
					}
					return nil, timeoutErr
				}
				time.Sleep(wait)
				continue
			}
			if failures++; failures < utils.MaxConsecutivePollFailures && isTransientPollFailure(err) {
				tick := time.Duration(interval) * time.Second
				wait := max(tick, utils.NextPollBackoff(tick, failures-1, retryAfter))
				if time.Since(startTime)+wait <= time.Duration(lifetime)*time.Second {
					time.Sleep(wait)
					continue
				}
			}
			return nil, mapAuth0Error(err)
		}

		return tokenResponse, nil
	}
}

// Sentinels for the device-code endings a caller may word its own remedy for;
// the text is what 'alpacon login' prints.
var (
	ErrDeviceCodeTimedOut    = errors.New("authentication timed out. Please restart the login process")
	ErrDeviceCodeDenied      = errors.New("authentication was denied. You may have cancelled the browser prompt")
	ErrDeviceCodeExpired     = errors.New("authentication session expired. Please run 'alpacon login' again")
	ErrDeviceCodeRateLimited = errors.New("the sign-in service is limiting requests right now. Run 'alpacon login' again shortly")
)

func mapAuth0Error(err error) error {
	var oauthErr *oauthError
	if !errors.As(err, &oauthErr) {
		return err
	}
	if oauthErr.rateLimited() {
		return ErrDeviceCodeRateLimited
	}
	// A description can include account details. Only show the CLI's own guidance.
	switch oauthErr.Code {
	case "access_denied":
		switch {
		case oauthErr.Desc == "Sign in with your original sign-in method.":
			return utils.Reword(ErrDeviceCodeDenied, "this email is already used by another Alpacon account. Run 'alpacon login' again and sign in the way you first signed up, such as with Google or a password")
		case oauthErr.Desc == "Please verify your email address. We could not send the verification email just now, so please try again shortly.":
			return utils.Reword(ErrDeviceCodeDenied, "we couldn't send the verification email. Run 'alpacon login' again shortly")
		case strings.HasPrefix(oauthErr.Desc, "Please verify your email address."):
			return utils.Reword(ErrDeviceCodeDenied, "your email address isn't verified yet. Verify it, then run 'alpacon login' again")
		case oauthErr.Desc == "signed_out":
			return utils.Reword(ErrDeviceCodeDenied, "you've been signed out. Sign in again in your browser, then run 'alpacon login' again")
		case oauthErr.Desc == "You signed out other devices. Sign in again to approve this one.":
			return utils.Reword(ErrDeviceCodeDenied, "you signed out other devices. Sign in again in your browser, then run 'alpacon login' again")
		}
		return ErrDeviceCodeDenied
	case "expired_token":
		return ErrDeviceCodeExpired
	default:
		return fmt.Errorf("error response from authentication server: %s", oauthErr.Code)
	}
}

// RefreshAccessToken serializes the complete grant against the login the caller loaded.
func RefreshAccessToken(workspaceURL string, httpClient *http.Client, started config.Config) (*TokenResponse, error) {
	stop := utils.ProtectRefreshOnSignal()
	defer stop()
	var response *TokenResponse
	var sent string
	renewed, err := config.RefreshAuth0Token(started, func(ctx context.Context, refreshToken string) (config.RenewedToken, error) {
		sent = refreshToken
		envInfo, err := fetchAuthEnv(ctx, workspaceURL, httpClient)
		if err != nil {
			return config.RenewedToken{}, err
		}
		orgName := resolveOrgName(envInfo, "")
		if orgName == "" {
			orgName, err = extractSubdomain(workspaceURL)
			if err != nil {
				return config.RenewedToken{}, err
			}
		}
		response, err = refreshWithDeviceScopeFallback(ctx, envInfo, httpClient, refreshToken, orgName)
		if err != nil {
			return config.RenewedToken{}, err
		}
		return config.RenewedToken{AccessToken: response.AccessToken, RefreshToken: response.RefreshToken, ExpiresIn: response.ExpiresIn}, nil
	})
	if err != nil {
		// Without rotation a failed save only makes the next command renew again.
		// A rotated token must reach disk before another process can use the login.
		if renewed.AccessToken == "" || (renewed.RefreshToken != "" && renewed.RefreshToken != sent) {
			return nil, err
		}
		utils.CliWarning("Could not save the refreshed access token, so the next command will refresh it again: %s", err)
	}
	if response == nil {
		response = &TokenResponse{TokenType: "Bearer"}
	}
	response.AccessToken = renewed.AccessToken
	response.RefreshToken = renewed.RefreshToken
	response.ExpiresIn = renewed.ExpiresIn
	return response, nil
}

// refreshWithDeviceScopeFallback runs the refresh-token grant with the device scope and retries
// once without it when the server refuses that scope (see isDeviceScopeRefusal).
//
// A login made before the device scope shipped holds a refresh token granted without
// `device:<id>`, and RFC 6749 §6 lets the server reject a refresh asking for more than the
// original grant, so an unconditional device scope could lock out every such installation.
// Never sending it on refresh fails too: the server keys the stored MFA claim by whether the
// identifier was sent, so a login with it and a refresh without it lose presence. The fallback
// therefore runs per exchange and costs one extra round-trip only when the server refuses the
// scope.
func refreshWithDeviceScopeFallback(ctx context.Context, envInfo *AuthEnvResponse, httpClient *http.Client, refreshToken, orgName string) (*TokenResponse, error) {
	scope := refreshScope(orgName, currentDeviceID())
	fallbackScope := refreshScope(orgName, "")

	tokenRes, err := requestRefreshedToken(ctx, envInfo, httpClient, refreshToken, scope)
	if err == nil || scope == fallbackScope {
		// Either it worked, or there was no device scope to drop and a retry
		// would send the identical request.
		return tokenRes, err
	}

	// Retry only a refusal the server actually sent back, and only one whose
	// code says the scope is what it refused. A transport or decoding failure
	// leaves it unknown whether the exchange was processed, and replaying it
	// could spend a refresh token the server already rotated.
	var oauthErr *oauthError
	if !errors.As(err, &oauthErr) || !isDeviceScopeRefusal(oauthErr.Code) {
		return nil, err
	}

	utils.CliDebug("The authentication server rejected the refresh request that included this installation's device scope (%s). "+
		"Retrying without it; MFA presence falls back to the server-side fingerprint until the next 'alpacon login'.", oauthErr.Code)

	return requestRefreshedToken(ctx, envInfo, httpClient, refreshToken, fallbackScope)
}

// isDeviceScopeRefusal reports whether an OAuth error code is the server declining the requested
// scope—the one refusal dropping `device:<id>` can fix.
//
// It is an allowlist because the codes to skip are not enumerable: Auth0 reports a rate limit as
// `too_many_requests` and also as `access_denied` with "Global limit has been reached", and a
// retry against a throttled endpoint doubles its load.
//
//   - invalid_scope is RFC 6749 §5.2's name for a scope exceeding the original grant.
//   - invalid_request covers a server that treats an unknown scope token as a bad parameter. It is
//     speculative, kept because a needless retry costs one request while a missed refusal
//     degrades presence keying for the whole login.
//
// access_denied stays out: it also carries policy denials, and retrying without the identifier
// could turn a denial made because of the device into a success. Transient codes (server_error,
// temporarily_unavailable) and codes a scope cannot change (invalid_grant, invalid_client,
// unauthorized_client, unsupported_grant_type) stay out too. Add a code only once it is observed
// refusing this scope; a missed one silently degrades presence keying to the IP fingerprint for
// the life of the login.
func isDeviceScopeRefusal(code string) bool {
	switch code {
	case "invalid_scope", "invalid_request":
		return true
	default:
		return false
	}
}

// requestRefreshedToken exchanges a refresh token for a new access token under
// the given scope. It neither reads nor writes the stored config, so the caller
// can attempt more than one scope before committing a result.
func requestRefreshedToken(ctx context.Context, envInfo *AuthEnvResponse, httpClient *http.Client, refreshToken, scope string) (*TokenResponse, error) {
	data := map[string]string{
		"grant_type":    "refresh_token",
		"client_id":     envInfo.Auth0.ClientID,
		"refresh_token": refreshToken,
		"scope":         scope,
	}

	jsonData, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}

	apiURL, err := utils.BuildURL("https://"+envInfo.Auth0.Domain, tokenPath, nil)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", apiURL, bytes.NewBuffer(jsonData))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/json")

	resp, err := sendToSignInService(httpClient, req)
	if err != nil {
		return nil, utils.WithRedirectStatus(err, resp)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var tokenRes TokenResponse
	err = json.Unmarshal(body, &tokenRes)
	if err != nil {
		return nil, err
	}

	if tokenRes.Error != "" {
		return nil, &oauthError{Code: tokenRes.Error, Desc: tokenRes.ErrorDesc, statusCode: resp.StatusCode}
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("response status: %s", resp.Status)
	}
	if tokenRes.AccessToken == "" {
		return nil, fmt.Errorf("authentication server returned an empty access token")
	}

	return &tokenRes, nil
}

// RevokeToken revokes refreshToken at the Auth0 domain envInfo names.
func RevokeToken(httpClient *http.Client, envInfo *AuthEnvResponse, refreshToken string) error {
	apiURL, err := utils.BuildURL("https://"+envInfo.Auth0.Domain, revokePath, nil)
	if err != nil {
		return fmt.Errorf("invalid Auth0 domain: %w", err)
	}
	data := map[string]string{
		"client_id": envInfo.Auth0.ClientID,
		"token":     refreshToken,
	}

	jsonData, err := json.Marshal(data)
	if err != nil {
		return err
	}

	req, err := http.NewRequest(http.MethodPost, apiURL, bytes.NewBuffer(jsonData))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := sendToSignInService(httpClient, req)
	if err != nil {
		return utils.WithRedirectStatus(err, resp)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, maxRevokeErrorBody))
		return fmt.Errorf("failed to revoke token. Status: %s, Body: %s", resp.Status, string(bodyBytes))
	}

	return nil
}

func requestAccessToken(ctx context.Context, deviceCode string, envInfo *AuthEnvResponse) (*TokenResponse, error) {
	data := map[string]string{
		"grant_type":  "urn:ietf:params:oauth:grant-type:device_code",
		"device_code": deviceCode,
		"client_id":   envInfo.Auth0.ClientID,
	}
	jsonData, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}

	apiURL, err := utils.BuildURL("https://"+envInfo.Auth0.Domain, tokenPath, nil)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, bytes.NewBuffer(jsonData))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/json")

	resp, err := sendToSignInService(deviceTokenClient, req)
	if err != nil {
		return nil, utils.WithRedirectStatus(err, resp)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	answered := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= http.StatusInternalServerError
	if err != nil && !answered { // typed as a transport failure, so the poll goes on
		return nil, &url.Error{Op: "Post", URL: apiURL, Err: err}
	}

	retryAfter := utils.RetryAfterFromHeader(resp.Header)
	var tokenRes TokenResponse
	decodeErr := json.Unmarshal(body, &tokenRes)
	if decodeErr == nil && tokenRes.Error != "" {
		return nil, &oauthError{Code: tokenRes.Error, Desc: tokenRes.ErrorDesc, statusCode: resp.StatusCode, retryAfter: retryAfter}
	}
	if resp.StatusCode == http.StatusTooManyRequests { // a rate limit even when the body does not say so
		return nil, &oauthError{Code: "too_many_requests", statusCode: resp.StatusCode, retryAfter: retryAfter}
	}
	// A gateway in front of the service answers in HTML, so the status is read before the decode error.
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		statusErr := utils.WithHTTPStatus(fmt.Errorf("response status: %s", resp.Status), resp.StatusCode)
		return nil, &statusError{error: statusErr, retryAfter: retryAfter}
	}
	if decodeErr != nil {
		return nil, decodeErr
	}
	if tokenRes.AccessToken == "" {
		return nil, errors.New("authentication server returned an empty access token")
	}

	return &tokenRes, nil
}

func extractSubdomain(workspaceURL string) (string, error) {
	parsedURL, err := url.Parse(workspaceURL)
	if err != nil {
		return "", fmt.Errorf("invalid URL format: %w", err)
	}

	parts := strings.Split(parsedURL.Host, ".")
	if len(parts) < 3 {
		return "", fmt.Errorf("invalid workspace URL: Subdomain is required")
	}

	return parts[0], nil
}
