package iam

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUserDeleteArchiveHome(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		flags       []string
		wantQuery   string
		wantWarning bool
	}{
		{name: "omitted"},
		{name: "explicit false", flags: []string{"--archive-home=false"}},
		{name: "accepted by a server that ignores the query", flags: []string{"--archive-home"}, wantQuery: "archive_home=true", wantWarning: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			build := userDeleteTestCommand(t, tt.wantQuery, http.StatusNoContent, "")
			_, stderr, code := cmdtest.RunCaptured(build, append([]string{"alice", "-y"}, tt.flags...)...)
			assert.Equal(t, 0, code, stderr)
			assert.Contains(t, stderr, "User deleted: alice")
			const warning = "Home archiving was requested. Verify the move on the affected servers before reusing the username."
			if tt.wantWarning {
				assert.Contains(t, stderr, warning)
			} else {
				assert.NotContains(t, stderr, warning)
			}
		})
	}
}

func TestUserDeleteCodedErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		errorCode string
		guidance  string
	}{
		{"home_purge_removed", "Delete the user, optionally archiving the home directory."},
		{"system_home_conflict", "Ask a server administrator to resolve its ownership before retrying."},
	}
	for _, tt := range tests {
		t.Run(tt.errorCode, func(t *testing.T) {
			t.Parallel()

			build := userDeleteTestCommand(t, "archive_home=true", http.StatusBadRequest, `{"code":"`+tt.errorCode+`"}`)
			_, stderr, code := cmdtest.RunJSON(build, "alice", "-y", "--archive-home")
			assert.Equal(t, utils.ExitCodeGeneralError, code)
			assert.Contains(t, stderr, `"error_code":"`+tt.errorCode+`"`)
			assert.Contains(t, stderr, tt.guidance)
		})
	}
}

func userDeleteTestCommand(t *testing.T, wantQuery string, status int, body string) cmdtest.Build {
	t.Helper()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/iam/users/-/{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"username":"operator","is_staff":true}`))
	})
	mux.HandleFunc("GET /api/iam/users/{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"550e8400-e29b-41d4-a716-446655440000","username":"alice"}]}`))
	})
	mux.HandleFunc("DELETE /api/iam/users/550e8400-e29b-41d4-a716-446655440000/{$}", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, wantQuery, r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if body != "" {
			_, _ = w.Write([]byte(body))
		}
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return func(ios *utils.IOStreams) *cobra.Command {
		return newUserDeleteCmd(cmdtest.ClientFactory(ts), ios)
	}
}

// sessionPrincipalRefusal is the whole body the server sends. Its hint offers a CLI sign-in, which
// deleting and reactivating a user refuse where the workspace signs in through Auth0.
const sessionPrincipalRefusal = `{"code":"auth_session_principal_required","gate":"presence","hint":"Only a person signed in can do this; an API or service token cannot. Sign in to the CLI or the web console, then retry.","decision":"denied","reason_class":"presence_needed","next_step":{"kind":"ask_human"}}`

const consoleOnlyMessage = "Delete or reactivate users in the Alpacon web console, on the user's page. On a self-hosted workspace without Auth0, you can also sign in to the CLI with a username and password, then retry."

func TestUserDeleteConsoleOnly(t *testing.T) {
	t.Parallel()

	for name, body := range map[string]string{
		"current server":        sessionPrincipalRefusal,
		"server without a hint": `{"code":"auth_session_principal_required"}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			build := userDeleteTestCommand(t, "", http.StatusForbidden, body)
			_, stderr, code := cmdtest.RunCaptured(build, "alice", "-y")
			assertConsoleOnlyText(t, stderr, code)

			_, stderr, code = cmdtest.RunJSON(build, "alice", "-y")
			assertConsoleOnlyJSON(t, body, stderr, code)
		})
	}
}

func assertConsoleOnlyText(t *testing.T, stderr string, code int) {
	t.Helper()
	assert.Equal(t, utils.ExitCodeGeneralError, code)
	assert.Contains(t, stderr, "Error: "+consoleOnlyMessage+"\n")
	assert.NotContains(t, stderr, "Hint:")
}

func assertConsoleOnlyJSON(t *testing.T, body, stderr string, code int) {
	t.Helper()
	assert.Equal(t, utils.ExitCodeGeneralError, code)
	var sent, envelope map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &sent))
	require.NoError(t, json.Unmarshal([]byte(stderr), &envelope), stderr)
	assert.Equal(t, utils.AuthSessionPrincipalRequired, envelope["error_code"])
	assert.EqualValues(t, http.StatusForbidden, envelope["http_status"])
	assert.Equal(t, consoleOnlyMessage, envelope["message"])
	server, _ := envelope["server"].(map[string]any)
	for _, field := range []string{"gate", "reason_class", "next_step"} {
		assert.Equal(t, sent[field], server[field], field)
	}
	assert.NotContains(t, server, "hint")
	assert.NotContains(t, stderr, "Sign in to the CLI or the web console")
}
