package ftp

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"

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

// cpJSONScene points HOME at an empty directory and returns a client factory answering from
// routes, keyed "METHOD /path"; an unknown route fails the test. Serial: it sets HOME.
func cpJSONScene(t *testing.T, routes map[string]func() (int, string)) (func() (*client.AlpaconClient, error), string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir reads it on Windows
	t.Setenv("ALPACON_WORK_SESSION", "")
	stub := testutil.StubClient(func(r *http.Request) (int, string) {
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
func TestCpJSONReportsTheUploadedFileAndItsID(t *testing.T) {
	newClient, home := cpJSONScene(t, map[string]func() (int, string){
		"GET /api/servers/servers/":                        reply(http.StatusOK, serverListBody),
		"POST /api/webftp/uploads/":                        reply(http.StatusCreated, `{"id": "`+uploadID+`"}`),
		"GET /api/webftp/uploads/" + uploadID + "/upload/": reply(http.StatusOK, `{}`),
		"GET /api/webftp/uploads/" + uploadID + "/status/": reply(http.StatusOK, completeStatus),
	})
	source := writeSource(t, home, "a.sh")

	stdout, stderr, code := runCpJSON(newClient, source, "my-server:/tmp/")

	assert.Equal(t, 0, code, stderr)
	assert.JSONEq(t, fmt.Sprintf(`{"ok": true, "direction": "upload", "results": [
		{"source": %q, "destination": "my-server:/tmp/a.sh", "file_id": %q, "status": "completed"}
	]}`, source, uploadID), stdout)
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONReportsEachFileWhenOneOfSeveralUploadsFails(t *testing.T) {
	newClient, home := cpJSONScene(t, map[string]func() (int, string){
		"GET /api/servers/servers/":                              reply(http.StatusOK, serverListBody),
		"POST /api/webftp/uploads/bulk/":                         reply(http.StatusCreated, `[{"id": "`+uploadID+`", "name": "a.sh"}, {"id": "`+secondUploadID+`", "name": "b.sh"}]`),
		"POST /api/webftp/uploads/bulk-upload/":                  reply(http.StatusOK, `{}`),
		"GET /api/webftp/uploads/" + uploadID + "/status/":       reply(http.StatusOK, completeStatus),
		"GET /api/webftp/uploads/" + secondUploadID + "/status/": reply(http.StatusOK, `{"success": false, "message": "No space left on device"}`),
	})
	first, second := writeSource(t, home, "a.sh"), writeSource(t, home, "b.sh")

	stdout, stderr, code := runCpJSON(newClient, first, second, "my-server:/tmp")

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	assert.JSONEq(t, fmt.Sprintf(`{"ok": false, "direction": "upload", "results": [
		{"source": %q, "destination": "my-server:/tmp/a.sh", "file_id": %q, "status": "completed"},
		{"source": %q, "destination": "my-server:/tmp/b.sh", "file_id": %q, "status": "failed", "message": "b.sh: No space left on device"}
	]}`, first, uploadID, second, secondUploadID), stdout)
	assert.Contains(t, stderr, "No space left on device")
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONReportsTheDownloadURL(t *testing.T) {
	newClient, home := cpJSONScene(t, map[string]func() (int, string){
		"GET /api/servers/servers/":                            reply(http.StatusOK, serverListBody),
		"POST /api/webftp/downloads/":                          reply(http.StatusCreated, downloadCreate),
		"GET /api/events/commands/" + downloadCmdID + "/":      reply(http.StatusOK, `{"status": "completed", "success": true}`),
		"GET /storage/app.log":                                 reply(http.StatusOK, "log line"),
		"GET /api/webftp/downloads/" + downloadID + "/status/": reply(http.StatusOK, completeStatus),
	})

	var stdout, stderr string
	var code int
	synctest.Test(t, func(t *testing.T) {
		stdout, stderr, code = runCpJSON(newClient, "my-server:/var/log/app.log", home)
	})

	assert.Equal(t, 0, code, stderr)
	assert.JSONEq(t, fmt.Sprintf(`{"ok": true, "direction": "download", "results": [
		{"source": "my-server:/var/log/app.log", "destination": %q, "file_id": %q, "status": "completed", "download_url": %q}
	]}`, filepath.Join(home, "app.log"), downloadID, downloadURL), stdout)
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
			name: "upload status never settles",
			routes: map[string]func() (int, string){
				"GET /api/servers/servers/":                        reply(http.StatusOK, serverListBody),
				"POST /api/webftp/uploads/":                        reply(http.StatusCreated, `{"id": "`+uploadID+`"}`),
				"GET /api/webftp/uploads/" + uploadID + "/upload/": reply(http.StatusOK, `{}`),
				"GET /api/webftp/uploads/" + uploadID + "/status/": reply(http.StatusOK, pendingStatus),
			},
			args: func(home string) []string { return []string{filepath.Join(home, "a.sh"), "my-server:/tmp/"} },
			want: func(home string) string {
				return fmt.Sprintf(`{"ok": false, "direction": "upload", "results": [
					{"source": %q, "destination": "my-server:/tmp/a.sh", "file_id": %q, "status": "pending"}
				], "next_actions": [{"command": %q, "description": %q}]}`,
					filepath.Join(home, "a.sh"), uploadID, uploadStatus,
					"The upload of "+filepath.Join(home, "a.sh")+" had not finished when cp stopped waiting; read its status instead of copying again")
			},
			next: uploadStatus,
		},
		{
			name: "download status never settles",
			routes: map[string]func() (int, string){
				"GET /api/servers/servers/":                            reply(http.StatusOK, serverListBody),
				"POST /api/webftp/downloads/":                          reply(http.StatusCreated, downloadCreate),
				"GET /api/events/commands/" + downloadCmdID + "/":      reply(http.StatusOK, `{"status": "completed", "success": true}`),
				"GET /storage/app.log":                                 reply(http.StatusOK, "log line"),
				"GET /api/webftp/downloads/" + downloadID + "/status/": reply(http.StatusOK, pendingStatus),
			},
			args: func(home string) []string { return []string{"my-server:/var/log/app.log", home} },
			want: func(home string) string {
				return fmt.Sprintf(`{"ok": false, "direction": "download", "results": [
					{"source": "my-server:/var/log/app.log", "destination": %q, "file_id": %q, "status": "pending", "download_url": %q}
				], "next_actions": [{"command": %q, "description": %q}]}`,
					filepath.Join(home, "app.log"), downloadID, downloadURL, downloadStatus,
					"The download of my-server:/var/log/app.log had not finished when cp stopped waiting; read its status instead of copying again")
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
			var envelope struct {
				Message     string             `json:"message"`
				NextActions []utils.NextAction `json:"next_actions"`
			}
			require.NoError(t, json.Unmarshal([]byte(stderr), &envelope), stderr)
			assert.Contains(t, envelope.Message, "had not finished when cp stopped waiting")
			require.Len(t, envelope.NextActions, 1)
			assert.Equal(t, tt.next, envelope.NextActions[0].Command)
		})
	}
}

// Serial: cpJSONScene sets HOME.
func TestCpTableFailsAPendingTransferAndNamesItsStatusCheck(t *testing.T) {
	newClient, home := cpJSONScene(t, map[string]func() (int, string){
		"GET /api/servers/servers/":                        reply(http.StatusOK, serverListBody),
		"POST /api/webftp/uploads/":                        reply(http.StatusCreated, `{"id": "`+uploadID+`"}`),
		"GET /api/webftp/uploads/" + uploadID + "/upload/": reply(http.StatusOK, `{}`),
		"GET /api/webftp/uploads/" + uploadID + "/status/": reply(http.StatusOK, pendingStatus),
	})
	source := writeSource(t, home, "a.sh")

	var stdout, stderr string
	var code int
	synctest.Test(t, func(t *testing.T) {
		stdout, stderr, code = cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command { return NewCpCmd(newClient, ios) }, source, "my-server:/tmp/")
	})

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "Error: the upload had not finished when cp stopped waiting; it may still complete\nNext:\n  alpacon api /api/webftp/uploads/"+uploadID+"/status/")
	assert.Contains(t, stderr, "alpacon api /api/webftp/uploads/"+uploadID+"/status/")
	assert.NotContains(t, stderr, "Uploaded")
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONPrintsNoResultsWhenTheServerRefusesTheCreate(t *testing.T) {
	newClient, home := cpJSONScene(t, map[string]func() (int, string){
		"GET /api/servers/servers/": reply(http.StatusOK, serverListBody),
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
		"GET /api/servers/servers/": reply(http.StatusOK, serverListBody),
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
	newClient, home := cpJSONScene(t, map[string]func() (int, string){
		"GET /api/servers/servers/":                              reply(http.StatusOK, serverListBody),
		"POST /api/webftp/uploads/bulk/":                         reply(http.StatusCreated, `[{"id": "`+uploadID+`", "name": "a.sh"}, {"id": "`+secondUploadID+`", "name": "b.sh"}]`),
		"POST /api/webftp/uploads/bulk-upload/":                  reply(http.StatusOK, `{}`),
		"GET /api/webftp/uploads/" + uploadID + "/status/":       reply(http.StatusOK, completeStatus),
		"GET /api/webftp/uploads/" + secondUploadID + "/status/": reply(http.StatusOK, pendingStatus),
	})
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
		"The upload of "+second+" had not finished when cp stopped waiting; read its status instead of copying again"), stdout)
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONGivesEverySourceOfABulkDownloadItsSharedTransfer(t *testing.T) {
	newClient, home := cpJSONScene(t, map[string]func() (int, string){
		"GET /api/servers/servers/":                            reply(http.StatusOK, serverListBody),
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
		{"source": "my-server:/var/log/a.log", "destination": %q, "file_id": %q, "status": "pending", "download_url": %q},
		{"source": "my-server:/var/log/b.log", "destination": %q, "file_id": %q, "status": "pending", "download_url": %q}
	], "next_actions": [{"command": %q, "description": %q}]}`, home, downloadID, downloadURL, home, downloadID, downloadURL,
		"alpacon api /api/webftp/downloads/"+downloadID+"/status/",
		"The download of my-server:/var/log/a.log had not finished when cp stopped waiting; read its status instead of copying again"), stdout)
}

func emptyZip(t *testing.T) string {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, zip.NewWriter(&buf).Close())
	return buf.String()
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONReportsAnUnreadStatusAsPendingAndFails(t *testing.T) {
	newClient, home := cpJSONScene(t, map[string]func() (int, string){
		"GET /api/servers/servers/":                        reply(http.StatusOK, serverListBody),
		"POST /api/webftp/uploads/":                        reply(http.StatusCreated, `{"id": "`+uploadID+`"}`),
		"GET /api/webftp/uploads/" + uploadID + "/upload/": reply(http.StatusOK, `{}`),
		"GET /api/webftp/uploads/" + uploadID + "/status/": reply(http.StatusNotFound, `{"detail": "gone"}`),
	})
	source := writeSource(t, home, "a.sh")

	stdout, stderr, code := runCpJSON(newClient, source, "my-server:/tmp/")

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	assert.JSONEq(t, fmt.Sprintf(`{"ok": false, "direction": "upload", "results": [
		{"source": %q, "destination": "my-server:/tmp/a.sh", "file_id": %q, "status": "pending"}
	], "next_actions": [{"command": %q, "description": %q}]}`, source, uploadID,
		"alpacon api /api/webftp/uploads/"+uploadID+"/status/",
		"The upload of "+source+" had not finished when cp stopped waiting; read its status instead of copying again"), stdout)
	var envelope struct {
		Message     string             `json:"message"`
		NextActions []utils.NextAction `json:"next_actions"`
	}
	require.NoError(t, json.Unmarshal([]byte(stderr), &envelope), stderr)
	assert.Contains(t, envelope.Message, "failed to check transfer status")
	require.NotEmpty(t, envelope.NextActions)
	assert.Equal(t, "alpacon api /api/webftp/uploads/"+uploadID+"/status/", envelope.NextActions[len(envelope.NextActions)-1].Command)
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONKeepsTheRateLimitHintOfAPendingTransfer(t *testing.T) {
	const hint = "Too many requests were made in a short time; wait, then retry."
	newClient, home := cpJSONScene(t, map[string]func() (int, string){
		"GET /api/servers/servers/":                        reply(http.StatusOK, serverListBody),
		"POST /api/webftp/uploads/":                        reply(http.StatusCreated, `{"id": "`+uploadID+`"}`),
		"GET /api/webftp/uploads/" + uploadID + "/upload/": reply(http.StatusOK, `{}`),
		"GET /api/webftp/uploads/" + uploadID + "/status/": reply(http.StatusTooManyRequests, `{"code": "api_rate_limited", "gate": "rate", "hint": "`+hint+`"}`),
	})
	source := writeSource(t, home, "a.sh")

	var stderr string
	var code int
	synctest.Test(t, func(t *testing.T) {
		_, stderr, code = runCpJSON(newClient, source, "my-server:/tmp/")
	})

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	var envelope struct {
		NextActions []utils.NextAction `json:"next_actions"`
	}
	require.NoError(t, json.Unmarshal([]byte(stderr), &envelope), stderr)
	require.Len(t, envelope.NextActions, 2)
	assert.Equal(t, hint, envelope.NextActions[0].Description)
	assert.Equal(t, "alpacon api /api/webftp/uploads/"+uploadID+"/status/", envelope.NextActions[1].Command)
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONGivesAFailedTransferAMessageWhenTheServerSendsNone(t *testing.T) {
	newClient, home := cpJSONScene(t, map[string]func() (int, string){
		"GET /api/servers/servers/":                        reply(http.StatusOK, serverListBody),
		"POST /api/webftp/uploads/":                        reply(http.StatusCreated, `{"id": "`+uploadID+`"}`),
		"GET /api/webftp/uploads/" + uploadID + "/upload/": reply(http.StatusOK, `{}`),
		"GET /api/webftp/uploads/" + uploadID + "/status/": reply(http.StatusOK, `{"success": false, "message": null}`),
	})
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
		"GET /api/servers/servers/": reply(http.StatusOK, serverListBody),
		"POST /api/webftp/downloads/": reply(http.StatusCreated,
			`{"id": "`+downloadID+`", "command": "../x", "download_url": "`+downloadURL+`"}`),
	})

	stdout, stderr, code := runCpJSON(newClient, "my-server:/var/log/app.log", home)

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	assert.JSONEq(t, fmt.Sprintf(`{"ok": false, "direction": "download", "results": [
		{"source": "my-server:/var/log/app.log", "destination": %q, "file_id": %q, "status": "failed",
		 "message": "the server returned an unusable command ID", "download_url": %q}
	]}`, filepath.Join(home, "app.log"), downloadID, downloadURL), stdout)
	assert.Contains(t, stderr, "unusable command ID")
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONKeepsAPendingFilesHintBesideAFailedOne(t *testing.T) {
	const hint = "Too many requests were made in a short time; wait, then retry."
	newClient, home := cpJSONScene(t, map[string]func() (int, string){
		"GET /api/servers/servers/":                              reply(http.StatusOK, serverListBody),
		"POST /api/webftp/uploads/bulk/":                         reply(http.StatusCreated, `[{"id": "`+uploadID+`", "name": "a.sh"}, {"id": "`+secondUploadID+`", "name": "b.sh"}]`),
		"POST /api/webftp/uploads/bulk-upload/":                  reply(http.StatusOK, `{}`),
		"GET /api/webftp/uploads/" + uploadID + "/status/":       reply(http.StatusOK, `{"success": false, "message": "No space left on device"}`),
		"GET /api/webftp/uploads/" + secondUploadID + "/status/": reply(http.StatusTooManyRequests, `{"code": "api_rate_limited", "gate": "rate", "hint": "`+hint+`"}`),
	})
	first, second := writeSource(t, home, "a.sh"), writeSource(t, home, "b.sh")

	var stderr string
	var code int
	synctest.Test(t, func(t *testing.T) {
		_, stderr, code = runCpJSON(newClient, first, second, "my-server:/tmp/")
	})

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	var envelope struct {
		Message     string             `json:"message"`
		NextActions []utils.NextAction `json:"next_actions"`
	}
	require.NoError(t, json.Unmarshal([]byte(stderr), &envelope), stderr)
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
	newClient, home := cpJSONScene(t, map[string]func() (int, string){
		"GET /api/servers/servers/":                              reply(http.StatusOK, serverListBody),
		"POST /api/webftp/uploads/bulk/":                         reply(http.StatusCreated, `[{"id": "`+uploadID+`", "name": "a.sh"}, {"id": "`+secondUploadID+`", "name": "b.sh"}]`),
		"POST /api/webftp/uploads/bulk-upload/":                  reply(http.StatusOK, `{}`),
		"GET /api/webftp/uploads/" + uploadID + "/status/":       reply(http.StatusNotFound, `{"detail": "gone"}`),
		"GET /api/webftp/uploads/" + secondUploadID + "/status/": reply(http.StatusNotFound, `{"detail": "gone"}`),
	})
	first, second := writeSource(t, home, "a.sh"), writeSource(t, home, "b.sh")

	_, stderr, code := runCpJSON(newClient, first, second, "my-server:/tmp/")

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	assert.NotContains(t, stderr, "upload failed")
	assert.Contains(t, stderr, "could not confirm the upload of 2 file(s)")
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONReportsABulkUploadWithAPendingAndARefusedFile(t *testing.T) {
	newClient, home := cpJSONScene(t, map[string]func() (int, string){
		"GET /api/servers/servers/":                              reply(http.StatusOK, serverListBody),
		"POST /api/webftp/uploads/bulk/":                         reply(http.StatusCreated, `[{"id": "`+uploadID+`", "name": "a.sh"}, {"id": "`+secondUploadID+`", "name": "b.sh"}]`),
		"POST /api/webftp/uploads/bulk-upload/":                  reply(http.StatusOK, `{}`),
		"GET /api/webftp/uploads/" + uploadID + "/status/":       reply(http.StatusOK, pendingStatus),
		"GET /api/webftp/uploads/" + secondUploadID + "/status/": reply(http.StatusOK, `{"success": false, "message": "permission denied"}`),
	})
	first, second := writeSource(t, home, "a.sh"), writeSource(t, home, "b.sh")

	var stderr string
	var code int
	synctest.Test(t, func(t *testing.T) {
		_, stderr, code = runCpJSON(newClient, first, second, "my-server:/tmp/")
	})

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	var envelope struct {
		Message string `json:"message"`
	}
	require.NoError(t, json.Unmarshal([]byte(stderr), &envelope), stderr)
	assert.Contains(t, envelope.Message, "alpacon cp -u root "+second+" my-server:/tmp/")
	assert.NotContains(t, envelope.Message, first)
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONKeepsTheDirectoryOfABulkUploadInItsCopyAgainAdvice(t *testing.T) {
	newClient, home := cpJSONScene(t, map[string]func() (int, string){
		"GET /api/servers/servers/":                              reply(http.StatusOK, serverListBody),
		"POST /api/webftp/uploads/bulk/":                         reply(http.StatusCreated, `[{"id": "`+uploadID+`", "name": "a.sh"}, {"id": "`+secondUploadID+`", "name": "b.sh"}]`),
		"POST /api/webftp/uploads/bulk-upload/":                  reply(http.StatusOK, `{}`),
		"GET /api/webftp/uploads/" + uploadID + "/status/":       reply(http.StatusOK, pendingStatus),
		"GET /api/webftp/uploads/" + secondUploadID + "/status/": reply(http.StatusOK, `{"success": false, "message": "permission denied"}`),
	})
	first, second := writeSource(t, home, "a.sh"), writeSource(t, home, "b.sh")

	var stderr string
	var code int
	synctest.Test(t, func(t *testing.T) {
		_, stderr, code = runCpJSON(newClient, first, second, "my-server:/tmp")
	})

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	var envelope struct {
		Message string `json:"message"`
	}
	require.NoError(t, json.Unmarshal([]byte(stderr), &envelope), stderr)
	assert.Contains(t, envelope.Message, "alpacon cp -u root "+second+" my-server:/tmp/")
	assert.NotContains(t, envelope.Message, first)
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONGivesNoCopyAgainAdviceWhenNoUploadFailed(t *testing.T) {
	newClient, home := cpJSONScene(t, map[string]func() (int, string){
		"GET /api/servers/servers/":                              reply(http.StatusOK, serverListBody),
		"POST /api/webftp/uploads/bulk/":                         reply(http.StatusCreated, `[{"id": "`+uploadID+`", "name": "a.sh"}, {"id": "`+secondUploadID+`", "name": "b.sh"}]`),
		"POST /api/webftp/uploads/bulk-upload/":                  reply(http.StatusOK, `{}`),
		"GET /api/webftp/uploads/" + uploadID + "/status/":       reply(http.StatusForbidden, `{"detail": "permission denied"}`),
		"GET /api/webftp/uploads/" + secondUploadID + "/status/": reply(http.StatusForbidden, `{"detail": "permission denied"}`),
	})
	first, second := writeSource(t, home, "a.sh"), writeSource(t, home, "b.sh")

	stdout, stderr, code := runCpJSON(newClient, first, second, "my-server:/tmp/")

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	assert.Contains(t, stdout, `"status": "pending"`)
	assert.NotContains(t, stderr, "alpacon cp -u root")
	assert.Contains(t, stderr, "alpacon api /api/webftp/uploads/"+uploadID+"/status/")
}

// Serial: cpJSONScene sets HOME.
func TestCpJSONGivesNoCopyAgainAdviceWhenTheDownloadIsPending(t *testing.T) {
	newClient, home := cpJSONScene(t, map[string]func() (int, string){
		"GET /api/servers/servers/":                            reply(http.StatusOK, serverListBody),
		"POST /api/webftp/downloads/":                          reply(http.StatusCreated, downloadCreate),
		"GET /api/events/commands/" + downloadCmdID + "/":      reply(http.StatusOK, `{"status": "completed", "success": true}`),
		"GET /storage/app.log":                                 reply(http.StatusOK, "log line"),
		"GET /api/webftp/downloads/" + downloadID + "/status/": reply(http.StatusForbidden, `{"detail": "permission denied"}`),
	})

	var stdout, stderr string
	var code int
	synctest.Test(t, func(t *testing.T) {
		stdout, stderr, code = runCpJSON(newClient, "my-server:/var/log/app.log", home)
	})

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	assert.Contains(t, stdout, `"status": "pending"`)
	assert.NotContains(t, stderr, "alpacon cp -u root")
	assert.Contains(t, stderr, "alpacon api /api/webftp/downloads/"+downloadID+"/status/")
}
