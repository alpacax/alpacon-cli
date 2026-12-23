package exec

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/alpacax/alpacon-cli/api/event"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestParseRemoteExecArgs_File covers the --file lane: the flags, the -- that
// separates the script's arguments, and the generic-lane fields staying
// untouched. Command is empty on this lane; Args are the words as typed.
func TestParseRemoteExecArgs_File(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		args     []string
		expected RemoteExecArgs
	}{
		{
			name: "file with no arguments",
			args: []string{"--file", "/opt/deploy.sh", "prod-web"},
			expected: RemoteExecArgs{
				Server: "prod-web",
				File:   &FileExecArgs{Path: "/opt/deploy.sh"},
			},
		},
		{
			name: "arguments after the separator, dashes included",
			args: []string{"--file", "/opt/deploy.sh", "prod-web", "--", "--fast", "-v", "two words"},
			expected: RemoteExecArgs{
				Server: "prod-web",
				File:   &FileExecArgs{Path: "/opt/deploy.sh", Args: []string{"--fast", "-v", "two words"}},
			},
		},
		{
			name: "separator with nothing after it",
			args: []string{"--file", "/opt/deploy.sh", "prod-web", "--"},
			expected: RemoteExecArgs{
				Server: "prod-web",
				File:   &FileExecArgs{Path: "/opt/deploy.sh", Args: []string{}},
			},
		},
		{
			name: "separator before the server also separates the arguments",
			args: []string{"--file", "/opt/deploy.sh", "--", "prod-web", "--fast"},
			expected: RemoteExecArgs{
				Server: "prod-web",
				File:   &FileExecArgs{Path: "/opt/deploy.sh", Args: []string{"--fast"}},
			},
		},
		{
			name: "equals forms and user@host",
			args: []string{"--file=/opt/deploy.sh", "--file-from=./deploy.sh", "--interpreter=/bin/sh", "root@prod-web"},
			expected: RemoteExecArgs{
				Username: "root",
				Server:   "prod-web",
				File:     &FileExecArgs{Path: "/opt/deploy.sh", From: "./deploy.sh", Interpreter: "/bin/sh"},
			},
		},
		{
			name: "reuse days at the floor as a separate value",
			args: []string{"--reuse-days", "1", "--file", "/opt/deploy.sh", "prod-web"},
			expected: RemoteExecArgs{
				Server: "prod-web",
				File:   &FileExecArgs{Path: "/opt/deploy.sh", ReuseDays: 1},
			},
		},
		{
			name: "reuse days at the ceiling with an equals sign",
			args: []string{"--reuse-days=366", "--file", "/opt/deploy.sh", "prod-web"},
			expected: RemoteExecArgs{
				Server: "prod-web",
				File:   &FileExecArgs{Path: "/opt/deploy.sh", ReuseDays: 366},
			},
		},
		{
			name: "repeated reuse days keeps the last value",
			args: []string{"--reuse-days", "1", "--reuse-days=366", "--file", "/opt/deploy.sh", "prod-web"},
			expected: RemoteExecArgs{
				Server: "prod-web",
				File:   &FileExecArgs{Path: "/opt/deploy.sh", ReuseDays: 366},
			},
		},
		{
			name: "reuse days given after file",
			args: []string{"--file", "/opt/deploy.sh", "--reuse-days", "30", "prod-web", "--", "--fast"},
			expected: RemoteExecArgs{
				Server: "prod-web",
				File:   &FileExecArgs{Path: "/opt/deploy.sh", Args: []string{"--fast"}, ReuseDays: 30},
			},
		},
		{
			name: "combines with the generic-lane flags",
			args: []string{"-u", "deploy", "-g", "ops", "--work-session", "ses-1", "--purpose", "rollout", "--wait", "--file", "/opt/deploy.sh", "prod-web", "--", "--fast"},
			expected: RemoteExecArgs{
				Username:      "deploy",
				Groupname:     "ops",
				WorkSessionID: "ses-1",
				Purpose:       "rollout",
				Wait:          true,
				Server:        "prod-web",
				File:          &FileExecArgs{Path: "/opt/deploy.sh", Args: []string{"--fast"}},
			},
		},
		{
			name: "upload from another local path",
			args: []string{"--upload", "--file", "/opt/deploy.sh", "--file-from", "./deploy.sh", "prod-web"},
			expected: RemoteExecArgs{
				Server: "prod-web",
				File:   &FileExecArgs{Path: "/opt/deploy.sh", From: "./deploy.sh", Upload: true},
			},
		},
		{
			name: "upload with overwrite and script arguments",
			args: []string{"--file", "/opt/deploy.sh", "--upload", "--overwrite", "root@prod-web", "--", "--fast"},
			expected: RemoteExecArgs{
				Username: "root",
				Server:   "prod-web",
				File: &FileExecArgs{
					Path: "/opt/deploy.sh", Args: []string{"--fast"}, Upload: true, Overwrite: true,
				},
			},
		},
		{
			name: "from-server with script arguments",
			args: []string{"--file", "/opt/deploy.sh", "--from-server", "root@prod-web", "--", "--fast"},
			expected: RemoteExecArgs{
				Username: "root",
				Server:   "prod-web",
				File:     &FileExecArgs{Path: "/opt/deploy.sh", Args: []string{"--fast"}, FromServer: true},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.expected.Env = map[string]string{}
			assert.Equal(t, tt.expected, ParseRemoteExecArgs(utils.Stdio, tt.args))
		})
	}
}

