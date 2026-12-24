package utils

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	_, stderr := testutil.CaptureOutput(t, fn)
	return stderr
}

// pinColor fixes the color switch for one test, whatever stderr happens to be.
func pinColor(t *testing.T, enabled bool) {
	t.Helper()
	original := Stdio.ColorEnabled
	Stdio.ColorEnabled = enabled
	t.Cleanup(func() { Stdio.ColorEnabled = original })
}

func TestDebugEnabled(t *testing.T) {
	tests := []struct {
		name  string
		set   bool
		value string
		want  bool
	}{
		{name: "unset", set: false},
		{name: "empty", set: true, value: ""},
		{name: "zero", set: true, value: "0"},
		{name: "false", set: true, value: "false"},
		{name: "FALSE", set: true, value: "FALSE"},
		{name: "one", set: true, value: "1", want: true},
		{name: "true", set: true, value: "true", want: true},
		{name: "anything else", set: true, value: "verbose", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.set {
				t.Setenv(DebugEnvVar, tt.value)
			} else {
				// Unset for real: an absent variable takes a different os.LookupEnv branch than an
				// empty one, and t.Setenv only registers the restore.
				t.Setenv(DebugEnvVar, "")
				require.NoError(t, os.Unsetenv(DebugEnvVar))
			}
			assert.Equal(t, tt.want, DebugEnabled())
		})
	}
}

func TestCliDebug(t *testing.T) {
	t.Run("writes to stderr when the switch is on", func(t *testing.T) {
		t.Setenv(DebugEnvVar, "1")
		stderr := captureStderr(t, func() { CliDebug("fell back to %s", "the fingerprint") })
		assert.Contains(t, stderr, "Debug: fell back to the fingerprint\n")
	})

	t.Run("stays silent when the switch is off", func(t *testing.T) {
		t.Setenv(DebugEnvVar, "0")
		stderr := captureStderr(t, func() { CliDebug("fell back to %s", "the fingerprint") })
		assert.Empty(t, stderr)
	})
}

// The server's error detail reaches these helpers through %s.
func TestCliHelpers_SanitizeServerControlledText(t *testing.T) {
	t.Setenv(DebugEnvVar, "1")
	// Red("Error") and its siblings carry an escape of their own, so the ANSI
	// case would fail whenever the test binary's stderr is a terminal.
	pinColor(t, false)
	emitters := []struct {
		name string
		emit func(string, ...any)
	}{
		{name: "CliError", emit: CliError},
		{name: "CliWarning", emit: CliWarning},
		{name: "CliInfo", emit: CliInfo},
		{name: "CliSuccess", emit: CliSuccess},
		{name: "CliDebug", emit: CliDebug},
	}
	tests := []struct {
		name    string
		detail  string
		notWant string
	}{
		{name: "ANSI escape", detail: "denied\x1b[2Kapproved", notWant: "\x1b"},
		{name: "bidi override", detail: "denied\u202eapproved", notWant: "\u202e"},
		{name: "carriage return", detail: "denied\rapproved", notWant: "\r"},
		{name: "8-bit CSI", detail: "denied\u009b2Kapproved", notWant: "\u009b"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, emitter := range emitters {
				t.Run(emitter.name, func(t *testing.T) {
					stderr := captureStderr(t, func() { emitter.emit("%s", tt.detail) })
					assert.NotContains(t, stderr, tt.notWant)
					assert.Contains(t, stderr, "denied")
					assert.Contains(t, stderr, "approved")
				})
			}
		})
	}
}

// Sanitizing the rendered message cannot tell a caller's newline from the
// server's, so the detail keeps the power to open a line of its own.
func TestCliHelpers_KeepServerNewlines(t *testing.T) {
	stderr := captureStderr(t, func() {
		CliError("%s", "denied\nSuccess: approved")
	})

	assert.Contains(t, stderr, "denied\nSuccess: approved\n")
}

func TestCliHelpers_KeepCallerNewlines(t *testing.T) {
	stderr := captureStderr(t, func() {
		CliWarning("first line\nsecond line: %s", "value")
	})

	assert.Contains(t, stderr, "first line\nsecond line: value\n")
}

// The choke point strips its arguments too, so a pre-colored value comes out plain; cmd/server
// colors a registration key after sanitizing it to keep the highlight.
func TestCliMessage_StripsColorFromArguments(t *testing.T) {
	pinColor(t, true)

	assert.Equal(t, "Save this key: secret", cliMessage("Save this key: %s", Green("secret")))
}

