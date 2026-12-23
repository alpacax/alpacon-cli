package exec

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alpacax/alpacon-cli/api/event"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type refusedFileStream struct {
	execOfferStream
	err error
}

func (s *refusedFileStream) RunFileCommand(string, event.FileExecution, string, string, string, string, io.Writer) error {
	return s.err
}

// A failure after --upload wrote a script says once that a re-run leaves the upload out. An install
// needs only the same command again, so it speaks of the file after a credential, and when the
// install failed on a file that was already there.
func TestExecFailureAfterUploadSaysWhatToDoWithTheFile(t *testing.T) {
	coded := func(code string) error { return utils.MarkSubmission(execUserCodedErr{code: code}) }
	denied := func(output string) error { return &event.RemoteCommandError{CommandID: "cmd-1", Output: output} }
	expires := time.Now().Add(time.Hour)
	const (
		credential = "The uploaded copy with the secret is still on the server: replace it with --upload --overwrite or delete it"
		scopes     = "use a session with the command, webftp and sudo scopes, which --install-to needs"
		unclear    = "the file may be at /home/alice/backup.sh on the server; if it holds a secret, check whether that copy is yours"
		existing   = "the file already at /home/alice/backup.sh was left as it is. If it holds other content, check whose file it is"
		existsNow  = `{"success":false,"message":"/home/alice/backup.sh already exists."}`
	)
	tests := []struct {
		name    string
		err     error  // of the run; nil when the upload itself fails, as the next three fields say
		status  string // of the transfer
		code    int    // of the status read
		trigger int
		submit  bool // --detach meets it too
		run     bool // the file lane that runs the script instead of --install-to
		want    string
		also    string
		without string
	}{
		{name: "work session required", err: coded(utils.WorkSessionRequired), submit: true, want: scopes},
		{name: "work session scope", err: coded(utils.WorkSessionScopeNotAllowed), submit: true, want: scopes},
		{name: "credential in the file", err: coded(utils.CommandInlineCredential), submit: true, want: credential, without: "leave out --upload"},
		{name: "credential in the script", err: coded(utils.CommandInlineCredential), submit: true, run: true, want: credential, without: "leave out --upload"},
		{name: "unsupported agent", err: coded("install_file_unsupported_agent"), submit: true},
		{name: "unsupported agent for a script", err: coded("file_exec_unsupported_agent"), submit: true, run: true, want: uploadedFile},
		{name: "account refused", err: coded("server_username_groupname_invalid"), submit: true, run: true, want: uploadedFile},
		{name: "any other refusal", err: coded("a_code_of_a_newer_server"), submit: true, run: true, want: uploadedFile},
		{name: "MFA", err: coded(utils.AuthMFARequired), submit: true, run: true, want: uploadedFile, also: "https://example.com/mfa"},
		{name: "lost response", err: utils.MarkOutcomeUnknown(errors.New("connection reset")), submit: true, run: true, want: uploadedFile},
		{name: "sudo approval pending", err: denied("Alpacon denied this sudo command (SUDO_APPROVAL_REQUIRED)."), want: "alpacon exec --file /home/alice/backup.sh --file-from ", also: " --upload --overwrite --install-to /etc/backup.sh"},
		{name: "sudo without a work session", err: denied("Alpacon denied this sudo command (SUDO_SESSION_MISSING)."), run: true, want: uploadedFile},
		{name: "sudo presence", err: denied("Alpacon denied this sudo command (SUDO_PRESENCE_REQUIRED)."), run: true, want: uploadedFile},
		{name: "sudo denied with the server's hint", err: denied("Alpacon denied this sudo command (SUDO_RISK_DENIED).\nHint: Ask an approver, then run it again.\n"), run: true, want: uploadedFile},
		{name: "command held for approval", err: &event.PendingApprovalError{CommandID: "cmd-1", CommandStatus: "awaiting_approval"}, run: true, want: uploadedFile},
		{name: "approved command not started", err: &event.PendingApprovalError{CommandID: "cmd-1", Approved: true}, run: true, want: uploadedFile},
		{name: "purpose demand", err: &event.AwaitingPurposeError{CommandID: "cmd-1", ExpiresAt: &expires}, run: true, want: uploadedFile, also: "do not resubmit"},
		{name: "rejected by an approver", err: &event.CommandRejectedError{CommandID: "cmd-1", Reported: true, Cause: event.RejectionCauseApprovalRejected}, run: true, want: uploadedFile},
		{name: "timeout before the start", err: &event.ClientTimeoutError{CommandID: "cmd-1"}, run: true, want: uploadedFile},
		{name: "timeout without an ID", err: &event.ClientTimeoutError{}, run: true, want: uploadedFile},
		{name: "failed read of the command", err: &event.CommandPollError{CommandID: "cmd-1", Err: errors.New("connection reset")}, run: true, want: uploadedFile},
		{name: "timeout during the run", err: &event.ClientTimeoutError{CommandID: "cmd-1", CommandStatus: "running"}, want: "Do not run it again", without: "--upload"},
		{name: "the script ran and failed", run: true, err: denied("backup.sh: No space left on device\n"), without: "--upload"},
		{name: "the install failed", err: denied("/etc/backup.sh was not changed: no space left on device.\n")},
		{name: "the install failed with an existing source", status: existsNow, err: denied("SOURCE must be a regular file with the SHA-256 in --sha256. Nothing was written.\n"), want: existing},
		{name: "credential with an existing source", status: existsNow, err: coded(utils.CommandInlineCredential), submit: true, want: existing, without: "The uploaded copy"},
		{name: "refused with an existing source", status: existsNow, err: coded("install_file_unsupported_agent"), submit: true, without: existing},
		{name: "sudo denied with an existing source", status: existsNow, err: denied("Alpacon denied this sudo command (SUDO_SESSION_MISSING)."), without: existing},
		{name: "upload without an end in time", status: `{"success":null}`, want: unclear},
		{name: "upload status refused", status: `{"code":"work_session_expired"}`, code: http.StatusForbidden, want: unclear},
		{name: "upload status refused for MFA", status: `{"code":"auth_mfa_required"}`, code: http.StatusForbidden, want: unclear},
		{name: "upload status unreadable", status: `{"success":`, want: unclear},
		{name: "upload trigger answered by a gateway error", trigger: http.StatusBadGateway, want: unclear},
		{name: "upload trigger refused", trigger: http.StatusForbidden, want: "failed to upload the file", without: unclear},
		{name: "upload failed on the server", status: `{"success":false,"message":"disk full"}`, want: "disk full", without: unclear},
	}
	for _, tt := range slices.Clone(tests) {
		if tt.want == uploadedFile { // an install needs no such advice
			tt.name, tt.run, tt.want = tt.name+" for an install", false, ""
			tests = append(tests, tt)
		}
	}
	for _, tt := range tests {
		lanes := map[string][]string{"wait": nil}
		if tt.submit {
			lanes["detach"] = []string{"--detach"}
		}
		for lane, laneArgs := range lanes {
			for _, format := range []string{utils.OutputFormatTable, utils.OutputFormatJSON} {
				t.Run(tt.name+"/"+lane+"/"+format, func(t *testing.T) {
					t.Setenv("ALPACON_NO_BROWSER", "1")
					s := fileUploadServer{statusCode: tt.code, triggerCode: tt.trigger}
					status := tt.status
					if status == "" {
						status = `{"success":true}`
					}
					originalStream, originalSubmit := newCommandStream, submitFileCommand
					t.Cleanup(func() { newCommandStream, submitFileCommand = originalStream, originalSubmit })
					newCommandStream = func(*client.AlpaconClient) commandStream { return &refusedFileStream{err: tt.err} }
					submitFileCommand = func(*client.AlpaconClient, string, event.FileExecution, string, string, string, string) (event.CommandResponse, error) {
						return event.CommandResponse{}, tt.err
					}
					local := filepath.Join(t.TempDir(), "backup.sh")
					require.NoError(t, os.WriteFile(local, []byte(installScript), 0o600))
					args := append(slices.Clip(laneArgs), "--upload", "--file", "/home/alice/backup.sh", "--file-from", local)
					if tt.status != existsNow {
						args = append(args, "--overwrite")
					}
					if !tt.run {
						args = append(args, "--install-to", "/etc/backup.sh", "--mode", "755")
					}

					stdout, stderr, exitCode, _ := runExecCommandInBubble(t, fileUploadHandler(&s, status), "", format, append(args, "prod")...)

					assert.NotZero(t, exitCode)
					assert.Contains(t, s.steps, "upload-trigger")
					out := stdout + stderr
					if tt.want != "" {
						assert.Equal(t, 1, strings.Count(out, tt.want), out)
					}
					assert.Contains(t, out, tt.also)
					if tt.without != "" {
						assert.NotContains(t, out, tt.without)
					}
					if !tt.run {
						assert.NotContains(t, out, "without --upload")
						assert.NotContains(t, out, "leave out --upload")
					}
					assert.Equal(t, tt.status == existsNow, strings.Contains(stderr, "A file is already at /home/alice/backup.sh on the server."), out)
				})
			}
		}
	}
}