// TestParseRemoteExecArgs_FileErrors pins the local refusals: a relative path or
// interpreter, a command line mixed with --file, --env on the file lane, the
// two companion flags given without --file, and misuse of --upload, --overwrite
// and --from-server.
func TestParseRemoteExecArgs_FileErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		args        []string
		expectedErr string
	}{
		{
			name:        "relative file path",
			args:        []string{"--file", "opt/deploy.sh", "prod-web"},
			expectedErr: "--file must be an absolute path on the target server (starting with /): opt/deploy.sh",
		},
		{
			name:        "empty file path",
			args:        []string{"--file=", "prod-web"},
			expectedErr: "--file requires the script's absolute path on the target server",
		},
		{
			name:        "file flag with no value",
			args:        []string{"--file"},
			expectedErr: "flag needs an argument: --file",
		},
		{
			name:        "bare interpreter name",
			args:        []string{"--file", "/opt/deploy.sh", "--interpreter", "bash", "prod-web"},
			expectedErr: "--interpreter must be an absolute path (starting with /): bash",
		},
		{
			name:        "command line mixed with file",
			args:        []string{"--file", "/opt/deploy.sh", "prod-web", "bash", "/opt/other.sh"},
			expectedErr: "--file cannot be combined with a command line; put the script's arguments after --",
		},
		{
			name:        "env on the file lane",
			args:        []string{"--env=KEY=value", "--file", "/opt/deploy.sh", "prod-web"},
			expectedErr: "--env cannot be combined with --file; a verified file takes no environment—set the variables inside the script",
		},
		{
			name:        "file-from without file",
			args:        []string{"--file-from", "./deploy.sh", "prod-web", "uptime"},
			expectedErr: "--file-from requires --file",
		},
		{
			name:        "empty file-from",
			args:        []string{"--file", "/opt/deploy.sh", "--file-from=", "prod-web"},
			expectedErr: "--file-from requires a local path to read the script from",
		},
		{
			name:        "interpreter without file",
			args:        []string{"--interpreter", "/bin/sh", "prod-web", "uptime"},
			expectedErr: "--interpreter requires --file",
		},
		{
			name:        "reuse days without file",
			args:        []string{"--reuse-days", "30", "prod-web", "uptime"},
			expectedErr: "--reuse-days requires --file; only a verified file execution can propose a reuse duration",
		},
		{
			name:        "reuse days below the floor",
			args:        []string{"--file", "/opt/deploy.sh", "--reuse-days", "0", "prod-web"},
			expectedErr: "--reuse-days must be 1 to 366 days: 0",
		},
		{
			name:        "reuse days above the ceiling",
			args:        []string{"--file", "/opt/deploy.sh", "--reuse-days=367", "prod-web"},
			expectedErr: "--reuse-days must be 1 to 366 days: 367",
		},
		{
			name:        "negative reuse days",
			args:        []string{"--file", "/opt/deploy.sh", "--reuse-days", "-5", "prod-web"},
			expectedErr: "--reuse-days must be 1 to 366 days: -5",
		},
		{
			name:        "reuse days that is not a whole number",
			args:        []string{"--file", "/opt/deploy.sh", "--reuse-days", "30d", "prod-web"},
			expectedErr: "--reuse-days requires a whole number of days (1 to 366): 30d",
		},
		{
			name:        "empty reuse days",
			args:        []string{"--file", "/opt/deploy.sh", "--reuse-days=", "prod-web"},
			expectedErr: "--reuse-days requires a whole number of days (1 to 366): ",
		},
		{
			name:        "reuse days flag with no value",
			args:        []string{"--file", "/opt/deploy.sh", "--reuse-days"},
			expectedErr: "flag needs an argument: --reuse-days",
		},
		{
			name:        "upload without file",
			args:        []string{"--upload", "prod-web", "uptime"},
			expectedErr: "--upload requires --file; it writes the script to the --file path on the server",
		},
		{
			name:        "overwrite without upload",
			args:        []string{"--file", "/opt/deploy.sh", "--overwrite", "prod-web"},
			expectedErr: "--overwrite requires --upload; it only applies to the file --upload writes",
		},
		{
			name:        "upload with a value",
			args:        []string{"--file", "/opt/deploy.sh", "--upload=true", "prod-web"},
			expectedErr: "--upload does not accept a value; use --upload alone",
		},
		{
			name:        "overwrite with a value",
			args:        []string{"--file", "/opt/deploy.sh", "--upload", "--overwrite=yes", "prod-web"},
			expectedErr: "--overwrite does not accept a value; use --overwrite alone",
		},
		{
			name:        "upload to a path with dot-dot",
			args:        []string{"--file", "/opt/link/../deploy.sh", "--upload", "prod-web"},
			expectedErr: "--upload needs a clean --file path, without '.', '..', or repeated or trailing slashes: /opt/link/../deploy.sh",
		},
		{
			name:        "upload to a windows path with dot-dot",
			args:        []string{"--file", `/C:\scripts\..\report.ps1`, "--upload", "win-server"},
			expectedErr: `--upload needs a clean --file path, without '.', '..', or repeated or trailing slashes: /C:\scripts\..\report.ps1`,
		},
		{
			name:        "upload to a path with a repeated slash",
			args:        []string{"--file", "/opt//deploy.sh", "--upload", "prod-web"},
			expectedErr: "--upload needs a clean --file path, without '.', '..', or repeated or trailing slashes: /opt//deploy.sh",
		},
		{
			name:        "from-server without file",
			args:        []string{"--from-server", "prod-web", "uptime"},
			expectedErr: "--from-server requires --file; it reads the script from the --file path on the server",
		},
		{
			name:        "from-server with upload",
			args:        []string{"--file", "/opt/deploy.sh", "--from-server", "--upload", "prod-web"},
			expectedErr: "--from-server cannot be combined with --upload; --from-server submits the file already on the server, --upload writes a local copy there",
		},
		{
			name:        "from-server with file-from",
			args:        []string{"--file", "/opt/deploy.sh", "--file-from", "./deploy.sh", "--from-server", "prod-web"},
			expectedErr: "--from-server cannot be combined with --file-from; the content is read from the --file path on the server, not from a local file",
		},
		{
			name:        "from-server with a value",
			args:        []string{"--file", "/opt/deploy.sh", "--from-server=true", "prod-web"},
			expectedErr: "--from-server does not accept a value; use --from-server alone",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ParseRemoteExecArgs(utils.Stdio, tt.args)
			assert.Equal(t, tt.expectedErr, result.Err)
			assert.Empty(t, result.Server)
			assert.Nil(t, result.File)
		})
	}
}

