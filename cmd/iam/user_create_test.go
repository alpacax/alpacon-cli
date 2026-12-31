package iam

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alpacax/alpacon-cli/config"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const userCreateInput = "alice\nAlice\nExample\nalice@example.com\n\n\n\n\nn\n"

// Serial: it swaps stdin and captures the process streams used by the prompts.
func TestUserCreatePasswordSources(t *testing.T) {
	setUserCreateConfig(t)

	const (
		password = "Gen3rated-Pw!x\n"
		base     = `{"id":"550e8400-e29b-41d4-a716-446655440000","username":"alice"`
		withPass = `,"password":"Gen3rated-Pw!x"`
	)
	tests := []struct {
		name       string
		body       string
		wantStdout string
		wantStderr string
		wantCode   int
	}{
		{"alpacon", base + `,"password_source":"alpacon"` + withPass + `}`, password, "This is the generated password.", 0},
		{"unknown", base + `,"password_source":"unknown"` + withPass + `}`, password, "The directory could not be checked. The member may have a company password.", 0},
		{"company", base + `,"password_source":"company"}`, "", "The member signs in with their company password.", 0},
		{"setup failed", base + `,"password_source":"setup_failed"}`, "", `User "alice" was created, but the directory account could not be set up. Make sure the member has a working account in your company directory, then have a superuser enable LDAP management for this user in the Alpacon web console.`, 1},
		{"older server", base + withPass + `}`, password, "This is the generated password.", 0},
		{"older server without a password", base + `}`, "", "The user was created, but the server returned no password. Set a new password for the user before they can log in.", 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, mode := range []struct {
				name string
				run  func(cmdtest.Build, ...string) (string, string, int)
			}{{"table", cmdtest.RunCaptured}, {"json", cmdtest.RunJSON}} {
				t.Run(mode.name, func(t *testing.T) {
					fake := userCreateServer(t, cmdtest.Reply{Status: http.StatusCreated, Body: tt.body})
					var stdout, stderr string
					var code int
					setUserCreateStdin(t, userCreateInput)
					processOut, prompts := testutil.CaptureOutput(t, func() {
						stdout, stderr, code = mode.run(func(ios *utils.IOStreams) *cobra.Command {
							return newUserCreateCmd(fake.Factory(), ios)
						})
					})
					assert.Equal(t, 1, fake.Hits("POST /api/iam/users/"))
					assert.Empty(t, processOut)
					assert.Equal(t, tt.wantStdout, stdout)
					assert.Equal(t, tt.wantCode, code)
					assert.NotContains(t, prompts, "Staff status")
					assert.NotContains(t, prompts, "Superuser status")
					assert.NotContains(t, stderr, strings.TrimSpace(password))
					if mode.name == "table" || tt.wantCode == 0 {
						assert.Equal(t, 1, strings.Count(stderr, tt.wantStderr), stderr)
					}
					if tt.wantStdout != "" {
						assert.Contains(t, stderr, "This is the generated password.")
					} else {
						assert.NotContains(t, stderr, "This is the generated password.")
					}
					if mode.name == "json" && tt.wantCode != 0 {
						var envelope struct {
							ExitCode int    `json:"exit_code"`
							Message  string `json:"message"`
							Context  struct {
								Created []utils.CreatedStep `json:"created"`
							} `json:"context"`
						}
						lines := strings.Split(strings.TrimSpace(stderr), "\n")
						require.NoError(t, json.Unmarshal([]byte(lines[len(lines)-1]), &envelope))
						assert.Equal(t, tt.wantCode, envelope.ExitCode)
						assert.Equal(t, tt.wantStderr, envelope.Message)
						if tt.name == "setup failed" {
							assert.Equal(t, []utils.CreatedStep{{Step: "user", ID: "550e8400-e29b-41d4-a716-446655440000"}}, envelope.Context.Created)
						}
					}
				})
			}
		})
	}
}

// Serial: it swaps stdin and captures the process streams used by the prompts.
func TestUserCreateRedirectsPrivilegeRequestsToConsole(t *testing.T) {
	setUserCreateConfig(t)
	tests := []struct {
		name    string
		answers string
	}{
		{"staff", "yes\nno\n"},
		{"superuser", "no\nyes\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := userCreateServer(t, cmdtest.Reply{Status: http.StatusCreated, Body: `{"password":"Gen3rated-Pw!x"}`})
			setUserCreateStdin(t, userCreateInput+tt.answers)
			stdout, stderr, code := runUserCreate(t, fake)
			assert.Equal(t, 0, fake.Hits("POST /api/iam/users/"))
			assert.Empty(t, stdout)
			assert.Equal(t, utils.ExitCodeUsageError, code)
			assert.Contains(t, stderr, "Create administrator and superuser accounts in the Alpacon web console.")
		})
	}
}

