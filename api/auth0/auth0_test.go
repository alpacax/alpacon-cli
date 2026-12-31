package auth0

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/alpacax/alpacon-cli/config"
	"github.com/alpacax/alpacon-cli/pkg/httpclient"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testDeviceID = "0f6f3f2e-2a9d-4a1e-8f2b-1c2d3e4f5a6b"

	refreshSuccessBody = `{"access_token":"new-access-token","expires_in":3600,"token_type":"Bearer"}`
	fallbackScope      = "cli org:myws"
)

type tokenRequest struct {
	GrantType string `json:"grant_type"`
	Scope     string `json:"scope"`
}

// refreshServer stands in for Auth0: it serves the workspace's auth env and the
// token endpoint, records every exchange, and answers each one however the test
// tells it to.
type refreshServer struct {
	*httptest.Server

	mu       sync.Mutex
	requests []tokenRequest
	respond  func(tokenRequest) (int, string)
}

func TestAppendDeviceScope(t *testing.T) {
	t.Parallel()
	const base = "openid profile email offline_access cli org:myws"

	tests := []struct {
		name     string
		deviceID string
		expected string
	}{
		{
			name:     "Well-formed identifier is appended last",
			deviceID: testDeviceID,
			expected: base + " device:" + testDeviceID,
		},
		{
			name:     "Missing identifier leaves the scope untouched",
			deviceID: "",
			expected: base,
		},
		{
			name:     "Too short for the Auth0 action pattern is dropped",
			deviceID: "abc1234",
			expected: base,
		},
		{
			name:     "Too long for the Auth0 action pattern is dropped",
			deviceID: strings.Repeat("a", 65),
			expected: base,
		},
		{
			name:     "Illegal character is dropped",
			deviceID: "not_a_valid_id",
			expected: base,
		},
		{
			name:     "Embedded space cannot inject a second scope",
			deviceID: "abcd1234 admin",
			expected: base,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, appendDeviceScope(base, tt.deviceID))
		})
	}
}

func TestDeviceCodeScope(t *testing.T) {
	t.Parallel()
	assert.Equal(t,
		"openid profile email offline_access cli org:myws device:"+testDeviceID,
		deviceCodeScope("myws", testDeviceID),
	)
	assert.Equal(t,
		"openid profile email offline_access cli org:myws",
		deviceCodeScope("myws", ""),
	)
}

func TestRefreshScope(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "cli org:myws device:"+testDeviceID, refreshScope("myws", testDeviceID))
	assert.Equal(t, "cli org:myws", refreshScope("myws", ""))
}

// TestCurrentDeviceID_StableAcrossCalls pins that both scope builders see the
// same identifier on every invocation of the CLI.
func TestCurrentDeviceID_StableAcrossCalls(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	first := currentDeviceID()
	require.True(t, config.IsValidDeviceID(first), "device id must satisfy the Auth0 action pattern: %q", first)
	assert.Equal(t, first, currentDeviceID())
}

func TestResolveOrgName(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		envInfo  *AuthEnvResponse
		fallback string
		expected string
	}{
		{
			name: "Server-provided schema name wins over the fallback label",
			envInfo: &AuthEnvResponse{
				Auth0: Auth0Config{Method: "auth0", SchemaName: "frozen-name"},
			},
			fallback: "renamed-label",
			expected: "frozen-name",
		},
		{
			name: "Older server without schema name falls back to the label",
			envInfo: &AuthEnvResponse{
				Auth0: Auth0Config{Method: "auth0"},
			},
			fallback: "myworkspace",
			expected: "myworkspace",
		},
		{
			name:     "Nil env info falls back to the label",
			envInfo:  nil,
			fallback: "myworkspace",
			expected: "myworkspace",
		},
		{
			name: "Empty fallback stays empty when the server omits the field",
			envInfo: &AuthEnvResponse{
				Auth0: Auth0Config{Method: "auth0"},
			},
			fallback: "",
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, resolveOrgName(tt.envInfo, tt.fallback))
		})
	}
}

func TestFetchAuthEnv(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name             string
		responseBody     string
		expectSchemaName string
	}{
		{
			name: "Server provides the frozen schema name",
			responseBody: `{
				"auth0": {
					"method": "auth0",
					"client_id": "client123",
					"domain": "auth.example.com",
					"audience": "https://api.example.com/",
					"schema_name": "frozen-name",
					"workspace_id": "8b0f2c8e-0000-0000-0000-000000000000"
				},
				"language": "en"
			}`,
			expectSchemaName: "frozen-name",
		},
		{
			name: "Older server omits the schema name",
			responseBody: `{
				"auth0": {
					"method": "auth0",
					"client_id": "client123",
					"domain": "auth.example.com",
					"audience": "https://api.example.com/"
				},
				"language": "en"
			}`,
			expectSchemaName: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/auth/env/", r.URL.Path)
				assert.Equal(t, "cli", r.URL.Query().Get("client"))
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tt.responseBody))
			}))
			defer ts.Close()

			envInfo, err := FetchAuthEnv(ts.URL, ts.Client())
			require.NoError(t, err)
			assert.Equal(t, "auth0", envInfo.Auth0.Method)
			assert.Equal(t, "client123", envInfo.Auth0.ClientID)
			assert.Equal(t, tt.expectSchemaName, envInfo.Auth0.SchemaName)
		})
	}
}