// TestParseRemoteExecArgs_GenericLaneHasNoFile pins that the generic lane leaves File nil and
// still joins Command.
func TestParseRemoteExecArgs_GenericLaneHasNoFile(t *testing.T) {
	t.Parallel()
	result := ParseRemoteExecArgs(utils.Stdio, []string{"prod-web", "--", "bash", "/opt/deploy.sh"})
	assert.Nil(t, result.File)
	assert.Equal(t, "bash /opt/deploy.sh", result.Command)
}

// TestLoadFileExecution covers the local read: defaults for --file-from and
// --interpreter, bytes sent exactly as read, and the refusals that never reach
// the server—a missing file, an empty one, one over the ceiling, and one that
// is not UTF-8 and so could not survive the JSON body intact.
func TestLoadFileExecution(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name string, data []byte) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, data, 0o600))
		return path
	}
	raw := []byte("#!/bin/sh\r\n  echo ' spaced '  \n\n")
	rawPath := write("raw.sh", raw)
	emptyPath := write("empty.sh", nil)
	atCeiling := write("ceiling.sh", bytes.Repeat([]byte("a"), FileContentMaxBytes))
	overCeiling := write("over.sh", bytes.Repeat([]byte("a"), FileContentMaxBytes+1))
	invalidUTF8 := write("latin1.sh", []byte("#!/bin/sh\necho caf\xe9\n"))

	t.Run("defaults from and interpreter, keeps the bytes", func(t *testing.T) {
		t.Parallel()
		got, msg := loadFileExecution(FileExecArgs{Path: rawPath})
		require.Empty(t, msg)
		assert.Equal(t, event.FileExecution{
			Path:        rawPath,
			Interpreter: DefaultInterpreter,
			Args:        nil,
			Content:     string(raw),
		}, got)
	})

	t.Run("reads from --file-from and keeps the flags as given", func(t *testing.T) {
		t.Parallel()
		got, msg := loadFileExecution(FileExecArgs{
			Path:        "/opt/deploy.sh",
			From:        rawPath,
			Interpreter: "/bin/sh",
			Args:        []string{"--fast", ""},
		})
		require.Empty(t, msg)
		assert.Equal(t, event.FileExecution{
			Path:        "/opt/deploy.sh",
			Interpreter: "/bin/sh",
			Args:        []string{"--fast", ""},
			Content:     string(raw),
		}, got)
	})

	t.Run("accepts a file exactly at the ceiling", func(t *testing.T) {
		t.Parallel()
		got, msg := loadFileExecution(FileExecArgs{Path: atCeiling})
		require.Empty(t, msg)
		assert.Len(t, got.Content, FileContentMaxBytes)
	})

	t.Run("no reuse days leaves the proposal zero", func(t *testing.T) {
		t.Parallel()
		got, msg := loadFileExecution(FileExecArgs{Path: rawPath})
		require.Empty(t, msg)
		assert.Zero(t, got.ReuseDays)
	})

	t.Run("reuse days travel as the proposal", func(t *testing.T) {
		t.Parallel()
		got, msg := loadFileExecution(FileExecArgs{Path: rawPath, ReuseDays: 30})
		require.Empty(t, msg)
		assert.Equal(t, 30, got.ReuseDays)
	})

	t.Run("refuses an empty file", func(t *testing.T) {
		t.Parallel()
		_, msg := loadFileExecution(FileExecArgs{Path: emptyPath})
		assert.Equal(t, "'"+emptyPath+"' is empty; a verified file needs content to hash", msg)
	})

	t.Run("refuses a file over the ceiling", func(t *testing.T) {
		t.Parallel()
		_, msg := loadFileExecution(FileExecArgs{Path: overCeiling})
		assert.Equal(t, "'"+overCeiling+"' exceeds 65536 bytes (64 KB), the ceiling for a verified file", msg)
	})

	t.Run("a directory is refused with the path once", func(t *testing.T) {
		t.Parallel()
		_, msg := loadFileExecution(FileExecArgs{Path: dir})
		assert.Equal(t, fmt.Sprintf("cannot read the file from '%s': is a directory", dir), msg)
	})
	t.Run("refuses content that is not UTF-8", func(t *testing.T) {
		t.Parallel()
		_, msg := loadFileExecution(FileExecArgs{Path: invalidUTF8})
		assert.Contains(t, msg, "is not valid UTF-8")
	})

	t.Run("a missing default path names --file-from", func(t *testing.T) {
		t.Parallel()
		missing := filepath.Join(dir, "missing.sh")
		_, msg := loadFileExecution(FileExecArgs{Path: missing})
		assert.Contains(t, msg, "cannot read the file from '"+missing+"'")
		assert.Contains(t, msg, "--file-from")
		assert.NotContains(t, msg, "open "+missing, "the path is named once, not again inside the OS error")
	})

	t.Run("a missing --file-from path does not suggest --file-from", func(t *testing.T) {
		t.Parallel()
		missing := filepath.Join(dir, "missing.sh")
		_, msg := loadFileExecution(FileExecArgs{Path: "/opt/deploy.sh", From: missing})
		assert.Contains(t, msg, "cannot read the file from '"+missing+"'")
		assert.NotContains(t, msg, "--file-from")
	})
}

