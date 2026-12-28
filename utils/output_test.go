package utils

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	osexec "os/exec"
	"strings"
	"testing"

	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type outputTestItem struct {
	Name string `table:"Name" json:"name"`
	ID   int    `table:"ID"   json:"id"`
}

func withFormat(format string, fn func()) {
	old := OutputFormat
	defer func() { OutputFormat = old }()
	OutputFormat = format
	fn()
}

func TestPrintTable_JSONOutput(t *testing.T) {
	items := []outputTestItem{
		{Name: "alpha", ID: 1},
		{Name: "beta", ID: 2},
	}
	var got string
	withFormat("json", func() {
		got = testutil.CaptureStdout(t, func() { assert.NoError(t, PrintTable(items)) })
	})
	assert.JSONEq(t, `[{"name":"alpha","id":1},{"name":"beta","id":2}]`, strings.TrimSpace(got))
	assert.Contains(t, got, "\n  ")
}

func TestPrintTable_JSONOutput_EmptySlice(t *testing.T) {
	items := []outputTestItem{}
	var got string
	withFormat("json", func() {
		got = testutil.CaptureStdout(t, func() { assert.NoError(t, PrintTable(items)) })
	})
	assert.Equal(t, "[]\n", got)
}

func TestPrintTable_JSONOutput_NilSlice(t *testing.T) {
	var items []outputTestItem
	var got string
	withFormat("json", func() {
		got = testutil.CaptureStdout(t, func() { assert.NoError(t, PrintTable(items)) })
	})
	assert.Equal(t, "[]\n", got)
}

func TestPrintTable_JSONOutput_KeepsControlSequencesEscaped(t *testing.T) {
	// Escaped, not stripped: no control byte reaches the terminal and a decoder
	// still reads back what the API sent.
	tests := []struct {
		name    string
		payload string
		escape  string
	}{
		{"7-bit CSI", "a\x1b[2Kb", `\u001b`},
		{"8-bit CSI", "a\u009b2Kb", `\u009b`},
		{"DEL", "a\x7fb", `\u007f`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			items := []outputTestItem{{Name: tt.payload, ID: 1}}
			var got string
			withFormat("json", func() {
				got = testutil.CaptureStdout(t, func() { assert.NoError(t, PrintTable(items)) })
			})
			assert.Contains(t, got, tt.escape)
			assert.NotContains(t, got, "\x1b")
			assert.NotContains(t, got, "\u009b")
			assert.NotContains(t, got, "\x7f")

			var decoded []outputTestItem
			require.NoError(t, json.Unmarshal([]byte(got), &decoded))
			assert.Equal(t, items, decoded)
		})
	}
}

func TestPrintTable_TableOutput(t *testing.T) {
	items := []outputTestItem{{Name: "alpha", ID: 1}}
	var got string
	withFormat("table", func() {
		got = testutil.CaptureStdout(t, func() { assert.NoError(t, PrintTable(items)) })
	})
	assert.Contains(t, got, "NAME")
	assert.Contains(t, got, "ID")
	assert.Contains(t, got, "alpha")
	assert.Contains(t, got, "1")
}

func TestPrintTable_HiddenTableFieldRemainsInJSON(t *testing.T) {
	type item struct {
		Name  string `json:"name" table:"Name"`
		Grant string `json:"grant" table:"-"`
	}
	items := []item{{Name: "alpha", Grant: "grant-1"}}
	var table string
	withFormat("table", func() {
		table = testutil.CaptureStdout(t, func() { assert.NoError(t, PrintTable(items)) })
	})
	assert.Contains(t, table, "alpha")
	assert.NotContains(t, table, "GRANT")
	assert.NotContains(t, table, "grant-1")
	var body string
	withFormat("json", func() {
		body = testutil.CaptureStdout(t, func() { assert.NoError(t, PrintTable(items)) })
	})
	assert.JSONEq(t, `[{"name":"alpha","grant":"grant-1"}]`, body)
}