func TestFetchAuthEnvSurfaces(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name             string
		surfaces         string
		expectKubernetes bool
	}{
		{name: "kubernetes on", surfaces: `,"surfaces":{"kubernetes":true}`, expectKubernetes: true},
		{name: "kubernetes off", surfaces: `,"surfaces":{"kubernetes":false}`},
		{name: "older server omits surfaces", surfaces: ""},
		{name: "surfaces without kubernetes", surfaces: `,"surfaces":{}`},
		{name: "surfaces null", surfaces: `,"surfaces":null`},
		{name: "surfaces not an object", surfaces: `,"surfaces":"yes"`},
		{name: "kubernetes not a bool", surfaces: `,"surfaces":{"kubernetes":"true"}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			body := `{"auth0":{"method":"auth0","client_id":"client123"},"language":"en"` + tt.surfaces + `}`
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(body))
			}))
			defer ts.Close()

			// A malformed surfaces value must not fail the fetch: login,
			// refresh, revoke and logout all decode this same response.
			envInfo, err := FetchAuthEnv(ts.URL, ts.Client())
			require.NoError(t, err)
			assert.Equal(t, "client123", envInfo.Auth0.ClientID)
			assert.Equal(t, tt.expectKubernetes, envInfo.Surfaces.Kubernetes)
		})
	}
}

func TestExtractSubdomain(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		url       string
		expected  string
		expectErr bool
	}{
		{
			name:     "Cloud workspace URL",
			url:      "https://myws.us1.alpacon.io",
			expected: "myws",
		},
		{
			name:      "Host without a subdomain",
			url:       "https://example.io",
			expectErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			subdomain, err := extractSubdomain(tt.url)
			if tt.expectErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.expected, subdomain)
		})
	}
}

func TestIsRefreshTokenRejected(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		status int
		code   string
		desc   string
		want   bool
	}{
		{name: "Invalid grant", status: http.StatusBadRequest, code: "invalid_grant", want: true},
		{name: "Unauthorized client", status: http.StatusUnauthorized, code: "unauthorized_client", want: true},
		{name: "Invalid request", status: http.StatusBadRequest, code: "invalid_request", want: true},
		{name: "Invalid client", status: http.StatusUnauthorized, code: "invalid_client", want: true},
		{name: "Access denied", status: http.StatusForbidden, code: "access_denied", want: true},
		{name: "Rate-limited access denied", status: http.StatusTooManyRequests, code: "access_denied", desc: "Global limit has been reached"},
		{name: "Lowercase rate-limited access denied", status: http.StatusForbidden, code: "access_denied", desc: "global limit has been reached"},
		{name: "Invalid scope", status: http.StatusBadRequest, code: "invalid_scope"},
		{name: "Rate limit", status: http.StatusTooManyRequests, code: "too_many_requests"},
		{name: "Rate limit reported as access denied", status: http.StatusTooManyRequests, code: "access_denied", desc: "Too many requests"},
		{name: "Rate limit reported as invalid grant", status: http.StatusTooManyRequests, code: "invalid_grant"},
		{name: "Server error", status: http.StatusInternalServerError, code: "invalid_grant"},
		{name: "Success status", status: http.StatusOK, code: "invalid_grant"},
		{name: "Redirect status", status: http.StatusFound, code: "invalid_grant"},
		{name: "Missing status", code: "invalid_grant"},
		{name: "Description alone", status: http.StatusBadRequest, code: "server_error", desc: "invalid_grant"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := &oauthError{Code: tt.code, Desc: tt.desc, statusCode: tt.status}
			assert.Equal(t, tt.want, IsRefreshTokenRejected(err))
			assert.Equal(t, tt.want, IsRefreshTokenRejected(fmt.Errorf("x: %w", err)))
		})
	}
	assert.False(t, IsRefreshTokenRejected(nil), "a missing error does not reject the refresh token")
	assert.False(t, IsRefreshTokenRejected(fmt.Errorf("invalid_grant")), "untyped error text does not reject the refresh token")
}

func newRefreshServer(t *testing.T, respond func(tokenRequest) (int, string)) *refreshServer {
	t.Helper()
	server := &refreshServer{respond: respond}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/auth/env/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"auth0":{"method":"auth0","client_id":"client123","domain":"`+
			strings.TrimPrefix(server.URL, "https://")+
			`","audience":"https://api.example.com/","schema_name":"myws"},"language":"en"}`)
	})
	mux.HandleFunc("/oauth/token/", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if !assert.NoError(t, err) {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var request tokenRequest
		if err = json.Unmarshal(body, &request); !assert.NoError(t, err) {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		server.mu.Lock()
		server.requests = append(server.requests, request)
		server.mu.Unlock()

		status, payload := server.respond(request)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, payload)
	})

	server.Server = httptest.NewTLSServer(mux)
	t.Cleanup(server.Close)
	return server
}

func (s *refreshServer) exchanges() []tokenRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]tokenRequest(nil), s.requests...)
}

func oauthErrorBody(code, description string) string {
	return `{"error":"` + code + `","error_description":"` + description + `"}`
}

// rejectDeviceScopeWith refuses, under code, a refresh asking for the device scope, as a server
// applying RFC 6749 §6 would to a grant made before that scope shipped.
func rejectDeviceScopeWith(code string) func(tokenRequest) (int, string) {
	return func(request tokenRequest) (int, string) {
		if strings.Contains(request.Scope, "device:") {
			return http.StatusForbidden, oauthErrorBody(code, "the requested scope exceeds the original grant")
		}
		return http.StatusOK, refreshSuccessBody
	}
}

// setupRefreshConfig points the CLI at server with a logged-in config, so
// RefreshAccessToken has a refresh token to exchange and somewhere to store the
// access token it gets back.
func setupRefreshConfig(t *testing.T, server *refreshServer) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	require.NoError(t, config.CreateConfig(
		server.URL, "myws",
		"", "", "old-access-token", "refresh-token",
		"alpacon.io", 3600, false,
	))
}

func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	_, stderr := testutil.CaptureOutput(t, fn)
	return stderr
}

// TestRefreshAccessToken_RetriesWithoutTheDeviceScopeWhenRejected: a refresh token granted
// before the device scope shipped may be refused with it, and without the retry every such
// installation would be logged out at its next token expiry.
func TestRefreshAccessToken_RetriesWithoutTheDeviceScopeWhenRejected(t *testing.T) {
	server := newRefreshServer(t, rejectDeviceScopeWith("invalid_scope"))
	setupRefreshConfig(t, server)

	tokenRes, err := RefreshAccessToken(server.URL, server.Client(), loadedRefreshConfig(t))
	require.NoError(t, err)
	assert.Equal(t, "new-access-token", tokenRes.AccessToken)

	exchanges := server.exchanges()
	require.Len(t, exchanges, 2, "the device scope is attempted first and retried without it")
	assert.Equal(t, "refresh_token", exchanges[0].GrantType)
	assert.Contains(t, exchanges[0].Scope, "device:")
	assert.Equal(t, fallbackScope, exchanges[1].Scope, "the retry drops only the device scope")

	// The refreshed token reached the config, so the next command is authenticated.
	storedConfig, err := config.LoadConfig()
	require.NoError(t, err)
	assert.Equal(t, "new-access-token", storedConfig.AccessToken)
}