func coded(code string) error {
	return hintedRefusal{code: code}
}

// TestFileExecRefusal covers the code-to-guidance table: each server code is
// rendered as a sentence rather than the raw code, the two client-bug codes say
// so, and anything else falls through so the generic path answers.
func TestFileExecRefusal(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		err           error
		wantMessage   string
		wantHintParts []string
		wantNoHint    bool
		wantOK        bool
	}{
		{
			name:        "unsupported agent names the server and the version",
			err:         coded("file_exec_unsupported_agent"),
			wantMessage: "the agent on 'prod-web' does not offer the file lane; it needs Alpamon 2.8.3 or newer on a platform that has the file lane",
			wantHintParts: []string{
				"if the server runs Alpamon older than 2.8.3, update it to 2.8.3 or newer",
				"On a platform without the file lane, such as Windows, updating does not help",
				"Either way, run the script as an ordinary command",
				"  alpacon exec prod-web -- /bin/bash /path/to/script.sh\n",
			},
			wantOK: true,
		},
		{
			name:          "assessor disabled",
			err:           coded("file_exec_assessor_disabled"),
			wantMessage:   "this deployment has the command assessor disabled, so 'prod-web' cannot run a verified file",
			wantHintParts: []string{"alpacon exec prod-web -- /bin/bash"},
			wantOK:        true,
		},
		{
			name:        "invalid path",
			err:         coded("file_exec_invalid_path"),
			wantMessage: "the server refused the file path or the interpreter: both must be absolute paths starting with /",
			wantNoHint:  true,
			wantOK:      true,
		},
		{
			name:          "content too large",
			err:           coded("file_exec_content_too_large"),
			wantMessage:   "the server refused the file: a verified file is limited to 65536 bytes (64 KB)",
			wantHintParts: []string{"split the script"},
			wantOK:        true,
		},
		{
			name:        "empty content",
			err:         coded("file_exec_empty_content"),
			wantMessage: "the server refused the file: it is empty, and a verified file needs content to hash",
			wantNoHint:  true,
			wantOK:      true,
		},
		{
			name:          "line too long",
			err:           coded("file_exec_line_too_long"),
			wantMessage:   "the interpreter, the path and the arguments together exceed the server's command line ceiling",
			wantHintParts: []string{"shorten the arguments"},
			wantOK:        true,
		},
		{
			name:          "env not allowed",
			err:           coded("file_exec_env_not_allowed"),
			wantMessage:   "the server refused the request: environment variables are not allowed on the file lane",
			wantHintParts: []string{"inside the script"},
			wantOK:        true,
		},
		{
			name:          "invalid reuse days names the range and the omission",
			err:           coded("file_exec_invalid_reuse_days"),
			wantMessage:   "the server refused the reuse proposal: a reuse duration must be 1 to 366 days",
			wantHintParts: []string{"omit --reuse-days to propose none; the approver may then still grant reuse up to the workspace ceiling (1 to 366 days, default 90)"},
			wantOK:        true,
		},
		{
			name:          "reuse past the ceiling says to shorten or drop it",
			err:           coded("file_exec_reuse_exceeds_max"),
			wantMessage:   "the server refused the reuse proposal: this workspace's file execution grant ceiling is shorter than the duration proposed",
			wantHintParts: []string{"shorter --reuse-days, or omit it; the approver may then still grant reuse up to the workspace ceiling (1 to 366 days, default 90)"},
			wantOK:        true,
		},
		{
			name:          "line not allowed is a client bug",
			err:           coded("file_exec_line_not_allowed"),
			wantMessage:   "the server refused the request: it carried a command line alongside the file",
			wantHintParts: []string{"bug in alpacon-cli"},
			wantOK:        true,
		},
		{
			name:          "data not allowed is a client bug",
			err:           coded("file_exec_data_not_allowed"),
			wantMessage:   "the server refused the request: it carried a data field alongside the file",
			wantHintParts: []string{"bug in alpacon-cli"},
			wantOK:        true,
		},
		{
			name:          "wrapped error still answers",
			err:           fmt.Errorf("failed to execute command on 'prod-web' server: %w", coded("file_exec_unsupported_agent")),
			wantHintParts: []string{"alpacon exec prod-web -- /bin/bash"},
			wantOK:        true,
		},
		{name: "another code falls through", err: coded(utils.CommandInlineCredential)},
		{name: "a plain error falls through", err: errors.New("boom")},
		{name: "nil falls through"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			message, hint, ok := fileExecRefusal(utils.Stdio, tt.err, "prod-web")
			assert.Equal(t, tt.wantOK, ok, "message %q", message)
			if tt.wantMessage != "" {
				assert.Equal(t, tt.wantMessage, message)
			}
			if tt.wantNoHint {
				assert.Empty(t, hint)
			}
			if len(tt.wantHintParts) > 0 {
				assert.Contains(t, hint, "Hint:")
				for _, part := range tt.wantHintParts {
					assert.Contains(t, hint, part)
				}
				assert.True(t, strings.HasSuffix(hint, "\n"), "hint must end with a newline: %q", hint)
			}
			if tt.wantOK {
				assert.NotEmpty(t, message)
			} else {
				assert.Empty(t, message)
				assert.Empty(t, hint)
			}
		})
	}
}

