package ftp

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	uploadID           = "550e8400-e29b-41d4-a716-446655440000"
	uploadCreateRoute  = "POST /api/webftp/uploads/"
	uploadTriggerRoute = "GET /api/webftp/uploads/" + uploadID + "/upload/"
)

// cpScene is a source file and a server that accepts its upload. Serial: it sets HOME,
// which the WorkSession lookup reads.
func cpScene(t *testing.T, createStatus int, createBody string) (*cmdtest.Fake, string) {
	t.Helper()
	return cpSceneWithStatus(t, createStatus, createBody, cmdtest.Reply{Status: http.StatusOK, Body: `{"success": true, "message": "uploaded"}`})
}

func cpSceneWithStatus(t *testing.T, createStatus int, createBody string, status cmdtest.Reply) (*cmdtest.Fake, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir reads it on Windows
	t.Setenv("ALPACON_WORK_SESSION", "")
	source := filepath.Join(home, "app.conf")
	require.NoError(t, os.WriteFile(source, []byte("listen 80"), 0o600))
	if createStatus == http.StatusCreated {
		storage := cmdtest.Server(t, map[string]cmdtest.Reply{"PUT /put": {Status: http.StatusOK}})
		createBody = `{"upload_url":"` + storage.URL + `/put",` + createBody[1:]
	}
	ts := cmdtest.Server(t, map[string]cmdtest.Reply{
		"GET /api/servers/servers/":                        {Status: http.StatusOK, Body: `{"count": 1, "results": [{"id": "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47", "name": "my-server"}]}`},
		uploadCreateRoute:                                  {Status: createStatus, Body: createBody},
		uploadTriggerRoute:                                 {Status: http.StatusOK, Body: `{}`},
		"GET /api/webftp/uploads/" + uploadID + "/status/": status,
	})
	return ts, source
}

// Serial: cpScene sets HOME.
func TestCpUploadsTheFile(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "0") // an upload waits for no command
	ts, source := cpScene(t, http.StatusCreated, `{"id": "`+uploadID+`"}`)

	_, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command { return NewCpCmd(ts.Factory(), ios) }, source, "my-server:/etc/app/")

	assert.Equal(t, 0, code, stderr)
	assert.Equal(t, 1, ts.Hits(uploadCreateRoute))
	assert.Equal(t, 1, ts.Hits(uploadTriggerRoute))
}

func TestCpRejectsNonpositiveTimeoutBeforeDownload(t *testing.T) {
	for _, value := range []string{"0", "-5m"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("ALPACON_EXEC_TIMEOUT", value)
			ts, _ := cpScene(t, http.StatusForbidden, `{"detail":"denied"}`)
			stdout, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command {
				return NewCpCmd(ts.Factory(), ios)
			}, "my-server:/etc/app.conf", t.TempDir())
			assert.Equal(t, utils.ExitCodeUsageError, code, stderr)
			assert.Empty(t, stdout)
			assert.Contains(t, stderr, "ALPACON_EXEC_TIMEOUT must be a positive duration (e.g. 30m or 1h)")
			assert.Zero(t, ts.Hits("GET /api/servers/servers/"))
			assert.Zero(t, ts.Hits("POST /api/webftp/downloads/"))
		})
	}
}

// Serial: cpSceneWithStatus sets HOME.
func TestCpUploadRewordedAfterTheCreateStillNamesTheUpload(t *testing.T) {
	ts, source := cpSceneWithStatus(t, http.StatusCreated, `{"id": "`+uploadID+`"}`, cmdtest.Reply{Status: http.StatusOK, Body: `{"success": false, "message": "permission denied"}`})

	_, stderr, code := cmdtest.RunJSON(func(ios *utils.IOStreams) *cobra.Command { return NewCpCmd(ts.Factory(), ios) }, source, "my-server:/etc/app/")

	assert.Equal(t, utils.ExitCodeGeneralError, code, stderr)
	assert.Contains(t, stderr, "Permission denied uploading")
	assert.Contains(t, stderr, `"created":[{"step":"upload","id":"`+uploadID+`"}]`)
}

// Serial: cpScene sets HOME.
func TestCpFails(t *testing.T) {
	tests := []struct {
		name      string
		newClient func(ts *cmdtest.Fake) func() (*client.AlpaconClient, error)
		wantCode  int
		want      string
	}{
		{
			name:      "no login",
			newClient: func(*cmdtest.Fake) func() (*client.AlpaconClient, error) { return cmdtest.NoClient },
			wantCode:  utils.ExitCodeGeneralError,
			want:      "Connection to Alpacon API failed: not logged in",
		},
		{
			name:      "server refuses the upload",
			newClient: (*cmdtest.Fake).Factory,
			wantCode:  utils.ExitCodeGeneralError,
			want:      "denied",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts, source := cpScene(t, http.StatusForbidden, `{"code": "permission_denied", "detail": "denied"}`)

			_, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command { return NewCpCmd(tt.newClient(ts), ios) }, source, "my-server:/etc/app/")

			assert.Equal(t, tt.wantCode, code, stderr)
			assert.Contains(t, stderr, tt.want)
			assert.Zero(t, ts.Hits(uploadTriggerRoute))
		})
	}
}

// Serial: it sets HOME, which the WorkSession lookup reads.
func TestCpUploadCreateRedirectedToAPermissionRefusalReportsTheOutcomeAsUnknown(t *testing.T) {
	const hinted, unhinted = `{"detail":"permission denied","hint":"Copy it again."}`, `{"detail":"permission denied"}`
	const gate = `{"code":"work_session_required","source":"webftp"}`
	tests := []struct {
		name string
		run  func(cmdtest.Build, ...string) (string, string, int)
		body string
	}{
		{name: "hinted_table", run: cmdtest.RunCaptured, body: hinted},
		{name: "hinted_json", run: cmdtest.RunJSON, body: hinted},
		{name: "unhinted_table", run: cmdtest.RunCaptured, body: unhinted},
		{name: "unhinted_json", run: cmdtest.RunJSON, body: unhinted},
		{name: "work_session_gate_table", run: cmdtest.RunCaptured, body: gate},
		{name: "work_session_gate_json", run: cmdtest.RunJSON, body: gate},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home) // os.UserHomeDir reads it on Windows
			t.Setenv("ALPACON_WORK_SESSION", "")
			source := filepath.Join(home, "app.conf")
			require.NoError(t, os.WriteFile(source, []byte("listen 80"), 0o600))
			var creates atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodPost:
					creates.Add(1)
					http.Redirect(w, r, "/result/", http.StatusSeeOther)
				case r.URL.Path == "/result/":
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(tt.body))
				default:
					_, _ = w.Write([]byte(`{"count": 1, "results": [{"id": "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47", "name": "my-server"}]}`))
				}
			}))
			defer ts.Close()

			_, stderr, code := tt.run(func(ios *utils.IOStreams) *cobra.Command { return NewCpCmd(cmdtest.ClientFactory(ts), ios) }, source, "my-server:/etc/app/")

			assert.Equal(t, utils.ExitCodeGeneralError, code)
			assert.Contains(t, stderr, "the server may already have acted on it")
			assert.NotContains(t, stderr, "Try these solutions")
			assert.NotContains(t, stderr, "alpacon cp")
			assert.Equal(t, int32(1), creates.Load())
		})
	}
}