func TestPrintTable_TableOutput_StripsControlSequences(t *testing.T) {
	// Each payload hides the second command behind a control sequence.
	// cell pins the join: the separator drops, it does not become a space.
	tests := []struct {
		name    string
		payload string
		cell    string
	}{
		{"7-bit CSI and CR", "reboot db-01\x1b[2K\rrm -rf /var/lib/postgresql", "reboot db-01rm -rf /var/lib/postgresql"},
		{"8-bit CSI", "reboot db-01\u009b2Krm -rf /var/lib/postgresql", "reboot db-012Krm -rf /var/lib/postgresql"}, // ansiEscapeRE matches ESC only; rests on StripControlChars
		{"bare LF", "reboot db-01\nrm -rf /var/lib/postgresql", "reboot db-01rm -rf /var/lib/postgresql"},
		{"DEL", "reboot db-01\x7frm -rf /var/lib/postgresql", "reboot db-01rm -rf /var/lib/postgresql"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got string
			withFormat("table", func() {
				got = testutil.CaptureStdout(t, func() { assert.NoError(t, PrintTable([]outputTestItem{{Name: tt.payload, ID: 1}})) })
			})
			assert.NotContains(t, got, "\x1b")
			assert.NotContains(t, got, "\r")
			assert.NotContains(t, got, "\u009b")
			assert.NotContains(t, got, "\x7f")
			assert.Contains(t, got, tt.cell)
			lines := strings.Split(strings.TrimSpace(got), "\n")
			assert.Len(t, lines, 2, "header plus a single row")
		})
	}
}

type unmarshalableItem struct {
	Name string    `json:"name"`
	Done chan bool `json:"done"`
}

// Serial: OutputFormat and os.Stdout are process-wide.
func TestPrintTable_ReturnsTheFailureInsteadOfExiting(t *testing.T) {
	tests := []struct {
		name    string
		format  string
		rows    any
		wantMsg string
	}{
		{name: "not a slice in table mode", format: OutputFormatTable, rows: outputTestItem{Name: "alpha"}, wantMsg: "Expected a list of rows."},
		{name: "not a slice in json mode", format: OutputFormatJSON, rows: map[string]int{"alpha": 1}, wantMsg: "Expected a list of rows."},
		{name: "rows json cannot encode", format: OutputFormatJSON, rows: []unmarshalableItem{{Name: "alpha"}}, wantMsg: "Failed to marshal data to JSON: json: unsupported type: chan bool"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var err error
			var stdout string
			withFormat(tt.format, func() {
				stdout = testutil.CaptureStdout(t, func() { err = PrintTable(tt.rows) })
			})

			exitErr, ok := errors.AsType[*ExitError](err)
			require.True(t, ok, "want an ExitError, got %v", err)
			assert.Equal(t, ExitCodeGeneralError, exitErr.Code)
			assert.Equal(t, tt.wantMsg, exitErr.Error())
			assert.Empty(t, stdout)
		})
	}
}

// Serial: OutputFormat and os.Stdout are process-wide.
func TestPartialTableExitError_ReturnsTheTableFailureOverTheSilentExit(t *testing.T) {
	var err error
	withFormat(OutputFormatJSON, func() {
		testutil.CaptureOutput(t, func() {
			err = PartialTableExitError([]unmarshalableItem{{Name: "alpha"}}, "Showing only %d entries.", 1)
		})
	})

	exitErr, ok := errors.AsType[*ExitError](err)
	require.True(t, ok, "want an ExitError, got %v", err)
	assert.Equal(t, ExitCodeGeneralError, exitErr.Code)
	assert.Equal(t, "Failed to marshal data to JSON: json: unsupported type: chan bool", exitErr.Error())
}

func TestPrintTable_TableOutput_StripsFormatChars(t *testing.T) {
	// Every table command reaches the terminal through here, and a bidi override
	// rewrites the cell without carrying a control byte for the other passes to find.
	var got string
	withFormat("table", func() {
		got = testutil.CaptureStdout(t, func() {
			assert.NoError(t, PrintTable([]outputTestItem{{Name: "denied\u202e\u2066 approved", ID: 1}}))
		})
	})
	assert.NotContains(t, got, "\u202e")
	assert.NotContains(t, got, "\u2066")
	assert.Contains(t, got, "denied approved")
}