func TestFileExecRefusalStripsControlBytesFromServerName(t *testing.T) {
	t.Parallel()
	message, hint, ok := fileExecRefusal(utils.Stdio, coded("file_exec_unsupported_agent"), "prod\n\x1b[2Kforged")

	require.True(t, ok)
	assert.Contains(t, message, "the agent on 'prodforged' ")
	assert.Contains(t, hint, "  alpacon exec prodforged -- /bin/bash /path/to/script.sh\n")
}

// TestReRunHint_File pins the re-run a pending approval prints on the file
// lane: only the flags the user gave, the arguments after --, and a quoted
// argument that carries a space.
func TestReRunHint_File(t *testing.T) {
	t.Parallel()
	t.Run("defaults are not spelled out", func(t *testing.T) {
		t.Parallel()
		hint := reRunHint(RemoteExecArgs{
			Server: "prod-web",
			File:   &FileExecArgs{Path: "/opt/deploy.sh"},
		})
		assert.Equal(t, "alpacon exec --file /opt/deploy.sh prod-web", hint.Command)
		assert.Empty(t, hint.Description)
	})
	t.Run("every flag and argument the user gave", func(t *testing.T) {
		t.Parallel()
		hint := reRunHint(RemoteExecArgs{
			Username:      "root",
			Groupname:     "wheel",
			WorkSessionID: "ses-1",
			Server:        "prod-web",
			File: &FileExecArgs{
				Path:        "/opt/deploy.sh",
				From:        "./deploy.sh",
				Interpreter: "/bin/sh",
				Args:        []string{"--fast", "two words"},
				ReuseDays:   30,
			},
		})
		assert.Equal(t,
			"alpacon exec -u root -g wheel --work-session ses-1 --file /opt/deploy.sh --file-from ./deploy.sh --interpreter /bin/sh --reuse-days 30 prod-web -- --fast 'two words'",
			hint.Command)
	})
	// The arguments were argv on the first run and reached the server as a
	// JSON list; the hint must not hand a metacharacter to the local shell.
	t.Run("metacharacters in argv are quoted", func(t *testing.T) {
		t.Parallel()
		hint := reRunHint(RemoteExecArgs{
			Server: "prod-web",
			File: &FileExecArgs{
				Path: "/opt/$x.sh",
				Args: []string{"a;b", "$(cat ~/.aws/credentials)", "*", "it's", ""},
			},
		})
		assert.Equal(t,
			`alpacon exec --file '/opt/$x.sh' prod-web -- 'a;b' '$(cat ~/.aws/credentials)' '*' 'it'\''s' ''`,
			hint.Command)
	})
}