// TestRefreshAccessToken_RetriesEveryScopeShapedRefusal walks the codes a server can use to
// refuse the requested scope: invalid_scope (RFC 6749 §5.2) and invalid_request.
func TestRefreshAccessToken_RetriesEveryScopeShapedRefusal(t *testing.T) {
	for _, code := range []string{"invalid_scope", "invalid_request"} {
		t.Run(code, func(t *testing.T) {
			server := newRefreshServer(t, rejectDeviceScopeWith(code))
			setupRefreshConfig(t, server)

			tokenRes, err := RefreshAccessToken(server.URL, server.Client(), loadedRefreshConfig(t))
			require.NoError(t, err)
			assert.Equal(t, "new-access-token", tokenRes.AccessToken)

			exchanges := server.exchanges()
			require.Len(t, exchanges, 2, "the device scope is attempted first and retried without it")
			assert.Equal(t, fallbackScope, exchanges[1].Scope, "the retry drops only the device scope")
		})
	}
}

// TestRefreshAccessToken_DoesNotRetryARefusalTheScopeCannotFix: a rate limit is the case that
// forced the allowlist, since a retry doubles the load on a throttled endpoint and cannot succeed.
// Auth0 reports it as `too_many_requests` and as `access_denied` with "Global limit has been
// reached", so the decision cannot be a list of codes to skip.
func TestRefreshAccessToken_DoesNotRetryARefusalTheScopeCannotFix(t *testing.T) {
	tests := []struct {
		name   string
		status int
		code   string
		desc   string
	}{
		{
			name:   "Rate limit",
			status: http.StatusTooManyRequests,
			code:   "too_many_requests",
			desc:   "global limit has been reached",
		},
		{
			name:   "Rate limit reported as a denial",
			status: http.StatusInternalServerError,
			code:   "access_denied",
			desc:   "global limit has been reached",
		},
		{
			name:   "Expired refresh token",
			status: http.StatusForbidden,
			code:   "invalid_grant",
			desc:   "the refresh token is expired",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newRefreshServer(t, func(tokenRequest) (int, string) {
				return tt.status, oauthErrorBody(tt.code, tt.desc)
			})
			setupRefreshConfig(t, server)

			_, err := RefreshAccessToken(server.URL, server.Client(), loadedRefreshConfig(t))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.code, "the server's own refusal must reach the caller unchanged")

			exchanges := server.exchanges()
			require.Len(t, exchanges, 1, "a refusal the scope cannot fix must not be sent a second time")
			assert.Contains(t, exchanges[0].Scope, "device:", "a retry has to have been possible for this to mean anything")
		})
	}
}

// TestRefreshAccessToken_FallbackIsObservable pins that the fallback leaves a trace; otherwise a
// permanently broken device scope would look exactly like a working one.
func TestRefreshAccessToken_FallbackIsObservable(t *testing.T) {
	server := newRefreshServer(t, rejectDeviceScopeWith("invalid_scope"))
	setupRefreshConfig(t, server)
	t.Setenv(utils.DebugEnvVar, "1")

	var err error
	stderr := captureStderr(t, func() {
		_, err = RefreshAccessToken(server.URL, server.Client(), loadedRefreshConfig(t))
	})
	require.NoError(t, err)
	assert.Contains(t, stderr, "device scope")
	assert.Contains(t, stderr, "invalid_scope", "the server's own refusal code is what makes the line actionable")
}

// TestRefreshAccessToken_FallbackIsQuietWithoutTheDebugSwitch: the fallback fires on every
// refresh for installations that predate the scope, and they cannot act on a warning.
func TestRefreshAccessToken_FallbackIsQuietWithoutTheDebugSwitch(t *testing.T) {
	server := newRefreshServer(t, rejectDeviceScopeWith("invalid_scope"))
	setupRefreshConfig(t, server)
	t.Setenv(utils.DebugEnvVar, "")

	var err error
	stderr := captureStderr(t, func() {
		_, err = RefreshAccessToken(server.URL, server.Client(), loadedRefreshConfig(t))
	})
	require.NoError(t, err)
	assert.Empty(t, stderr)
}

// TestRefreshAccessToken_KeepsTheDeviceScopeWhenAccepted pins that the fallback
// costs nothing once a login has been made with the scope in the grant.
func TestRefreshAccessToken_KeepsTheDeviceScopeWhenAccepted(t *testing.T) {
	server := newRefreshServer(t, func(tokenRequest) (int, string) {
		return http.StatusOK, refreshSuccessBody
	})
	setupRefreshConfig(t, server)

	tokenRes, err := RefreshAccessToken(server.URL, server.Client(), loadedRefreshConfig(t))
	require.NoError(t, err)
	assert.Equal(t, "new-access-token", tokenRes.AccessToken)

	exchanges := server.exchanges()
	require.Len(t, exchanges, 1, "a refresh the server accepts must not be sent twice")
	assert.Contains(t, exchanges[0].Scope, "device:")
}

func TestRefreshAccessToken_DoesNotFileTheTokenUnderAnotherLogin(t *testing.T) {
	server := newRefreshServer(t, func(tokenRequest) (int, string) {
		return http.StatusOK, refreshSuccessBody
	})
	setupRefreshConfig(t, server)
	started := loadedRefreshConfig(t)
	// Another shell logged in to a self-hosted workspace before the lock was acquired.
	require.NoError(t, config.CreateConfig("https://alpacon.example.com", "self-hosted", "api-key", "", "", "", "", 0, false))

	tokenRes, err := RefreshAccessToken(server.URL, server.Client(), started)

	require.ErrorIs(t, err, config.ErrLoginChanged)
	assert.Nil(t, tokenRes)
	assert.Empty(t, server.exchanges())
	storedConfig, err := config.LoadConfig()
	require.NoError(t, err)
	assert.Empty(t, storedConfig.AccessToken)
	assert.Equal(t, "api-key", storedConfig.Token)
}