func TestPrintJSON_JSONOutput(t *testing.T) {
	compact := []byte(`{"name":"alpha","id":1}`)
	var got string
	withFormat("json", func() {
		got = testutil.CaptureStdout(t, func() { require.NoError(t, PrintJSON(compact)) })
	})
	assert.JSONEq(t, `{"name":"alpha","id":1}`, got)
	assert.Contains(t, got, "\n  \"name\": \"alpha\"")
	assert.Contains(t, got, "\n  \"id\": 1")
}

func TestPrintJSON_JSONOutput_EscapesRawControlBytes(t *testing.T) {
	// A server may send these unescaped: JSON only requires escaping below U+0020.
	body := []byte("{\"name\":\"a\u009b2K\x7fb\"}")
	var got string
	withFormat("json", func() {
		got = testutil.CaptureStdout(t, func() { require.NoError(t, PrintJSON(body)) })
	})
	assert.Contains(t, got, `\u009b`)
	assert.Contains(t, got, `\u007f`)
	assert.NotContains(t, got, "\u009b")
	assert.NotContains(t, got, "\x7f")

	var decoded map[string]string
	require.NoError(t, json.Unmarshal([]byte(got), &decoded))
	assert.Equal(t, "a\u009b2K\x7fb", decoded["name"])
}

func TestPrintJSON_JSONOutput_EscapesBareC1Byte(t *testing.T) {
	// json.Indent does not validate UTF-8, so a body may carry C1 as a bare byte.
	// Multibyte runes must survive it: their continuation bytes sit in the same range.
	tests := []struct {
		name string
		body string
		want string
	}{
		{"bare C1", "{\"name\":\"a\x9b2Kb\"}", "a\u009b2Kb"},
		{"multibyte rune", `{"name":"가나"}`, "가나"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got string
			withFormat("json", func() {
				got = testutil.CaptureStdout(t, func() { require.NoError(t, PrintJSON([]byte(tt.body))) })
			})
			assert.NotContains(t, got, "\x9b")

			var decoded map[string]string
			require.NoError(t, json.Unmarshal([]byte(got), &decoded))
			assert.Equal(t, tt.want, decoded["name"])
		})
	}
}

func TestPrintJSON_JSONOutput_EscapesFormatChars(t *testing.T) {
	// Escaped, not stripped: the terminal never receives a rune that reorders the
	// line, and a decoder still reads back the value the API sent.
	tests := []struct {
		name   string
		raw    string
		escape string
	}{
		{"bidi override", "denied\u202e\u2066 approved", `\u202e`},
		{"past the BMP", "a\U000E0001b", `\udb40\udc01`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, err := json.Marshal(map[string]string{"name": tt.raw})
			require.NoError(t, err)

			var got string
			withFormat("json", func() {
				got = testutil.CaptureStdout(t, func() { require.NoError(t, PrintJSON(body)) })
			})
			assert.Contains(t, got, tt.escape)
			assert.NotContains(t, got, tt.raw)

			var decoded map[string]string
			require.NoError(t, json.Unmarshal([]byte(got), &decoded))
			assert.Equal(t, tt.raw, decoded["name"])
		})
	}
}

func TestEscapeJSONControls(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"plain ASCII", `{"name":"alpha"}`, `{"name":"alpha"}`},
		{"Korean text", `{"name":"서버"}`, `{"name":"서버"}`},
		{"only a control", "\x7f", `\u007f`},
		{"control at each end", "\u009babc\x7f", `\u009babc\u007f`},
		{"text between controls", "a\u202e서버\x9bb", `a\u202e서버\u009bb`},
		{"adjacent controls", "a\x7f\u200bb", `a\u007f\u200bb`},
		{"past the BMP", "a\U000E0001b", `a\udb40\udc01b`},
		{"bare byte with the value of a Cf rune", "a\xadb", "a\xadb"}, // malformed UTF-8, not U+00AD
		{"soft hyphen", "a\u00adb", `a\u00adb`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, string(escapeJSONControls([]byte(tt.input))))
		})
	}
}