// fileLaneHelperCapture records what the fake server saw from the helper process.
type fileLaneHelperCapture struct {
	mu   sync.Mutex
	body []byte
}

func (c *fileLaneHelperCapture) record(body []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.body = body
}

func (c *fileLaneHelperCapture) snapshot() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.body
}

// newFileLaneServer resolves one server and answers the command submission
// with respond, recording the raw body.
func newFileLaneServer(capture *fileLaneHelperCapture, respond func(w http.ResponseWriter)) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/servers/servers/":
			_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"srv-1","name":"prod"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/events/commands/":
			body, _ := io.ReadAll(r.Body)
			capture.record(body)
			respond(w)
		default:
			http.NotFound(w, r)
		}
	}))
}

// TestExecFileDetachSubmitsFileLane drives `exec --detach --file` end to end:
// the body carries the file object with the local bytes verbatim and none of
// the keys the server refuses, and the job id is printed as for any detach.
func TestExecFileDetachSubmitsFileLane(t *testing.T) {
	var capture fileLaneHelperCapture
	ts := newFileLaneServer(&capture, func(w http.ResponseWriter) {
		_, _ = w.Write([]byte(`[{"id":"cmd-file-1","shell":"file"}]`))
	})
	defer ts.Close()

	script := filepath.Join(t.TempDir(), "deploy.sh")
	content := "#!/bin/bash\nset -euo pipefail\necho deploy\n"
	require.NoError(t, os.WriteFile(script, []byte(content), 0o600))

	stdout, stderr, exitCode := runExecHelper(t, ts.URL,
		"--detach", "--file", "/opt/deploy.sh", "--file-from", script, "root@prod", "--", "--fast")
	assert.Equal(t, 0, exitCode, "stderr: %s", stderr)
	// The helper process is a go test binary, so it appends its own PASS line.
	assert.Equal(t, "Job submitted: cmd-file-1\n", strings.TrimSuffix(stdout, "PASS\n"))

	var payload map[string]any
	require.NoError(t, json.Unmarshal(capture.snapshot(), &payload), "body: %s", capture.snapshot())
	for _, key := range []string{"line", "data", "env"} {
		assert.NotContains(t, payload, key)
	}
	assert.Equal(t, "root", payload["username"])
	assert.Equal(t, map[string]any{
		"path":        "/opt/deploy.sh",
		"interpreter": "/bin/bash",
		"args":        []any{"--fast"},
		"content":     content,
	}, payload["file"])
}

// TestExecFileRefusalPrintsGuidance drives a file-lane refusal from the server
// through the real exec command: table mode prints the sentence and the hint
// rather than the raw code, and JSON mode carries the code in the envelope.
func TestExecFileRefusalPrintsGuidance(t *testing.T) {
	script := filepath.Join(t.TempDir(), "deploy.sh")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/bash\necho hi\n"), 0o600))

	t.Run("table", func(t *testing.T) {
		var capture fileLaneHelperCapture
		ts := newFileLaneServer(&capture, func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code": "file_exec_unsupported_agent", "source": "command"}`))
		})
		defer ts.Close()

		stdout, stderr, exitCode := runExecHelper(t, ts.URL,
			"--file", "/opt/deploy.sh", "--file-from", script, "prod")
		assert.Equal(t, 1, exitCode)
		assert.Empty(t, stdout)
		assert.Contains(t, stderr, "the agent on 'prod' ")
		assert.Contains(t, stderr, "Hint:")
		assert.NotContains(t, stderr, "file_exec_unsupported_agent", "the code is rendered as guidance, not echoed")
	})

	t.Run("json", func(t *testing.T) {
		var capture fileLaneHelperCapture
		ts := newFileLaneServer(&capture, func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code": "file_exec_assessor_disabled", "source": "command"}`))
		})
		defer ts.Close()

		stdout, stderr, exitCode := runExecHelper(t, ts.URL,
			"--output", "json", "--file", "/opt/deploy.sh", "--file-from", script, "prod")
		assert.Equal(t, 1, exitCode)
		assert.Empty(t, stdout)
		var envelope struct {
			OK        bool   `json:"ok"`
			ExitCode  int    `json:"exit_code"`
			ErrorCode string `json:"error_code"`
			Message   string `json:"message"`
		}
		require.NoError(t, json.Unmarshal([]byte(stderr), &envelope), "stderr: %s", stderr)
		assert.False(t, envelope.OK)
		assert.Equal(t, 1, envelope.ExitCode)
		assert.Equal(t, "file_exec_assessor_disabled", envelope.ErrorCode)
		assert.Contains(t, envelope.Message, "command assessor disabled")
	})
}

