package exec

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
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

const (
	installScript = "#!/bin/sh\necho backup\n"
	installSHA256 = "c0e4bd8e3688470eaad69cce902a84f828146886448c5e9bf129f0ee90d52c9b"
)

func installFlagsFor(target string, more ...string) []string {
	return append(append([]string{"--file", "/home/alice/backup.sh", "--install-to", target}, more...), "prod")
}

func TestParseRemoteExecArgs_Install(t *testing.T) {
	t.Parallel()
	parsed := ParseRemoteExecArgs(nil, installFlagsFor("/usr/local/bin/backup.sh", "--mode", "755"))
	require.Empty(t, parsed.Err)
	assert.Equal(t, &InstallArgs{Target: "/usr/local/bin/backup.sh", Mode: "755", Owner: "root", Group: "root"}, parsed.File.Install)

	parsed = ParseRemoteExecArgs(nil, installFlagsFor("/etc/systemd/system/app@.service", "--mode=0644", "--owner=0", "--group", "www-data"))
	require.Empty(t, parsed.Err)
	assert.Equal(t, &InstallArgs{Target: "/etc/systemd/system/app@.service", Mode: "0644", Owner: "0", Group: "www-data"}, parsed.File.Install)
}

func TestParseRemoteExecArgs_InstallErrors(t *testing.T) {
	t.Parallel()
	const pathRule = " must be an absolute path of letters, digits and . _ / @ + -, without '.', '..' or empty parts, and not under /dev, /proc or /sys: "
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "mode alone", args: []string{"--mode", "644", "prod", "uptime"}, want: "--mode requires --install-to"},
		{name: "owner alone", args: []string{"--file", "/a", "--owner", "bob", "prod"}, want: "--owner requires --install-to"},
		{name: "empty owner", args: installFlagsFor("/etc/a", "--mode", "644", "--owner="), want: "--owner requires a value"},
		{name: "no value", args: []string{"--install-to"}, want: "flag needs an argument: --install-to"},
		{name: "no file", args: []string{"--install-to", "/etc/a", "--mode", "644", "prod"}, want: "--install-to requires --file, the file's path on the server"},
		{name: "no mode", args: installFlagsFor("/etc/a"), want: "--install-to requires --mode, such as --mode 644"},
		{name: "setuid mode", args: installFlagsFor("/etc/a", "--mode", "4755"), want: "--mode must be three octal digits, such as 644: 4755"},
		{name: "symbolic mode", args: installFlagsFor("/etc/a", "--mode", "u+x"), want: "--mode must be three octal digits, such as 644: u+x"},
		{name: "owner with group", args: installFlagsFor("/etc/a", "--mode", "644", "--owner", "root:root"), want: "--owner must be a plain account name or number: root:root"},
		{name: "no-change group id", args: installFlagsFor("/etc/a", "--mode", "644", "--group", "4294967295"), want: "--group must be a plain account name or number: 4294967295"},
		{name: "relative target", args: installFlagsFor("etc/a", "--mode", "644"), want: "with --install-to, --install-to" + pathRule + "etc/a"},
		{name: "space in target", args: installFlagsFor("/etc/a b", "--mode", "644"), want: "with --install-to, --install-to" + pathRule + "/etc/a b"},
		{name: "newline after target", args: installFlagsFor("/etc/a\n", "--mode", "644"), want: "with --install-to, --install-to" + pathRule + "/etc/a\n"},
		{name: "dot-dot target", args: installFlagsFor("/srv/../etc/a", "--mode", "644"), want: "with --install-to, --install-to" + pathRule + "/srv/../etc/a"},
		{name: "device target", args: installFlagsFor("/dev/a", "--mode", "644"), want: "with --install-to, --install-to" + pathRule + "/dev/a"},
		{name: "metacharacter in source", args: []string{"--file", "/home/a$b", "--install-to", "/etc/a", "--mode", "644", "prod"}, want: "with --install-to, --file" + pathRule + "/home/a$b"},
		{name: "target is the source", args: installFlagsFor("/home/alice/backup.sh", "--mode", "644"), want: "--install-to and --file must be different paths; the command copies one to the other"},
		{name: "target is the uploaded source", args: installFlagsFor("/home/alice/backup.sh", "--mode", "644", "--upload"), want: "--install-to and --file must be different paths; the command copies one to the other"},
		{name: "interpreter", args: installFlagsFor("/etc/a", "--mode", "644", "--interpreter", "/bin/sh"), want: "--install-to cannot be combined with --interpreter, --reuse-days or arguments after --; it writes the file instead of running it"},
		{name: "script arguments", args: append(installFlagsFor("/etc/a", "--mode", "644"), "--", "--fast"), want: "--install-to cannot be combined with --interpreter, --reuse-days or arguments after --; it writes the file instead of running it"},
		{name: "line over the limit", args: installFlagsFor("/etc/"+strings.Repeat("a", 1900), "--mode", "644"), want: "--file and --install-to are too long together; the command is limited to 2048 characters"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, ParseRemoteExecArgs(nil, tt.args).Err)
		})
	}
}