func TestEscapeJSONControlsDoesNotAllocateWithoutControls(t *testing.T) { // AllocsPerRun refuses a parallel test
	body := []byte(strings.Repeat(`{"name":"서버 alpha"}`, 100))

	allocs := testing.AllocsPerRun(10, func() { _ = escapeJSONControls(body) })

	assert.Zero(t, allocs)
}

func TestPrintJSON_TableOutput(t *testing.T) {
	compact := []byte(`{"name":"alpha","id":1}`)
	var got string
	withFormat("table", func() {
		got = testutil.CaptureStdout(t, func() { require.NoError(t, PrintJSON(compact)) })
	})
	assert.Contains(t, got, "\"name\": \"alpha\"")
	assert.Contains(t, got, "\"id\": 1")
}

func TestPrintJSON_ReturnsTheNotJSONFailureAndPrintsNothing(t *testing.T) {
	tests := []struct {
		name   string
		format string
		body   string
	}{
		{name: "html page in table format", format: OutputFormatTable, body: "<html>bad gateway</html>"},
		{name: "html page in json format", format: OutputFormatJSON, body: "<html>bad gateway</html>"},
		{name: "empty body in table format", format: OutputFormatTable, body: ""},
		{name: "truncated object in json format", format: OutputFormatJSON, body: `{"name":`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout string
			var printed bytes.Buffer

			withFormat(tt.format, func() {
				var err error
				stdout = testutil.CaptureStdout(t, func() { err = PrintJSON([]byte(tt.body)) })

				exitErr, ok := errors.AsType[*ExitError](err)
				require.True(t, ok, "want an ExitError, got %v", err)
				assert.Equal(t, ExitCodeGeneralError, exitErr.Code)
				FprintExitError(&printed, exitErr)
			})

			assert.Empty(t, stdout)
			if tt.format == OutputFormatJSON {
				envelope := decodeSingleLineEnvelope(t, printed.String())
				assert.Equal(t, ExitCodeGeneralError, envelope.ExitCode)
				assert.Equal(t, ErrorCodeCLI, envelope.ErrorCode)
				assert.Equal(t, "Failed to parse data: expected JSON.", envelope.Message)
				return
			}
			assert.Contains(t, printed.String(), "Failed to parse data: expected JSON.\n")
			assert.Contains(t, printed.String(), gitIssueURL, "the failure keeps its report-an-issue footer")
		})
	}
}

func TestFormatJSON_DisablesHTMLEscaping(t *testing.T) {
	t.Parallel()
	got, err := FormatJSON(map[string]string{"next": `alpacon work-session use <ID>`})
	require.NoError(t, err)
	assert.Contains(t, got, "<ID>")
	assert.NotContains(t, got, "\\u003c")
}

func TestPrintJSONError_SingleLineFillsCommandAndKeepsExitCode(t *testing.T) {
	withCommandName(t, "server ls")
	var buf bytes.Buffer
	PrintJSONError(&buf, JSONErrorEnvelope[map[string]string]{
		Message: "a <b>\u202e",
		Context: map[string]string{},
	})

	out := buf.String()
	assert.Equal(t, 1, strings.Count(out, "\n"))
	assert.JSONEq(t, `{"ok":false,"exit_code":0,"error_code":"cli_error","message":"a <b>\u202e","command":"server ls","context":{}}`, out)
}

func TestPrintJSONError_KeepsExplicitCommandAndOptionalFields(t *testing.T) {
	withCommandName(t, "server ls")
	code := 3
	var buf bytes.Buffer
	PrintJSONError(&buf, JSONErrorEnvelope[map[string]string]{
		ExitCode: 1, ErrorCode: "x", Message: "m", Command: "own",
		HTTPStatus: 429, RetryAfter: 5, Server: map[string]any{"gate": "plan"},
		RemoteExitCode: &code, Partial: &PartialInfo{Count: 2},
	})

	assert.JSONEq(t, `{"ok":false,"exit_code":1,"error_code":"x","message":"m","command":"own","context":null,
		"http_status":429,"retry_after":5,"server":{"gate":"plan"},"remote_exit_code":3,"partial":{"count":2}}`, buf.String())
}