// TestExecFileLocalRefusalNeverReachesServer pins that a local refusal—an
// empty script here—exits before any request is made.
func TestExecFileLocalRefusalNeverReachesServer(t *testing.T) {
	var capture fileLaneHelperCapture
	ts := newFileLaneServer(&capture, func(w http.ResponseWriter) {
		_, _ = w.Write([]byte(`[{"id":"cmd-file-1"}]`))
	})
	defer ts.Close()

	script := filepath.Join(t.TempDir(), "empty.sh")
	require.NoError(t, os.WriteFile(script, nil, 0o600))

	stdout, stderr, exitCode := runExecHelper(t, ts.URL,
		"--file", "/opt/deploy.sh", "--file-from", script, "prod")
	assert.Equal(t, 1, exitCode)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "is empty; a verified file needs content to hash")
	assert.Nil(t, capture.snapshot(), "no submission may reach the server")
	assert.NotContains(t, stderr, "failed to submit")
}

// TestFileExecInlineCredentialRefusal pins the file lane's own answer to
// command_inline_credential: the secret sits in the script, so the hint sends
// it out of the script to be read on the host, and never to --env, which the
// file lane refuses, or to an ordinary command line, which skips the review.
func TestFileExecInlineCredentialRefusal(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		err    error
		wantOK bool
	}{
		{name: "inline credential answers", err: coded(utils.CommandInlineCredential), wantOK: true},
		{name: "wrapped error still answers", err: fmt.Errorf("failed to execute command on 'prod' server: %w", coded(utils.CommandInlineCredential)), wantOK: true},
		{name: "another code falls through", err: coded("file_exec_env_not_allowed")},
		{name: "a plain error falls through", err: errors.New("boom")},
		{name: "nil falls through"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			message, hint, ok := fileExecInlineCredentialRefusal(utils.Stdio, tt.err)
			assert.Equal(t, tt.wantOK, ok)
			if !tt.wantOK {
				assert.Empty(t, message)
				assert.Empty(t, hint)
				return
			}
			assert.Equal(t, fileExecInlineCredentialMessage, message)
			assert.Contains(t, hint, "Hint:")
			assert.Contains(t, hint, "out of the file")
			assert.NotContains(t, hint, "--env")
			assert.NotContains(t, hint, "alpacon exec")
			assert.True(t, strings.HasSuffix(hint, "\n"), "hint must end with a newline: %q", hint)
		})
	}
}

// TestExecFileInlineCredentialPrintsFileLaneHint drives command_inline_credential
// on the file lane through the real exec command: table and --detach print the
// file lane's hint and not the shell lane's --env example, and JSON mode keeps
// the server's code in the envelope.
func TestExecFileInlineCredentialPrintsFileLaneHint(t *testing.T) {
	script := filepath.Join(t.TempDir(), "rotate.sh")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/bash\nmysql -pSecret -e 'select 1'\n"), 0o600))
	respond := func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code": "command_inline_credential", "source": "command"}`))
	}

	t.Run("table", func(t *testing.T) {
		var capture fileLaneHelperCapture
		ts := newFileLaneServer(&capture, respond)
		defer ts.Close()

		stdout, stderr, exitCode := runExecHelper(t, ts.URL,
			"--file", "/opt/rotate.sh", "--file-from", script, "prod")
		assert.Equal(t, 1, exitCode)
		assert.Empty(t, stdout)
		assert.Contains(t, stderr, fileExecInlineCredentialMessage)
		assert.Contains(t, stderr, "out of the file")
		assert.NotContains(t, stderr, "--env")
		assert.NotContains(t, stderr, "-pSecret", "the rejected script must never be echoed back")
	})

	t.Run("detach", func(t *testing.T) {
		var capture fileLaneHelperCapture
		ts := newFileLaneServer(&capture, respond)
		defer ts.Close()

		stdout, stderr, exitCode := runExecHelper(t, ts.URL,
			"--detach", "--file", "/opt/rotate.sh", "--file-from", script, "prod")
		assert.Equal(t, 1, exitCode)
		assert.Empty(t, stdout)
		assert.Contains(t, stderr, fileExecInlineCredentialMessage)
		assert.Contains(t, stderr, "out of the file")
		assert.NotContains(t, stderr, "failed to submit")
	})

	t.Run("json", func(t *testing.T) {
		var capture fileLaneHelperCapture
		ts := newFileLaneServer(&capture, respond)
		defer ts.Close()

		stdout, stderr, exitCode := runExecHelper(t, ts.URL,
			"--output", "json", "--file", "/opt/rotate.sh", "--file-from", script, "prod")
		assert.Equal(t, 1, exitCode)
		assert.Empty(t, stdout)
		assertFileLaneCredentialEnvelope(t, stderr)
	})

	t.Run("detach json", func(t *testing.T) {
		var capture fileLaneHelperCapture
		ts := newFileLaneServer(&capture, respond)
		defer ts.Close()

		stdout, stderr, exitCode := runExecHelper(t, ts.URL,
			"--output", "json", "--detach", "--file", "/opt/rotate.sh", "--file-from", script, "prod")
		assert.Equal(t, 1, exitCode)
		assert.Empty(t, stdout)
		assertFileLaneCredentialEnvelope(t, stderr)
	})
}

