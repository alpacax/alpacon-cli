package cmd

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/config"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReportLogout(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		err        error
		wantStderr string
	}{
		{name: "config removed", wantStderr: "Logout succeeded!"},
		{name: "another shell logged in meanwhile", err: fmt.Errorf("delete: %w", config.ErrLoginChanged),
			wantStderr: "Logged out, but kept the config: another shell logged in since this command started."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ios, _, errOut := utils.TestIOStreams()
			err := reportLogout(ios, tt.err)
			stderr := errOut.String()

			require.NoError(t, err)
			assert.Contains(t, stderr, tt.wantStderr)
		})
	}
}

type blacklistRefusal struct{ hint string }

func (e blacklistRefusal) Error() string {
	return "permission denied (HTTP 403, code: permission_denied)"
}
func (e blacklistRefusal) ErrorCode() string   { return "permission_denied" }
func (e blacklistRefusal) ErrorSource() string { return "" }
func (e blacklistRefusal) ErrorHint() string   { return e.hint }

func TestBlacklistFailure(t *testing.T) {
	t.Parallel()
	const hint = "This account or credential does not have permission for this action."

	hinted := blacklistFailure(blacklistRefusal{hint: hint})
	assert.Equal(t, "Failed to add the token to the blocklist: permission denied (HTTP 403, code: permission_denied).", hinted.Error())
	assert.Equal(t, hint, utils.RefusalHint(hinted))

	// Without a hint the retry advice stays.
	plain := blacklistFailure(errors.New("request failed"))
	assert.Equal(t, "Failed to add the token to the blocklist. Please try again later.", plain.Error())
	assert.Empty(t, utils.RefusalHint(plain))
}

// Serial: the config lives under HOME, which t.Setenv sets.
func TestRunLogout_RemovesCredentialsWhenTheSessionIsUnusable(t *testing.T) {
	tests := []struct {
		name         string
		unreachable  bool
		token        string
		accessToken  string
		refreshToken string
		expiresIn    int
		wantPath     string
		wantNoPath   []string
		wantWarning  string
	}{
		{name: "api key and unreachable workspace", unreachable: true, token: "fake-api-key", wantWarning: "Failed to fetch authentication environment"},
		{name: "expired access token and unreachable workspace", unreachable: true, accessToken: "expired", refreshToken: "refresh", wantWarning: "Failed to create Alpacon API client"},
		{name: "expired access token without refresh token", accessToken: "expired", wantNoPath: []string{blacklistURL, "/api/auth/logout/"}, wantWarning: "Failed to create Alpacon API client"},
		{name: "valid access token and failing blacklist", accessToken: "access", refreshToken: "refresh", expiresIn: 3600, wantPath: blacklistURL, wantNoPath: []string{"/api/auth/logout/"}, wantWarning: "Failed to add the token to the blocklist"},
		{name: "api key and failing logout request", token: "fake-api-key", wantPath: "/api/auth/logout/", wantNoPath: []string{blacklistURL}, wantWarning: "Failed to log out of Alpacon"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			var paths []string
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				paths = append(paths, r.URL.Path)
				mu.Unlock()
				http.Error(w, `{"detail":"boom"}`, http.StatusInternalServerError)
			}))
			t.Cleanup(ts.Close)
			workspaceURL := ts.URL
			if tt.unreachable {
				workspaceURL = testutil.NewDroppingServer(t).URL
			}

			home := t.TempDir()
			setTestHome(t, home)
			require.NoError(t, config.CreateConfig(workspaceURL, "my-workspace", tt.token, "", tt.accessToken, tt.refreshToken, "", tt.expiresIn, false))
			login, err := config.LoadConfig()
			require.NoError(t, err)

			ios, _, errOut := utils.TestIOStreams()
			runErr := runLogout(ios, client.NewAlpaconAPIClient, login)
			stderr := errOut.String()

			require.NoError(t, runErr)
			assert.NoFileExists(t, filepath.Join(home, ".alpacon", "config.json"))
			assert.Contains(t, stderr, tt.wantWarning)
			assert.Contains(t, stderr, "server-side session may still be valid")
			mu.Lock()
			defer mu.Unlock()
			if tt.wantPath != "" {
				assert.Contains(t, paths, tt.wantPath)
			}
			for _, p := range tt.wantNoPath {
				assert.NotContains(t, paths, p)
			}
		})
	}
}