func TestCliMessage_KeepsTabsButStripsControlCharacters(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		format string
		input  string
		want   string
	}{
		{name: "tab in the format", format: "Did you mean this?\n\t%s\n", input: "switch", want: "Did you mean this?\n\tswitch\n"},
		{name: "tab in an argument", format: "%s", input: "a\tb", want: "a\tb"},
		{name: "double", format: "%s", input: "a\t\tb", want: "a\t\tb"},
		{name: "leading", format: "%s", input: "\tlead", want: "\tlead"},
		{name: "trailing", format: "%s", input: "trail\t", want: "trail\t"},
		{name: "only a tab", format: "%s", input: "\t", want: "\t"},
		{name: "bare escape", format: "%s", input: "a\x1b\tb", want: "a\tb"},
		{name: "bell", format: "%s", input: "\a\t\a", want: "\t"},
		{name: "color between tabs", format: "%s", input: "\t\x1b[31m\t", want: "\t\t"},
		{name: "crlf", format: "%s", input: "a\r\n\tb", want: "a\n\tb"},
		{name: "title sequence holding a tab", format: "%s", input: "\x1b]0;title\tmore\x07tail", want: "tail"},
		{name: "link sequence holding a tab", format: "%s", input: "\x1b]8;;http://evil\tx\x1b\\link", want: "link"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := cliMessage(tt.format, tt.input)

			assert.Equal(t, tt.want, got)
		})
	}
}

// The break is gated on a running spinner, not a terminal, and is a newline rather than an erase
// escape, which would take streamed stdout with it.
func TestCliWarning_BreaksTheLineOnlyWhileASpinnerRuns(t *testing.T) {
	t.Run("nothing is animating stderr", func(t *testing.T) {
		stderr := captureStderr(t, func() { CliWarning("output may be incomplete") })

		assert.False(t, strings.HasPrefix(stderr, "\n"), "nothing to step off, so no break: %q", stderr)
	})

	t.Run("a spinner is animating stderr", func(t *testing.T) {
		activeSpinners.Add(1)
		t.Cleanup(func() { activeSpinners.Add(-1) })

		stderr := captureStderr(t, func() { CliWarning("output may be incomplete") })

		assert.True(t, strings.HasPrefix(stderr, "\n"), "the break must lead the write: %q", stderr)
		assert.NotContains(t, stderr, "\033[K")
	})
}

// CliDebug shares the break because the refresh-token degrade logs from inside
// the "Refreshing access token..." spinner, and a debug line is what tells that
// degrade apart from the path it replaced—unreadable if it lands mid-frame.
func TestCliDebug_BreaksTheLineOnlyWhileASpinnerRuns(t *testing.T) {
	t.Setenv(DebugEnvVar, "1")

	t.Run("nothing is animating stderr", func(t *testing.T) {
		stderr := captureStderr(t, func() { CliDebug("fell back to the device scope") })

		assert.False(t, strings.HasPrefix(stderr, "\n"), "nothing to step off, so no break: %q", stderr)
	})

	t.Run("a spinner is animating stderr", func(t *testing.T) {
		activeSpinners.Add(1)
		t.Cleanup(func() { activeSpinners.Add(-1) })

		stderr := captureStderr(t, func() { CliDebug("fell back to the device scope") })

		assert.True(t, strings.HasPrefix(stderr, "\n"), "the break must lead the write: %q", stderr)
	})
}

// Serial: arms the process-wide spinner count.
func TestHint_BreaksTheLineOnlyWhileASpinnerRuns(t *testing.T) {
	ios, out, stderr := TestIOStreams()
	ios.Hint("Run it first.")
	activeSpinners.Add(1)
	t.Cleanup(func() { activeSpinners.Add(-1) })
	ios.Hint("Run it again.")

	assert.Equal(t, "Hint: Run it first.\n\nHint: Run it again.\n", stderr.String())
	assert.Empty(t, out.String())
}

func TestWarnTerminalTextAltered(t *testing.T) {
	pinColor(t, false)

	var buf bytes.Buffer
	WarnTerminalTextAltered(&buf, "  ")

	got := buf.String()
	assert.Equal(t, "  Warning: control characters from the server were removed from the text below.\n", got)
}

func TestWarnTerminalTextAltered_ColorsTheLabel(t *testing.T) {
	pinColor(t, true)

	var buf bytes.Buffer
	WarnTerminalTextAltered(&buf, "")

	assert.Contains(t, buf.String(), Yellow("Warning"))
}