// Serial: each case sets HOME.
func TestRefreshAccessTokenDoesNotExchangeAfterConfigRemoval(t *testing.T) {
	server := newRefreshServer(t, func(tokenRequest) (int, string) { return http.StatusOK, refreshSuccessBody })
	setupRefreshConfig(t, server)
	started := loadedRefreshConfig(t)
	path := filepath.Join(os.Getenv("HOME"), config.ConfigFileDir, config.ConfigFileName)
	require.NoError(t, os.Remove(path))
	token, err := RefreshAccessToken(server.URL, server.Client(), started)
	require.Error(t, err)
	assert.Nil(t, token)
	assert.Empty(t, server.exchanges())
}

// TestRefreshAccessToken_ReportsTheFallbackFailure: when the retry after a scope refusal fails
// for another reason, such as a revoked token, the user sees that failure, not the scope refusal.
func TestRefreshAccessToken_ReportsTheFallbackFailure(t *testing.T) {
	server := newRefreshServer(t, func(request tokenRequest) (int, string) {
		if strings.Contains(request.Scope, "device:") {
			return http.StatusForbidden, oauthErrorBody("invalid_scope", "the requested scope exceeds the original grant")
		}
		return http.StatusForbidden, oauthErrorBody("invalid_grant", "the refresh token is expired")
	})
	setupRefreshConfig(t, server)

	_, err := RefreshAccessToken(server.URL, server.Client(), loadedRefreshConfig(t))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid_grant")
	assert.Len(t, server.exchanges(), 2)
}

// TestRefreshAccessToken_DoesNotReplayAnUnansweredExchange pins that the retry
// is limited to a refusal the server actually sent. When the reply cannot be
// read it is unknown whether the exchange was processed, and replaying it could
// spend a refresh token the server has already rotated.
func TestRefreshAccessToken_DoesNotReplayAnUnansweredExchange(t *testing.T) {
	server := newRefreshServer(t, func(tokenRequest) (int, string) {
		return http.StatusBadGateway, "<html>upstream is down</html>"
	})
	setupRefreshConfig(t, server)

	_, err := RefreshAccessToken(server.URL, server.Client(), loadedRefreshConfig(t))
	require.Error(t, err)
	assert.Len(t, server.exchanges(), 1, "an unreadable reply must not be retried")
}

// TestRefreshAccessToken_DoesNotRetryWhenNoDeviceScopeWasSent pins that a
// refusal is not retried when the retry would send the identical request. The
// identifier is unavailable here—an unreadable file is how that happens in the
// field—so there was never a device scope to drop.
func TestRefreshAccessToken_DoesNotRetryWhenNoDeviceScopeWasSent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix file mode bits are not meaningful on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file permission checks")
	}
	server := newRefreshServer(t, func(tokenRequest) (int, string) {
		return http.StatusForbidden, oauthErrorBody("invalid_grant", "the refresh token is expired")
	})
	setupRefreshConfig(t, server)

	homeDir, err := os.UserHomeDir()
	require.NoError(t, err)
	deviceIDPath := filepath.Join(homeDir, config.ConfigFileDir, config.DeviceIDFileName)
	require.NoError(t, os.WriteFile(deviceIDPath, []byte(testDeviceID+"\n"), 0600))
	require.NoError(t, os.Chmod(deviceIDPath, 0000))
	t.Cleanup(func() { _ = os.Chmod(deviceIDPath, 0600) })
	require.Empty(t, currentDeviceID(), "the identifier must be unavailable for this test to mean anything")

	_, err = RefreshAccessToken(server.URL, server.Client(), loadedRefreshConfig(t))
	require.Error(t, err)
	assert.Len(t, server.exchanges(), 1, "there was no device scope to drop, so the retry would be identical")
}

func TestEvaluatePollResponse_DecidesRetryAndNextInterval(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		err          error
		interval     int
		wantRetry    bool
		wantInterval int
	}{
		{
			name:         "authorization_pending keeps polling at the same interval",
			err:          &oauthError{Code: "authorization_pending"},
			interval:     5,
			wantRetry:    true,
			wantInterval: 5,
		},
		{
			name:         "slow_down keeps polling and widens the interval by 5 seconds",
			err:          &oauthError{Code: "slow_down"},
			interval:     5,
			wantRetry:    true,
			wantInterval: 10,
		},
		{
			name:         "slow_down widens again on a repeated occurrence",
			err:          &oauthError{Code: "slow_down"},
			interval:     10,
			wantRetry:    true,
			wantInterval: 15,
		},
		{
			name:      "access_denied stops polling",
			err:       &oauthError{Code: "access_denied"},
			interval:  5,
			wantRetry: false,
		},
		{
			name:      "access_denied whose description mentions slow_down still stops",
			err:       &oauthError{Code: "access_denied", Desc: "slow_down your requests"},
			interval:  5,
			wantRetry: false,
		},
		{
			name:      "a non-oauth transport error stops polling",
			err:       fmt.Errorf("dial tcp: connection refused"),
			interval:  5,
			wantRetry: false,
		},
		{
			name:         "slow_down whose description mentions authorization_pending still widens",
			err:          &oauthError{Code: "slow_down", Desc: "see authorization_pending"},
			interval:     5,
			wantRetry:    true,
			wantInterval: 10,
		},
		{
			name:         "slow_down widens past what an arbitrary cap would allow",
			err:          &oauthError{Code: "slow_down"},
			interval:     299,
			wantRetry:    true,
			wantInterval: 304,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			interval, retry := evaluatePollResponse(tt.err, tt.interval)
			assert.Equal(t, tt.wantRetry, retry)
			assert.Equal(t, tt.wantInterval, interval)
		})
	}
}

func TestDevicePollInterval_DefaultsNonPositiveToRFCMinimum(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		interval int
		want     int
	}{
		{name: "positive interval is kept", interval: 8, want: 8},
		{name: "zero interval defaults to the RFC minimum", interval: 0, want: 5},
		{name: "negative interval defaults to the RFC minimum", interval: -1, want: 5},
		{name: "an interval well past any RFC-typical value is preserved", interval: 301, want: 301},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, devicePollInterval(tt.interval))
		})
	}
}

