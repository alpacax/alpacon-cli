package exec

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alpacax/alpacon-cli/api/event"
	"github.com/alpacax/alpacon-cli/api/types"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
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

// A failure after --upload wrote the file says once what a re-run leaves out: for a script the
// upload, for an install only --overwrite. No re-run replaces the file again.
func TestExecFailureAfterUploadSaysWhatToDoWithTheFile(t *testing.T) {
	coded := func(code string) error { return utils.MarkSubmission(execUserCodedErr{code: code}) }
	denied := func(output string) error { return &event.RemoteCommandError{CommandID: "cmd-1", Output: output} }
	secret := func(code string) error {
		return &event.CommandRejectedError{CommandID: "cmd-1", Reported: true, Cause: "risk_denied", DenialCode: types.SentString{Value: code, Sent: true}}
	}
	ac, _ := forbiddenClient(t, testutil.AgentBlockedBody)
	_, blocked := ac.SendGetRequest("/api/events/commands/")
	require.Error(t, blocked)
	expires := time.Now().Add(time.Hour)
	const (
		scriptAgain  = "run it without --upload and --overwrite: the file is already on the server"
		installAgain = "run it without --overwrite: the file is already on the server"
		credential   = "The uploaded copy with the secret is still on the server: replace it with --upload --overwrite or delete it"
		uploaded     = "the uploaded copy is still at /home/alice/backup.sh on the server: once the secret is out of the file, pass --overwrite to replace that copy, or delete it"
		scopes       = "use a session with the command, webftp and sudo scopes, which --install-to needs"
		unclear      = "the file may be at /home/alice/backup.sh on the server; if it holds a secret, check whether that copy is yours"
		existing     = "the file already at /home/alice/backup.sh was left as it is. If it holds other content, check whose file it is"
		existsNow    = `{"success":false,"message":"/home/alice/backup.sh already exists."}`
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
		{name: "credential in the file", err: coded(utils.CommandInlineCredential), submit: true, want: credential, without: "run it with"},
		{name: "credential in the script", err: coded(utils.CommandInlineCredential), submit: true, run: true, want: credential, without: "run it with"},
		{name: "unmaskable credential in the script", err: secret(event.DenialCodeCredentialUnmaskable), run: true, want: uploaded, without: "run it with"},
		{name: "exposed secret in the script", err: secret(event.DenialCodeSecretExposed), run: true, want: uploaded, without: "run it with"},
		{name: "exposed secret in the file", err: secret(event.DenialCodeSecretExposed), want: uploaded, without: "run it with"},
		{name: "exposed secret with an existing source", status: existsNow, err: secret(event.DenialCodeSecretExposed), want: existing, without: "the uploaded copy"},
		{name: "unsupported agent", err: coded("install_file_unsupported_agent"), submit: true},
		{name: "unsupported agent for a script", err: coded("file_exec_unsupported_agent"), submit: true, run: true, want: scriptAgain},
		{name: "account refused", err: coded("server_username_groupname_invalid"), submit: true, run: true, want: scriptAgain},
		{name: "any other refusal", err: coded("a_code_of_a_newer_server"), submit: true, run: true, want: scriptAgain},
		{name: "MFA", err: coded(utils.AuthMFARequired), submit: true, run: true, want: scriptAgain, also: "https://example.com/mfa"},
		{name: "lost response", err: utils.MarkOutcomeUnknown(errors.New("connection reset")), submit: true, run: true, want: scriptAgain},
		{name: "sudo approval pending", err: denied("Alpacon denied this sudo command (SUDO_APPROVAL_REQUIRED)."), want: "alpacon exec --file /home/alice/backup.sh --file-from ", also: " --upload --install-to /etc/backup.sh"},
		{name: "sudo without a work session", err: denied("Alpacon denied this sudo command (SUDO_SESSION_MISSING)."), run: true, want: scriptAgain},
		{name: "sudo presence", err: denied("Alpacon denied this sudo command (SUDO_PRESENCE_REQUIRED)."), run: true, want: scriptAgain},
		{name: "sudo denied with the server's hint", err: denied("Alpacon denied this sudo command (SUDO_RISK_DENIED).\nHint: Ask an approver, then run it again.\n"), run: true, want: scriptAgain},
		{name: "command held for approval", err: &event.PendingApprovalError{CommandID: "cmd-1", CommandStatus: "awaiting_approval"}, run: true, want: scriptAgain},
		{name: "approved command not started", err: &event.PendingApprovalError{CommandID: "cmd-1", Approved: true}, run: true, want: scriptAgain},
		{name: "purpose demand", err: &event.AwaitingPurposeError{CommandID: "cmd-1", ExpiresAt: &expires}, run: true, want: scriptAgain, also: "do not resubmit"},
		{name: "rejected by an approver", err: &event.CommandRejectedError{CommandID: "cmd-1", Reported: true, Cause: event.RejectionCauseApprovalRejected}, run: true, want: scriptAgain},
		{name: "timeout before the start", err: &event.ClientTimeoutError{CommandID: "cmd-1"}, run: true, want: scriptAgain},
		{name: "timeout without an ID", err: &event.ClientTimeoutError{}, run: true, want: scriptAgain},
		{name: "failed read of the command", err: &event.CommandPollError{CommandID: "cmd-1", Err: errors.New("connection reset")}, run: true, want: scriptAgain},
		{name: "timeout during the run", err: &event.ClientTimeoutError{CommandID: "cmd-1", CommandStatus: "running"}, want: "Do not run it again", without: "--upload"},
		{name: "the script ran and failed", run: true, err: denied("backup.sh: No space left on device\n"), without: "--upload"},
		{name: "agent blocked at submission", err: utils.MarkSubmission(blocked), submit: true, also: testutil.AgentBlockedHint, without: "run it without"},
		{name: "agent blocked during polling", err: &event.CommandPollError{CommandID: "cmd-1", Err: blocked}, run: true, also: testutil.AgentBlockedHint, without: "run it without"},
		{name: "agent blocked during upload", status: testutil.AgentBlockedBody, code: http.StatusForbidden, also: testutil.AgentBlockedHint, without: "check whether that copy is yours"},
		{name: "agent blocked during install", err: &event.RemoteCommandError{CommandID: "cmd-1", ErrorPhase: "terminated", DenialCode: utils.AgentBlocked}, want: blockedTermination, without: "run it without"},
		{name: "the install failed", err: denied("/etc/backup.sh was not changed: no space left on device.\n"), want: installAgain},
		{name: "the install failed with an existing source", status: existsNow, err: denied("SOURCE must be a regular file with the SHA-256 in --sha256. Nothing was written.\n"), want: existing},
		{name: "credential with an existing source", status: existsNow, err: coded(utils.CommandInlineCredential), submit: true, want: existing, without: "The uploaded copy"},
		{name: "refused with an existing source", status: existsNow, err: coded("install_file_unsupported_agent"), submit: true, without: existing},
		{name: "unsupported agent with an existing source", status: existsNow, err: coded("install_file_unsupported_agent"), submit: true, want: "so check its content first", without: "'sudo install'"},
		{name: "sudo scope", err: denied("Alpacon denied this sudo command (WORK_SESSION_SCOPE_NOT_ALLOWED)."), want: "--scope command,webftp,sudo", also: installAgain},
		{name: "sudo scope for a script", run: true, err: denied("Alpacon denied this sudo command (WORK_SESSION_SCOPE_NOT_ALLOWED)."), want: "--scope command,sudo", also: scriptAgain},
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
		if tt.want == scriptAgain {
			tt.name, tt.run, tt.want = tt.name+" for an install", false, installAgain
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
					}
					assert.NotRegexp(t, `alpacon exec [^\n"]*--overwrite`, out)
					assert.Equal(t, tt.status == existsNow, strings.Contains(stderr, "A file is already at /home/alice/backup.sh on the server."), out)
				})
			}
		}
	}
}

