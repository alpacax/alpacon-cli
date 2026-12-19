package edit

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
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
	downloadID = "550e8400-e29b-41d4-a716-446655440000"
	commandID  = "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47"
)

// editServer serves the download of /etc/app.conf and counts upload creates; createStatus
// is what the download create answers.
func editServer(t *testing.T, createStatus int, status string, uploads *atomic.Int32) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /api/servers/servers/":
			_, _ = w.Write([]byte(`{"count": 1, "results": [{"id": "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47", "name": "my-server"}]}`))
		case "POST /api/webftp/downloads/":
			w.WriteHeader(createStatus)
			_, _ = w.Write([]byte(`{"id": "` + downloadID + `", "command": "` + commandID + `", "download_url": "http://` + r.Host + `/files/app.conf", "code": "permission_denied", "detail": "denied"}`))
		case "GET /api/events/commands/" + commandID + "/":
			_, _ = w.Write([]byte(`{"id": "` + commandID + `", "status": "success", "success": true}`))
		case "GET /files/app.conf":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte("listen 80\n"))
		case "GET /api/webftp/downloads/" + downloadID + "/status/":
			_, _ = w.Write([]byte(status))
		case "POST /api/webftp/uploads/":
			uploads.Add(1)
			w.WriteHeader(http.StatusForbidden)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(ts.Close)
	return ts
}

func TestEditRejectsZeroTimeoutBeforeDownload(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "0")
	ts := cmdtest.Server(t, nil)
	_, stderr, code := cmdtest.RunJSON(func(ios *utils.IOStreams) *cobra.Command {
		return NewEditCmd(ts.Factory(), ios)
	}, "--editor", "vi", "my-server:/etc/app.conf")
	assert.Equal(t, utils.ExitCodeUsageError, code, stderr)
	assert.Contains(t, stderr, "ALPACON_EXEC_TIMEOUT must be a positive duration (e.g. 30m or 1h)")
}

// Serial: it sets HOME, which the auth method and WorkSession lookups read.
func TestEditLeavesAnUnchangedFileAlone(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir reads it on Windows
	t.Setenv("ALPACON_WORK_SESSION", "")
	var uploads atomic.Int32
	ts := editServer(t, http.StatusCreated, `{"success": true, "message": "downloaded"}`, &uploads)

	_, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command {
		return NewEditCmd(cmdtest.ClientFactory(ts), ios)
	}, "my-server:/etc/app.conf", "--editor", "true")

	assert.Equal(t, 0, code, stderr)
	assert.Contains(t, stderr, "No changes")
	assert.Zero(t, uploads.Load())
}

// Serial: it sets HOME, which the auth method and WorkSession lookups read.
func TestEditFails(t *testing.T) {
	tests := []struct {
		name     string
		target   string
		noLogin  bool
		wantCode int
		want     string
	}{
		{name: "target without a path", target: "my-server", noLogin: true, wantCode: utils.ExitCodeUsageError, want: "SERVER:PATH"},
		{name: "path naming no file", target: "my-server:/tmp/", wantCode: utils.ExitCodeGeneralError, want: "file name"},
		{name: "no login", target: "my-server:/etc/app.conf", noLogin: true, wantCode: utils.ExitCodeGeneralError, want: "Connection to Alpacon API failed: not logged in"},
		{name: "server refuses the download", target: "my-server:/etc/app.conf", wantCode: utils.ExitCodeGeneralError, want: "Failed to edit 'my-server:/etc/app.conf'"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("ALPACON_WORK_SESSION", "")
			var uploads atomic.Int32
			newClient := cmdtest.ClientFactory(editServer(t, http.StatusForbidden, "", &uploads))
			if tt.noLogin {
				newClient = cmdtest.NoClient
			}

			_, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command { return NewEditCmd(newClient, ios) }, tt.target, "--editor", "true")

			assert.Equal(t, tt.wantCode, code, stderr)
			assert.Contains(t, stderr, tt.want)
			assert.Zero(t, uploads.Load())
		})
	}
}