func pollForTokenWithScript(t *testing.T, deviceCodeRes *DeviceCodeResponse, scripted []error) ([]time.Time, *TokenResponse, error) {
	t.Helper()
	orig := requestAccessTokenFunc
	t.Cleanup(func() { requestAccessTokenFunc = orig })

	var times []time.Time
	call := 0
	requestAccessTokenFunc = func(context.Context, string, *AuthEnvResponse) (*TokenResponse, error) {
		times = append(times, time.Now())
		if call < len(scripted) {
			err := scripted[call]
			call++
			return nil, err
		}
		return &TokenResponse{AccessToken: "final-token"}, nil
	}

	var tokenRes *TokenResponse
	var err error
	synctest.Test(t, func(*testing.T) {
		tokenRes, err = PollForToken(deviceCodeRes, &AuthEnvResponse{})
	})
	return times, tokenRes, err
}

func gaps(times []time.Time) []time.Duration {
	if len(times) < 2 {
		return nil
	}
	result := make([]time.Duration, len(times)-1)
	for i := 1; i < len(times); i++ {
		result[i-1] = times[i].Sub(times[i-1])
	}
	return result
}

func TestPollForToken_DenialMessages(t *testing.T) {
	const (
		original   = "Sign in with your original sign-in method."
		verify     = "Please verify your email address."
		notSent    = "Please verify your email address. We could not send the verification email just now, so please try again shortly."
		unverified = "your email address isn't verified yet. Verify it, then run 'alpacon login' again"
		generic    = "authentication was denied. You may have cancelled the browser prompt"
	)
	tests := []struct {
		name string
		body string
		want string
	}{
		{name: "original sign-in method", body: oauthErrorBody("access_denied", original),
			want: "this email is already used by another Alpacon account. Run 'alpacon login' again and sign in the way you first signed up, such as with Google or a password"},
		{name: "original method must match exactly", body: oauthErrorBody("access_denied", original+" Extra detail"), want: generic},
		{name: "unverified email", body: oauthErrorBody("access_denied", verify), want: unverified},
		{name: "verification email sent", body: oauthErrorBody("access_denied", verify+" We have sent you a verification email."), want: unverified},
		{name: "verification email not sent", body: oauthErrorBody("access_denied", notSent),
			want: "we couldn't send the verification email. Run 'alpacon login' again shortly"},
		{name: "delivery failure must match exactly", body: oauthErrorBody("access_denied", notSent+" "), want: unverified},
		{name: "unverified email with details", body: oauthErrorBody("access_denied", verify+" Sent to alice@example.com"), want: unverified},
		{name: "signed out", body: `{"error":"access_denied","error_description":"signed_out"}`,
			want: "you've been signed out. Sign in again in your browser, then run 'alpacon login' again"},
		{name: "signed out other devices", body: `{"error":"access_denied","error_description":"You signed out other devices. Sign in again to approve this one."}`,
			want: "you signed out other devices. Sign in again in your browser, then run 'alpacon login' again"},
		{name: "other devices with trailing space", body: oauthErrorBody("access_denied", "You signed out other devices. Sign in again to approve this one. "), want: generic},
		{name: "other devices without final period", body: oauthErrorBody("access_denied", "You signed out other devices. Sign in again to approve this one"), want: generic},
		{name: "sign-out check unavailable", body: oauthErrorBody("access_denied", "signed_out_check_unavailable"), want: generic},
		{name: "unknown description", body: oauthErrorBody("access_denied", "Refused for alice@example.com"), want: generic},
		{name: "no description", body: `{"error":"access_denied"}`, want: generic},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newRefreshServer(t, func(tokenRequest) (int, string) {
				return http.StatusForbidden, tt.body
			})
			orig := deviceTokenClient
			t.Cleanup(func() { deviceTokenClient = orig })
			deviceTokenClient = server.Client()
			env := &AuthEnvResponse{Auth0: Auth0Config{Domain: strings.TrimPrefix(server.URL, "https://")}}

			_, err := PollForToken(&DeviceCodeResponse{DeviceCode: "dc", ExpiresIn: 60}, env)

			require.ErrorIs(t, err, ErrDeviceCodeDenied)
			assert.EqualError(t, err, tt.want)
		})
	}
}

func TestMapAuth0Error_OtherCodesOmitTheDescription(t *testing.T) {
	t.Parallel()
	err := mapAuth0Error(&oauthError{Code: "invalid_grant", Desc: "Please verify your email address. Sent to alice@example.com"})
	assert.EqualError(t, err, "error response from authentication server: invalid_grant")
}

