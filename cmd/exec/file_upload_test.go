package exec

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alpacax/alpacon-cli/api/event"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/cmd/worksession"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The first run already wrote the file, so the re-run verifies it in place:
// repeating --upload would fail on the existing file, and adding --overwrite
// would rewrite a file a reviewer may be looking at.
func TestReRunHint_FileUploadIsNotRepeated(t *testing.T) {
	t.Parallel()
	hint := reRunHint(RemoteExecArgs{
		Username: "root",
		Server:   "prod-web",
		File: &FileExecArgs{
			Path: "/opt/deploy.sh", From: "./deploy.sh", Upload: true, Overwrite: true,
		},
	})
	assert.Equal(t, "alpacon exec -u root --file /opt/deploy.sh --file-from ./deploy.sh prod-web", hint.Command)
}

type fileApprovalStream struct {
	execOfferStream
	denial  error
	submits int
}

func (s *fileApprovalStream) RunFileCommand(string, event.FileExecution, string, string, string, string, io.Writer) error {
	s.submits++
	return s.denial
}

func TestExecFileUploadLateApprovalSuggestsSkippingUpload(t *testing.T) {
	home := t.TempDir()
	writeExecCommandTestConfig(t, home, "https://workspace.example")
	t.Setenv("HOME", home)
	script := filepath.Join(home, "deploy.sh")
	require.NoError(t, os.WriteFile(script, []byte("echo deploy\n"), 0o600))
	synctest.Test(t, func(t *testing.T) {
		stream := &fileApprovalStream{denial: stubApprovalWaitSeams(t, time.Second, "SUDO_APPROVAL_REQUIRED")}
		originalStream, originalUpload := newCommandStream, uploadContentAs
		t.Cleanup(func() { newCommandStream, uploadContentAs = originalStream, originalUpload })
		newCommandStream = func(*client.AlpaconClient) commandStream { return stream }
		installExecOfferSelection(t, worksession.FileCommand)
		uploads := 0
		uploadContentAs = func(*client.AlpaconClient, string, string, []byte, string, string, string, bool) (utils.CreatedStep, error) {
			uploads++
			return utils.CreatedStep{}, nil
		}
		getCommandByID = func(context.Context, *client.AlpaconClient, string) (event.EventDetails, error) {
			time.Sleep(time.Second + time.Millisecond)
			return event.EventDetails{SudoGrantStatus: new("authorized")}, nil
		}
		ios, stdout, stderr := utils.TestIOStreams()
		parsed := ParseRemoteExecArgs(ios, []string{
			"--wait-approval", "2s", "--upload", "--overwrite", "--file", "/opt/deploy.sh", "--file-from", script, "prod",
		})
		require.Empty(t, parsed.Err)
		err := RemoteExec(ios, testClientFactory("https://workspace.example"), stdout, stderr, parsed)
		var exitErr *utils.ExitError
		require.ErrorAs(t, err, &exitErr)
		assert.Equal(t, utils.ExitCodeGeneralError, exitErr.Code)
		ios.PrintExitError(exitErr)
		assert.Equal(t, 1, uploads)
		assert.Equal(t, 1, stream.submits)
		assert.Contains(t, stderr.String(), "Approval was granted.")
		assert.Contains(t, stderr.String(), "Re-run the command without --upload and --overwrite")
	})
}

// fileUploadServer answers a one-step --file run: the server lookup, the
// upload create, the object PUT, the transfer trigger and status, and the
// command submission. It records the order of the steps and what each carried.
type fileUploadServer struct {
	mu            sync.Mutex
	steps         []string
	uploadRequest map[string]any
	putBody       []byte
	commandBody   []byte
	// createRefusals is how many leading upload creates are refused with 403
	// auth_mfa_required before one is accepted.
	createRefusals int
	submitRefusal  string // the submission's 403 body when set
	triggerCode    int    // the trigger's HTTP status when set
	statusCode     int    // the transfer status read's HTTP status when set
}

func (s *fileUploadServer) record(step string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.steps = append(s.steps, step)
}

func newFileUploadServer(s *fileUploadServer, status string) *httptest.Server {
	return httptest.NewServer(fileUploadHandler(s, status))
}

