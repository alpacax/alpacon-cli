package ftp

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/alpacax/alpacon-cli/api/ftp"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	secondUploadID = "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47"
	downloadID     = "7c9e6679-7425-40de-944b-e07fc1f90ae7"
	downloadCmdID  = "9b2f4d1e-3c5a-4e7b-8f6d-1a2b3c4d5e6f"
	serverListBody = `{"count": 1, "results": [{"id": "6fa459ea-ee8a-3ca4-894e-db77e160355e", "name": "my-server"}]}`
	pendingStatus  = `{"success": null, "message": ""}`
	completeStatus = `{"success": true, "message": "done"}`
	downloadURL    = testutil.StubBaseURL + "/storage/app.log?X-Amz-Signature=abc"
	downloadCreate = `{"id": "` + downloadID + `", "command": "` + downloadCmdID + `", "download_url": "` + downloadURL + `"}`
)

// Serial: cpJSONScene sets HOME.
func TestCpJSONReportsTheUploadedFileAndItsID(t *testing.T) {
	newClient, home := cpJSONScene(t, singleUploadRoutes(reply(http.StatusOK, completeStatus)))
	source := writeSource(t, home, "a.sh")

	stdout, stderr, code := runCpJSON(newClient, source, "my-server:/tmp/")

	assert.Equal(t, 0, code, stderr)
	assert.JSONEq(t, fmt.Sprintf(`{"ok": true, "direction": "upload", "results": [
		{"source": %q, "destination": "my-server:/tmp/a.sh", "file_id": %q, "status": "completed"}
	]}`, source, uploadID), stdout)
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONReportsEachFileWhenOneOfSeveralUploadsFails(t *testing.T) {
	newClient, home := cpJSONScene(t, bulkUploadRoutes(reply(http.StatusOK, completeStatus), reply(http.StatusOK, `{"success": false, "message": "No space left on device"}`)))
	first, second := writeSource(t, home, "a.sh"), writeSource(t, home, "b.sh")

	stdout, stderr, code := runCpJSON(newClient, first, second, "my-server:/tmp")

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	assert.JSONEq(t, fmt.Sprintf(`{"ok": false, "direction": "upload", "results": [
		{"source": %q, "destination": "my-server:/tmp/a.sh", "file_id": %q, "status": "completed"},
		{"source": %q, "destination": "my-server:/tmp/b.sh", "file_id": %q, "status": "failed", "message": "b.sh: No space left on device"}
	]}`, first, uploadID, second, secondUploadID), stdout)
	assert.Contains(t, stderr, "No space left on device")
}

func cpJSONScene(t *testing.T, routes map[string]func() (int, string)) (func() (*client.AlpaconClient, error), string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir reads it on Windows
	t.Setenv("ALPACON_WORK_SESSION", "")
	stub := testutil.StubClient(func(r *http.Request) (int, string) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/servers/servers/" {
			return http.StatusOK, serverListBody
		}
		reply, ok := routes[r.Method+" "+r.URL.Path]
		if !ok {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			return http.StatusInternalServerError, `{}`
		}
		return reply()
	})
	return func() (*client.AlpaconClient, error) {
		return &client.AlpaconClient{HTTPClient: stub, BaseURL: testutil.StubBaseURL, UserAgent: "alpacon-test"}, nil
	}, home
}

func singleUploadRoutes(status func() (int, string)) map[string]func() (int, string) {
	return map[string]func() (int, string){
		"PUT /put":                  reply(http.StatusOK, ""),
		"POST /api/webftp/uploads/": reply(http.StatusCreated, `{"upload_url":"http://stub.invalid/put","id": "`+uploadID+`"}`),
		"GET /api/webftp/uploads/" + uploadID + "/upload/": reply(http.StatusOK, `{}`),
		"GET /api/webftp/uploads/" + uploadID + "/status/": status,
	}
}

func bulkUploadRoutes(first, second func() (int, string)) map[string]func() (int, string) {
	return map[string]func() (int, string){
		"PUT /put":                                               reply(http.StatusOK, ""),
		"POST /api/webftp/uploads/bulk/":                         reply(http.StatusCreated, `[{"upload_url":"http://stub.invalid/put","id": "`+uploadID+`", "name": "a.sh"}, {"upload_url":"http://stub.invalid/put","id": "`+secondUploadID+`", "name": "b.sh"}]`),
		"POST /api/webftp/uploads/bulk-upload/":                  reply(http.StatusOK, `{}`),
		"GET /api/webftp/uploads/" + uploadID + "/status/":       first,
		"GET /api/webftp/uploads/" + secondUploadID + "/status/": second,
	}
}

func downloadRoutes(status func() (int, string)) map[string]func() (int, string) {
	return map[string]func() (int, string){
		"POST /api/webftp/downloads/":                          reply(http.StatusCreated, downloadCreate),
		"GET /api/events/commands/" + downloadCmdID + "/":      reply(http.StatusOK, `{"status": "completed", "success": true}`),
		"GET /storage/app.log":                                 reply(http.StatusOK, "log line"),
		"GET /api/webftp/downloads/" + downloadID + "/status/": status,
	}
}

type cpErrorEnvelope struct {
	Message     string             `json:"message"`
	NextActions []utils.NextAction `json:"next_actions"`
}

func readCpErrorEnvelope(t *testing.T, stderr string) cpErrorEnvelope {
	t.Helper()
	var envelope cpErrorEnvelope
	require.NoError(t, json.Unmarshal([]byte(stderr), &envelope), stderr)
	return envelope
}

func reply(status int, body string) func() (int, string) {
	return func() (int, string) { return status, body }
}

func writeSource(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, []byte("echo hi"), 0o600))
	return path
}