func TestPrintJSONError_FallsBackWhenMarshalFails(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	PrintJSONError(&buf, JSONErrorEnvelope[func()]{
		ExitCode: 4, ErrorCode: "e\"x", Message: "line\nbreak", Context: func() {},
	})

	assert.Equal(t, 1, strings.Count(buf.String(), "\n"))
	assert.JSONEq(t, `{"ok":false,"exit_code":4,"error_code":"e\"x","message":"line\nbreak","context":{}}`, buf.String())
}

func TestPrintJSONError(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	PrintJSONError(&buf, JSONErrorEnvelope[map[string]string]{
		ExitCode:  3,
		ErrorCode: "work_session_required",
		Message:   "command requires a work session",
		Context: map[string]string{
			"required_scope": "command",
		},
		NextActions: []NextAction{{Command: "alpacon work-session use <ID>"}},
	})

	assert.JSONEq(t, `{
		"ok": false,
		"exit_code": 3,
		"error_code": "work_session_required",
		"message": "command requires a work session",
		"context": {"required_scope": "command"},
		"next_actions": [{"command": "alpacon work-session use <ID>"}]
	}`, buf.String())
}

// Callers write PlainText raw, outside the Cli* helpers, and interpolate server-returned ids into
// Command.
func TestNextActionPlainTextSanitizesTerminalText(t *testing.T) {
	t.Parallel()
	const (
		command     = "alpacon exec logs job-1\x1b[2K\u202e"
		description = "after\x1b]0;pwn\x07 approval\u202e"
	)
	tests := []struct {
		name   string
		action NextAction
		want   string
	}{
		{
			name:   "command and description",
			action: NextAction{Command: command, Description: description},
			want:   "alpacon exec logs job-1  # after approval",
		},
		{
			name:   "command only",
			action: NextAction{Command: command},
			want:   "alpacon exec logs job-1",
		},
		{
			name:   "description only",
			action: NextAction{Description: description},
			want:   "after approval",
		},
		{
			name:   "url takes the place of a missing command",
			action: NextAction{URL: "https://auth.example.com/mfa\x1b[2K", Description: description},
			want:   "https://auth.example.com/mfa  # after approval",
		},
		{
			name:   "url already in the description is not repeated",
			action: NextAction{URL: "https://auth.example.com/mfa", Description: "Open this link: https://auth.example.com/mfa"},
			want:   "Open this link: https://auth.example.com/mfa",
		},
		{
			name:   "command sanitizes to empty leaves no dangling separator",
			action: NextAction{Command: "\x1b[2K\u202e", Description: description},
			want:   "after approval",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.action.PlainText())
		})
	}
}

func TestPartialListOutput_RowsToStdoutReasonToStderrAndExitCode(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		helperCase   string
		wantExit     int
		wantStdout   string
		wantJSON     string
		wantStderr   string
		stdoutIsNone bool
	}{
		{
			name:       "partial table",
			helperCase: "partial-table",
			wantExit:   ExitCodeGeneralError,
			wantStdout: "alpha",
			wantStderr: "read before the request failed",
		},
		{
			// Only the exit code marks the list short here, so stdout must stay a
			// plain array a script can parse.
			name:       "partial json",
			helperCase: "partial-json",
			wantExit:   ExitCodeGeneralError,
			wantJSON:   `[{"name":"alpha","id":1}]`,
			wantStderr: "read before the request failed",
		},
		{
			name:       "list complete",
			helperCase: "list-complete",
			wantExit:   0,
			wantStdout: "alpha",
		},
		{
			name:       "list partial",
			helperCase: "list-partial",
			wantExit:   ExitCodeGeneralError,
			wantStdout: "alpha",
			wantStderr: "Showing only the 1 entries read before the request failed: boom.",
		},
		{
			name:         "list empty with error",
			helperCase:   "list-failed",
			wantExit:     ExitCodeGeneralError,
			wantStderr:   "Failed to get logs: boom.",
			stdoutIsNone: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			helper := osexec.Command(os.Args[0], "-test.run=^TestPartialListOutputHelperProcess$")
			helper.Env = append(os.Environ(), "GO_WANT_PARTIAL_LIST_HELPER="+tt.helperCase)
			helper.Stdout = &stdout
			helper.Stderr = &stderr

			err := helper.Run()

			exitCode := 0
			var exitErr *osexec.ExitError
			if errors.As(err, &exitErr) {
				exitCode = exitErr.ExitCode()
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.wantExit, exitCode, "stderr: %s", stderr.String())

			if tt.wantStdout != "" {
				assert.Contains(t, stdout.String(), tt.wantStdout)
			}
			if tt.wantJSON != "" {
				assert.JSONEq(t, tt.wantJSON, stdout.String())
			}
			if tt.stdoutIsNone {
				assert.Empty(t, strings.TrimSpace(stdout.String()))
			}
			if tt.wantStderr != "" {
				assert.Contains(t, stderr.String(), tt.wantStderr)
				assert.NotContains(t, stdout.String(), tt.wantStderr)
			}
		})
	}
}