func TestLoadFileExecution_Install(t *testing.T) {
	t.Parallel()
	install := &InstallArgs{Target: "/etc/app.conf", Mode: "640", Owner: "root", Group: "app"}
	load := func(t *testing.T, content string) (event.FileExecution, string) {
		t.Helper()
		local := filepath.Join(t.TempDir(), "app.conf")
		require.NoError(t, os.WriteFile(local, []byte(content), 0o600))
		return loadFileExecution(FileExecArgs{Path: "/home/alice/app.conf", From: local, Install: install})
	}

	accepted := []struct{ name, content, sha256 string }{
		{name: "text as it is", content: "a\r\n\tb", sha256: "700347c1219ef37ba9f05606be964c872bebe12c7d088173c389a608a67f40f9"},
		{name: "empty file", content: "", sha256: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},
	}
	for _, tt := range accepted {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, msg := load(t, tt.content)
			require.Empty(t, msg)
			assert.Equal(t, tt.content, got.Content)
			assert.Equal(t, "sudo /usr/bin/alpamon install-file --sha256 "+tt.sha256+" --mode 640 --owner root --group app /home/alice/app.conf /etc/app.conf", got.InstallLine)
		})
	}

	t.Run("exactly at the ceiling", func(t *testing.T) {
		t.Parallel()
		_, msg := load(t, strings.Repeat("é", FileContentMaxBytes/2))
		assert.Empty(t, msg)
	})
	t.Run("over the ceiling", func(t *testing.T) {
		t.Parallel()
		_, msg := load(t, strings.Repeat("a", FileContentMaxBytes+1))
		assert.Contains(t, msg, "exceeds 65536 bytes (64 KB), the ceiling for --install-to; 'sudo install' takes a larger file")
	})

	for name, content := range map[string]string{
		"nul": "marker\x00", "escape": "marker\x1b[2J", "delete": "marker\x7f", "c1 control": "marker\u009b", "invalid utf-8": "marker\xe9",
	} {
		t.Run("not text, "+name, func(t *testing.T) {
			t.Parallel()
			_, msg := load(t, content)
			if name == "invalid utf-8" {
				assert.Contains(t, msg, "If this is a binary file already at /home/alice/app.conf on the server")
				assert.Contains(t, msg, "sudo /usr/bin/alpamon install-file --sha256 ")
			} else {
				assert.Contains(t, msg, "remove the control character")
				assert.NotContains(t, msg, "install-file")
			}
			assert.NotContains(t, msg, "marker")
		})
	}
}

// The upload and the submission carry the same bytes, and the request is a plain command line with
// the content beside it.
func TestExecInstallUploadsThenSubmitsTheLineWithItsContent(t *testing.T) {
	script := filepath.Join(t.TempDir(), "backup.sh")
	require.NoError(t, os.WriteFile(script, []byte(installScript), 0o600))
	var s fileUploadServer
	ts := newFileUploadServer(&s, `{"success":true}`)
	defer ts.Close()

	stdout, stderr, exitCode := runExecHelper(t, ts.URL, "--detach", "--upload", "--file", "/home/alice/backup.sh", "--file-from", script,
		"--install-to", "/usr/local/bin/backup.sh", "--mode", "755", "alice@prod")
	assert.Equal(t, 0, exitCode, "stderr: %s", stderr)
	assert.NotContains(t, stdout+stderr, "echo backup")

	s.mu.Lock()
	defer s.mu.Unlock()
	assert.Equal(t, []string{"upload-create", "upload-put", "upload-trigger", "command-submit"}, s.steps)
	assert.Equal(t, installScript, string(s.putBody))
	var payload map[string]any
	require.NoError(t, json.Unmarshal(s.commandBody, &payload), "body: %s", s.commandBody)
	assert.Equal(t, "sudo /usr/bin/alpamon install-file --sha256 "+installSHA256+" --mode 755 --owner root --group root /home/alice/backup.sh /usr/local/bin/backup.sh", payload["line"])
	assert.Equal(t, installScript, payload["file_content"])
	assert.Equal(t, "alice", payload["username"])
	assert.NotContains(t, payload, "file")
	assert.Empty(t, payload["env"])
	assert.Empty(t, payload["data"])
}