func TestPollForToken_CarriesWidenedIntervalIntoNextPoll(t *testing.T) {
	t.Run("slow_down and authorization_pending thread the widened interval", func(t *testing.T) {
		times, tokenRes, err := pollForTokenWithScript(t,
			&DeviceCodeResponse{DeviceCode: "dc", ExpiresIn: 60, Interval: 5},
			[]error{
				&oauthError{Code: "slow_down"},
				&oauthError{Code: "authorization_pending"},
				&oauthError{Code: "slow_down"},
			},
		)
		require.NoError(t, err)
		assert.Equal(t, "final-token", tokenRes.AccessToken)
		assert.Equal(t, []time.Duration{10 * time.Second, 10 * time.Second, 15 * time.Second}, gaps(times))
	})

	t.Run("a zero device-code interval waits the RFC minimum on the first poll", func(t *testing.T) {
		times, tokenRes, err := pollForTokenWithScript(t,
			&DeviceCodeResponse{DeviceCode: "dc", ExpiresIn: 60, Interval: 0},
			[]error{&oauthError{Code: "authorization_pending"}},
		)
		require.NoError(t, err)
		assert.Equal(t, "final-token", tokenRes.AccessToken)
		assert.Equal(t, []time.Duration{5 * time.Second}, gaps(times))
	})

	t.Run("dropped connections back off from the interval", func(t *testing.T) {
		dropped := &url.Error{Op: "Post", URL: "https://auth.example.com/oauth/token/", Err: io.ErrUnexpectedEOF}
		times, tokenRes, err := pollForTokenWithScript(t,
			&DeviceCodeResponse{DeviceCode: "dc", ExpiresIn: 60, Interval: 5},
			[]error{dropped, dropped, dropped},
		)
		require.NoError(t, err)
		assert.Equal(t, "final-token", tokenRes.AccessToken)
		assert.Equal(t, []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second}, gaps(times))
	})

	t.Run("a failure whose retry would pass expiry is reported as itself", func(t *testing.T) {
		dropped := &url.Error{Op: "Post", URL: "https://auth.example.com/oauth/token/", Err: io.ErrUnexpectedEOF}
		times, _, err := pollForTokenWithScript(t,
			&DeviceCodeResponse{DeviceCode: "dc", ExpiresIn: 12, Interval: 5},
			[]error{dropped, dropped},
		)
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		assert.Equal(t, []time.Duration{5 * time.Second}, gaps(times))
	})

	t.Run("a fatal oauth error stops immediately without sleeping", func(t *testing.T) {
		times, _, err := pollForTokenWithScript(t,
			&DeviceCodeResponse{DeviceCode: "dc", ExpiresIn: 60, Interval: 5},
			[]error{&oauthError{Code: "access_denied"}},
		)
		require.Error(t, err)
		assert.Len(t, times, 1, "a fatal error must not be retried")
	})

	t.Run("a retry whose next poll would pass expiry returns the timeout without sleeping", func(t *testing.T) {
		times, _, err := pollForTokenWithScript(t,
			&DeviceCodeResponse{DeviceCode: "dc", ExpiresIn: 12, Interval: 5},
			[]error{
				&oauthError{Code: "slow_down"},
				&oauthError{Code: "slow_down"},
			},
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "timed out")
		assert.Len(t, times, 2, "the poll whose retry would pass expiry must not be attempted again")
		assert.Equal(t, []time.Duration{10 * time.Second}, gaps(times))
	})

	t.Run("an interval longer than the code lifetime times out after exactly one poll", func(t *testing.T) {
		times, _, err := pollForTokenWithScript(t,
			&DeviceCodeResponse{DeviceCode: "dc", ExpiresIn: 20, Interval: 30},
			[]error{&oauthError{Code: "authorization_pending"}},
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "timed out")
		assert.Len(t, times, 1)
	})

	t.Run("a huge interval does not overflow and times out after exactly one poll", func(t *testing.T) {
		times, _, err := pollForTokenWithScript(t,
			&DeviceCodeResponse{DeviceCode: "dc", ExpiresIn: 60, Interval: math.MaxInt},
			[]error{&oauthError{Code: "slow_down"}},
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "timed out")
		assert.Len(t, times, 1)
	})

	t.Run("a huge expires_in bounds the lifetime and times out after exactly one poll", func(t *testing.T) {
		times, _, err := pollForTokenWithScript(t,
			&DeviceCodeResponse{DeviceCode: "dc", ExpiresIn: math.MaxInt, Interval: math.MaxInt},
			[]error{&oauthError{Code: "slow_down"}},
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "timed out")
		assert.Len(t, times, 1)
	})

	t.Run("a huge expires_in does not break normal polling", func(t *testing.T) {
		times, tokenRes, err := pollForTokenWithScript(t,
			&DeviceCodeResponse{DeviceCode: "dc", ExpiresIn: math.MaxInt, Interval: 5},
			[]error{&oauthError{Code: "authorization_pending"}},
		)
		require.NoError(t, err)
		assert.Equal(t, "final-token", tokenRes.AccessToken)
		assert.Len(t, times, 2)
		assert.Equal(t, []time.Duration{5 * time.Second}, gaps(times))
	})
}

func TestFetchAuthEnv_ErrorCarriesTheStatus(t *testing.T) {
	t.Parallel()
	notFound := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(notFound.Close)
	unavailable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(unavailable.Close)
	unreachable := testutil.NewDroppingServer(t).URL + "/team404"
	tests := []struct {
		name       string
		url        string
		wantStatus int
	}{
		{name: "404 response", url: notFound.URL, wantStatus: http.StatusNotFound},
		{name: "503 response", url: unavailable.URL, wantStatus: http.StatusServiceUnavailable},
		{name: "unreachable workspace with 404 in its URL", url: unreachable, wantStatus: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := FetchAuthEnv(tt.url, notFound.Client())

			require.Error(t, err)
			assert.Equal(t, tt.wantStatus, utils.HTTPStatusCode(err))
		})
	}
}

func TestFetchAuthEnv_ReturnsAnErrorForAWorkspaceURLThatDoesNotParse(t *testing.T) {
	t.Parallel()

	env, err := FetchAuthEnv("https://[::1", http.DefaultClient)

	assert.Nil(t, env)
	assert.ErrorContains(t, err, "missing ']' in host")
}

func TestRequestDeviceCode_ReturnsAnErrorForAnAuth0DomainThatDoesNotParse(t *testing.T) {
	t.Parallel()
	env := &AuthEnvResponse{Auth0: Auth0Config{Method: "auth0", Domain: "[::1"}}

	code, err := requestDeviceCode(http.DefaultClient, env, "openid", "https://alpacon.test/")

	assert.Nil(t, code)
	assert.ErrorContains(t, err, "missing ']' in host")
}

func TestRevokeToken_RefusesAnAuth0DomainThatDoesNotParse(t *testing.T) {
	t.Parallel()
	env := &AuthEnvResponse{Auth0: Auth0Config{Method: "auth0", Domain: "[::1"}}

	err := RevokeToken(http.DefaultClient, env, "refresh")

	assert.ErrorContains(t, err, "invalid Auth0 domain")
}

func TestRevokeToken_CarriesAtMostTheCapOfTheErrorBody(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		body     string
		wantBody string
	}{
		{name: "normal body", body: `{"error":"invalid_request"}`, wantBody: `{"error":"invalid_request"}`},
		{name: "oversized body", body: strings.Repeat("a", maxRevokeErrorBody+1024), wantBody: strings.Repeat("a", maxRevokeErrorBody)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer ts.Close()
			env := &AuthEnvResponse{Auth0: Auth0Config{Method: "auth0", Domain: strings.TrimPrefix(ts.URL, "https://")}}

			err := RevokeToken(ts.Client(), env, "refresh")

			require.Error(t, err)
			assert.Equal(t, "failed to revoke token. Status: 400 Bad Request, Body: "+tt.wantBody, err.Error())
		})
	}
}