// Serial: the child reaches an os.Exit.
func TestPartialListOutputHelperProcess(t *testing.T) {
	helperCase := os.Getenv("GO_WANT_PARTIAL_LIST_HELPER")
	if helperCase == "" {
		return
	}
	rows := []outputTestItem{{Name: "alpha", ID: 1}}
	boom := errors.New("boom")
	switch helperCase {
	case "partial-table":
		exitOnError(PartialTableExitError(rows, "Showing only the %d entries read before the request failed: %s.", 1, boom))
	case "partial-json":
		OutputFormat = OutputFormatJSON
		exitOnError(PartialTableExitError(rows, "Showing only the %d entries read before the request failed: %s.", 1, boom))
	case "list-complete":
		exitOnError(PrintList(rows, nil, "Failed to get logs"))
	case "list-partial":
		exitOnError(PrintList(rows, boom, "Failed to get logs"))
	case "list-failed":
		exitOnError(PrintList([]outputTestItem{}, boom, "Failed to get logs"))
	}
	os.Exit(0)
}

func TestOutputFormatInReadsTheLastOutputValueBeforeTheSeparator(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		args        []string
		want        string
		wantGiven   bool
		wantMissing bool
	}{
		{name: "no output flag", args: []string{"server", "ls", "--bogus"}},
		{name: "separate value", args: []string{"server", "ls", "--bogus", "--output", "json"}, want: "json", wantGiven: true},
		{name: "equals form", args: []string{"server", "ls", "--bogus", "--output=json"}, want: "json", wantGiven: true},
		{name: "last one wins", args: []string{"--output", "json", "server", "ls", "--output=table"}, want: "table", wantGiven: true},
		{name: "flag without a value", args: []string{"server", "ls", "--output"}, wantMissing: true},
		{name: "flag without a value after a set one", args: []string{"--output=json", "server", "ls", "--output"}, want: "json", wantGiven: true, wantMissing: true},
		{name: "empty value after a set one", args: []string{"--output=json", "--output="}, wantGiven: true},
		{name: "separator taken as the value", args: []string{"--output", "--", "--output", "json"}, want: "json", wantGiven: true},
		{name: "value of a long flag", args: []string{"--field", "--output=json"}},
		{name: "value of a short flag", args: []string{"-f", "--output=json"}},
		{name: "value of a short flag behind a bool one", args: []string{"-vf", "--output=json"}},
		{name: "short flag with its value attached", args: []string{"-fx", "--output=json"}, want: "json", wantGiven: true},
		{name: "long flag with its value attached", args: []string{"--field=x", "--output=json"}, want: "json", wantGiven: true},
		{name: "after a bool flag", args: []string{"-v", "--verbose", "--output=json"}, want: "json", wantGiven: true},
		{name: "value of a flag the parent defines", args: []string{"--region", "--output=json"}},
		{name: "after the separator", args: []string{"tunnel", "my-server", "--", "tool", "--output", "json"}},
		{name: "before the separator", args: []string{"tunnel", "--output=json", "my-server", "--", "tool", "--output", "table"}, want: "json", wantGiven: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			root, cmd := &cobra.Command{Use: "root"}, &cobra.Command{Use: "leaf"}
			root.AddCommand(cmd)
			root.PersistentFlags().String("region", "", "")
			cmd.Flags().StringP("field", "f", "", "")
			cmd.Flags().BoolP("verbose", "v", false, "")

			format, given, missing := OutputFormatIn(cmd, tt.args)

			assert.Equal(t, tt.want, format)
			assert.Equal(t, tt.wantGiven, given)
			assert.Equal(t, tt.wantMissing, missing)
		})
	}
}