// A re-run after piped input reads the server's copy, so input that is empty by then never gets there.
func TestExecRerunAfterPipedInputReadsTheServersCopy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no /dev/fd")
	}
	for _, overwrite := range []bool{false, true} {
		t.Run(fmt.Sprintf("overwrite=%t", overwrite), func(t *testing.T) {
			read, write, err := os.Pipe()
			require.NoError(t, err)
			defer func() { _ = read.Close() }()
			_, err = write.WriteString(installScript)
			require.NoError(t, err)
			require.NoError(t, write.Close())

			stream := &deniedOnceStream{}
			stream.denial = &event.RemoteCommandError{CommandID: "cmd-1", Output: "Alpacon denied this sudo command (SUDO_APPROVAL_REQUIRED)."}
			originalStream, originalDownload := newCommandStream, downloadFileContent
			t.Cleanup(func() { newCommandStream, downloadFileContent = originalStream, originalDownload })
			newCommandStream = func(*client.AlpaconClient) commandStream { return stream }
			downloadFileContent = func(*client.AlpaconClient, string, string, string, string, string, int64) ([]byte, error) {
				return []byte(installScript), nil
			}
			args := append([]string{"--upload", "--file-from", fmt.Sprintf("/dev/fd/%d", read.Fd())}, installFlagsFor("/etc/backup.sh", "--mode", "755")...)
			if overwrite {
				args = append([]string{"--overwrite"}, args...)
			}
			var first, second fileUploadServer

			stdout, stderr, exitCode, _ := runExecCommandInBubble(t, fileUploadHandler(&first, `{"success":true}`), "", utils.OutputFormatTable, args...)
			require.Equal(t, utils.ExitCodePendingApproval, exitCode, stderr)
			assert.Equal(t, installScript, string(first.putBody))
			rerun := regexp.MustCompile(`alpacon exec (--file .*)`).FindStringSubmatch(stdout + stderr)
			require.NotNil(t, rerun, stdout+stderr)
			assert.Contains(t, rerun[1], "--from-server")

			_, stderr, exitCode, _ = runExecCommandInBubble(t, fileUploadHandler(&second, `{"success":true}`), "", utils.OutputFormatTable, strings.Fields(rerun[1])...)
			assert.Zero(t, exitCode, stderr)
			assert.Empty(t, second.steps, "nothing is uploaded")
			require.Len(t, stream.files, 2)
			assert.Equal(t, stream.files[0], stream.files[1])
		})
	}
}