// Serial: the refresh config is selected through HOME.
func TestRefreshAccessTokenSerializesGoroutines(t *testing.T) {
	server := newRefreshServer(t, func(tokenRequest) (int, string) {
		return http.StatusOK, `{"access_token":"rotated-access","refresh_token":"rotated-refresh","expires_in":3600}`
	})
	setupRefreshConfig(t, server)
	started := loadedRefreshConfig(t)
	const n = 12
	var done sync.WaitGroup
	for range n {
		done.Go(func() {
			token, err := RefreshAccessToken(server.URL, server.Client(), started)
			if assert.NoError(t, err) {
				assert.Equal(t, "rotated-access", token.AccessToken)
			}
		})
	}
	done.Wait()
	assert.Len(t, server.exchanges(), 1)
	cfg, err := config.LoadConfig()
	require.NoError(t, err)
	assert.Equal(t, "rotated-refresh", cfg.RefreshToken)
}

func loadedRefreshConfig(t *testing.T) config.Config {
	t.Helper()
	cfg, err := config.LoadConfig()
	require.NoError(t, err)
	return cfg
}

// The workspace names its own address as the sign-in service, so comparing addresses would let
// the token through unverified.
func TestSignInServiceCertificateIsVerifiedUnderInsecure(t *testing.T) {
	var mu sync.Mutex
	var reached []string
	var unverified *httptest.Server
	unverified = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reached = append(reached, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"auth0":{"method":"auth0","client_id":"cli","domain":"`+strings.TrimPrefix(unverified.URL, "https://")+`","schema_name":"myws"}}`)
	}))
	unverified.TLS = testutil.UntrustedTLS(t)
	unverified.StartTLS()
	t.Cleanup(unverified.Close)
	env := &AuthEnvResponse{Auth0: Auth0Config{Method: "auth0", ClientID: "cli", Domain: strings.TrimPrefix(unverified.URL, "https://")}}

	tests := []struct {
		name        string
		send        func(t *testing.T, insecure *http.Client) error
		wantReached []string
	}{
		{name: "device code", send: func(_ *testing.T, c *http.Client) error {
			_, err := RequestDeviceCode("myws", c, env)
			return err
		}},
		{name: "refresh", wantReached: []string{"/api/auth/env/"}, send: func(t *testing.T, c *http.Client) error {
			t.Helper()
			require.NoError(t, config.CreateConfig(unverified.URL, "myws", "", "", "old", "refresh-token", "alpacon.io", 3600, true))
			_, err := RefreshAccessToken(unverified.URL, c, loadedRefreshConfig(t))
			return err
		}},
		{name: "token exchange", send: func(*testing.T, *http.Client) error {
			_, err := PollForToken(&DeviceCodeResponse{DeviceCode: "dc", ExpiresIn: 6, Interval: 1}, env)
			return err
		}},
		{name: "revoke", send: func(_ *testing.T, c *http.Client) error { return RevokeToken(c, env, "refresh-token") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			mu.Lock()
			reached = nil
			mu.Unlock()

			err := tt.send(t, httpclient.New(true))

			require.ErrorContains(t, err, "could not verify the certificate of the sign-in service "+env.Auth0.Domain)
			assert.Equal(t, utils.ErrorCodeNetwork, utils.ClassifyError(err))
			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, tt.wantReached, reached)
		})
	}
}

func TestPollForToken_StopsAtAProxyCertificateAndDoesNotBlameTheService(t *testing.T) {
	proxy := httptest.NewUnstartedServer(http.NotFoundHandler())
	proxy.TLS = testutil.UntrustedTLS(t)
	proxy.StartTLS()
	t.Cleanup(proxy.Close)
	proxyURL, err := url.Parse(proxy.URL)
	require.NoError(t, err)
	polls := 0
	viaProxy := httpclient.New(false)
	transport, ok := viaProxy.Transport.(*http.Transport)
	require.True(t, ok, "transport is %T", viaProxy.Transport)
	transport.Proxy = func(*http.Request) (*url.URL, error) {
		polls++
		return proxyURL, nil
	}
	orig := deviceTokenClient
	t.Cleanup(func() { deviceTokenClient = orig })
	deviceTokenClient = viaProxy

	_, err = PollForToken(&DeviceCodeResponse{DeviceCode: "dc", ExpiresIn: 6, Interval: 1}, &AuthEnvResponse{Auth0: Auth0Config{Domain: "auth.example.com"}})

	require.ErrorContains(t, err, "proxyconnect")
	assert.NotContains(t, err.Error(), "certificate of the sign-in service")
	assert.Equal(t, 1, polls)
}