func fileUploadHandler(s *fileUploadServer, status string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/servers/servers/":
			_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"srv-1","name":"prod"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/auth0/mfa/":
			_, _ = w.Write([]byte(`{"mfa_url":"https://example.com/mfa"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/webftp/uploads/":
			body, _ := io.ReadAll(r.Body)
			s.mu.Lock()
			refuse := s.createRefusals > 0
			if refuse {
				s.createRefusals--
			} else {
				_ = json.Unmarshal(body, &s.uploadRequest)
			}
			s.mu.Unlock()
			if refuse {
				s.record("upload-create-refused")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"code":"auth_mfa_required","source":"webftp"}`))
				return
			}
			s.record("upload-create")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"upload-1","upload_url":"http://` + r.Host + `/s3/deploy.sh"}`))
		case r.Method == http.MethodPut && r.URL.Path == "/s3/deploy.sh":
			body, _ := io.ReadAll(r.Body)
			s.mu.Lock()
			s.putBody = body
			s.mu.Unlock()
			s.record("upload-put")
		case r.Method == http.MethodGet && r.URL.Path == "/api/webftp/uploads/upload-1/upload/":
			s.record("upload-trigger")
			if s.triggerCode != 0 {
				w.WriteHeader(s.triggerCode)
			}
		case r.Method == http.MethodGet && r.URL.Path == "/api/webftp/uploads/upload-1/status/":
			if s.statusCode != 0 {
				w.WriteHeader(s.statusCode)
			}
			_, _ = w.Write([]byte(status))
		case r.Method == http.MethodPost && r.URL.Path == "/api/events/commands/":
			body, _ := io.ReadAll(r.Body)
			s.mu.Lock()
			s.commandBody = body
			s.mu.Unlock()
			s.record("command-submit")
			if s.submitRefusal != "" {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(s.submitRefusal))
				return
			}
			_, _ = w.Write([]byte(`[{"id":"cmd-file-1","shell":"file"}]`))
		default:
			http.NotFound(w, r)
		}
	})
}

// TestExecFileUploadWritesThenSubmitsTheSameBytes drives the one-step form end
// to end: the script is written to the --file path as the run-as account
// before the submission, without overwrite unless asked, and the bytes written
// are the bytes submitted for review.
func TestExecFileUploadWritesThenSubmitsTheSameBytes(t *testing.T) {
	script := filepath.Join(t.TempDir(), "deploy.sh")
	content := "#!/bin/bash\nset -euo pipefail\necho deploy\n"
	require.NoError(t, os.WriteFile(script, []byte(content), 0o600))

	for name, overwrite := range map[string]bool{"keep_existing": false, "overwrite": true} {
		t.Run(name, func(t *testing.T) {
			var s fileUploadServer
			ts := newFileUploadServer(&s, `{"success":true}`)
			defer ts.Close()

			args := []string{"--detach", "--upload", "--file", "/opt/app/deploy.sh", "--file-from", script}
			if overwrite {
				args = append(args, "--overwrite")
			}
			args = append(args, "root@prod", "--", "--fast")
			stdout, stderr, exitCode := runExecHelper(t, ts.URL, args...)
			assert.Equal(t, 0, exitCode, "stderr: %s", stderr)
			assert.Equal(t, "Job submitted: cmd-file-1\n", strings.TrimSuffix(stdout, "PASS\n"))

			s.mu.Lock()
			defer s.mu.Unlock()
			assert.Equal(t, []string{"upload-create", "upload-put", "upload-trigger", "command-submit"}, s.steps)
			assert.Equal(t, "deploy.sh", s.uploadRequest["name"])
			assert.Equal(t, "/opt/app/", s.uploadRequest["path"])
			assert.Equal(t, "root", s.uploadRequest["username"])
			assert.Equal(t, overwrite, s.uploadRequest["allow_overwrite"])
			assert.Equal(t, content, string(s.putBody))

			var payload struct {
				File struct {
					Path    string `json:"path"`
					Content string `json:"content"`
				} `json:"file"`
			}
			require.NoError(t, json.Unmarshal(s.commandBody, &payload), "body: %s", s.commandBody)
			assert.Equal(t, "/opt/app/deploy.sh", payload.File.Path)
			assert.Equal(t, string(s.putBody), payload.File.Content)
		})
	}
}

// TestExecFileUploadRetriesTheCreateAfterMFA pins that an upload create refused
// for MFA is sent again once MFA completes, and that nothing after the accepted
// create repeats: one write, then the submission.
func TestExecFileUploadRetriesTheCreateAfterMFA(t *testing.T) {
	script := filepath.Join(t.TempDir(), "deploy.sh")
	content := "#!/bin/bash\necho hi\n"
	require.NoError(t, os.WriteFile(script, []byte(content), 0o600))

	s := fileUploadServer{createRefusals: 1}

	t.Setenv("ALPACON_NO_BROWSER", "1")
	_, stderr, exitCode := runExecInBubble(t, fileUploadHandler(&s, `{"success":true}`),
		"--detach", "--upload", "--file", "/opt/deploy.sh", "--file-from", script, "prod")
	assert.Equal(t, 0, exitCode, "stderr: %s", stderr)

	s.mu.Lock()
	defer s.mu.Unlock()
	assert.Equal(t, []string{"upload-create-refused", "upload-create", "upload-put", "upload-trigger", "command-submit"}, s.steps)
	assert.Equal(t, content, string(s.putBody))
}

// An agent whose script upload went through but whose submission was refused learns the upload is
// done, so a re-run can drop --upload instead of writing the script again. A refusal the submission
// path prints itself names it too.
func TestExecFileUploadThenRefusedSubmissionNamesTheUpload(t *testing.T) {
	cases := []struct {
		name    string
		refusal string
		want    string
	}{
		{name: "mfa refusal", refusal: `{"code":"auth_mfa_required","source":"command"}`, want: `"url":"https://example.com/mfa"`},
		{name: "refusal printed by the submission path", refusal: `{"code":"file_exec_unsupported_agent","source":"command"}`, want: `"error_code":"file_exec_unsupported_agent"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("ALPACON_WORK_SESSION", "")
			script := filepath.Join(home, "deploy.sh")
			require.NoError(t, os.WriteFile(script, []byte("echo deploy\n"), 0o600))
			s := fileUploadServer{submitRefusal: tc.refusal}
			ts := newFileUploadServer(&s, `{"success":true}`)
			defer ts.Close()
			writeExecCommandTestConfig(t, home, ts.URL)
			original := utils.Stdio
			t.Cleanup(func() { utils.Stdio = original })
			ios, stdout, stderr := utils.TestIOStreams()
			ios.SetOutputDefaults("", true)
			utils.Stdio = ios
			parsed := ParseRemoteExecArgs(ios, []string{"--detach", "--upload", "--file", "/opt/deploy.sh", "--file-from", script, "prod"})
			require.Empty(t, parsed.Err)

			err := RemoteExec(ios, testClientFactory(ts.URL), stdout, stderr, parsed)

			var exitErr *utils.ExitError
			require.ErrorAs(t, err, &exitErr)
			ios.PrintExitError(exitErr)
			assert.Contains(t, stderr.String(), tc.want)
			assert.Equal(t, 1, strings.Count(stderr.String(), `"created":[{"step":"upload","id":"upload-1"}]`), stderr.String())
		})
	}
}