func TestExecInstallFromServerSendsAnEmptyFile(t *testing.T) {
	var s fileDownloadServer
	ts := newFileDownloadServer(&s, []byte{}, "")
	defer ts.Close()

	_, stderr, exitCode := runExecHelper(t, ts.URL, "--detach", "--file", "/home/alice/cron.deny", "--from-server", "--install-to", "/etc/cron.deny", "--mode", "644", "prod")
	assert.Equal(t, 0, exitCode, "stderr: %s", stderr)

	s.mu.Lock()
	defer s.mu.Unlock()
	var payload map[string]any
	require.NoError(t, json.Unmarshal(s.commandBody, &payload), "body: %s", s.commandBody)
	content, sent := payload["file_content"]
	assert.True(t, sent, "an empty file is sent as empty content, not left out")
	assert.Empty(t, content)
}

func TestExecInstallLocalRefusalUploadsNothing(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "tool")
	require.NoError(t, os.WriteFile(binary, []byte("\x7fELF\x02\x00marker"), 0o600))
	var s fileUploadServer
	ts := newFileUploadServer(&s, `{"success":true}`)
	defer ts.Close()

	stdout, stderr, exitCode := runExecHelper(t, ts.URL, "--output", "json", "--upload", "--file", "/home/alice/tool", "--file-from", binary,
		"--install-to", "/usr/local/bin/tool", "--mode", "755", "prod")
	assert.Equal(t, 1, exitCode)
	assert.Contains(t, stderr, "is not plain text")
	assert.NotContains(t, stdout+stderr, "marker")
	s.mu.Lock()
	defer s.mu.Unlock()
	assert.Empty(t, s.steps)
}