func TestPollForToken_RidesOutFailuresThatAnswerNothing(t *testing.T) {
	const pages, granted = "<html>bad gateway</html>", `{"access_token":"granted","expires_in":3600}`
	type reply struct {
		status     int
		body       string
		cut        bool // the connection drops after body
		retryAfter string
	}
	badGateway := reply{status: http.StatusBadGateway, body: pages}
	grant := reply{status: http.StatusOK, body: granted}
	limited := reply{status: http.StatusForbidden, body: oauthErrorBody("access_denied", "Global limit has been reached")}
	slowDown := reply{status: http.StatusTooManyRequests, body: `{"error":"slow_down"}`}
	tests := []struct {
		name      string
		replies   []reply
		wantToken string
		wantErr   string
		wantPolls int
		wantWait  time.Duration // checked when set
	}{
		{name: "gateway error then a grant", replies: []reply{badGateway, grant}, wantToken: "granted", wantPolls: 2},
		{name: "rate limit then a grant", replies: []reply{{status: http.StatusTooManyRequests, body: `{"error":"too_many_requests"}`}, grant}, wantToken: "granted", wantPolls: 2},
		{name: "rate limit sent as a denial then a grant", replies: []reply{limited, grant}, wantToken: "granted", wantPolls: 2},
		{name: "rate limit that never lifts", replies: []reply{limited}, wantErr: "the sign-in service is limiting requests", wantPolls: 5},
		{name: "rate limit without a readable body", replies: []reply{{status: http.StatusTooManyRequests, body: pages}}, wantErr: "the sign-in service is limiting requests", wantPolls: 5},
		{name: "rate limit cut short", replies: []reply{{status: http.StatusTooManyRequests, body: `{"err`, cut: true}}, wantErr: "the sign-in service is limiting requests", wantPolls: 5},
		{name: "rate limit that names its wait", replies: []reply{{status: http.StatusTooManyRequests, retryAfter: "120"}, grant}, wantToken: "granted", wantPolls: 2, wantWait: 2 * time.Minute},
		{name: "rate limit that names a shorter wait than the interval", replies: []reply{{status: http.StatusTooManyRequests, retryAfter: "1"}, grant}, wantToken: "granted", wantPolls: 2, wantWait: 5 * time.Second},
		{name: "gateway error that names its wait", replies: []reply{{status: http.StatusServiceUnavailable, body: pages, retryAfter: "120"}, grant}, wantToken: "granted", wantPolls: 2, wantWait: 2 * time.Minute},
		{name: "gateway error cut short that names its wait", replies: []reply{{status: http.StatusServiceUnavailable, body: "<ht", cut: true, retryAfter: "120"}, grant}, wantToken: "granted", wantPolls: 2, wantWait: 2 * time.Minute},
		{name: "coded server error that names its wait", replies: []reply{{status: http.StatusServiceUnavailable, body: `{"error":"temporarily_unavailable"}`, retryAfter: "120"}, grant}, wantToken: "granted", wantPolls: 2, wantWait: 2 * time.Minute},
		{name: "slow_down sent as a 429 is no failure", replies: []reply{slowDown, slowDown, slowDown, slowDown, slowDown, grant}, wantToken: "granted", wantPolls: 6},
		{name: "slow_down that names its wait", replies: []reply{{status: http.StatusTooManyRequests, body: `{"error":"slow_down"}`, retryAfter: "120"}, grant}, wantToken: "granted", wantPolls: 2, wantWait: 2 * time.Minute},
		{name: "slow_down that names a shorter wait than the interval", replies: []reply{{status: http.StatusTooManyRequests, body: `{"error":"slow_down"}`, retryAfter: "1"}, grant}, wantToken: "granted", wantPolls: 2, wantWait: 10 * time.Second},
		{name: "pending answer that names its wait", replies: []reply{{status: http.StatusForbidden, body: `{"error":"authorization_pending"}`, retryAfter: "60"}, grant}, wantToken: "granted", wantPolls: 2, wantWait: time.Minute},
		{name: "slow_down whose waits pass the expiry", replies: []reply{{status: http.StatusTooManyRequests, body: `{"error":"slow_down"}`, retryAfter: "500"}}, wantErr: "the sign-in service is limiting requests", wantPolls: 2, wantWait: 500 * time.Second},
		{name: "coded server error then a grant", replies: []reply{{status: http.StatusServiceUnavailable, body: `{"error":"temporarily_unavailable"}`}, grant}, wantToken: "granted", wantPolls: 2},
		{name: "answer cut short then a grant", replies: []reply{{status: http.StatusOK, body: `{"access_`, cut: true}, grant}, wantToken: "granted", wantPolls: 2},
		{name: "pending answer restarts the count", wantToken: "granted", wantPolls: 10,
			replies: []reply{badGateway, badGateway, badGateway, badGateway, {status: http.StatusForbidden, body: `{"error":"authorization_pending"}`},
				badGateway, badGateway, badGateway, badGateway, grant}},
		{name: "gives up after five failures", replies: []reply{badGateway}, wantErr: "response status: 502 Bad Gateway", wantPolls: 5},
		{name: "refusal without a code", replies: []reply{{status: http.StatusBadRequest, body: pages}}, wantErr: "response status: 400 Bad Request", wantPolls: 1},
		{name: "empty token", replies: []reply{{status: http.StatusOK, body: `{}`}}, wantErr: "empty access token", wantPolls: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			polls := 0
			orig := deviceTokenClient
			t.Cleanup(func() { deviceTokenClient = orig })
			deviceTokenClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				next := tt.replies[min(polls, len(tt.replies)-1)]
				polls++
				body := io.Reader(strings.NewReader(next.body))
				if next.cut {
					body = io.MultiReader(body, iotest.ErrReader(io.ErrUnexpectedEOF))
				}
				header := http.Header{}
				if next.retryAfter != "" {
					header.Set("Retry-After", next.retryAfter)
				}
				return &http.Response{StatusCode: next.status, Status: fmt.Sprintf("%d %s", next.status, http.StatusText(next.status)),
					Header: header, Body: io.NopCloser(body), Request: req}, nil
			})}

			var token *TokenResponse
			var err error
			var waited time.Duration
			synctest.Test(t, func(*testing.T) {
				started := time.Now()
				token, err = PollForToken(&DeviceCodeResponse{DeviceCode: "dc", ExpiresIn: 900, Interval: 5}, &AuthEnvResponse{Auth0: Auth0Config{Domain: "auth.example.com"}})
				waited = time.Since(started)
			})

			assert.Equal(t, tt.wantPolls, polls)
			if tt.wantWait != 0 {
				assert.Equal(t, tt.wantWait, waited)
			}
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.Nil(t, token)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantToken, token.AccessToken)
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestPollForToken_EndsAnExchangeThatOutlivesTheCode(t *testing.T) {
	orig := deviceTokenClient
	t.Cleanup(func() { deviceTokenClient = orig })
	deviceTokenClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		<-req.Context().Done() // the service accepted the request and never answers
		return nil, req.Context().Err()
	})}

	synctest.Test(t, func(t *testing.T) {
		started := time.Now()

		_, err := PollForToken(&DeviceCodeResponse{DeviceCode: "dc", ExpiresIn: 60}, &AuthEnvResponse{Auth0: Auth0Config{Domain: "auth.example.com"}})

		require.ErrorIs(t, err, ErrDeviceCodeTimedOut)
		assert.Equal(t, time.Minute, time.Since(started))
	})
}