// TestExecFileUploadRefusedExistingFileNeverSubmits pins that a failed write
// stops the run before the submission, and that a refusal of an existing file
// names --overwrite as the way to replace it.
func TestExecFileUploadRefusedExistingFileNeverSubmits(t *testing.T) {
	script := filepath.Join(t.TempDir(), "deploy.sh")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/bash\necho hi\n"), 0o600))

	var s fileUploadServer
	ts := newFileUploadServer(&s, `{"success":false,"message":"/opt/deploy.sh already exists."}`)
	defer ts.Close()

	stdout, stderr, exitCode := runExecHelper(t, ts.URL,
		"--upload", "--file", "/opt/deploy.sh", "--file-from", script, "prod")
	assert.Equal(t, 1, exitCode)
	assert.Empty(t, strings.TrimSuffix(stdout, "PASS\n"))
	assert.Contains(t, stderr, "failed to upload the file to 'prod:/opt/deploy.sh': /opt/deploy.sh already exists.")
	assert.Contains(t, stderr, "--overwrite")

	s.mu.Lock()
	defer s.mu.Unlock()
	assert.NotContains(t, s.steps, "command-submit")
}

// TestExecFileUploadFailureSanitizesTheAgentMessage pins that an escape
// sequence in the agent's refusal never reaches the terminal raw.
func TestExecFileUploadFailureSanitizesTheAgentMessage(t *testing.T) {
	script := filepath.Join(t.TempDir(), "deploy.sh")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/bash\necho hi\n"), 0o600))

	var s fileUploadServer
	ts := newFileUploadServer(&s, `{"success":false,"message":"disk full\u001b[2J"}`)
	defer ts.Close()

	_, stderr, exitCode := runExecHelper(t, ts.URL,
		"--upload", "--file", "/opt/deploy.sh", "--file-from", script, "prod")
	assert.Equal(t, 1, exitCode)
	assert.Contains(t, stderr, "failed to upload the file to 'prod:/opt/deploy.sh': disk full")
	assert.NotContains(t, stderr, "\x1b[2J")
}
