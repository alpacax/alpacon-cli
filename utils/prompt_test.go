package utils

import (
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPromptForBoolReadsAnswer(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		input string
		want  bool
	}{
		{name: "y", input: "y\n", want: true},
		{name: "yes uppercase", input: "YES\n", want: true},
		{name: "n", input: "n\n", want: false},
		{name: "no with spaces", input: "  no  \n", want: false},
		{name: "invalid then yes", input: "maybe\ny\n", want: true},
		{name: "partial final line yes", input: "yes", want: true},
		{name: "partial final line no", input: "n", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			reader := strings.NewReader(tt.input)

			got := promptForBool(reader, "Proceed?")

			assert.Equal(t, tt.want, got)
		})
	}
}

func TestPromptForBoolDeclinesWhenInputEnds(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		reader io.Reader
	}{
		{name: "empty stdin", reader: strings.NewReader("")},
		{name: "invalid then EOF", reader: strings.NewReader("maybe\n")},
		{name: "invalid partial final line", reader: strings.NewReader("maybe")},
		{name: "read error", reader: iotest.ErrReader(errors.New("stdin closed"))},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			done := make(chan bool, 1)

			go func() { done <- promptForBool(tt.reader, "Proceed?") }()

			select {
			case got := <-done:
				assert.False(t, got)
			case <-time.After(5 * time.Second):
				t.Fatal("promptForBool kept looping after its input ended")
			}
		})
	}
}

func TestPromptForInputReadsLine(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		input string
		want  string
	}{
		{name: "line", input: "my-server\n", want: "my-server"},
		{name: "surrounding spaces", input: "  my-server  \n", want: "my-server"},
		{name: "empty line", input: "\n", want: ""},
		{name: "partial final line", input: "my-server", want: "my-server"},
		{name: "partial final line with spaces", input: "  my-server  ", want: "my-server"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			reader := strings.NewReader(tt.input)

			got, err := promptForInput(reader, "Name: ")

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestPromptForInputFailsWhenInputEnds(t *testing.T) {
	t.Parallel()

	readErr := errors.New("stdin closed")
	tests := []struct {
		name    string
		reader  io.Reader
		wantErr error
	}{
		{name: "empty stdin", reader: strings.NewReader(""), wantErr: io.EOF},
		{name: "spaces then EOF", reader: strings.NewReader("   "), wantErr: io.EOF},
		{name: "read error", reader: iotest.ErrReader(readErr), wantErr: readErr},
		{name: "partial line then read error", reader: io.MultiReader(strings.NewReader("my-ser"), iotest.ErrReader(readErr)), wantErr: readErr},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := promptForInput(tt.reader, "Name: ")

			require.ErrorIs(t, err, tt.wantErr)
			assert.Empty(t, got)
		})
	}
}

func TestReadRequiredInput_AsksAgainUntilALineIsGiven(t *testing.T) {
	t.Parallel()
	reader := iotest.OneByteReader(strings.NewReader("\n  \nmy-server\n")) // a terminal hands over a line at a time

	got, err := readRequiredInput(reader, "Name: ")

	require.NoError(t, err)
	assert.Equal(t, "my-server", got)
}

func TestReadRequiredInput_ReturnsTheNoInputFailure(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		input string
	}{
		{name: "empty stdin", input: ""},
		{name: "empty lines then EOF", input: "\n\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := readRequiredInput(strings.NewReader(tt.input), "Name: ")

			exitErr, ok := errors.AsType[*ExitError](err)
			require.True(t, ok, "want an ExitError, got %v", err)
			assert.Equal(t, ExitCodeGeneralError, exitErr.Code)
			assert.Equal(t, "No input received.", exitErr.Error())
			assert.True(t, exitErr.footer, "the failure keeps its report-an-issue footer")
			assert.Empty(t, got)
		})
	}
}