// The re-run after piped input reads the server's copy over WebFTP, also for a script.
func TestExecScopeHintAfterPipedScriptKeepsWebFTP(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no /dev/fd")
	}
	read, write, err := os.Pipe()
	require.NoError(t, err)
	defer func() { _ = read.Close() }()
	_, err = write.WriteString(installScript)
	require.NoError(t, err)
	require.NoError(t, write.Close())
	originalStream := newCommandStream
	t.Cleanup(func() { newCommandStream = originalStream })
	newCommandStream = func(*client.AlpaconClient) commandStream {
		return &refusedFileStream{err: &event.RemoteCommandError{CommandID: "cmd-1", Output: "Alpacon denied this sudo command (WORK_SESSION_SCOPE_NOT_ALLOWED)."}}
	}
	var s fileUploadServer

	stdout, stderr, exitCode, _ := runExecCommandInBubble(t, fileUploadHandler(&s, `{"success":true}`), "", utils.OutputFormatTable,
		"--upload", "--file", "/home/alice/backup.sh", "--file-from", fmt.Sprintf("/dev/fd/%d", read.Fd()), "prod")

	assert.NotZero(t, exitCode)
	assert.Contains(t, stdout+stderr, "--scope command,webftp,sudo")
	assert.Contains(t, stdout+stderr, "with --from-server")
}