func TestEditFailsForAServerThatIsNotRegistered(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("ALPACON_WORK_SESSION", "")
	var transfers atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/api/servers/servers/" {
			_, _ = w.Write([]byte(`{"count": 0, "results": []}`))
			return
		}
		transfers.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(ts.Close)

	_, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command {
		return NewEditCmd(cmdtest.ClientFactory(ts), ios)
	}, "no-such-server:/etc/app.conf", "--editor", "true")

	assert.Equal(t, utils.ExitCodeGeneralError, code, stderr)
	assert.Contains(t, stderr, "Failed to edit 'no-such-server:/etc/app.conf'")
	assert.Zero(t, transfers.Load())
}

type editServerCounts struct {
	lookupRefusals atomic.Int32
	mfaLinks       atomic.Int32
	downloads      atomic.Int32
}

func invalidTransferPath(p string) bool { // the WebFTP checks a Windows edit path can trip
	return strings.Contains(p, `\`) || strings.HasPrefix(p, "//") || unrootedDrive.MatchString(p) || dotElement.MatchString(p) ||
		!strings.HasPrefix(p, "/") && !strings.HasPrefix(p, "~/")
}

var (
	unrootedDrive = regexp.MustCompile(`^/[A-Za-z]:[^/]`)
	dotElement    = regexp.MustCompile(`(^|/)\.\.?(/|$)|.//|[\x00-\x1f\x7f-\x{9f}]`)
)

func windowsEditServer(t *testing.T, download, upload *map[string]any, counts *editServerCounts) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch route := r.Method + " " + r.URL.Path; {
		case route == "GET /api/servers/servers/" && counts.lookupRefusals.Add(-1) >= 0:
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"code":"auth_mfa_required","source":"servers"}`))
		case route == "GET /api/auth0/mfa/":
			counts.mfaLinks.Add(1)
			_, _ = w.Write([]byte(`{"mfa_url":"https://example.com/mfa"}`))
		case route == "GET /api/servers/servers/":
			_, _ = w.Write([]byte(`{"count": 1, "results": [{"id": "` + commandID + `", "name": "win-server", "platform": "windows"}]}`))
		case route == "POST /api/webftp/downloads/":
			counts.downloads.Add(1)
			_ = json.NewDecoder(r.Body).Decode(download)
			if p, _ := (*download)["path"].(string); invalidTransferPath(p) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"code":"webftp_invalid_path"}`))
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id": "` + downloadID + `", "command": "` + commandID + `", "download_url": "http://` + r.Host + `/files/report.txt"}`))
		case route == "GET /api/events/commands/"+commandID+"/":
			_, _ = w.Write([]byte(`{"id": "` + commandID + `", "status": "success", "success": true}`))
		case route == "GET /files/report.txt":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte("original\n"))
		case route == "POST /api/webftp/uploads/":
			_ = json.NewDecoder(r.Body).Decode(upload)
			if p, _ := (*upload)["path"].(string); invalidTransferPath(p) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"code":"webftp_invalid_path"}`))
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id": "` + downloadID + `", "name": "report.txt", "upload_url": "http://` + r.Host + `/s3/report.txt"}`))
		case route == "PUT /s3/report.txt":
			w.WriteHeader(http.StatusOK)
		case strings.HasSuffix(r.URL.Path, "/status/"):
			_, _ = w.Write([]byte(`{"success": true, "message": "done"}`))
		case route == "GET /api/webftp/uploads/"+downloadID+"/upload/":
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(ts.Close)
	return ts
}