func runCpJSON(newClient func() (*client.AlpaconClient, error), args ...string) (string, string, int) {
	return cmdtest.RunJSON(func(ios *utils.IOStreams) *cobra.Command { return NewCpCmd(newClient, ios) }, args...)
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONOmitsTheDownloadURL(t *testing.T) {
	newClient, home := cpJSONScene(t, downloadRoutes(reply(http.StatusOK, completeStatus)))

	var stdout, stderr string
	var code int
	synctest.Test(t, func(t *testing.T) {
		stdout, stderr, code = runCpJSON(newClient, "my-server:/var/log/app.log", home)
	})

	assert.Equal(t, 0, code, stderr)
	assert.NotContains(t, stdout+stderr, downloadURL)
	assert.JSONEq(t, fmt.Sprintf(`{"ok": true, "direction": "download", "results": [
		{"source": "my-server:/var/log/app.log", "destination": %q, "file_id": %q, "status": "completed"}
	]}`, filepath.Join(home, "app.log"), downloadID), stdout)
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONReportsATimedOutTransferAsPendingWithAStatusCheck(t *testing.T) {
	uploadStatus := "alpacon api /api/webftp/uploads/" + uploadID + "/status/"
	downloadStatus := "alpacon api /api/webftp/downloads/" + downloadID + "/status/"
	tests := []struct {
		name   string
		routes map[string]func() (int, string)
		args   func(home string) []string
		want   func(home string) string
		next   string
	}{
		{
			name:   "upload status never settles",
			routes: singleUploadRoutes(reply(http.StatusOK, pendingStatus)),
			args:   func(home string) []string { return []string{filepath.Join(home, "a.sh"), "my-server:/tmp/"} },
			want: func(home string) string {
				return fmt.Sprintf(`{"ok": false, "direction": "upload", "results": [
					{"source": %q, "destination": "my-server:/tmp/a.sh", "file_id": %q, "status": "pending"}
				], "next_actions": [{"command": %q, "description": %q}]}`,
					filepath.Join(home, "a.sh"), uploadID, uploadStatus,
					"cp could not confirm the upload of "+filepath.Join(home, "a.sh")+". Check its status before copying again")
			},
			next: uploadStatus,
		},
		{
			name:   "download status never settles",
			routes: downloadRoutes(reply(http.StatusOK, pendingStatus)),
			args:   func(home string) []string { return []string{"my-server:/var/log/app.log", home} },
			want: func(home string) string {
				return fmt.Sprintf(`{"ok": false, "direction": "download", "results": [
					{"source": "my-server:/var/log/app.log", "destination": %q, "file_id": %q, "status": "pending"}
				], "next_actions": [{"command": %q, "description": %q}]}`,
					filepath.Join(home, "app.log"), downloadID, downloadStatus,
					"cp could not confirm the download of my-server:/var/log/app.log. Check its status before copying again")
			},
			next: downloadStatus,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			newClient, home := cpJSONScene(t, tt.routes)
			writeSource(t, home, "a.sh")

			var stdout, stderr string
			var code int
			synctest.Test(t, func(t *testing.T) {
				stdout, stderr, code = runCpJSON(newClient, tt.args(home)...)
			})

			assert.Equal(t, utils.ExitCodeGeneralError, code)
			assert.JSONEq(t, tt.want(home), stdout)
			envelope := readCpErrorEnvelope(t, stderr)
			assert.Contains(t, envelope.Message, "cp could not confirm the")
			require.Len(t, envelope.NextActions, 1)
			assert.Equal(t, tt.next, envelope.NextActions[0].Command)
		})
	}
}

// Serial: cpJSONScene sets HOME.
func TestCpTableFailsAPendingTransferAndNamesItsStatusCheck(t *testing.T) {
	newClient, home := cpJSONScene(t, singleUploadRoutes(reply(http.StatusOK, pendingStatus)))
	source := writeSource(t, home, "a.sh")

	var stdout, stderr string
	var code int
	synctest.Test(t, func(t *testing.T) {
		stdout, stderr, code = cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command { return NewCpCmd(newClient, ios) }, source, "my-server:/tmp/")
	})

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "Error: cp could not confirm the upload; it may still complete\nNext:\n  alpacon api /api/webftp/uploads/"+uploadID+"/status/")
	assert.NotContains(t, stderr, "Uploaded")
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONPrintsNoResultsWhenTheServerRefusesTheCreate(t *testing.T) {
	newClient, home := cpJSONScene(t, map[string]func() (int, string){
		"POST /api/webftp/uploads/": reply(http.StatusForbidden, `{"code": "permission_denied", "detail": "denied"}`),
	})
	source := writeSource(t, home, "a.sh")

	stdout, stderr, code := runCpJSON(newClient, source, "my-server:/tmp/")

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "denied")
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONMarksTheUntriggeredFilesWhenOneStorageUploadFails(t *testing.T) {
	newClient, home := cpJSONScene(t, map[string]func() (int, string){
		"POST /api/webftp/uploads/bulk/": reply(http.StatusCreated, `[
			{"id": "`+uploadID+`", "name": "a.sh", "upload_url": "`+testutil.StubBaseURL+`/storage/a.sh"},
			{"id": "`+secondUploadID+`", "name": "b.sh", "upload_url": "`+testutil.StubBaseURL+`/storage/b.sh"}]`),
		"PUT /storage/a.sh": reply(http.StatusForbidden, ``),
		"PUT /storage/b.sh": reply(http.StatusOK, ``),
	})
	first, second := writeSource(t, home, "a.sh"), writeSource(t, home, "b.sh")

	stdout, stderr, code := runCpJSON(newClient, first, second, "my-server:/tmp/")

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	assert.JSONEq(t, fmt.Sprintf(`{"ok": false, "direction": "upload", "results": [
		{"source": %q, "destination": "my-server:/tmp/a.sh", "file_id": %q, "status": "failed", "message": "a.sh: failed to upload to storage: upload failed with status 403"},
		{"source": %q, "destination": "my-server:/tmp/b.sh", "file_id": %q, "status": "failed", "message": "not started: another file in the batch failed to upload"}
	]}`, first, uploadID, second, secondUploadID), stdout)
	assert.Contains(t, stderr, "upload failed with status 403")
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONFailsWhenOneFileIsPendingBesideACompletedOne(t *testing.T) {
	newClient, home := cpJSONScene(t, bulkUploadRoutes(reply(http.StatusOK, completeStatus), reply(http.StatusOK, pendingStatus)))
	first, second := writeSource(t, home, "a.sh"), writeSource(t, home, "b.sh")

	var stdout, stderr string
	var code int
	synctest.Test(t, func(t *testing.T) {
		stdout, stderr, code = runCpJSON(newClient, first, second, "my-server:/tmp/")
	})

	assert.Equal(t, utils.ExitCodeGeneralError, code, stderr)
	assert.JSONEq(t, fmt.Sprintf(`{"ok": false, "direction": "upload", "results": [
		{"source": %q, "destination": "my-server:/tmp/a.sh", "file_id": %q, "status": "completed"},
		{"source": %q, "destination": "my-server:/tmp/b.sh", "file_id": %q, "status": "pending"}
	], "next_actions": [{"command": %q, "description": %q}]}`, first, uploadID, second, secondUploadID,
		"alpacon api /api/webftp/uploads/"+secondUploadID+"/status/",
		"cp could not confirm the upload of "+second+". Check its status before copying again"), stdout)
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONGivesEverySourceOfABulkDownloadItsSharedTransfer(t *testing.T) {
	newClient, home := cpJSONScene(t, map[string]func() (int, string){
		"POST /api/webftp/downloads/bulk/":                     reply(http.StatusCreated, downloadCreate),
		"GET /api/events/commands/" + downloadCmdID + "/":      reply(http.StatusOK, `{"status": "completed", "success": true}`),
		"GET /storage/app.log":                                 reply(http.StatusOK, emptyZip(t)),
		"GET /api/webftp/downloads/" + downloadID + "/status/": reply(http.StatusOK, pendingStatus),
	})

	var stdout, stderr string
	var code int
	synctest.Test(t, func(t *testing.T) {
		stdout, stderr, code = runCpJSON(newClient, "my-server:/var/log/a.log", "my-server:/var/log/b.log", home)
	})

	assert.Equal(t, utils.ExitCodeGeneralError, code, stderr)
	assert.JSONEq(t, fmt.Sprintf(`{"ok": false, "direction": "download", "results": [
		{"source": "my-server:/var/log/a.log", "destination": %q, "file_id": %q, "status": "pending"},
		{"source": "my-server:/var/log/b.log", "destination": %q, "file_id": %q, "status": "pending"}
	], "next_actions": [{"command": %q, "description": %q}]}`, home, downloadID, home, downloadID,
		"alpacon api /api/webftp/downloads/"+downloadID+"/status/",
		"cp could not confirm the download of my-server:/var/log/a.log. Check its status before copying again"), stdout)
}

func emptyZip(t *testing.T) string {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, zip.NewWriter(&buf).Close())
	return buf.String()
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONReportsAnUnreadStatusAsPendingAndFails(t *testing.T) {
	newClient, home := cpJSONScene(t, singleUploadRoutes(reply(http.StatusNotFound, `{"detail": "gone"}`)))
	source := writeSource(t, home, "a.sh")

	stdout, stderr, code := runCpJSON(newClient, source, "my-server:/tmp/")

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	assert.JSONEq(t, fmt.Sprintf(`{"ok": false, "direction": "upload", "results": [
		{"source": %q, "destination": "my-server:/tmp/a.sh", "file_id": %q, "status": "pending"}
	], "next_actions": [{"command": %q, "description": %q}]}`, source, uploadID,
		"alpacon api /api/webftp/uploads/"+uploadID+"/status/",
		"cp could not confirm the upload of "+source+". Check its status before copying again"), stdout)
	envelope := readCpErrorEnvelope(t, stderr)
	assert.Contains(t, envelope.Message, "failed to check transfer status")
	require.NotEmpty(t, envelope.NextActions)
	assert.Equal(t, "alpacon api /api/webftp/uploads/"+uploadID+"/status/", envelope.NextActions[len(envelope.NextActions)-1].Command)
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONKeepsTheRateLimitHintOfAPendingTransfer(t *testing.T) {
	const hint = "Too many requests were made in a short time; wait, then retry."
	newClient, home := cpJSONScene(t, singleUploadRoutes(reply(http.StatusTooManyRequests, `{"code": "api_rate_limited", "gate": "rate", "hint": "`+hint+`"}`)))
	source := writeSource(t, home, "a.sh")

	var stderr string
	var code int
	synctest.Test(t, func(t *testing.T) {
		_, stderr, code = runCpJSON(newClient, source, "my-server:/tmp/")
	})

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	envelope := readCpErrorEnvelope(t, stderr)
	require.Len(t, envelope.NextActions, 2)
	assert.Equal(t, hint, envelope.NextActions[0].Description)
	assert.Equal(t, "alpacon api /api/webftp/uploads/"+uploadID+"/status/", envelope.NextActions[1].Command)
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONGivesAFailedTransferAMessageWhenTheServerSendsNone(t *testing.T) {
	newClient, home := cpJSONScene(t, singleUploadRoutes(reply(http.StatusOK, `{"success": false, "message": null}`)))
	source := writeSource(t, home, "a.sh")

	stdout, stderr, code := runCpJSON(newClient, source, "my-server:/tmp/")

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	assert.JSONEq(t, fmt.Sprintf(`{"ok": false, "direction": "upload", "results": [
		{"source": %q, "destination": "my-server:/tmp/a.sh", "file_id": %q, "status": "failed", "message": "the server reported the transfer failed without a reason"}
	]}`, source, uploadID), stdout)
	assert.Contains(t, stderr, "the server reported the transfer failed without a reason")
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONReportsADownloadWhoseCommandIDIsUnusable(t *testing.T) {
	newClient, home := cpJSONScene(t, map[string]func() (int, string){
		"POST /api/webftp/downloads/": reply(http.StatusCreated,
			`{"id": "`+downloadID+`", "command": "../x", "download_url": "`+downloadURL+`"}`),
	})

	stdout, stderr, code := runCpJSON(newClient, "my-server:/var/log/app.log", home)

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	assert.JSONEq(t, fmt.Sprintf(`{"ok": false, "direction": "download", "results": [
		{"source": "my-server:/var/log/app.log", "destination": %q, "file_id": %q, "status": "failed",
		 "message": "the server returned an unusable command ID"}
	]}`, filepath.Join(home, "app.log"), downloadID), stdout)
	assert.Contains(t, stderr, "unusable command ID")
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONKeepsAPendingFilesHintBesideAFailedOne(t *testing.T) {
	const hint = "Too many requests were made in a short time; wait, then retry."
	newClient, home := cpJSONScene(t, bulkUploadRoutes(reply(http.StatusOK, `{"success": false, "message": "No space left on device"}`), reply(http.StatusTooManyRequests, `{"code": "api_rate_limited", "gate": "rate", "hint": "`+hint+`"}`)))
	first, second := writeSource(t, home, "a.sh"), writeSource(t, home, "b.sh")

	var stderr string
	var code int
	synctest.Test(t, func(t *testing.T) {
		_, stderr, code = runCpJSON(newClient, first, second, "my-server:/tmp/")
	})

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	envelope := readCpErrorEnvelope(t, stderr)
	assert.Contains(t, envelope.Message, "No space left on device")
	var descriptions, commands []string
	for _, action := range envelope.NextActions {
		descriptions, commands = append(descriptions, action.Description), append(commands, action.Command)
	}
	assert.Contains(t, descriptions, hint)
	assert.Contains(t, commands, "alpacon api /api/webftp/uploads/"+secondUploadID+"/status/")
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONDoesNotCountUnreadStatusesAsFailedUploads(t *testing.T) {
	newClient, home := cpJSONScene(t, bulkUploadRoutes(reply(http.StatusNotFound, `{"detail": "gone"}`), reply(http.StatusNotFound, `{"detail": "gone"}`)))
	first, second := writeSource(t, home, "a.sh"), writeSource(t, home, "b.sh")

	_, stderr, code := runCpJSON(newClient, first, second, "my-server:/tmp/")

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	assert.NotContains(t, stderr, "upload failed")
	assert.Contains(t, stderr, "could not confirm the upload of 2 file(s)")
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONRetriesOnlyTheFailedBulkUploadInItsOriginalDirectory(t *testing.T) {
	tests := []struct {
		name  string
		flags []string
		dest  string
		want  string
	}{
		{name: "with trailing slash", dest: "my-server:/tmp/", want: "alpacon cp -u root "},
		{name: "without trailing slash", dest: "my-server:/tmp", want: "alpacon cp -u root "},
		{name: "keeping no-overwrite", flags: []string{"--no-overwrite"}, dest: "my-server:/tmp/", want: "alpacon cp -u root --no-overwrite "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			newClient, home := cpJSONScene(t, bulkUploadRoutes(
				reply(http.StatusOK, pendingStatus),
				reply(http.StatusOK, `{"success": false, "message": "permission denied"}`),
			))
			t.Chdir(home) // a bare name is one shell word on every platform
			writeSource(t, home, "a.sh")
			writeSource(t, home, "b.sh")
			args := append(append([]string{}, tt.flags...), "a.sh", "b.sh", tt.dest)

			var stderr string
			var code int
			synctest.Test(t, func(t *testing.T) {
				_, stderr, code = runCpJSON(newClient, args...)
			})

			assert.Equal(t, utils.ExitCodeGeneralError, code)
			envelope := readCpErrorEnvelope(t, stderr)
			assert.Contains(t, envelope.Message, tt.want+"b.sh 'my-server:/tmp/'")
			assert.NotContains(t, envelope.Message, "a.sh")
		})
	}
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONGivesNoCopyAgainAdviceForPendingTransfers(t *testing.T) {
	forbidden := reply(http.StatusForbidden, `{"detail": "permission denied"}`)
	tests := []struct {
		name       string
		routes     map[string]func() (int, string)
		args       func(*testing.T, string) []string
		statusPath string
	}{
		{
			name:   "bulk upload",
			routes: bulkUploadRoutes(forbidden, forbidden),
			args: func(t *testing.T, home string) []string {
				t.Helper()
				return []string{writeSource(t, home, "a.sh"), writeSource(t, home, "b.sh"), "my-server:/tmp/"}
			},
			statusPath: "/api/webftp/uploads/" + uploadID + "/status/",
		},
		{
			name:   "single download",
			routes: downloadRoutes(forbidden),
			args: func(_ *testing.T, home string) []string {
				return []string{"my-server:/var/log/app.log", home}
			},
			statusPath: "/api/webftp/downloads/" + downloadID + "/status/",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			newClient, home := cpJSONScene(t, tt.routes)
			args := tt.args(t, home)

			var stdout, stderr string
			var code int
			synctest.Test(t, func(t *testing.T) {
				stdout, stderr, code = runCpJSON(newClient, args...)
			})

			assert.Equal(t, utils.ExitCodeGeneralError, code)
			assert.Contains(t, stdout, `"status": "pending"`)
			assert.NotContains(t, stderr, "alpacon cp -u root")
			assert.Contains(t, stderr, "alpacon api "+tt.statusPath)
		})
	}
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONKeepsEachFilesErrorWhenOnlyAnotherFileHitAPermissionError(t *testing.T) {
	newClient, home := cpJSONScene(t, bulkUploadRoutes(
		reply(http.StatusForbidden, `{"detail": "permission denied"}`),
		reply(http.StatusOK, `{"success": false, "message": "No space left on device"}`),
	))
	first, second := writeSource(t, home, "a.sh"), writeSource(t, home, "b.sh")

	var stdout, stderr string
	var code int
	synctest.Test(t, func(t *testing.T) {
		stdout, stderr, code = runCpJSON(newClient, first, second, "my-server:/tmp/")
	})

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	assert.Contains(t, stdout, `"status": "pending"`)
	assert.NotContains(t, stderr, "alpacon cp -u root")
	assert.Contains(t, stderr, "No space left on device")
	assert.Contains(t, stderr, "alpacon api /api/webftp/uploads/"+uploadID+"/status/")
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONReportsTheFilePathTheServerResolvedForASingleUpload(t *testing.T) {
	tests := []struct {
		name       string
		dest       string
		serverPath string
		want       string
	}{
		{name: "home directory", dest: "my-server:~", serverPath: "/home/alice/a.sh", want: "my-server:/home/alice/a.sh"},
		{name: "directory echoed as sent", dest: "my-server:/tmp/", serverPath: "/tmp/", want: "my-server:/tmp/a.sh"},
		{name: "home echoed as sent", dest: "my-server:~", serverPath: "~", want: "my-server:~"},
		{name: "no path in the response", dest: "my-server:/tmp/", want: "my-server:/tmp/a.sh"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			routes := singleUploadRoutes(reply(http.StatusOK, completeStatus))
			routes["POST /api/webftp/uploads/"] = reply(http.StatusCreated, fmt.Sprintf(`{"upload_url":"http://stub.invalid/put","id": %q, "path": %q}`, uploadID, tt.serverPath))
			newClient, home := cpJSONScene(t, routes)
			source := writeSource(t, home, "a.sh")

			stdout, stderr, code := runCpJSON(newClient, source, tt.dest)

			assert.Equal(t, 0, code, stderr)
			assert.JSONEq(t, fmt.Sprintf(`{"ok": true, "direction": "upload", "results": [
				{"source": %q, "destination": %q, "file_id": %q, "status": "completed"}
			]}`, source, tt.want, uploadID), stdout)
		})
	}
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONKeepsAnUnreadDownloadStatusPendingInsteadOfCallingTheSourceMissing(t *testing.T) {
	newClient, home := cpJSONScene(t, downloadRoutes(reply(http.StatusNotFound, `{"detail": "file not found"}`)))

	var stdout, stderr string
	var code int
	synctest.Test(t, func(t *testing.T) {
		stdout, stderr, code = runCpJSON(newClient, "my-server:/var/log/app.log", home)
	})

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	assert.Contains(t, stdout, `"status": "pending"`)
	assert.NotContains(t, stderr, "Source file not found")
	assert.Contains(t, stderr, "Could not confirm the download from")
	assert.Contains(t, stderr, "alpacon api /api/webftp/downloads/"+downloadID+"/status/")
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONGivesNoRemoteAdviceForALocalFileItCannotRead(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("mode 0000 does not stop this account from reading the file")
	}
	newClient, home := cpJSONScene(t, singleUploadRoutes(reply(http.StatusOK, completeStatus)))
	source := writeSource(t, home, "a.sh")
	require.NoError(t, os.Chmod(source, 0o000))

	_, stderr, code := runCpJSON(newClient, source, "my-server:/tmp/")

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	assert.Contains(t, stderr, "permission denied")
	assert.NotContains(t, stderr, "alpacon cp -u root")
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONBlamesNoLocalSourceForAnErrorAfterTheUploadStarted(t *testing.T) {
	missing := reply(http.StatusNotFound, `{"detail": "no such file or directory"}`)
	tests := []struct {
		name   string
		second func() (int, string)
		want   string
	}{
		{name: "beside a full disk", second: reply(http.StatusOK, `{"success": false, "message": "No space left on device"}`), want: "No space left on device"},
		{name: "with no confirmed failure", second: reply(http.StatusOK, completeStatus), want: "Could not confirm the upload to"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			newClient, home := cpJSONScene(t, bulkUploadRoutes(missing, tt.second))
			first, second := writeSource(t, home, "a.sh"), writeSource(t, home, "b.sh")

			var stderr string
			var code int
			synctest.Test(t, func(t *testing.T) {
				_, stderr, code = runCpJSON(newClient, first, second, "my-server:/tmp/")
			})

			assert.Equal(t, utils.ExitCodeGeneralError, code)
			assert.NotContains(t, stderr, "Source file(s) not found")
			assert.Contains(t, stderr, tt.want)
		})
	}
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONKeepsTheDestinationErrorOfARefusedCreate(t *testing.T) {
	newClient, home := cpJSONScene(t, map[string]func() (int, string){
		"POST /api/webftp/uploads/": reply(http.StatusBadRequest, `{"detail": "destination: no such file or directory"}`),
	})
	source := writeSource(t, home, "a.sh")

	_, stderr, code := runCpJSON(newClient, source, "my-server:/missing/")

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	assert.Contains(t, stderr, "destination: no such file or directory")
	assert.NotContains(t, stderr, "Source file(s) not found")
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONDoesNotCallTheServerMissingForAnUnreadUploadStatus(t *testing.T) {
	newClient, home := cpJSONScene(t, singleUploadRoutes(reply(http.StatusNotFound, `{"detail": "server not found"}`)))
	source := writeSource(t, home, "a.sh")

	var stderr string
	var code int
	synctest.Test(t, func(t *testing.T) {
		_, stderr, code = runCpJSON(newClient, source, "my-server:/tmp/")
	})

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	assert.Contains(t, stderr, "Could not confirm the upload to")
	assert.NotContains(t, stderr, "Server is registered")
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONKeepsRecursiveInTheDownloadRetry(t *testing.T) {
	routes := downloadRoutes(reply(http.StatusOK, `{"success": false, "message": "permission denied"}`))
	routes["GET /api/webftp/downloads/"+downloadID+"/status/"] = reply(http.StatusOK, `{"success":false}`)
	routes["GET /api/events/commands/"+downloadCmdID+"/"] = reply(http.StatusOK, `{"status": "failed", "success": false, "result": "permission denied"}`)
	newClient, home := cpJSONScene(t, routes)
	t.Chdir(home)

	var stderr string
	var code int
	synctest.Test(t, func(t *testing.T) {
		_, stderr, code = runCpJSON(newClient, "-r", "my-server:/var/log", ".")
	})

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	assert.Contains(t, readCpErrorEnvelope(t, stderr).Message, "alpacon cp -u root -r 'my-server:/var/log' .")
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONKeepsEachPathOneWordInAnUploadRetry(t *testing.T) {
	denied := reply(http.StatusOK, `{"success": false, "message": "permission denied"}`)
	tests := []struct {
		name    string
		file    string
		want    string
		notWant string
	}{
		{name: "space", file: "src assets", want: "alpacon cp -u root 'src assets' 'my-server:/opt/'"},
		{name: "a name no shell quoting keeps everywhere", file: "it's", want: "Upload again with -u root", notWant: "alpacon cp -u root"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			newClient, home := cpJSONScene(t, singleUploadRoutes(denied))
			t.Chdir(home)
			writeSource(t, home, tt.file)

			_, stderr, code := runCpJSON(newClient, tt.file, "my-server:/opt/")

			assert.Equal(t, utils.ExitCodeGeneralError, code)
			message := readCpErrorEnvelope(t, stderr).Message
			assert.Contains(t, message, tt.want)
			if tt.notWant != "" {
				assert.NotContains(t, message, tt.notWant)
			}
		})
	}
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONSeparatesTheSourcesOfADownloadRetry(t *testing.T) {
	routes := downloadRoutes(reply(http.StatusOK, pendingStatus))
	routes["POST /api/webftp/downloads/bulk/"] = routes["POST /api/webftp/downloads/"]
	routes["GET /api/webftp/downloads/"+downloadID+"/status/"] = reply(http.StatusOK, `{"success":false}`)
	routes["GET /api/events/commands/"+downloadCmdID+"/"] = reply(http.StatusOK, `{"status": "failed", "success": false, "result": "permission denied"}`)
	newClient, home := cpJSONScene(t, routes)
	t.Chdir(home)

	var stderr string
	var code int
	synctest.Test(t, func(t *testing.T) {
		_, stderr, code = runCpJSON(newClient, "my-server:/a.log", "my-server:/b.log", ".")
	})

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	assert.Contains(t, readCpErrorEnvelope(t, stderr).Message, "alpacon cp -u root 'my-server:/a.log' 'my-server:/b.log' .")
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONKeepsTheAccountWhenTheRemotePathIsItsHome(t *testing.T) {
	denied := reply(http.StatusOK, `{"success": false, "message": "permission denied"}`)
	t.Run("partial upload", func(t *testing.T) {
		for _, dest := range []string{"my-server:~", "my-server:~/dir"} {
			newClient, home := cpJSONScene(t, bulkUploadRoutes(reply(http.StatusOK, completeStatus), denied))
			first, second := writeSource(t, home, "a.sh"), writeSource(t, home, "b.sh")

			_, stderr, code := runCpJSON(newClient, "-u", "alice", first, second, dest)

			assert.Equal(t, utils.ExitCodeGeneralError, code, dest)
			message := readCpErrorEnvelope(t, stderr).Message
			assert.Contains(t, message, "Permission denied uploading", dest)
			assert.NotContains(t, message, "-u root", dest)
		}
	})
	t.Run("download", func(t *testing.T) {
		for _, source := range []string{"my-server:~/app.log", `alice@my-server:"~/app.log"`} {
			routes := downloadRoutes(reply(http.StatusOK, pendingStatus))
			routes["GET /api/webftp/downloads/"+downloadID+"/status/"] = reply(http.StatusOK, `{"success":false}`)
			routes["GET /api/events/commands/"+downloadCmdID+"/"] = reply(http.StatusOK, `{"status": "failed", "success": false, "result": "permission denied"}`)
			newClient, home := cpJSONScene(t, routes)

			var stderr string
			var code int
			synctest.Test(t, func(t *testing.T) {
				_, stderr, code = runCpJSON(newClient, source, home)
			})

			assert.Equal(t, utils.ExitCodeGeneralError, code)
			message := readCpErrorEnvelope(t, stderr).Message
			assert.Contains(t, message, "Permission denied downloading", source)
			assert.NotContains(t, message, "alpacon cp -u", source)
		}
	})
	t.Run("retry command", func(t *testing.T) {
		routes := downloadRoutes(reply(http.StatusOK, pendingStatus))
		routes["GET /api/webftp/downloads/"+downloadID+"/status/"] = reply(http.StatusOK, `{"success":false}`)
		routes["GET /api/events/commands/"+downloadCmdID+"/"] = reply(http.StatusOK, `{"status": "failed", "success": false, "result": "file not found"}`)
		newClient, _ := cpJSONScene(t, routes)

		var stderr string
		var code int
		synctest.Test(t, func(t *testing.T) {
			_, stderr, code = runCpJSON(newClient, "alice@my-server:~/app.log", ".")
		})

		assert.Equal(t, utils.ExitCodeGeneralError, code)
		message := readCpErrorEnvelope(t, stderr).Message
		assert.Contains(t, message, "alpacon exec -u alice my-server 'ls -la ~'")
		assert.Contains(t, message, "alpacon cp -u alice -r 'my-server:~/app.log' .")
	})
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONKeepsAOneLetterServerRemoteInItsResults(t *testing.T) {
	t.Run("download", func(t *testing.T) {
		newClient, home := cpJSONScene(t, downloadRoutes(reply(http.StatusOK, completeStatus)))

		var stdout, stderr string
		var code int
		synctest.Test(t, func(t *testing.T) {
			stdout, stderr, code = runCpJSON(newClient, "alice@h:/var/log/app.log", home)
		})

		assert.Equal(t, 0, code, stderr)
		var report copyReport
		require.NoError(t, json.Unmarshal([]byte(stdout), &report), stdout)
		require.Len(t, report.Results, 1)
		assert.Equal(t, "alice@h:/var/log/app.log", report.Results[0].Source)
		assert.True(t, utils.IsRemoteTargetOnEveryOS(report.Results[0].Source), report.Results[0].Source)
	})
	t.Run("upload", func(t *testing.T) {
		newClient, home := cpJSONScene(t, singleUploadRoutes(reply(http.StatusOK, completeStatus)))
		source := writeSource(t, home, "a.sh")

		stdout, stderr, code := runCpJSON(newClient, source, "alice@h:/tmp/")

		assert.Equal(t, 0, code, stderr)
		var report copyReport
		require.NoError(t, json.Unmarshal([]byte(stdout), &report), stdout)
		require.Len(t, report.Results, 1)
		assert.Equal(t, "alice@h:/tmp/a.sh", report.Results[0].Destination)
		assert.True(t, utils.IsRemoteTargetOnEveryOS(report.Results[0].Destination), report.Results[0].Destination)
	})
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONReportsEachPathTheServerResolvedForABulkUpload(t *testing.T) {
	tests := []struct {
		name          string
		first, second string
		want          []string
	}{
		{name: "home directory", first: "/home/alice/a.sh", second: "/home/alice/b.sh", want: []string{"my-server:/home/alice/a.sh", "my-server:/home/alice/b.sh"}},
		{name: "directory echoed as sent", first: "~/", second: "~/", want: []string{"alice@my-server:~/a.sh", "alice@my-server:~/b.sh"}},
		{name: "one path missing", first: "/home/alice/a.sh", want: []string{"my-server:/home/alice/a.sh", "alice@my-server:~/b.sh"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			done := reply(http.StatusOK, completeStatus)
			routes := bulkUploadRoutes(done, done)
			routes["POST /api/webftp/uploads/bulk/"] = reply(http.StatusCreated, fmt.Sprintf(`[{"upload_url":"http://stub.invalid/put","id": %q, "name": "a.sh", "path": %q}, {"upload_url":"http://stub.invalid/put","id": %q, "name": "b.sh", "path": %q}]`, uploadID, tt.first, secondUploadID, tt.second))
			newClient, home := cpJSONScene(t, routes)

			stdout, stderr, code := runCpJSON(newClient, "-u", "alice", writeSource(t, home, "a.sh"), writeSource(t, home, "b.sh"), "my-server:~")

			require.Zero(t, code, stderr)
			var report copyReport
			require.NoError(t, json.Unmarshal([]byte(stdout), &report))
			got := make([]string, len(report.Results))
			for i, result := range report.Results {
				got[i] = result.Destination
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONReadsNoPermissionErrorInAFileName(t *testing.T) {
	const name = "access denied.log"
	routes := bulkUploadRoutes(
		reply(http.StatusOK, `{"success": false, "message": "No space left on device"}`),
		reply(http.StatusOK, completeStatus),
	)
	routes["POST /api/webftp/uploads/bulk/"] = reply(http.StatusCreated, fmt.Sprintf(`[{"upload_url":"http://stub.invalid/put","id": %q, "name": %q}, {"upload_url":"http://stub.invalid/put","id": %q, "name": "b.sh"}]`, uploadID, name, secondUploadID))
	newClient, home := cpJSONScene(t, routes)

	_, stderr, code := runCpJSON(newClient, writeSource(t, home, name), writeSource(t, home, "b.sh"), "my-server:/tmp/")

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	message := readCpErrorEnvelope(t, stderr).Message
	assert.Contains(t, message, name+": No space left on device")
	assert.NotContains(t, message, "-u root")
}

func TestCopyAdviceNamesNoCommandForABackslashPath(t *testing.T) {
	t.Parallel()

	got := copyAdvice("Upload as root", "Upload again with -u root", copyOptions{}.as("root"), true, []string{`C:\tmp\b.sh`}, "my-server:/tmp/")

	assert.Equal(t, "Upload again with -u root", got)
}

// Serial: cpJSONScene sets HOME. Every way cp builds a result meets every way the account is
// chosen here, so a new transfer path that loses the account fails this table.
func TestCpJSONNamesTheAccountOfEveryHomeRelativeRemotePath(t *testing.T) {
	uploadCreate := func(account string) string {
		return `{"upload_url":"http://stub.invalid/put","id": "` + uploadID + `", "username": "` + account + `"}`
	}
	bulkCreate := func(account string) string {
		return `[{"upload_url":"http://stub.invalid/put","id": "` + uploadID + `", "name": "a", "username": "` + account + `"}, {"upload_url":"http://stub.invalid/put","id": "` + secondUploadID + `", "name": "b", "username": "` + account + `"}]`
	}
	done := reply(http.StatusOK, completeStatus)
	shapes := []struct {
		name   string
		upload bool
		zip    bool // the storage serves an archive cp extracts
		flags  []string
		paths  []string // the remote paths as typed, without an account
		local  func(t *testing.T, home string) []string
		routes func(account string) map[string]func() (int, string)
		want   []string // the remote side of each result, with ACCOUNT@ where the account belongs
	}{
		{
			name: "file upload", upload: true, paths: []string{"my-server:~/dir/"},
			local: func(t *testing.T, home string) []string { t.Helper(); return []string{writeSource(t, home, "a")} },
			routes: func(account string) map[string]func() (int, string) {
				routes := singleUploadRoutes(done)
				routes["POST /api/webftp/uploads/"] = reply(http.StatusCreated, uploadCreate(account))
				return routes
			},
			want: []string{"ACCOUNT@my-server:~/dir/a"},
		},
		{
			name: "bulk upload", upload: true, paths: []string{"my-server:~/dir/"},
			local: func(t *testing.T, home string) []string {
				t.Helper()
				return []string{writeSource(t, home, "a"), writeSource(t, home, "b")}
			},
			routes: func(account string) map[string]func() (int, string) {
				routes := bulkUploadRoutes(done, done)
				routes["POST /api/webftp/uploads/bulk/"] = reply(http.StatusCreated, bulkCreate(account))
				return routes
			},
			want: []string{"ACCOUNT@my-server:~/dir/a", "ACCOUNT@my-server:~/dir/b"},
		},
		{
			name: "folder upload", upload: true, flags: []string{"-r"}, paths: []string{"my-server:~/dir/"},
			local: func(t *testing.T, home string) []string { t.Helper(); return []string{sourceDir(t, home, "a")} },
			routes: func(account string) map[string]func() (int, string) {
				routes := singleUploadRoutes(done)
				routes["POST /api/webftp/uploads/"] = reply(http.StatusCreated, uploadCreate(account))
				return routes
			},
			want: []string{"ACCOUNT@my-server:~/dir/a"},
		},
		{
			name: "bulk folder upload", upload: true, flags: []string{"-r"}, paths: []string{"my-server:~/dir/"},
			local: func(t *testing.T, home string) []string {
				t.Helper()
				return []string{sourceDir(t, home, "a"), sourceDir(t, home, "b")}
			},
			routes: func(account string) map[string]func() (int, string) {
				routes := bulkUploadRoutes(done, done)
				routes["POST /api/webftp/uploads/bulk/"] = reply(http.StatusCreated, bulkCreate(account))
				return routes
			},
			want: []string{"ACCOUNT@my-server:~/dir/a", "ACCOUNT@my-server:~/dir/b"},
		},
		{
			name: "file download", paths: []string{"my-server:~/app.log"},
			routes: func(account string) map[string]func() (int, string) { return accountDownloadRoutes(account, "") },
			want:   []string{"ACCOUNT@my-server:~/app.log"},
		},
		{
			name: "quoted file download", paths: []string{`my-server:"~/app.log"`},
			routes: func(account string) map[string]func() (int, string) { return accountDownloadRoutes(account, "") },
			want:   []string{"ACCOUNT@my-server:~/app.log"},
		},
		{
			name: "archive download", zip: true, paths: []string{"my-server:~/a.log", "my-server:/var/b.log"},
			routes: func(account string) map[string]func() (int, string) { return accountDownloadRoutes(account, "bulk/") },
			want:   []string{"ACCOUNT@my-server:~/a.log", "my-server:/var/b.log"},
		},
		{
			name: "archive download from home", zip: true, paths: []string{"my-server:~/a.log", "my-server:~/b.log"},
			routes: func(account string) map[string]func() (int, string) { return accountDownloadRoutes(account, "bulk/") },
			want:   []string{"ACCOUNT@my-server:~/a.log", "ACCOUNT@my-server:~/b.log"},
		},
		{
			name: "folder download", zip: true, flags: []string{"-r"}, paths: []string{"my-server:~/logs"},
			routes: func(account string) map[string]func() (int, string) { return accountDownloadRoutes(account, "") },
			want:   []string{"ACCOUNT@my-server:~/logs"},
		},
	}
	accounts := []struct {
		name, inline, flag, reported, want string
	}{
		{name: "inline user", inline: "alice@", want: "alice"},
		{name: "-u over the inline user", inline: "alice@", flag: "bob", want: "bob"},
		{name: "the server's account over the requested one", flag: "bob", reported: "carol", want: "carol"},
		{name: "default account the server reports", reported: "carol", want: "carol"},
		{name: "default account the server does not report"},
	}
	for _, shape := range shapes {
		for _, account := range accounts {
			t.Run(shape.name+" with "+account.name, func(t *testing.T) {
				routes := shape.routes(account.reported)
				if shape.zip {
					routes["GET /storage/app.log"] = reply(http.StatusOK, emptyZip(t))
				}
				newClient, home := cpJSONScene(t, routes)
				args := slices.Clone(shape.flags)
				if account.flag != "" {
					args = append(args, "-u", account.flag)
				}
				remote := make([]string, len(shape.paths))
				for i, path := range shape.paths {
					remote[i] = account.inline + path
				}
				if shape.upload {
					args = append(append(args, shape.local(t, home)...), remote...)
				} else {
					args = append(append(args, remote...), home)
				}

				var stdout, stderr string
				var code int
				synctest.Test(t, func(t *testing.T) {
					stdout, stderr, code = runCpJSON(newClient, args...)
				})

				require.Equal(t, 0, code, stderr)
				var report copyReport
				require.NoError(t, json.Unmarshal([]byte(stdout), &report), stdout)
				got := make([]string, len(report.Results))
				for i, result := range report.Results {
					got[i] = result.Source
					if shape.upload {
						got[i] = result.Destination
					}
				}
				prefix := ""
				if account.want != "" {
					prefix = account.want + "@"
				}
				want := make([]string, len(shape.want))
				for i, path := range shape.want {
					want[i] = strings.Replace(path, "ACCOUNT@", prefix, 1)
				}
				assert.Equal(t, want, got)
			})
		}
	}
}

// accountDownloadRoutes serves a download whose create response names account, at the single
// route or, with bulk "bulk/", the archive route.
func accountDownloadRoutes(account, bulk string) map[string]func() (int, string) {
	routes := downloadRoutes(reply(http.StatusOK, completeStatus))
	delete(routes, "POST /api/webftp/downloads/")
	routes["POST /api/webftp/downloads/"+bulk] = reply(http.StatusCreated, strings.Replace(downloadCreate, `{`, `{"username": "`+account+`", `, 1))
	return routes
}

func sourceDir(t *testing.T, home, name string) string {
	t.Helper()
	dir := filepath.Join(home, name)
	require.NoError(t, os.Mkdir(dir, 0o700))
	writeSource(t, dir, "f")
	return dir
}

// unansweredThenRefused plays a trigger whose first attempt got no answer and whose replay the
// WorkSession gate refused, as the transport reports both to the request's trace.
type unansweredThenRefused struct{ next http.RoundTripper }

func (u unansweredThenRefused) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Path != "/api/webftp/uploads/"+uploadID+"/upload/" {
		return u.next.RoundTrip(req)
	}
	trace := httptrace.ContextClientTrace(req.Context())
	trace.GetConn(req.URL.Host)
	trace.GotConn(httptrace.GotConnInfo{Reused: true})
	trace.GetConn(req.URL.Host)
	trace.GotConn(httptrace.GotConnInfo{})
	trace.GotFirstResponseByte()
	return &http.Response{
		StatusCode: http.StatusForbidden,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"code": "work_session_expired"}`)),
		Request:    req,
	}, nil
}

// Serial: cpJSONScene sets HOME.
func TestCpKeepsThePendingStatusCheckWhenTheWorkSessionGateRefusesTheReplay(t *testing.T) {
	statusCheck := "alpacon api /api/webftp/uploads/" + uploadID + "/status/"
	tests := []struct {
		name string
		run  func(cmdtest.Build, ...string) (string, string, int)
		want func(t *testing.T, stderr string)
	}{
		{
			name: "json",
			run:  cmdtest.RunJSON,
			want: func(t *testing.T, stderr string) {
				t.Helper()
				commands := []string{}
				for _, action := range readCpErrorEnvelope(t, stderr).NextActions {
					commands = append(commands, action.Command)
				}
				assert.Contains(t, commands, statusCheck)
			},
		},
		{
			name: "table",
			run:  cmdtest.RunCaptured,
			want: func(t *testing.T, stderr string) {
				t.Helper()
				assert.Equal(t, 1, strings.Count(stderr, statusCheck), stderr)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stubbed, home := cpJSONScene(t, singleUploadRoutes(reply(http.StatusOK, completeStatus)))
			source := writeSource(t, home, "a.sh")
			newClient := func() (*client.AlpaconClient, error) {
				ac, err := stubbed()
				if err != nil {
					return nil, err
				}
				ac.HTTPClient = &http.Client{Transport: unansweredThenRefused{next: ac.HTTPClient.Transport}}
				return ac, nil
			}

			_, stderr, code := tt.run(func(ios *utils.IOStreams) *cobra.Command { return NewCpCmd(newClient, ios) }, source, "my-server:/tmp/")

			assert.Equal(t, utils.ExitCodeWorkSessionDenied, code, stderr)
			tt.want(t, stderr)
		})
	}
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONPointsADownloadsChecksAtTheAccountTheServerRanItAs(t *testing.T) {
	const session = "550e8400-e29b-41d4-a716-446655440000"
	tests := []struct {
		name, reported, result, want string
	}{
		{name: "missing file", reported: "carol", result: "file not found", want: "alpacon exec -u carol -g ops my-server 'ls -la ~'"},
		{name: "permission denied", reported: "carol", result: "permission denied", want: "alpacon exec -u carol -g ops my-server 'ls -la ~/app.log'"},
		{
			name: "account no shell reads alike", reported: `EXAMPLE\\carol`, result: "file not found",
			want: `File exists: run ls -la on "~" on server 'my-server' as user 'EXAMPLE\carol', group 'ops'`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			routes := accountDownloadRoutes(tt.reported, "")
			routes["GET /api/webftp/downloads/"+downloadID+"/status/"] = reply(http.StatusOK, `{"success":false}`)
			routes["GET /api/events/commands/"+downloadCmdID+"/"] = reply(http.StatusOK, `{"status": "failed", "success": false, "result": "`+tt.result+`"}`)
			newClient, home := cpJSONScene(t, routes)

			var stderr string
			var code int
			synctest.Test(t, func(t *testing.T) {
				_, stderr, code = runCpJSON(newClient, "-u", "bob", "-g", "ops", "--work-session", session, "my-server:~/app.log", home)
			})

			assert.Equal(t, utils.ExitCodeGeneralError, code)
			message := readCpErrorEnvelope(t, stderr).Message
			assert.Contains(t, message, tt.want)
			assert.NotContains(t, message, "bob")
		})
	}
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONKeepsTheOptionsInTheFolderExampleForAMissingLocalSource(t *testing.T) {
	newClient, home := cpJSONScene(t, map[string]func() (int, string){})
	t.Chdir(home)

	_, stderr, code := runCpJSON(newClient, "-u", "alice", "-g", "ops", "--work-session", "550e8400-e29b-41d4-a716-446655440000", "missing", "my-server:/opt/")

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	assert.Contains(t, readCpErrorEnvelope(t, stderr).Message,
		"For folders, use -r flag: alpacon cp -u alice -g ops -r --work-session 550e8400-e29b-41d4-a716-446655440000 '/local/folder' 'my-server:/opt/'")
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONKeepsTheAccountGroupAndSessionInARetryToAnotherDirectory(t *testing.T) {
	newClient, home := cpJSONScene(t, bulkUploadRoutes(
		reply(http.StatusOK, completeStatus),
		reply(http.StatusOK, `{"success": false, "message": "permission denied"}`),
	))
	t.Chdir(home) // a bare name is one shell word on every platform
	writeSource(t, home, "a.sh")
	writeSource(t, home, "b.sh")

	var stderr string
	var code int
	synctest.Test(t, func(t *testing.T) {
		_, stderr, code = runCpJSON(newClient, "-u", "alice", "-g", "ops", "--work-session", "550e8400-e29b-41d4-a716-446655440000", "a.sh", "b.sh", "my-server:/opt/")
	})

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	message := readCpErrorEnvelope(t, stderr).Message
	assert.Contains(t, message, "alpacon cp -u alice -g ops --work-session 550e8400-e29b-41d4-a716-446655440000 b.sh 'my-server:/tmp/'")
	assert.Contains(t, message, "Upload as root (with an agent WorkSession, root must be the account it approves): alpacon cp -u root --work-session 550e8400-e29b-41d4-a716-446655440000 b.sh 'my-server:/opt/'")
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONNamesNoCheckCommandForAPathTheRemoteShellWouldSplit(t *testing.T) {
	tests := []struct {
		name, source string
		unixOnly     bool // a Windows client reads a backslash as a separator
	}{
		{name: "command separator", source: "my-server:/var/log/a;b.log"},
		{name: "space", source: "my-server:/var/my logs/app.log"},
		{name: "single quote", source: "my-server:/var/log/it's.log"},
		{name: "backslash", source: `my-server:/var/log/a\b.log`, unixOnly: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.unixOnly && runtime.GOOS == "windows" {
				t.Skip("a Windows client reads a backslash as a separator")
			}
			routes := downloadRoutes(reply(http.StatusOK, pendingStatus))
			routes["GET /api/webftp/downloads/"+downloadID+"/status/"] = reply(http.StatusOK, `{"success":false}`)
			routes["GET /api/events/commands/"+downloadCmdID+"/"] = reply(http.StatusOK, `{"status": "failed", "success": false, "result": "permission denied"}`)
			newClient, home := cpJSONScene(t, routes)

			var stderr string
			var code int
			synctest.Test(t, func(t *testing.T) {
				_, stderr, code = runCpJSON(newClient, tt.source, home)
			})

			assert.Equal(t, utils.ExitCodeGeneralError, code)
			message := readCpErrorEnvelope(t, stderr).Message
			assert.Contains(t, message, "Check file permissions: run ls -la on")
			assert.NotContains(t, message, "alpacon exec")
		})
	}
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONPointsAPendingTransferWithoutAUUIDAtTheWebConsole(t *testing.T) {
	newClient, home := cpJSONScene(t, map[string]func() (int, string){
		"PUT /put":                            reply(http.StatusOK, ""),
		"POST /api/webftp/uploads/":           reply(http.StatusCreated, `{"upload_url":"http://stub.invalid/put","id": "t-1"}`),
		"GET /api/webftp/uploads/t-1/upload/": reply(http.StatusOK, `{}`),
		"GET /api/webftp/uploads/t-1/status/": reply(http.StatusOK, pendingStatus),
	})
	source := writeSource(t, home, "a.sh")

	var stdout, stderr string
	var code int
	synctest.Test(t, func(t *testing.T) {
		stdout, stderr, code = runCpJSON(newClient, source, "my-server:/tmp/")
	})

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	var report copyReport
	require.NoError(t, json.Unmarshal([]byte(stdout), &report), stdout)
	assert.Equal(t, []utils.NextAction{{Description: "cp could not confirm the upload of " + source + ". Check its status before copying again (check transfer t-1 in the Alpacon web console)"}}, report.NextActions)
	assert.Equal(t, report.NextActions, readCpErrorEnvelope(t, stderr).NextActions)
}

func TestReportCopyWarnsOfAPendingTransferAFailureCannotCarry(t *testing.T) {
	t.Parallel()
	ios, _, stderr := utils.TestIOStreams()
	results := []ftp.TransferResult{{Source: "a.sh", FileID: "t-1", Status: ftp.TransferPending}}

	err := reportCopy(ios, "upload", results, utils.NewSilentExitError(utils.ExitCodeGeneralError))

	require.Error(t, err)
	assert.Contains(t, stderr.String(), "cp could not confirm the upload of a.sh. Check its status before copying again (check transfer t-1 in the Alpacon web console)")
}

type closedPipe struct{}

func (closedPipe) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestReportCopyNamesTheCreatedTransfersInTheFailureItWords(t *testing.T) {
	t.Parallel()
	const id = "550e8400-e29b-41d4-a716-446655440000"
	tests := []struct {
		name   string
		status string
		out    io.Writer
	}{
		{name: "pending transfer", status: ftp.TransferPending, out: &bytes.Buffer{}},
		{name: "completed transfer whose results cannot be written", status: ftp.TransferCompleted, out: closedPipe{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ios, _, stderr := utils.TestIOStreams()
			require.NoError(t, ios.SetOutputFormat(utils.OutputFormatJSON))
			ios.Out = tt.out
			results := []ftp.TransferResult{{Source: "a.sh", FileID: id, Status: tt.status}}

			err := reportCopy(ios, "upload", results, nil)

			exitErr, ok := errors.AsType[*utils.ExitError](err)
			require.True(t, ok, "err: %v", err)
			ios.PrintExitError(exitErr)
			var envelope struct {
				Context struct {
					Created []utils.CreatedStep `json:"created"`
				} `json:"context"`
			}
			require.NoError(t, json.Unmarshal(stderr.Bytes(), &envelope), stderr.String())
			assert.Equal(t, []utils.CreatedStep{{Step: "upload", ID: id}}, envelope.Context.Created)
		})
	}
}

// Serial because cpJSONScene sets HOME.
func TestCpJSONTransferRefusal(t *testing.T) {
	for _, tc := range []struct {
		name, status, code, want string
		mint                     int
	}{
		{"too many requests", completeStatus, "throttled", "Wait before requesting a link.", 429},
		{"missing transfer", completeStatus, "webftp_transfer_not_found", "Transfer not found.", 404},
		{"storage failure", `{"success":false,"error_code":"webftp_checksum_mismatch","message":null}`, "webftp_checksum_mismatch", "File integrity verification failed.", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := "/api/webftp/downloads/" + downloadID + "/download-link/"
			routes := downloadRoutes(reply(200, tc.status))
			routes["POST /api/webftp/downloads/"] = reply(201, fmt.Sprintf(`{"id":%q,"download_link_path":%q,"download_url":%q}`, downloadID, path, downloadURL))
			delete(routes, "GET /storage/app.log")
			var minted int
			if tc.mint != 0 {
				routes["POST "+path] = func() (int, string) {
					minted++
					if tc.mint == 429 {
						return 429, `{"code":"throttled","hint":"Wait before requesting a link."}`
					}
					return tc.mint, fmt.Sprintf(`{"code":%q,"detail":"generic"}`, tc.code)
				}
			}
			newClient, home := cpJSONScene(t, routes)
			stdout, stderr, code := runCpJSON(newClient, "my-server:/var/log/app.log", home)
			assert.Equal(t, 1, code, stderr)
			assert.Contains(t, stderr, tc.want)
			assert.Contains(t, stderr, tc.code)
			assert.Contains(t, stdout, downloadID)
			assert.NotContains(t, stdout+stderr, downloadURL)
			assert.NoFileExists(t, filepath.Join(home, "app.log"))
			if tc.mint != 0 {
				assert.Equal(t, 1, minted)
			}
		})
	}
}

// Serial because cpJSONScene sets HOME.
func TestCpMissingStatusScopeKeepsTheCopyUnconfirmed(t *testing.T) {
	for _, tc := range []struct{ name, id, scope string }{
		{"download", downloadID, "downloaded_file:status"},
		{"upload", uploadID, "uploaded_file:status"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refusal := reply(403, fmt.Sprintf(`{"code":"api_token_scope_missing","gate":"token_scope","missing":%q}`, tc.scope))
			routes := downloadRoutes(refusal)
			if tc.name == "upload" {
				routes = singleUploadRoutes(refusal)
			}
			newClient, home := cpJSONScene(t, routes)
			source, dest := "my-server:/var/log/app.log", home
			if tc.name == "upload" {
				source, dest = writeSource(t, home, "a.sh"), "my-server:/tmp/"
			}
			synctest.Test(t, func(t *testing.T) {
				stdout, stderr, code := runCpJSON(newClient, source, dest)
				assert.Equal(t, 1, code, stderr)
				assert.Contains(t, stderr, utils.APITokenScopeMissing)
				var report copyReport
				require.NoError(t, json.Unmarshal([]byte(stdout), &report))
				require.Len(t, report.Results, 1)
				assert.Equal(t, tc.id, report.Results[0].FileID)
				assert.Equal(t, ftp.TransferPending, report.Results[0].Status)
				assert.Contains(t, stdout, "alpacon api /api/webftp/"+tc.name+"s/"+tc.id+"/status/")
				if tc.name == "download" {
					data, err := os.ReadFile(filepath.Join(home, "app.log"))
					require.NoError(t, err)
					assert.Equal(t, "log line", string(data))
				}
			})
		})
	}
}

// Serial because cpJSONScene sets HOME.
func TestCpMintsAfterCommandWithoutDownloadStatusScope(t *testing.T) {
	const (
		statusPath  = "/api/webftp/downloads/" + downloadID + "/status/"
		commandPath = "/api/events/commands/" + downloadCmdID + "/"
		mintPath    = "/api/webftp/downloads/" + downloadID + "/download-link/"
		legacy      = "https://legacy.example/unused"
		notReady    = "The file is still being prepared. Check its status again."
	)
	for _, tc := range []struct {
		name   string
		status int
		body   string
		table  bool
	}{
		{"ready", 200, `{"url":"https://files.example/minted"}`, false},
		{"not ready table", 409, `{"code":"webftp_not_ready","detail":"generic"}`, true},
		{"not ready json", 409, `{"code":"webftp_not_ready","detail":"generic"}`, false},
		{"forbidden", 403, `{"code":"permission_denied"}`, false},
		{"missing", 404, `{"code":"webftp_transfer_not_found"}`, false},
		{"throttled", 429, `{"code":"api_rate_limited"}`, false},
		{"unavailable", 503, `{"code":"webftp_storage_unavailable"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			reads := 0
			routes := map[string]func() (int, string){
				"POST /api/webftp/downloads/": func() (int, string) {
					calls = append(calls, "create")
					return 201, fmt.Sprintf(`{"id":%q,"command":%q,"download_link_path":%q,"download_url":%q}`, downloadID, downloadCmdID, mintPath, legacy)
				},
				"GET " + statusPath: func() (int, string) {
					calls = append(calls, "status")
					return 403, `{"code":"api_token_scope_missing","gate":"token_scope","missing":"downloaded_file:status"}`
				},
				"GET " + commandPath: func() (int, string) {
					reads++
					if reads == 1 {
						calls = append(calls, "running")
						return 200, `{"status":"running"}`
					}
					calls = append(calls, "completed")
					return 200, `{"status":"completed","success":true}`
				},
				"POST " + mintPath: func() (int, string) { calls = append(calls, "mint"); return tc.status, tc.body },
				"GET /minted":      func() (int, string) { calls = append(calls, "fetch"); return 200, "new bytes" },
				"GET /unused":      func() (int, string) { calls = append(calls, "legacy"); return 200, "legacy bytes" },
			}
			newClient, home := cpJSONScene(t, routes)
			run := cmdtest.RunJSON
			if tc.table {
				run = cmdtest.RunCaptured
			}
			synctest.Test(t, func(t *testing.T) {
				stdout, stderr, code := run(func(ios *utils.IOStreams) *cobra.Command { return NewCpCmd(newClient, ios) }, "my-server:/var/log/app.log", home)
				assert.Equal(t, 1, code, stderr)
				assert.NotContains(t, stdout+stderr, legacy)
				want := []string{"create", "status", "running", "completed", "mint"}
				dest := filepath.Join(home, "app.log")
				if tc.status == 200 {
					want = append(want, "fetch")
					data, err := os.ReadFile(dest)
					require.NoError(t, err)
					assert.Equal(t, "new bytes", string(data))
					assert.Contains(t, stderr, utils.APITokenScopeMissing)
				} else {
					assert.NoFileExists(t, dest)
					assert.NotContains(t, stderr, utils.APITokenScopeMissing)
				}
				assert.Equal(t, want, calls)
				if tc.status == 409 {
					assert.Contains(t, stderr, "download transfer "+downloadID+": "+notReady)
					if !tc.table {
						assert.Contains(t, stdout, downloadID)
						assert.Contains(t, stderr, `"error_code":"webftp_not_ready"`)
					}
				}
			})
		})
	}
}

// Serial because cpJSONScene sets HOME.
func TestCpPendingDownloadStopsOnCommandFailure(t *testing.T) {
	for _, tc := range []struct {
		name, detail string
		held         bool
		exit         int
	}{
		{"rejected", `{"status":"rejected","rejection_cause":"risk_denied"}`, false, 6},
		{"approval denied", `{"status":"denied","denial_code":"account_not_resolved"}`, true, 6},
		{"denied at deadline", `{"status":"denied","denial_code":"account_not_resolved"}`, true, 6},
		{"failed", `{"status":"completed","success":false,"result":"copy stopped"}`, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "denied at deadline" {
				t.Setenv("ALPACON_EXEC_TIMEOUT", "1s")
			}
			polls, commands := 0, 0
			routes := downloadRoutes(func() (int, string) { polls++; return 200, pendingStatus })
			delete(routes, "GET /storage/app.log")
			routes["GET /api/events/commands/"+downloadCmdID+"/"] = func() (int, string) {
				commands++
				if tc.held && commands == 1 {
					return 200, `{"status":"awaiting_approval"}`
				}
				return 200, tc.detail
			}
			newClient, home := cpJSONScene(t, routes)
			synctest.Test(t, func(t *testing.T) {
				stdout, stderr, code := runCpJSON(newClient, "my-server:/var/log/app.log", home)
				assert.Equal(t, tc.exit, code, stderr)
				assert.Equal(t, 1, polls)
				assert.Contains(t, stdout, `"status": "failed"`)
				if tc.exit == 1 {
					assert.Contains(t, stderr, "copy stopped")
				}
				assert.NoFileExists(t, filepath.Join(home, "app.log"))
			})
		})
	}
}

func TestCpJSONDownloadIntegrity(t *testing.T) {
	newClient, home := cpJSONScene(t, downloadRoutes(reply(200, `{"success":true,"integrity":"verified","size":0}`)))
	stdout, stderr, code := runCpJSON(newClient, "my-server:/var/log/app.log", home)
	assert.Equal(t, 1, code)
	assert.NoFileExists(t, filepath.Join(home, "app.log"))
	assert.Contains(t, stdout, downloadID)
	assert.NotContains(t, stdout+stderr, downloadURL)
	envelope := readCpErrorEnvelope(t, stderr)
	assert.Contains(t, envelope.Message, downloadID)
	assert.Contains(t, envelope.Message, "alpacon cp")
}

func TestCpUploadPreparation(t *testing.T) {
	original := prepareUploadFiles
	t.Cleanup(func() { prepareUploadFiles = original })
	for _, paths := range [][]string{{"a"}, {"a", "b"}} {
		t.Run(fmt.Sprint(len(paths)), func(t *testing.T) {
			msg := utils.WebFTPMessage("webftp_file_too_large")
			prepareUploadFiles = func(got []string) (*ftp.PreparedUpload, error) {
				assert.Equal(t, paths, got)
				return nil, errors.New(msg)
			}
			newClient := func() (*client.AlpaconClient, error) {
				t.Error("unexpected client creation")
				return nil, errors.New("unexpected client creation")
			}
			out, stderr, code := runCpJSON(newClient, append(paths, "my-server:/tmp/")...)
			assert.Empty(t, out)
			assert.Equal(t, 1, code)
			assert.Contains(t, stderr, msg)
		})
	}
}