func TestExecInstallOfAKeySaysHowToInstallItWithoutItsContent(t *testing.T) {
	const (
		key      = "-----BEGIN PRIVATE KEY-----\nYWJj\n-----END PRIVATE KEY-----"
		separate = "Take the secret out of the file. Keep it in a separate file and refer to it."
		install  = "`alpacon exec -u alice -g app prod -- sudo /usr/bin/alpamon install-file --sha256 342033717fe061f827490e060b0682a4255c9f22f17d3eef3b29614e29485d59 --mode 600 --owner root --group root /home/alice/tls.pem /etc/tls.pem`"
		sees     = ". The approver then sees only the command and the file's SHA-256, not its content. Once the key is installed, delete your uploaded copy."
		reason   = "This file may have a password, token or private key."
	)
	local := filepath.Join(t.TempDir(), "tls.pem")
	rejected := func(code string) error {
		details := event.EventDetails{ID: "cmd-1", Status: "rejected", Result: reason}
		details.RejectionCause = types.SentString{Value: "risk_denied", Sent: true}
		details.RejectionGate = types.SentString{Value: "risk", Sent: true}
		details.DenialCode = types.SentString{Value: code, Sent: code != ""}
		return details.Rejection()
	}
	tests := []struct {
		name    string
		status  string // of the transfer
		args    []string
		run     bool // the file lane that runs the file instead of --install-to
		code    string
		want    string
		content string
	}{
		{
			name: "script with a password", args: []string{"--file-from", local}, code: event.DenialCodeCredentialUnmaskable, content: "#!/bin/sh\npassword=example\n",
			want: separate,
		},
		{
			name: "uploaded script", args: []string{"--upload", "--file-from", local}, code: event.DenialCodeCredentialUnmaskable, content: installScript,
			want: "the uploaded copy is still at /home/alice/tls.pem on the server. " + separate,
		},
		{
			name: "uploaded", args: []string{"--upload", "--overwrite", "--file-from", local}, code: event.DenialCodeCredentialUnmaskable,
			want: "the uploaded copy is still at /home/alice/tls.pem on the server. Install the key with " + install + sees,
		},
		{
			name: "existing source", status: `{"success":false,"message":"/home/alice/tls.pem already exists."}`, args: []string{"--upload", "--file-from", local}, code: event.DenialCodeCredentialUnmaskable,
			want: "the file already at /home/alice/tls.pem was left as it is. Install the key with " + install + sees,
		},
		{
			name: "not uploaded", args: []string{"--file-from", local}, code: event.DenialCodeCredentialUnmaskable,
			want: "Install the key with " + install + ". If it is not at /home/alice/tls.pem yet, first copy it with `alpacon cp --no-overwrite -u alice -g app " + argvQuote(local) + " prod:/home/alice/tls.pem`, in a session with the command, webftp and sudo scopes" + sees,
		},
		{name: "another code", args: []string{"--file-from", local}, code: "a_code_of_a_newer_server"},
		{name: "no code", args: []string{"--file-from", local}},
		{name: "a script", args: []string{"--file-from", local}, run: true, code: event.DenialCodeCredentialUnmaskable},
	}
	for _, tt := range tests {
		for _, format := range []string{utils.OutputFormatTable, utils.OutputFormatJSON} {
			t.Run(tt.name+"/"+format, func(t *testing.T) {
				content := tt.content
				if content == "" {
					content = key
				}
				require.NoError(t, os.WriteFile(local, []byte(content), 0o600))
				status := tt.status
				if status == "" {
					status = `{"success":true}`
				}
				originalStream := newCommandStream
				t.Cleanup(func() { newCommandStream = originalStream })
				newCommandStream = func(*client.AlpaconClient) commandStream { return &refusedFileStream{err: rejected(tt.code)} }
				args := append([]string{"-u", "alice", "-g", "app", "--file", "/home/alice/tls.pem"}, tt.args...)
				if !tt.run {
					args = append(args, "--install-to", "/etc/tls.pem", "--mode", "600")
				}
				var s fileUploadServer

				stdout, stderr, exitCode, _ := runExecCommandInBubble(t, fileUploadHandler(&s, status), "", format, append(args, "prod")...)

				assert.Equal(t, utils.ExitCodeNotApproved, exitCode)
				var advice []string
				if format == utils.OutputFormatTable {
					for line := range strings.Lines(stderr) {
						if next, ok := strings.CutPrefix(line, "Next: "); ok {
							advice = append(advice, strings.TrimSuffix(next, "\n"))
						}
					}
				} else {
					for _, action := range lastEnvelope(t, stderr).NextActions[1:] {
						assert.Empty(t, action.Command)
						advice = append(advice, action.Description)
					}
				}
				if tt.want == "" {
					assert.Empty(t, advice)
				} else {
					assert.Equal(t, []string{tt.want}, advice)
				}
				assert.NotContains(t, stdout+stderr, "echo backup")
				assert.NotContains(t, stdout+stderr, "YWJj")
				assert.NotContains(t, stdout+stderr, "password=example")
				if tt.code == event.DenialCodeCredentialUnmaskable {
					assert.NotContains(t, stderr, "risk assessor")
					assert.NotContains(t, stderr, "refused the same way")
				}
			})
		}
	}
}