func TestSetOutputFormatAppliesTableOrJSON(t *testing.T) {
	for _, value := range []string{OutputFormatTable, OutputFormatJSON} {
		t.Run(value, func(t *testing.T) {
			withFormat("", func() {
				err := SetOutputFormat(value)

				require.NoError(t, err)
				assert.Equal(t, value, OutputFormat)
			})
		})
	}
}

func TestSetOutputFormatRefusesAnyOtherValueAsAUsageError(t *testing.T) {
	for _, tt := range []struct{ name, value string }{{name: "xml", value: "xml"}, {name: "empty", value: ""}} {
		t.Run(tt.name, func(t *testing.T) {
			withFormat(OutputFormatTable, func() {
				err := SetOutputFormat(tt.value)

				require.EqualError(t, err, fmt.Sprintf("invalid --output value %q (expected \"table\" or \"json\")", tt.value))
				assert.True(t, IsUsageError(err), "err: %v", err)
				assert.Equal(t, OutputFormatTable, OutputFormat)
			})
		})
	}
}

func TestPrintListTo_JSONReportsPartialRowsInOneEnvelope(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		cause      error
		wantStderr string
	}{
		{
			name:       "plain error",
			cause:      errors.New("\x1b[31mboom\x1b[0m"),
			wantStderr: `{"ok":false,"exit_code":1,"error_code":"cli_error","message":"Showing only the 1 entries read before the request failed: boom.","context":{"operation":""},"partial":{"count":1}}`,
		},
		{
			name:       "refusal keeps its metadata",
			cause:      &statusWrap{err: &hintedError{code: "rbac_permission_required", hint: "Ask an admin."}, status: 403},
			wantStderr: `{"ok":false,"exit_code":1,"error_code":"rbac_permission_required","message":"Showing only the 1 entries read before the request failed: permission denied.","context":{"operation":""},"http_status":403,"partial":{"count":1},"next_actions":[{"description":"Ask an admin."}]}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ios, out, errOut := TestIOStreams()
			require.NoError(t, ios.SetOutputFormat(OutputFormatJSON))
			rows := []outputTestItem{{Name: "alpha", ID: 1}}

			err := PrintListTo(ios, rows, tt.cause, "Failed to get logs")

			var exitErr *ExitError
			require.ErrorAs(t, err, &exitErr)
			assert.Equal(t, ExitCodeGeneralError, exitErr.Code)
			ios.PrintExitError(exitErr)
			assert.JSONEq(t, `[{"name":"alpha","id":1}]`, out.String())
			assert.JSONEq(t, tt.wantStderr, errOut.String())
		})
	}
}

func TestPrintersReportIncompleteOutput(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, format string
		print        func(*IOStreams) error
	}{
		{"detail", "json", func(s *IOStreams) error { return s.PrintJSON([]byte(`{"id":1}`)) }},
		{"list", "json", func(s *IOStreams) error { return s.PrintTable([]outputTestItem{{ID: 1}}) }},
		{"table", "table", func(s *IOStreams) error { return s.PrintTable([]outputTestItem{{ID: 1}}) }},
		{"partial", "json", func(s *IOStreams) error {
			return PrintListTo(s, []outputTestItem{{ID: 1}}, errors.New("read failed"), "get list")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ios, _, stderr := TestIOStreams()
			require.NoError(t, ios.SetOutputFormat(tc.format))
			ios.Out = &testutil.LimitedOutput{Remaining: 2, Err: errors.New("disk full")}
			var exit *ExitError
			require.ErrorAs(t, tc.print(ios), &exit)
			assert.Equal(t, 1, exit.Code)
			ios.PrintExitError(exit)
			assert.Contains(t, stderr.String(), "disk full")
			if tc.name == "partial" {
				assert.Contains(t, stderr.String(), "read failed")
			}
		})
	}
}
