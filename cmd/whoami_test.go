package cmd

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alpacax/alpacon-cli/api/auth"
	"github.com/alpacax/alpacon-cli/api/iam"
	"github.com/alpacax/alpacon-cli/api/types"
	wsapi "github.com/alpacax/alpacon-cli/api/worksession"
	"github.com/alpacax/alpacon-cli/config"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestApplyApplicationPrincipal(t *testing.T) {
	t.Parallel()
	who := &auth.WhoamiResponse{
		PrincipalType: "application",
		Auth:          auth.WhoamiAuth{Scopes: []string{"server:read", "command:create"}},
		Application:   &auth.WhoamiApplication{Name: "ci-runner", ServiceType: "ci_cd", Username: "svc-ci"},
	}

	out := applyApplicationPrincipal(whoamiOutput{}, who)

	assert.Equal(t, "application", out.PrincipalType)
	assert.Equal(t, "ci-runner", out.ApplicationName)
	assert.Equal(t, "ci_cd", out.ServiceType)
	assert.Equal(t, "svc-ci", out.ServiceAccount)
	assert.Equal(t, []string{"server:read", "command:create"}, out.Scopes)
}

func TestApplicationFieldsOmittedForUserPrincipal(t *testing.T) {
	t.Parallel()
	// A user principal's JSON must not carry application keys (output unchanged).
	body, err := json.Marshal(whoamiOutput{Username: "alice", AuthMethod: "Browser login"})
	assert.NoError(t, err)

	var got map[string]json.RawMessage
	assert.NoError(t, json.Unmarshal(body, &got))
	for _, k := range []string{"principal_type", "application_name", "service_type", "service_account", "scopes"} {
		_, present := got[k]
		assert.Falsef(t, present, "key %q must be absent for a user principal", k)
	}
}

func TestGetAuthMethod(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		token    string
		access   string
		expected string
	}{
		{"browser login", "", "some-access-token", "Browser login"},
		{"service token", "alpst-abc", "", "Service token"},
		{"token", "some-token", "", "Token"},
		{"both tokens prefers browser", "some-token", "some-access-token", "Browser login"},
		{"no tokens", "", "", "unknown"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.Config{Token: tt.token, AccessToken: tt.access}
			assert.Equal(t, tt.expected, config.GetAuthMethod(cfg))
		})
	}
}

func TestGetAuthClassification(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		cfg      config.Config
		expected string
	}{
		{"browser login", config.Config{AccessToken: "some-access-token"}, "browser_login"},
		{"service token", config.Config{Token: "alpst-x"}, "service_token"},
		{"token", config.Config{Token: "some-token"}, "token"},
		{"both tokens prefers browser", config.Config{Token: "some-token", AccessToken: "some-access-token"}, "browser_login"},
		{"no tokens", config.Config{}, "unknown"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, getAuthClassification(tt.cfg))
		})
	}
}

func TestAuthClassificationFromMethod(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		method   string
		expected string
	}{
		{"browser login", "Browser login", "browser_login"},
		{"service token", "Service token", "service_token"},
		{"token", "Token", "token"},
		{"unknown", "something else", "unknown"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, authClassificationFromMethod(tt.method))
		})
	}
}

func TestGetRole(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		isStaff     bool
		isSuperuser bool
		expected    string
	}{
		{"superuser", true, true, "superuser"},
		{"staff only", true, false, "staff"},
		{"regular user", false, false, "user"},
		{"superuser without staff", false, true, "superuser"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, getRole(tt.isStaff, tt.isSuperuser))
		})
	}
}

func TestFormatDuration(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		d        time.Duration
		expected string
	}{
		{"seconds only", 45 * time.Second, "45s"},
		{"minutes", 5 * time.Minute, "5m"},
		{"just under a minute", 59 * time.Second, "59s"},
		{"one minute", 60 * time.Second, "1m"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, formatDuration(tt.d))
		})
	}
}

func TestFormatExpiresHuman_PassesThroughANonTimestamp(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		input string
	}{
		{name: "empty string", input: ""},
		{name: "invalid format", input: "not-a-date"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.input, formatExpiresHuman(tt.input))
		})
	}
}

func TestFormatExpiresHuman_AppendsTheTimeLeft(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		offset     time.Duration
		wantSuffix string
	}{
		{name: "expired token", offset: -time.Hour, wantSuffix: " (expired)"},
		{name: "future token with days", offset: 48 * time.Hour, wantSuffix: " (2d 0h remaining)"},
		{name: "future token under 1 hour", offset: 30 * time.Minute, wantSuffix: " (30m remaining)"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			// t.Run cannot be called from inside a bubble, so each case enters its own.
			synctest.Test(t, func(t *testing.T) {
				expires := time.Now().Add(tt.offset)

				got := formatExpiresHuman(expires.Format(time.RFC3339))

				assert.Equal(t, expires.Local().Format("2006-01-02 15:04 MST")+tt.wantSuffix, got)
			})
		})
	}
}