func TestConfirm_ProceedsOnlyOnAYes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		input string
		want  bool
	}{
		{name: "yes", input: "y\n", want: true},
		{name: "no", input: "n\n", want: false},
		{name: "input ends", input: "", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := confirm(true, strings.NewReader(tt.input), "Delete %s?", "my-group")

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// Serial: it swaps os.Stderr to read the notice.
func TestConfirm_PrintsThePromptAndCancelNoticeOnStderr(t *testing.T) {
	var proceed bool
	var err error

	stdout, stderr := testutil.CaptureOutput(t, func() {
		proceed, err = confirm(true, strings.NewReader("n\n"), "Delete %s?", "my-group")
	})

	require.NoError(t, err)
	assert.False(t, proceed)
	assert.NotContains(t, stdout, "Operation cancelled.")
	assert.Contains(t, stderr, "Delete my-group?")
	assert.Contains(t, stderr, "Info: Operation cancelled.\n")
}

func TestConfirm_RefusesWithoutATerminal(t *testing.T) {
	t.Parallel()

	got, err := confirm(false, strings.NewReader("y\n"), "Delete %s?", "my-group")

	exitErr, ok := errors.AsType[*ExitError](err)
	require.True(t, ok, "want an ExitError, got %v", err)
	assert.Equal(t, ExitCodeUsageError, exitErr.Code)
	assert.Equal(t, ErrorCodeConfirmationRequired, exitErr.errorCode)
	assert.False(t, exitErr.footer, "a usage failure carries no report-an-issue footer")
	assert.False(t, got)
}

// A confirmation names what the answer acts on; a server's value carrying an
// escape sequence, a carriage return or a bidi override must not repaint it.
func TestConfirmPrompt_RemovesControlCharacters(t *testing.T) {
	t.Parallel()
	prompt := confirmPrompt("Revoke the role from %s?", "alice@example.com\x1b[2K\rbob@example.com\u202e")

	assert.NotContains(t, prompt, "\x1b")
	assert.NotContains(t, prompt, "\r")
	assert.NotContains(t, prompt, "\u202e")
	assert.Contains(t, prompt, "alice@example.com")
}

// Serial: it swaps os.Stdin. A pipe hands over every queued line in one read, unlike a terminal.
func TestPromptsOnPipedStdinEachGetTheirOwnLine(t *testing.T) {
	tests := []struct {
		name, input string
		prompts     []func() (any, error)
		want        []any
	}{
		{name: "two inputs", input: "ops\nOps Team\n", prompts: []func() (any, error){
			func() (any, error) { return ReadInput("Name: ") },
			func() (any, error) { return ReadRequiredInput("Display name: ") },
		}, want: []any{"ops", "Ops Team"}},
		{name: "input then confirmation", input: "ops\ny\n", prompts: []func() (any, error){
			func() (any, error) { return ReadInput("Name: ") },
			func() (any, error) { return PromptForBool("Proceed?"), nil },
		}, want: []any{"ops", true}},
		{name: "default then integer", input: "ops\n0\n", prompts: []func() (any, error){
			func() (any, error) { return ReadInputWithDefault("Name: ", "saved") },
			func() (any, error) { return ReadIntInput("Count: ", 7) },
		}, want: []any{"ops", 0}},
		{name: "required input asks again", input: "\nops\n", prompts: []func() (any, error){
			func() (any, error) { return ReadRequiredInput("Name: ") },
		}, want: []any{"ops"}},
		{name: "required integer asks again", input: "bad\n3\n", prompts: []func() (any, error){
			func() (any, error) { return ReadRequiredIntInput("Count: ") },
		}, want: []any{3}},
		{name: "username then password", input: "alice\ns3cret\n", prompts: []func() (any, error){
			func() (any, error) { return ReadRequiredInput("Username: ") },
			func() (any, error) { return PromptForPassword("Password: ") },
		}, want: []any{"alice", "s3cret"}},
		{name: "password without a final newline", input: "s3cret", prompts: []func() (any, error){
			func() (any, error) { return PromptForPassword("Password: ") },
		}, want: []any{"s3cret"}},
		{name: "password on empty input", input: "", prompts: []func() (any, error){
			func() (any, error) { return PromptForPassword("Password: ") },
		}, want: []any{""}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, w, err := os.Pipe()
			require.NoError(t, err)
			_, err = w.WriteString(tt.input)
			require.NoError(t, err)
			require.NoError(t, w.Close())
			saved := os.Stdin
			os.Stdin = r
			t.Cleanup(func() { os.Stdin = saved; _ = r.Close() })

			var got []any
			for _, prompt := range tt.prompts {
				answer, err := prompt()
				require.NoError(t, err)
				got = append(got, answer)
			}

			assert.Equal(t, tt.want, got)
		})
	}
}

func TestReadRawPasswordReturnsTypedLine(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		input string
		want  string
		echo  string
	}{
		{name: "enter", input: "pw\r", want: "pw", echo: "**\r\n"},
		{name: "newline", input: "pw\n", want: "pw", echo: "**\r\n"},
		{name: "backspace", input: "pwx\x7f\r", want: "pw", echo: "***\b \b\r\n"},
		{name: "control byte ignored", input: "p\x01w\r", want: "pw", echo: "**\r\n"},
		{name: "input ends", input: "pw", want: "pw", echo: "**\n"},
		{name: "backspace on empty", input: "\x7fpw\r", want: "pw", echo: "**\r\n"},
		{name: "ctrl h", input: "pwx\b\r", want: "pw", echo: "***\b \b\r\n"},
		{name: "surrounding spaces", input: " pw \r", want: "pw", echo: "****\r\n"},
		{name: "enter only", input: "\r", want: "", echo: "\r\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var echo strings.Builder

			got, err := readRawPasswordWithOutput(strings.NewReader(tt.input), &echo, false)

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.echo, echo.String())
		})
	}
}