// Serial: it sets HOME and replaces the editor runner, a package-level seam.
func TestEditWritesAWindowsBackslashPathBackToTheSameFile(t *testing.T) {
	tests := []struct {
		name         string
		target       string
		wantDownload string
		wantUpload   string
	}{
		{name: "drive path", target: `alice@win-server:C:\Users\alice\report.txt`, wantDownload: "/C:/Users/alice/report.txt", wantUpload: "/C:/Users/alice/"},
		{name: "home path", target: `alice@win-server:~\Documents\report.txt`, wantDownload: "~/Documents/report.txt", wantUpload: "~/Documents/"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("ALPACON_WORK_SESSION", "")
			var download, upload map[string]any
			ts := windowsEditServer(t, &download, &upload, new(editServerCounts))
			var editedName string
			originalEditor := localEditorRunner
			localEditorRunner = func(_, filePath string) error {
				editedName = filePath
				return os.WriteFile(filePath, []byte("edited\n"), 0600)
			}
			t.Cleanup(func() { localEditorRunner = originalEditor })

			_, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command {
				return NewEditCmd(cmdtest.ClientFactory(ts), ios)
			}, tt.target, "--editor", "true")

			require.Equal(t, 0, code, stderr)
			assert.Equal(t, "report.txt", filepath.Base(editedName))
			assert.Equal(t, tt.wantDownload, download["path"])
			assert.Equal(t, "report.txt", upload["name"])
			assert.Equal(t, tt.wantUpload, upload["path"])
		})
	}
}

// Serial: it sets HOME and replaces the editor runner, a package-level seam.
func TestEditLooksTheServerUpAgainAfterMFA(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("ALPACON_WORK_SESSION", "")
	t.Setenv("ALPACON_NO_BROWSER", "1")
	var download, upload map[string]any
	var counts editServerCounts
	counts.lookupRefusals.Store(1)
	ts := windowsEditServer(t, &download, &upload, &counts)
	originalEditor := localEditorRunner
	localEditorRunner = func(_, _ string) error { return nil } // no real editor binary on every runner
	t.Cleanup(func() { localEditorRunner = originalEditor })
	newClient := func() (*client.AlpaconClient, error) {
		return &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL, UserAgent: "alpacon-test", WorkspaceName: "my-workspace"}, nil
	}

	_, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command {
		return NewEditCmd(newClient, ios)
	}, `alice@win-server:C:\Users\alice\report.txt`, "--editor", "true")

	require.Equal(t, 0, code, stderr)
	assert.Equal(t, int32(1), counts.mfaLinks.Load())
	assert.Equal(t, int32(1), counts.downloads.Load())
	assert.Equal(t, "/C:/Users/alice/report.txt", download["path"])
}

func TestEditRefusesAWindowsPathThatDoesNotStartAtADrivesRoot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("ALPACON_WORK_SESSION", "")
	var download, upload map[string]any
	ts := windowsEditServer(t, &download, &upload, new(editServerCounts))

	_, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command {
		return NewEditCmd(cmdtest.ClientFactory(ts), ios)
	}, `alice@win-server:Documents\report.txt`, "--editor", "true")

	assert.Equal(t, utils.ExitCodeUsageError, code, stderr)
	assert.Contains(t, stderr, "drive's root")
	assert.Nil(t, download)
	assert.Nil(t, upload)
}

func TestEditDownloadIntegrity(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("ALPACON_WORK_SESSION", "")
	marker := filepath.Join(home, "editor-started")
	originalEditor := localEditorRunner
	localEditorRunner = func(_, _ string) error {
		return os.WriteFile(marker, []byte("started"), 0600)
	}
	t.Cleanup(func() { localEditorRunner = originalEditor })
	var uploads atomic.Int32
	ts := editServer(t, http.StatusCreated, `{"success":true,"integrity":"verified","size":0}`, &uploads)
	_, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command {
		return NewEditCmd(cmdtest.ClientFactory(ts), ios)
	}, "my-server:/etc/app.conf", "--editor", "true")
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr, downloadID)
	assert.Contains(t, stderr, "alpacon cp")
	assert.NoFileExists(t, marker)
	assert.Zero(t, uploads.Load())
}