// The file read from the server is there already, so there is nothing to copy.
func TestKeyFileAdviceForAFileReadFromTheServer(t *testing.T) {
	t.Parallel()
	refused := &event.CommandRejectedError{DenialCode: types.SentString{Value: event.DenialCodeCredentialUnmaskable, Sent: true}}
	parsed := RemoteExecArgs{Server: "prod", File: &FileExecArgs{Path: "/home/alice/tls.pem", FromServer: true, Install: &InstallArgs{Target: "/etc/tls.pem"}}}

	const key = "-----BEGIN RSA PRIVATE KEY-----\nYWJj\n-----END RSA PRIVATE KEY-----"
	for _, tt := range []struct {
		name, content string
		keyOnly       bool
	}{
		{"key only", key, true},
		{"trailing newline", key + "\n", true},
		{"surrounding whitespace", " \n" + key + "\n\t", true},
		{"headers", strings.Replace(key, "YWJj", "Proc-Type: 4,ENCRYPTED\nDEK-Info: AES-256-CBC,00112233445566778899AABBCCDDEEFF\n\nYWJj\nZGVm", 1), true},
		{"free text header", strings.Replace(key, "YWJj", "Label: example text\n\nYWJj", 1), false},
		{"invalid encryption header", strings.Replace(key, "YWJj", "Proc-Type: 4,ENCRYPTED\nDEK-Info: AES-256-CBC,not-hex\n\nYWJj", 1), false},
		{"incomplete headers", strings.Replace(key, "YWJj", "Proc-Type: 4,ENCRYPTED\n\nYWJj", 1), false},
		{"windows lines", strings.ReplaceAll(key, "\n", "\r\n"), true},
		{"no content", "", false},
		{"comment", key + "\n# comment", false},
		{"two keys", key + "\n" + key, false},
		{"certificate and key", "-----BEGIN CERTIFICATE-----\nYWJj\n-----END CERTIFICATE-----\n" + key, false},
		{"labels differ", strings.Replace(key, "END RSA", "END EC", 1), false},
		{"invalid base64", strings.Replace(key, "YWJj", "invalid!", 1), false},
		{"extra padding", strings.Replace(key, "YWJj", "YWJj====", 1), false},
		{"empty body", strings.Replace(key, "YWJj", "", 1), false},
		{"comment in body", strings.Replace(key, "YWJj", "YWJj\n# comment", 1), false},
		{"header after data", strings.Replace(key, "YWJj", "YWJj\nLabel: value", 1), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			file := event.FileExecution{InstallLine: "sudo LINE", Content: tt.content}
			actions := uploadAdvice(withKeyFileAdvice(refused, &fileUpload{}, parsed, file))
			want := "Take the secret out of the file. Keep it in a separate file and refer to it."
			if tt.keyOnly {
				want = "Install the key with `alpacon exec prod -- sudo LINE`. The approver then sees only the command and the file's SHA-256, not its content. Once the key is installed, delete your uploaded copy."
			}
			assert.Equal(t, []utils.NextAction{{Description: want}}, actions)
		})
	}
}

func TestCanReadAgain(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := filepath.Join(dir, "app.conf")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	for path, want := range map[string]bool{file: true, dir: false, filepath.Join(dir, "gone"): false, "/dev/stdin": false, "/dev/fd/0": false, "/proc/self/fd/0": false} {
		assert.Equal(t, want, canReadAgain(path), path)
	}
}