// Serial: the config lives under HOME, which t.Setenv sets.
func TestRunLogout_RemovesCredentialsWhenTheAuthServerRefuses(t *testing.T) {
	tests := []struct {
		name         string
		expiresIn    int
		wantPaths    []string
		wantNoPaths  []string
		wantWarnings []string
	}{
		{
			name:         "refresh token rejected",
			wantPaths:    []string{"/oauth/token", "/oauth/revoke"},
			wantNoPaths:  []string{strings.TrimSuffix(blacklistURL, "/")},
			wantWarnings: []string{"Failed to create Alpacon API client", "Failed to revoke token"},
		},
		{
			name:         "blacklist and revoke refused",
			expiresIn:    3600,
			wantPaths:    []string{strings.TrimSuffix(blacklistURL, "/"), "/oauth/revoke"},
			wantNoPaths:  []string{"/oauth/token"},
			wantWarnings: []string{"Failed to add the token to the blocklist", "Failed to revoke token"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			var paths []string
			var ts *httptest.Server
			ts = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				paths = append(paths, strings.TrimSuffix(r.URL.Path, "/"))
				mu.Unlock()
				switch strings.TrimSuffix(r.URL.Path, "/") {
				case "/api/auth/env":
					domain := strings.TrimPrefix(ts.URL, "https://")
					_, _ = fmt.Fprintf(w, `{"auth0":{"method":"auth0","client_id":"cid","domain":%q}}`, domain)
				case "/oauth/token":
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"Unknown or invalid refresh token."}`))
				default:
					http.Error(w, `{"detail":"refused"}`, http.StatusBadRequest)
				}
			}))
			t.Cleanup(ts.Close)

			home := t.TempDir()
			setTestHome(t, home)
			require.NoError(t, config.CreateConfig(ts.URL, "my-workspace", "", "", "access", "refresh", "", tt.expiresIn, true))
			login, err := config.LoadConfig()
			require.NoError(t, err)

			ios, _, errOut := utils.TestIOStreams()
			runErr := runLogout(ios, client.NewAlpaconAPIClient, login)
			stderr := errOut.String()

			require.NoError(t, runErr)
			assert.NoFileExists(t, filepath.Join(home, ".alpacon", "config.json"))
			for _, w := range tt.wantWarnings {
				assert.Contains(t, stderr, w)
			}
			assert.Contains(t, stderr, "server-side session may still be valid")
			mu.Lock()
			defer mu.Unlock()
			for _, p := range tt.wantPaths {
				assert.Contains(t, paths, p)
			}
			for _, p := range tt.wantNoPaths {
				assert.NotContains(t, paths, p)
			}
		})
	}
}

// Serial: the config lives under HOME, which t.Setenv sets.
func TestRunLogout_KeepsALoginAnotherShellMade(t *testing.T) {
	home := t.TempDir()
	setTestHome(t, home)
	require.NoError(t, config.CreateConfig("https://my-workspace.invalid", "my-workspace", "other-shell-key", "", "", "", "", 0, false))
	stale := config.Config{WorkspaceURL: "https://my-workspace.invalid", Token: "fake-api-key"}

	ios, _, _ := utils.TestIOStreams()
	runErr := runLogout(ios, client.NewAlpaconAPIClient, stale)

	require.ErrorIs(t, runErr, config.ErrLoginChanged)
	kept, err := config.LoadConfig()
	require.NoError(t, err)
	assert.Equal(t, "other-shell-key", kept.Token)
}

// Serial: the config lives under HOME, which t.Setenv sets.
func TestRunLogout_DoesNotWarnWhenTheServerLogsOut(t *testing.T) {
	tests := []struct {
		name         string
		method       string
		token        string
		accessToken  string
		refreshToken string
		wantPaths    []string
	}{
		{name: "api key", token: "fake-api-key", wantPaths: []string{"/api/auth/logout"}},
		{name: "auth0 session", method: "auth0", accessToken: "access", refreshToken: "refresh", wantPaths: []string{strings.TrimSuffix(blacklistURL, "/"), "/oauth/revoke"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			var paths []string
			var ts *httptest.Server
			ts = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				path := strings.TrimSuffix(r.URL.Path, "/")
				mu.Lock()
				paths = append(paths, path)
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				if path == "/api/auth/env" {
					_, _ = fmt.Fprintf(w, `{"auth0":{"method":%q,"client_id":"cid","domain":%q}}`, tt.method, strings.TrimPrefix(ts.URL, "https://"))
					return
				}
				_, _ = w.Write([]byte(`{}`))
			}))
			t.Cleanup(ts.Close)
			home := t.TempDir()
			setTestHome(t, home)
			require.NoError(t, config.CreateConfig(ts.URL, "my-workspace", tt.token, "", tt.accessToken, tt.refreshToken, "", 3600, true))
			login, err := config.LoadConfig()
			require.NoError(t, err)

			ios, _, errOut := utils.TestIOStreams()
			runErr := runLogout(ios, client.NewAlpaconAPIClient, login)
			stderr := errOut.String()

			require.NoError(t, runErr)
			assert.NoFileExists(t, filepath.Join(home, ".alpacon", "config.json"))
			assert.NotContains(t, stderr, "Warning")
			mu.Lock()
			defer mu.Unlock()
			for _, p := range tt.wantPaths {
				assert.Contains(t, paths, p)
			}
		})
	}
}

// Serial: the config lives under HOME, which t.Setenv sets.
func TestRunLogout_RemovesCredentialsWhenTheWorkspaceURLDoesNotParse(t *testing.T) {
	home := t.TempDir()
	setTestHome(t, home)
	require.NoError(t, config.CreateConfig("http://[::1", "my-workspace", "fake-api-key", "", "", "", "", 0, false))
	login := config.Config{WorkspaceURL: "http://[::1", Token: "fake-api-key"}

	ios, _, errOut := utils.TestIOStreams()
	runErr := runLogout(ios, client.NewAlpaconAPIClient, login)
	stderr := errOut.String()

	require.NoError(t, runErr)
	assert.NoFileExists(t, filepath.Join(home, ".alpacon", "config.json"))
	assert.Contains(t, stderr, "workspace URL does not parse")
}

// Serial: it sets HOME and captures stdout and stderr.
func TestLogoutEndsTheSessionThroughTheFactory(t *testing.T) {
	tests := []struct {
		name        string
		noClient    bool
		wantStderr  string
		wantLogouts int
	}{
		{name: "server logout", wantLogouts: 1},
		{name: "client cannot be built", noClient: true, wantStderr: "Failed to create Alpacon API client: not logged in."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv(homeEnvVar(), home)
			ts := cmdtest.Server(t, map[string]cmdtest.Reply{
				"GET /api/auth/env/":     {Status: http.StatusOK, Body: `{"auth0": {"method": "legacy"}}`},
				"POST /api/auth/logout/": {Status: http.StatusOK, Body: `{}`},
			})
			require.NoError(t, config.CreateConfig(ts.URL, "my-workspace", "api-token", "", "", "", "", 0, false))
			newClient := ts.Factory()
			if tt.noClient {
				newClient = cmdtest.NoClient
			}

			_, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command { return newLogoutCmd(newClient, ios) })

			assert.Equal(t, 0, code, stderr)
			assert.Contains(t, stderr, tt.wantStderr)
			assert.Equal(t, tt.wantLogouts, ts.Hits("POST /api/auth/logout/"))
			assert.NoFileExists(t, filepath.Join(home, ".alpacon", "config.json"))
		})
	}
}

func TestBlacklistFailureOfAnUnknownOutcomeGivesNoRetryAdvice(t *testing.T) {
	t.Parallel()
	marked := utils.MarkOutcomeUnknown(errors.New("unexpected EOF"))

	got := blacklistFailure(marked)

	assert.Contains(t, got.Error(), "the server may already have acted on it")
	assert.NotContains(t, got.Error(), "try again")
}