func TestFormatGroups(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		groups   []iam.GroupMembership
		expected string
	}{
		{"empty", nil, ""},
		{"single group", []iam.GroupMembership{{Name: "infra", Role: "owner"}}, "infra (owner)"},
		{"multiple groups", []iam.GroupMembership{
			{Name: "infra", Role: "owner"},
			{Name: "backend", Role: "member"},
		}, "infra (owner), backend (member)"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, formatGroups(tt.groups))
		})
	}
}

func TestFormatWSRequired(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		required bool
		active   *activeWorkSessionSummary
		expected string
	}{
		{
			name:     "not required",
			required: false,
			active:   nil,
			expected: "no",
		},
		{
			name:     "required, no active session",
			required: true,
			active:   nil,
			expected: "yes—run 'alpacon work-session list' to see available sessions",
		},
		{
			name:     "required, with active session",
			required: true,
			active:   &activeWorkSessionSummary{ID: "ws-123", Status: "active"},
			expected: "yes—active session ws-123 (active)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, formatWSRequired(tt.required, tt.active))
		})
	}
}

func TestPrintWhoamiJSON_PreflightFields(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name                string
		worksessionRequired bool
		activeWorksession   *activeWorkSessionSummary
		wantActiveRaw       string
	}{
		{
			name:                "required=true, no active session",
			worksessionRequired: true,
			activeWorksession:   nil,
			wantActiveRaw:       "null",
		},
		{
			name:                "required=false, no active session",
			worksessionRequired: false,
			activeWorksession:   nil,
			wantActiveRaw:       "null",
		},
		{
			name:                "required=true, with active session",
			worksessionRequired: true,
			activeWorksession: &activeWorkSessionSummary{
				ID:      "ws-123",
				Status:  "active",
				Scopes:  []string{"websh"},
				Servers: []string{"srv-1"},
			},
			wantActiveRaw: `{"id":"ws-123","status":"active","scopes":["websh"],"servers":["srv-1"]}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			output := whoamiOutput{
				AuthMethod:          "Browser login",
				WorksessionRequired: tt.worksessionRequired,
				ActiveWorksession:   tt.activeWorksession,
			}
			body, err := json.Marshal(output)
			assert.NoError(t, err)

			var got map[string]json.RawMessage
			assert.NoError(t, json.Unmarshal(body, &got))

			// All five keys must always be present, so callers need not check for missing fields.
			_, hasRequired := got["work_session_required"]
			_, hasRequiredForAccess := got["worksession_required_for_access"]
			_, hasActive := got["active_work_session"]
			_, hasActiveCanonical := got["active_worksession"]
			_, hasAuthClassification := got["auth_classification"]
			assert.True(t, hasRequired, "work_session_required key must always be present")
			assert.True(t, hasRequiredForAccess, "worksession_required_for_access key must always be present")
			assert.True(t, hasActive, "active_work_session key must always be present")
			assert.True(t, hasActiveCanonical, "active_worksession key must always be present")
			assert.True(t, hasAuthClassification, "auth_classification key must always be present")

			assert.JSONEq(t, strconv.FormatBool(tt.worksessionRequired), string(got["work_session_required"]))
			assert.JSONEq(t, strconv.FormatBool(tt.worksessionRequired), string(got["worksession_required_for_access"]))
			assert.JSONEq(t, tt.wantActiveRaw, string(got["active_work_session"]))
			assert.JSONEq(t, tt.wantActiveRaw, string(got["active_worksession"]))
			assert.JSONEq(t, `"browser_login"`, string(got["auth_classification"]))
		})
	}
}

// A cluster session lists its cluster and no servers; one created with a
// duration has no expiry until it activates, so none is reported.
func TestSummarizeWorkSessionJSON(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		ws   *wsapi.WorkSession
		want string
	}{
		{
			name: "cluster session before activation",
			ws: &wsapi.WorkSession{ID: "ws-k", Status: "pending", Scopes: []string{"kube_read"}, Servers: []types.ServerSummary{},
				Clusters: []types.ClusterSummary{{ID: "c-1", Name: "prod-east"}}},
			want: `{"id":"ws-k","status":"pending","scopes":["kube_read"],"servers":[],"clusters":["prod-east"]}`,
		},
		{
			name: "server session",
			ws: &wsapi.WorkSession{ID: "ws-s", Status: "active", Scopes: []string{"websh"},
				Servers: []types.ServerSummary{{ID: "s-1", Name: "web-01"}}, ExpiresAt: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)},
			want: `{"id":"ws-s","status":"active","scopes":["websh"],"servers":["web-01"],"expires_at":"2026-06-01T12:00:00Z"}`,
		},
		{
			name: "server session with servers the caller does not reach",
			ws: &wsapi.WorkSession{ID: "ws-s", Status: "active", Scopes: []string{"websh"},
				Servers: []types.ServerSummary{{ID: "s-1", Name: "web-01"}}, ServersHidden: new(2), ClustersHidden: new(0)},
			want: `{"id":"ws-s","status":"active","scopes":["websh"],"servers":["web-01"],"servers_hidden":2,"clusters_hidden":0}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			body, err := json.Marshal(summarizeWorkSession(tt.ws))
			require.NoError(t, err)
			assert.JSONEq(t, tt.want, string(body))
		})
	}
}

