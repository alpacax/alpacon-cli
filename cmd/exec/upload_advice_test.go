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

// Every failure since the transfer began says what a re-run does about the file, once, and none of
// them sends the caller back to the command as typed.
func TestExecFailureAfterUploadSaysWhatToDoWithTheFile(t *testing.T) {
	coded := func(code string) error { return utils.MarkSubmission(execUserCodedErr{code: code}) }
	denied := func(output string) error { return &event.RemoteCommandError{CommandID: "cmd-1", Output: output} }
	expires := time.Now().Add(time.Hour)
	const (
		credential = "The uploaded copy with the secret is still on the server: replace it with --upload --overwrite or delete it"
		install    = " --install-to /etc/backup.sh"
		scopes     = "use a session with the command and sudo scopes, which --install-to needs"
	)
	tests := []struct {
		name    string
		err     error // of the run; nil when the upload itself fails, as the next three fields say
		status  string
		code    int // of the status read
		trigger int
		submit  bool // --detach meets it too
		run     bool // the file lane that runs the script instead of --install-to
		want    string
		also    string
		without string
	}{
		{name: "work session required", err: coded(utils.WorkSessionRequired), submit: true, want: uploadedSameFile, also: scopes, without: "webftp"},
		{name: "work session scope", err: coded(utils.WorkSessionScopeNotAllowed), submit: true, want: uploadedSameFile, also: scopes},
		{name: "credential in the file", err: coded(utils.CommandInlineCredential), submit: true, want: credential, without: "leave out --upload"},
		{name: "credential in the script", err: coded(utils.CommandInlineCredential), submit: true, run: true, want: credential, without: "leave out --upload"},
		{name: "unsupported agent", err: coded("install_file_unsupported_agent"), submit: true, want: uploadedSameFile},
		{name: "unsupported agent for a script", err: coded("file_exec_unsupported_agent"), submit: true, run: true, want: uploadedSameFile},
		{name: "invalid request", err: coded("install_file_request_invalid"), submit: true, want: uploadedAnotherPath},
		{name: "content mismatch", err: coded("install_file_content_mismatch"), submit: true, want: uploadedSameFile},
		{name: "content too large", err: coded("install_file_content_too_large"), submit: true, want: uploadedNewContent},
		{name: "content not text", err: coded("install_file_content_not_text"), submit: true, want: uploadedNewContent},
		{name: "account refused", err: coded("server_username_groupname_invalid"), submit: true, want: uploadedSameFile},
		{name: "any other refusal", err: coded("a_code_of_a_newer_server"), submit: true, want: uploadedSameFile},
		{name: "MFA", err: coded(utils.AuthMFARequired), submit: true, want: uploadedSameFile, also: "https://example.com/mfa"},
		{name: "lost response", err: utils.MarkOutcomeUnknown(errors.New("connection reset")), submit: true, want: uploadedSameFile},
		{name: "sudo approval pending", err: denied("Alpacon denied this sudo command (SUDO_APPROVAL_REQUIRED)."), want: "alpacon exec --file /home/alice/backup.sh --file-from ", also: install},
		{name: "sudo without a work session", err: denied("Alpacon denied this sudo command (SUDO_SESSION_MISSING)."), want: uploadedSameFile},
		{name: "sudo presence", err: denied("Alpacon denied this sudo command (SUDO_PRESENCE_REQUIRED)."), want: uploadedSameFile},
		{name: "sudo denied with the server's hint", err: denied("Alpacon denied this sudo command (SUDO_RISK_DENIED).\nHint: Ask an approver, then run it again.\n"), want: uploadedSameFile},
		{name: "command held for approval", err: &event.PendingApprovalError{CommandID: "cmd-1", CommandStatus: "awaiting_approval"}, want: uploadedSameFile},
		{name: "approved command not started", err: &event.PendingApprovalError{CommandID: "cmd-1", Approved: true}, want: uploadedSameFile},
		{name: "purpose demand", err: &event.AwaitingPurposeError{CommandID: "cmd-1", ExpiresAt: &expires}, want: uploadedSameFile, also: "do not resubmit"},
		{name: "rejected by an approver", err: &event.CommandRejectedError{CommandID: "cmd-1", Reported: true, Cause: event.RejectionCauseApprovalRejected}, want: uploadedSameFile},
		{name: "timeout before the start", err: &event.ClientTimeoutError{CommandID: "cmd-1"}, want: uploadedSameFile},
		{name: "timeout without an ID", err: &event.ClientTimeoutError{}, want: uploadedSameFile},
		{name: "failed read of the command", err: &event.CommandPollError{CommandID: "cmd-1", Err: errors.New("connection reset")}, want: uploadedSameFile},
		{name: "timeout during the run", err: &event.ClientTimeoutError{CommandID: "cmd-1", CommandStatus: "running"}, want: "Do not run it again", without: "--upload"},
		{name: "the script ran and failed", run: true, err: denied("backup.sh: No space left on device\n"), without: "--upload"},
		{name: "the target could not be written", err: denied("/etc/backup.sh was not changed: no space left on device.\n"), want: uploadedSameInstall},
		{name: "the uploaded file changed", err: denied("SOURCE must be a regular file with the SHA-256 in --sha256. Nothing was written.\n"), want: uploadedSameInstall},
		{name: "upload without an end in time", status: `{"success":null}`, want: uploadUnclear},
		{name: "upload status refused", status: `{"code":"work_session_expired"}`, code: http.StatusForbidden, want: uploadUnclear},
		{name: "upload status refused for MFA", status: `{"code":"auth_mfa_required"}`, code: http.StatusForbidden, want: uploadUnclear},
		{name: "upload status unreadable", status: `{"success":`, want: uploadUnclear},
		{name: "upload trigger answered by a gateway error", trigger: http.StatusBadGateway, want: uploadUnclear},
		{name: "upload trigger refused", trigger: http.StatusForbidden, want: "failed to upload the file", without: uploadUnclear},
		{name: "upload failed on the server", status: `{"success":false,"message":"disk full"}`, want: "disk full", without: uploadUnclear},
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
					if tt.err != nil {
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
					args := append(slices.Clip(laneArgs), "--upload", "--overwrite", "--file", "/home/alice/backup.sh", "--file-from", local)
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
					assert.NotContains(t, out, "--upload --file")
				})
			}
		}
	}
}