// Serial: it swaps stdin and captures the process streams used by the prompts.
func TestUserCreateResultsWhileInputPipeIsOpen(t *testing.T) {
	setUserCreateConfig(t)
	tests := []struct {
		name       string
		answers    string
		wantCode   int
		wantPosts  int
		wantStdout string
	}{
		{"member", "", 0, 1, "Gen3rated-Pw!x\n"},
		{"complete answers", "no\nyes\n", utils.ExitCodeUsageError, 0, ""},
		{"blank line between answers", "no\n\nyes\n", utils.ExitCodeUsageError, 0, ""},
		{"unrecognized line between answers", "n\nmaybe\nY\n", utils.ExitCodeUsageError, 0, ""},
		{"input after two answers", "no\nno\nyes\n", 0, 1, "Gen3rated-Pw!x\n"},
		{"unfinished line", "yes", 0, 1, "Gen3rated-Pw!x\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input, writer, err := os.Pipe()
			require.NoError(t, err)
			previous := os.Stdin
			os.Stdin = input
			t.Cleanup(func() {
				os.Stdin = previous
				_ = input.Close()
				_ = writer.Close()
			})
			_, err = writer.WriteString(userCreateInput + tt.answers)
			require.NoError(t, err)

			fake := userCreateServer(t, cmdtest.Reply{
				Status: http.StatusCreated,
				Body:   `{"password":"Gen3rated-Pw!x"}`,
			})
			var forcedClose atomic.Bool
			stop := time.AfterFunc(2*time.Second, func() {
				forcedClose.Store(true)
				_ = writer.Close()
			})
			defer stop.Stop()
			stdout, stderr, code := runUserCreate(t, fake)
			assert.False(t, forcedClose.Load(), "the command waited for the input pipe to close")
			assert.Equal(t, tt.wantPosts, fake.Hits("POST /api/iam/users/"))
			assert.Equal(t, tt.wantCode, code, stderr)
			assert.Equal(t, tt.wantStdout, stdout)
		})
	}
}

// Serial: it swaps stdin and captures the process streams used by the prompts.
func TestUserCreatePreservesServerConsoleRefusal(t *testing.T) {
	setUserCreateConfig(t)
	setUserCreateStdin(t, userCreateInput+"no\nno\n")
	fake := userCreateServer(t, cmdtest.Reply{
		Status: http.StatusForbidden,
		Body:   `{"detail":"Permission denied.","error_code":"user_no_permission","hint":"Do this in the console."}`,
	})
	stdout, stderr, code := runUserCreate(t, fake)
	assert.Equal(t, 1, fake.Hits("POST /api/iam/users/"))
	assert.Empty(t, stdout)
	assert.Equal(t, utils.ExitCodeGeneralError, code)
	assert.Contains(t, stderr, "Hint: Do this in the console.\n")
}

func runUserCreate(t *testing.T, fake *cmdtest.Fake) (stdout, stderr string, code int) {
	t.Helper()
	_, prompts := testutil.CaptureOutput(t, func() {
		stdout, stderr, code = cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command {
			return newUserCreateCmd(fake.Factory(), ios)
		})
	})
	assert.NotContains(t, prompts, "Staff status")
	assert.NotContains(t, prompts, "Superuser status")
	return stdout, stderr, code
}

func setUserCreateConfig(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	require.NoError(t, config.CreateConfig("https://workspace.example.com", "my-workspace", "", "", "", "", "", 0, false))
}

func setUserCreateStdin(t *testing.T, input string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stdin")
	require.NoError(t, os.WriteFile(path, []byte(input), 0o600))
	stdin, err := os.Open(path)
	require.NoError(t, err)
	previous := os.Stdin
	os.Stdin = stdin
	t.Cleanup(func() {
		os.Stdin = previous
		_ = stdin.Close()
	})
}

func userCreateServer(t *testing.T, reply cmdtest.Reply) *cmdtest.Fake {
	t.Helper()
	return cmdtest.Server(t, map[string]cmdtest.Reply{
		"GET /api/iam/users/-/": {Status: http.StatusOK, Body: `{"username":"admin","is_staff":true,"is_superuser":true}`},
		"POST /api/iam/users/":  reply,
	})
}

func TestPrintGeneratedPassword(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		password   string
		wantStdout string
		wantErr    string
	}{
		{"password present", "Gen3rated-Pw!x", "Gen3rated-Pw!x\n", ""},
		{"password empty", "", "", "the server returned no password"},
		{"password with an ANSI escape is withheld", "\x1b[31mpw\x1b[0m", "", "the generated password contains characters that cannot be shown safely"},
		{"password with a format character is withheld", "pw\u202eab", "", "the generated password contains characters that cannot be shown safely"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			info := func(msg string, args ...any) { _, _ = fmt.Fprintf(&stderr, msg, args...) }

			err := printGeneratedPassword(&stdout, info, tt.password)

			assert.Equal(t, tt.wantStdout, stdout.String())
			if tt.wantErr == "" {
				require.NoError(t, err)
				assert.Contains(t, stderr.String(), "This is the generated password")
				return
			}
			require.EqualError(t, err, tt.wantErr)
			assert.Empty(t, stderr.String())
		})
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("no space left on device") }

func TestPrintGeneratedPassword_ReportsWriteFailure(t *testing.T) {
	t.Parallel()
	ignore := func(string, ...any) {}

	err := printGeneratedPassword(failingWriter{}, ignore, "Gen3rated-Pw!x")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "no space left on device")
}