// Ctrl+C hands the caller a silent exit-1 failure instead of ending the
// process, so its deferred cleanup still runs.
func TestReadRawPasswordCtrlCReturnsSilentExit(t *testing.T) {
	t.Parallel()
	var echo strings.Builder

	got, err := readRawPasswordWithOutput(strings.NewReader("pw\x03ignored\r"), &echo, false)

	exitErr, ok := errors.AsType[*ExitError](err)
	require.True(t, ok, "want an ExitError, got %v", err)
	assert.Equal(t, ExitCodeGeneralError, exitErr.Code)
	assert.Empty(t, got)
	assert.Equal(t, "**\r\n", echo.String())
	var printed strings.Builder
	FprintExitError(&printed, exitErr)
	assert.Empty(t, printed.String(), "Ctrl+C prints nothing past the line break")
}

func TestPasswordCancellationUnderJSON(t *testing.T) {
	t.Parallel()
	ios, stdout, stderr := TestIOStreams()
	require.NoError(t, ios.SetOutputFormat(OutputFormatJSON))
	var echo bytes.Buffer

	password, err := readRawPasswordWithOutput(strings.NewReader("pw\x03ignored\r"), &echo, true)

	require.Error(t, err)
	var exitErr *ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Empty(t, password)
	assert.Equal(t, "**\r\n", echo.String())
	assert.Equal(t, ExitCodeGeneralError, exitErr.Code)
	ios.PrintExitError(exitErr)
	assert.Empty(t, stdout.String())
	assert.JSONEq(t, `{"ok":false,"exit_code":1,"error_code":"cli_error","message":"password entry cancelled","context":{"operation":""}}`, stderr.String())
	assert.True(t, strings.HasSuffix(stderr.String(), "\n"), "stderr: %q", stderr.String())
	assert.Equal(t, 1, strings.Count(stderr.String(), "\n"))
}

func TestAgentConfirmationRequiresYesEvenOnATerminal(t *testing.T) {
	original := *Stdio
	originalFormat := OutputFormat
	t.Cleanup(func() {
		*Stdio = original
		OutputFormat = originalFormat
	})
	Stdio.SetOutputDefaults("json", true)
	require.NoError(t, Stdio.ResolveOutput("", false))

	answer := strings.NewReader("yes\n")
	confirmed, err := confirm(true, answer, "Delete the resource?")

	require.Error(t, err)
	var exit *ExitError
	require.ErrorAs(t, err, &exit)
	assert.Equal(t, ExitCodeUsageError, exit.Code)
	assert.Contains(t, err.Error(), "--yes")
	assert.False(t, confirmed)
	assert.Equal(t, len("yes\n"), answer.Len())
}

func TestHumanJSONAndAgentTableCanConfirm(t *testing.T) {
	original, format := *Stdio, OutputFormat
	t.Cleanup(func() { *Stdio, OutputFormat = original, format })
	for _, tc := range []struct {
		name, flag string
		agent      bool
	}{
		{"human environment JSON", "", false},
		{"agent explicit table", "table", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			Stdio.SetOutputDefaults("json", tc.agent)
			require.NoError(t, Stdio.ResolveOutput(tc.flag, tc.flag != ""))
			answer := strings.NewReader("yes\n")
			confirmed, err := confirm(true, answer, "Delete the resource?")
			require.NoError(t, err)
			assert.True(t, confirmed, "answer was yes")
			assert.Zero(t, answer.Len())
		})
	}
}