func TestExecInstallRefusals(t *testing.T) {
	script := filepath.Join(t.TempDir(), "backup.sh")
	require.NoError(t, os.WriteFile(script, []byte(installScript), 0o600))
	tests := []struct {
		name, code, message, next string
	}{
		{name: "request invalid", code: "install_file_request_invalid", message: "the server refused the install command.", next: "a path that looks like a credential is refused"},
		{name: "content mismatch", code: "install_file_content_mismatch", message: "does not match the SHA-256 in the command", next: "run the command again"},
		{name: "content too large", code: "install_file_content_too_large", message: "at most 65536 bytes (64 KB)", next: "'sudo install' takes a larger file"},
		{name: "content not text", code: "install_file_content_not_text", message: "it is not plain text", next: "remove the control character"},
		{name: "unsupported agent", code: "install_file_unsupported_agent", message: "does not support --install-to", next: "so check its content first"},
		{name: "inline credential", code: utils.CommandInlineCredential, message: fileExecInlineCredentialMessage, next: "take the secret out of the file"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, mode := range [][]string{nil, {"--detach"}, {"--output", "json"}} {
				var capture fileLaneHelperCapture
				ts := newFileLaneServer(&capture, func(w http.ResponseWriter) {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"code":"` + tt.code + `","source":"command"}`))
				})
				args := append(append([]string{}, mode...), "--file", "/home/alice/backup.sh", "--file-from", script,
					"--install-to", "/usr/local/bin/backup.sh", "--mode", "755", "prod")
				stdout, stderr, exitCode := runExecHelper(t, ts.URL, args...)
				ts.Close()

				assert.Equal(t, 1, exitCode)
				assert.NotContains(t, stdout+stderr, "echo backup")
				if len(mode) < 2 {
					assert.Contains(t, stderr, tt.message)
					assert.Contains(t, stderr, tt.next)
					continue
				}
				var envelope utils.JSONErrorEnvelope[map[string]any]
				require.NoError(t, json.Unmarshal([]byte(stderr), &envelope), "stderr: %s", stderr)
				assert.Equal(t, tt.code, envelope.ErrorCode)
				assert.Contains(t, envelope.Message, tt.message)
				require.Len(t, envelope.NextActions, 1)
				assert.Contains(t, envelope.NextActions[0].Description, tt.next)
			}
		})
	}
}

// deniedOnceStream needs an approval for its first submission and accepts the next.
type deniedOnceStream struct {
	fileApprovalStream
	files []event.FileExecution
}

func (s *deniedOnceStream) RunFileCommand(_ string, file event.FileExecution, _, _, _, _ string, _ io.Writer) error {
	s.files = append(s.files, file)
	if len(s.files) == 1 {
		return s.denial
	}
	return nil
}

func TestExecInstallRerunAfterApprovalUploadsOnce(t *testing.T) {
	home := t.TempDir()
	writeExecCommandTestConfig(t, home, "https://workspace.example")
	t.Setenv("HOME", home)
	script := filepath.Join(home, "backup.sh")
	require.NoError(t, os.WriteFile(script, []byte(installScript), 0o600))
	synctest.Test(t, func(t *testing.T) {
		stream := &deniedOnceStream{}
		stream.denial = stubApprovalWaitSeams(t, time.Second, "SUDO_APPROVAL_REQUIRED")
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
			return event.EventDetails{SudoGrantStatus: new("authorized")}, nil
		}
		ios, stdout, stderr := utils.TestIOStreams()
		parsed := ParseRemoteExecArgs(ios, append([]string{"--wait-approval", "1m", "--upload", "--file-from", script},
			installFlagsFor("/usr/local/bin/backup.sh", "--mode", "755")...))
		require.Empty(t, parsed.Err)
		require.NoError(t, RemoteExec(ios, testClientFactory("https://workspace.example"), stdout, stderr, parsed), "stderr: %s", stderr)
		assert.Equal(t, 1, uploads)
		require.Len(t, stream.files, 2)
		assert.Equal(t, stream.files[0], stream.files[1])
		assert.Contains(t, stream.files[1].InstallLine, installSHA256)
	})
}

func TestExecInstallOfferAsksForSudo(t *testing.T) {
	const accept = "y\npurpose\n1h\n"
	install := []string{"--install-to", "/etc/backup.sh", "--mode", "755"}
	tests := []struct {
		name      string
		answer    string
		args      []string
		operation worksession.Operation
		uploadIDs []string
		scopes    []string
	}{
		{name: "upload and install", answer: accept, args: append([]string{"--upload"}, install...), operation: worksession.FileCommand, uploadIDs: []string{"old-session", "new-session"}, scopes: []string{"command", "webftp", "sudo"}},
		{name: "install of the file already there", answer: accept, args: install, operation: worksession.Command, scopes: []string{"command", "sudo"}},
		{name: "upload to run", answer: accept, args: []string{"--upload"}, operation: worksession.FileCommand, uploadIDs: []string{"old-session", "new-session"}, scopes: []string{"command", "webftp"}},
		{name: "declined", answer: "n\n", args: append([]string{"--upload"}, install...), operation: worksession.FileCommand, uploadIDs: []string{"old-session"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var scopes []string
			server := execOfferServer(t, &scopes)
			defer server.Close()
			answerExecOffer(t, tt.answer)
			installExecOfferSelection(t, tt.operation)
			originalUpload, originalSubmit := uploadContentAs, submitFileCommand
			t.Cleanup(func() { uploadContentAs, submitFileCommand = originalUpload, originalSubmit })
			refused := utils.MarkSubmission(execUserCodedErr{code: utils.WorkSessionRequired})
			var uploadIDs, submitIDs []string
			uploadContentAs = func(_ *client.AlpaconClient, _, _ string, _ []byte, _, _, id string, _ bool) (utils.CreatedStep, error) {
				uploadIDs = append(uploadIDs, id)
				if id == "old-session" {
					return utils.CreatedStep{}, refused
				}
				return utils.CreatedStep{}, nil
			}
			submitFileCommand = func(_ *client.AlpaconClient, _ string, _ event.FileExecution, _, _, id, _ string) (event.CommandResponse, error) {
				submitIDs = append(submitIDs, id)
				if id == "old-session" {
					return event.CommandResponse{}, refused
				}
				return event.CommandResponse{ID: "cmd-1"}, nil
			}
			local := filepath.Join(t.TempDir(), "backup.sh")
			require.NoError(t, os.WriteFile(local, []byte(installScript), 0o600))

			args := append([]string{"--detach", "--file", "/home/alice/backup.sh", "--file-from", local}, tt.args...)
			_, stderr, exitCode := runInProcess(t, server.URL, "", "", append(args, "prod"))

			// The first upload is the one the server refused, so a declined offer uploads nothing.
			assert.Equal(t, tt.uploadIDs, uploadIDs)
			assert.ElementsMatch(t, tt.scopes, scopes)
			if tt.scopes == nil {
				assert.Equal(t, utils.ExitCodeWorkSessionDenied, exitCode)
				assert.Empty(t, submitIDs)
				assert.Contains(t, stderr, "use a session with the command, webftp and sudo scopes, which --install-to needs")
				return
			}
			assert.Equal(t, 0, exitCode, "stderr: %s", stderr)
			require.NotEmpty(t, submitIDs)
			assert.Equal(t, "new-session", submitIDs[len(submitIDs)-1])
		})
	}
}

func TestReRunHint_Install(t *testing.T) {
	t.Parallel()
	hint := reRunHint(RemoteExecArgs{
		Username: "alice",
		Server:   "prod",
		File: &FileExecArgs{
			Path: "/home/alice/app.conf", From: "./app.conf", Upload: true, Overwrite: true,
			Install: &InstallArgs{Target: "/etc/app.conf", Mode: "640", Owner: "root", Group: "app"},
		},
	})
	assert.Equal(t, "alpacon exec -u alice --file /home/alice/app.conf --file-from ./app.conf --upload --install-to /etc/app.conf --mode 640 --group app prod", hint.Command)
}