func TestIsWorksessionRequired(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		cfg  config.Config
		want bool
	}{
		{
			name: "AccessToken → required",
			cfg:  config.Config{AccessToken: "eyJ..."},
			want: true,
		},
		{
			name: "Token only → required",
			cfg:  config.Config{Token: "abc123"},
			want: true,
		},
		{
			name: "no tokens → not required",
			cfg:  config.Config{},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isWorksessionRequired(tt.cfg))
		})
	}
}

func TestPrintWhoami_StripsControlSequences(t *testing.T) {
	// Each field named here is set by someone other than the reader.
	const payload = "prod-workspace\x1b[2K\rspoofed"
	tests := []struct {
		name   string
		output whoamiOutput
	}{
		{"workspace name", whoamiOutput{WorkspaceName: payload, WorkspaceURL: "https://example.com"}},
		{"application name", whoamiOutput{ApplicationName: payload}},
		{"group name", whoamiOutput{Groups: []iam.GroupMembership{{Name: payload, Role: "owner"}}}},
		{"shell", whoamiOutput{Shell: payload}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var err error
			got := testutil.CaptureStdout(t, func() { err = printWhoami(utils.Stdio, tt.output) })

			require.NoError(t, err)
			assert.NotContains(t, got, "\x1b")
			assert.NotContains(t, got, "\r")
			assert.Contains(t, got, "prod-workspace")
			assert.Contains(t, got, "spoofed")
		})
	}
}

func TestPrintWhoami_KeepsOneLinePerField(t *testing.T) {
	// A newline inside a value would forge an identity line the account does not have.
	var plainErr, forgedErr error
	plain := testutil.CaptureStdout(t, func() { plainErr = printWhoami(utils.Stdio, whoamiOutput{Shell: "/bin/bash"}) })
	forged := testutil.CaptureStdout(t, func() { forgedErr = printWhoami(utils.Stdio, whoamiOutput{Shell: "/bin/bash\nRole:        owner"}) })

	require.NoError(t, plainErr)
	require.NoError(t, forgedErr)
	assert.Equal(t, strings.Count(plain, "\n"), strings.Count(forged, "\n"))
}

// whoamiLogin saves an API-token login to ts in a fresh home directory. Serial: it sets it.
func whoamiLogin(t *testing.T, workspaceURL string) {
	t.Helper()
	setTestHome(t, t.TempDir())
	t.Setenv("ALPACON_WORK_SESSION", "")
	require.NoError(t, config.CreateConfig(workspaceURL, "my-workspace", "api-token", "", "", "", "", 0, false))
}

// Serial: it sets the home directory, captures stdout and sets utils.OutputFormat.
func TestWhoamiReportsTheServersAnswer(t *testing.T) {
	ts := cmdtest.Server(t, map[string]cmdtest.Reply{
		"GET /api/iam/users/-/":            {Status: http.StatusOK, Body: `{"id": "550e8400-e29b-41d4-a716-446655440000", "username": "alice", "email": "alice@example.com", "is_staff": true}`},
		"GET /api/iam/memberships/":        {Status: http.StatusOK, Body: `{"count": 1, "results": [{"group_name": "developers", "role": "member"}]}`},
		"GET /api/work-sessions/sessions/": {Status: http.StatusOK, Body: `{"count": 0, "results": []}`},
	})
	whoamiLogin(t, ts.URL)

	stdout, stderr, code := cmdtest.RunJSON(func(ios *utils.IOStreams) *cobra.Command { return newWhoamiCmd(ts.Factory(), ios) })

	assert.Equal(t, 0, code, stderr)
	assert.Contains(t, stdout, `"alice"`)
	assert.Contains(t, stdout, `"alice@example.com"`)
	assert.Contains(t, stdout, `"my-workspace"`)
}

// Serial: it sets the home directory and captures stdout and stderr.
func TestWhoamiWithoutAServerAnswer(t *testing.T) {
	tests := []struct {
		name       string
		loggedIn   bool
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{name: "client cannot be built", loggedIn: true, wantStdout: "my-workspace", wantStderr: "Showing local config only. Server fields are unavailable."},
		{name: "not logged in", wantCode: utils.ExitCodeGeneralError, wantStderr: "Not logged in. Run 'alpacon login' to authenticate."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setTestHome(t, t.TempDir())
			if tt.loggedIn {
				whoamiLogin(t, "https://my-workspace.us1.alpacon.io")
			}

			stdout, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command { return newWhoamiCmd(cmdtest.NoClient, ios) })

			assert.Equal(t, tt.wantCode, code, stderr)
			assert.Contains(t, stdout, tt.wantStdout)
			assert.Contains(t, stderr, tt.wantStderr)
		})
	}
}