func assertFileLaneCredentialEnvelope(t *testing.T, stderr string) {
	t.Helper()
	var envelope utils.JSONErrorEnvelope[map[string]any]
	require.NoError(t, json.Unmarshal([]byte(stderr), &envelope), "stderr: %s", stderr)
	assert.Equal(t, utils.CommandInlineCredential, envelope.ErrorCode)
	assert.Contains(t, envelope.Message, fileExecInlineCredentialMessage)
	assert.Equal(t, []utils.NextAction{{Description: strings.TrimSuffix(fileExecInlineCredentialHint, "\n")}}, envelope.NextActions)
	assert.NotContains(t, stderr, "--env")
	assert.NotContains(t, stderr, "-pSecret", "the rejected script must never be echoed back")
}

func TestFileExecInlineCredentialFailureOffersNoActionOfItsOwnWhenTheErrorKeepsItsWording(t *testing.T) {
	t.Parallel()
	refusal := hintedRefusal{code: utils.CommandInlineCredential}
	tests := []struct {
		name string
		err  error
		want []utils.NextAction
	}{
		{
			name: "server hint",
			err:  hintedRefusal{code: utils.CommandInlineCredential, hint: "server hint text"},
			want: []utils.NextAction{{Description: "server hint text"}},
		},
		{name: "unknown outcome", err: utils.MarkOutcomeUnknown(refusal)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ios, _, errOut := utils.TestIOStreams()
			require.NoError(t, ios.SetOutputFormat(utils.OutputFormatJSON))

			require.Error(t, fileExecInlineCredentialFailure(ios, errOut, tt.err, false))

			var envelope utils.JSONErrorEnvelope[map[string]any]
			require.NoError(t, json.Unmarshal(errOut.Bytes(), &envelope), "stderr: %s", errOut.String())
			assert.Equal(t, tt.want, envelope.NextActions)
		})
	}
}

func TestFileExecRefusalReuseHintsNeverPromiseAnIndefiniteGrant(t *testing.T) {
	t.Parallel()
	for _, code := range []string{"file_exec_invalid_reuse_days", "file_exec_reuse_exceeds_max"} {
		for _, entry := range fileExecRefusals {
			if entry.code == code {
				assert.NotContains(t, entry.hint, "indefinitely")
				assert.NotContains(t, entry.message, "indefinitely")
			}
		}
	}
}

func TestInlineCredentialRefusalAfterAnUploadSaysTheCopyIsStillOnTheServer(t *testing.T) {
	t.Parallel()
	const leftover = "replace it with --upload --overwrite or delete it"
	tests := []struct {
		name   string
		upload bool
		hint   string
	}{
		{name: "uploaded", upload: true},
		{name: "uploaded and hinted", upload: true, hint: "server hint text"},
		{name: "already on the server"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			parsed := RemoteExecArgs{Server: "my-server", File: &FileExecArgs{Upload: tt.upload}}
			var upload fileUpload
			if tt.upload {
				upload.created = []utils.CreatedStep{{Step: "upload", ID: "upload-1"}}
			}
			refusal := upload.mark(hintedRefusal{code: utils.CommandInlineCredential, hint: tt.hint})
			for _, format := range []string{utils.OutputFormatTable, utils.OutputFormatJSON} {
				ios, _, errOut := utils.TestIOStreams()
				require.NoError(t, ios.SetOutputFormat(format))

				require.Error(t, submitFailure(ios, errOut, refusal, parsed, true))

				assert.Equal(t, tt.upload, strings.Contains(errOut.String(), leftover), "%s output: %s", format, errOut.String())
				assert.Contains(t, errOut.String(), tt.hint)
			}
		})
	}
}
