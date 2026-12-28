package utils

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"text/tabwriter"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/spf13/cobra"
)

// Valid values for the --output persistent flag.
const (
	OutputFormatTable = "table"
	OutputFormatJSON  = "json"
)

// OutputFormat holds the value of the --output persistent flag.
var OutputFormat string

// SetOutputFormat applies an --output value, refusing anything but table or json as a usage error.
func SetOutputFormat(value string) error { return Stdio.SetOutputFormat(value) }

func invalidOutputFormat(value string) error {
	return MarkUsageError(fmt.Errorf("invalid --output value %q (expected %q or %q)", value, OutputFormatTable, OutputFormatJSON))
}

// OutputFormatIn is the last --output value before any "--" in args, skipping the values of cmd's other
// flags, for a command line whose parse stopped before reaching it; given reports whether one was read, and
// missing whether a final --output had no value, which leaves an earlier value in force.
func OutputFormatIn(cmd *cobra.Command, args []string) (format string, given, missing bool) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		value, inline := strings.CutPrefix(arg, "--output=")
		switch {
		case inline:
			format, given = value, true
		case arg == "--output":
			i++
			if i == len(args) {
				return format, given, true
			}
			format, given = args[i], true
		case takesNextArg(cmd, arg):
			i++
		}
	}
	return format, given, false
}

// takesNextArg reports whether arg is a flag of cmd whose value is the next argument, as pflag reads it.
func takesNextArg(cmd *cobra.Command, arg string) bool {
	if name, ok := strings.CutPrefix(arg, "--"); ok {
		flag := cmd.Flag(name) // a name=value form matches no flag and takes nothing
		return flag != nil && flag.NoOptDefVal == ""
	}
	if !strings.HasPrefix(arg, "-") {
		return false
	}
	inherited := cmd.InheritedFlags()
	for i := 1; i < len(arg); i++ {
		flag := cmd.Flags().ShorthandLookup(arg[i : i+1])
		if flag == nil {
			flag = inherited.ShorthandLookup(arg[i : i+1])
		}
		if flag == nil {
			return false
		}
		if flag.NoOptDefVal == "" {
			return i == len(arg)-1
		}
	}
	return false
}

type PartialInfo struct {
	Count int `json:"count"`
}

// JSONErrorEnvelope is the --output json failure line. Fields are additive only; exit_code
// and error_code are always present.
type JSONErrorEnvelope[T any] struct {
	OK             bool           `json:"ok"`
	ExitCode       int            `json:"exit_code"`
	ErrorCode      string         `json:"error_code"`
	OutcomeUnknown bool           `json:"outcome_unknown,omitempty"`
	Message        string         `json:"message"`
	Command        string         `json:"command,omitempty"`
	Reason         string         `json:"reason,omitempty"`
	Context        T              `json:"context"`
	HTTPStatus     int            `json:"http_status,omitempty"`
	RetryAfter     int            `json:"retry_after,omitempty"`
	Server         map[string]any `json:"server,omitempty"`
	RemoteExitCode *int           `json:"remote_exit_code,omitempty"`
	Partial        *PartialInfo   `json:"partial,omitempty"`
	NextActions    []NextAction   `json:"next_actions,omitempty"`
	// The command's sudo approval state; see SudoGrant.
	SudoGrantStatus json.RawMessage `json:"sudo_grant_status,omitempty"`
	SudoGrantReason json.RawMessage `json:"sudo_grant_reason,omitempty"`
	Held            json.RawMessage `json:"held,omitempty"`
	SudoDenial      *SudoDenial     `json:"sudo_denial,omitempty"`
}

// NextAction is one follow-up: Command a runnable command with no inline comment, URL a page a
// person opens, Description the human hint; any may be empty.
type NextAction struct {
	Command     string   `json:"command,omitempty"`
	URL         string   `json:"url,omitempty"`
	Description string   `json:"description,omitempty"`
	Argv        []string `json:"argv,omitempty"`
}

func (e *JSONErrorEnvelope[T]) setSudoGrant(g *SudoGrant) {
	f := g.fields()
	e.SudoGrantStatus, e.SudoGrantReason, e.Held, e.SudoDenial = f.SudoGrantStatus, f.SudoGrantReason, f.Held, f.SudoDenial
}

func (a NextAction) equal(b NextAction) bool {
	return a.Command == b.Command && a.URL == b.URL && a.Description == b.Description && slices.Equal(a.Argv, b.Argv)
}

// PlainText renders "command  # description", sanitized since callers print it outside the Cli*
// helpers; a URL stands in for a missing command unless the description already holds it.
func (a NextAction) PlainText() string {
	command := SanitizeTerminalText(a.Command)
	if command == "" && !strings.Contains(a.Description, a.URL) {
		command = SanitizeTerminalText(a.URL)
	}
	description := SanitizeTerminalText(a.Description)
	switch {
	case command != "" && description != "":
		return command + "  # " + description
	case command != "":
		return command
	default:
		return description
	}
}

// escapeJSONControls rewrites DEL, the C1 block, and Unicode format characters as
// \u escapes. encoding/json escapes only below U+0020, so these reach the terminal
// untouched: 8-bit CSI opens a control sequence there and a bidi override reorders
// the line. Escaping rather than stripping keeps the value a decoder reads back
// unchanged. Valid JSON carries them inside strings alone, so scanning needs no
// parser. json.Indent does not validate UTF-8, so C1 can arrive as a bare byte;
// decoding by rune keeps the continuation bytes of valid runes from being mistaken
// for one. With nothing to escape it returns b itself, not a copy.
func escapeJSONControls(b []byte) []byte {
	var out []byte
	copied := 0 // b[:copied] is already in out
	for i := 0; i < len(b); {
		if b[i] < 0x7f {
			i++
			continue
		}
		r, size := utf8.DecodeRune(b[i:])
		if r == utf8.RuneError && size == 1 {
			r = rune(b[i])
		}
		if IsC1OrDEL(r) || unicode.Is(unicode.Cf, r) && size > 1 {
			out = appendUnicodeEscape(append(out, b[copied:i]...), r)
			copied = i + size
		}
		i += size
	}
	if copied == 0 {
		return b
	}
	return append(out, b[copied:]...)
}

// appendUnicodeEscape writes r as JSON \u escapes, which are UTF-16 code units:
// anything past the BMP needs a surrogate pair.
func appendUnicodeEscape(out []byte, r rune) []byte {
	if r > 0xffff {
		hi, lo := utf16.EncodeRune(r)
		return append(out, fmt.Sprintf(`\u%04x\u%04x`, hi, lo)...)
	}
	return append(out, fmt.Sprintf(`\u%04x`, r)...)
}

func FormatJSON(value any) (string, error) {
	out, err := encodeJSON(value, "  ")
	return string(out), err
}

func encodeJSON(value any, indent string) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", indent)
	if err := enc.Encode(value); err != nil {
		return nil, err
	}
	return escapeJSONControls(bytes.TrimRight(buf.Bytes(), "\n")), nil
}

func PrintJSONValue(w io.Writer, value any) error {
	rendered, err := FormatJSON(value)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(TrackOutput(w), rendered)
	return err
}

func PrintJSONError[T any](w io.Writer, envelope JSONErrorEnvelope[T]) {
	envelope.OK = false
	if envelope.Command == "" {
		envelope.Command = CommandName
	}
	if envelope.ErrorCode == "" {
		envelope.ErrorCode = exitCodeFallback(envelope.ExitCode)
	}
	line, err := encodeJSON(envelope, "")
	if err != nil {
		line, _ = encodeJSON(JSONErrorEnvelope[struct{}]{
			ExitCode: envelope.ExitCode, ErrorCode: envelope.ErrorCode, Message: envelope.Message, Command: envelope.Command,
		}, "")
	}
	line = append(line, '\n')
	if isProcessStderr(w) {
		if stderrMidLine.Swap(false) || activeSpinners.Load() > 0 {
			line = append([]byte{'\n'}, line...)
		}
	}
	_, _ = w.Write(line)
}

// PrintTable writes rows as a table or JSON and returns exit 1 on a rendering or write failure.
func PrintTable(slice any) error { return Stdio.PrintTable(slice) }

// PrintTable writes rows to s.Out as a table or JSON and returns exit 1 on a rendering or write failure.
func (s *IOStreams) PrintTable(slice any) error {
	v := reflect.ValueOf(slice)

	if v.Kind() != reflect.Slice {
		return NewExitError("Expected a list of rows.")
	}

	if s.IsJSON() {
		if v.IsNil() || v.Len() == 0 {
			return s.writeLine("[]")
		}
		data, err := json.MarshalIndent(slice, "", "  ")
		if err != nil {
			return NewExitError("Failed to marshal data to JSON: %s", err)
		}
		return s.writeLine(string(escapeJSONControls(data)))
	}

	out, flush := s.PagedOutput()
	tw := tabwriter.NewWriter(out, 0, 0, 3, ' ', 0)

	var fields []int
	var headers []string
	for i := range v.Type().Elem().NumField() {
		field := v.Type().Elem().Field(i)
		if field.Tag.Get("table") == "-" {
			continue
		}
		fields = append(fields, i)
		if tag := field.Tag.Get("table"); tag != "" {
			headers = append(headers, strings.ToUpper(tag))
		} else {
			headers = append(headers, strings.ToUpper(camelToWords(field.Name)))
		}
	}
	_, _ = fmt.Fprintln(tw, strings.Join(headers, "\t"))

	for i := range v.Len() {
		row := make([]string, len(fields))
		for j, field := range fields {
			// API values are untrusted, so control sequences are stripped; newlines drop too, not
			// becoming spaces as in cmd/event/render.go, so a cell cannot spill into a second row.
			// --output json returns the value whole.
			row[j] = SanitizeTerminalText(fmt.Sprintf("%v", v.Index(i).Field(field)))
		}
		_, _ = fmt.Fprintln(tw, strings.Join(row, "\t"))
	}

	_ = tw.Flush() // out retains errors from both buffered and immediate writes.
	return flush()
}

// PartialTableExitError prints rows to stdout and the reason to stderr (an envelope under --output json),
// then returns exit 1, or PrintTable's failure when rows do not print. It does not check for empty rows.
func PartialTableExitError(rows any, msg string, args ...any) error {
	return Stdio.PartialTableExitError(rows, msg, args...)
}

// PartialTableExitError is the package-level PartialTableExitError on s.
func (s *IOStreams) PartialTableExitError(rows any, msg string, args ...any) error {
	if !s.IsJSON() {
		s.Warning(msg, args...)
	}
	if err := s.PrintTable(rows); err != nil {
		if !errors.Is(err, ErrOutput) {
			return err
		}
		// The count describes printed rows, which a failed write cannot guarantee.
		failure := envelopeFailure(ExitCodeGeneralError, "", msg, args)
		failure.Message = SanitizeTerminalText(failure.Message)
		return WithOutputError(NewFailureExitError(failure, nil), err)
	}
	return NewPartialExitError(reflect.ValueOf(rows).Len(), msg, args...)
}

// NewPartialExitError reports how many entries were printed before a read failed.
// The caller prints the partial data and any table-mode warning.
func NewPartialExitError(count int, msg string, args ...any) error {
	failure := envelopeFailure(ExitCodeGeneralError, "", msg, args)
	failure.Message = SanitizeTerminalText(failure.Message)
	failure.Partial = &PartialInfo{Count: count}
	return NewFailureExitError(failure, nil /* table */)
}

// PrintList prints a list a paginated read returned with err. On a nil err it is PrintTable; otherwise
// it prints the rows as partial through PartialTableExitError, or fails with failMsg when there are none.
func PrintList[T any](rows []T, err error, failMsg string) error {
	return PrintListTo(Stdio, rows, err, failMsg)
}

// PrintListTo is PrintList on s; a generic function, since Go methods take no type parameters.
func PrintListTo[T any](s *IOStreams, rows []T, err error, failMsg string) error {
	switch {
	case err != nil && len(rows) > 0:
		return s.PartialTableExitError(rows, "Showing only the %d entries read before the request failed: %s.", len(rows), err)
	case err != nil:
		return NewExitError("%s: %s.", failMsg, err)
	}
	return s.PrintTable(rows)
}

// PrintJSON prints body to stdout as indented JSON, or returns the exit-1 failure when body is invalid or the write fails.
func PrintJSON(body []byte) error { return Stdio.PrintJSON(body) }

// PrintJSON prints body to s.Out as indented JSON, or returns the exit-1 failure when body is invalid or the write fails.
func (s *IOStreams) PrintJSON(body []byte) error {
	if s.IsJSON() {
		var buf bytes.Buffer
		if err := json.Indent(&buf, body, "", "  "); err != nil {
			return notJSONError()
		}
		return s.writeLine(string(escapeJSONControls(buf.Bytes())))
	}

	var prettyJSON bytes.Buffer
	err := json.Indent(&prettyJSON, body, "", "    ")
	if err != nil {
		return notJSONError()
	}

	formattedJSON := strings.ReplaceAll(string(escapeJSONControls(prettyJSON.Bytes())), "\\n", "\n")
	formattedJSON = strings.ReplaceAll(formattedJSON, "\\t", "\t")

	return s.writeLine(formattedJSON)
}

func (s *IOStreams) writeLine(line string) error {
	out := TrackOutput(s.Out)
	_, _ = fmt.Fprintln(out, line)
	return out.Finish(nil)
}

func notJSONError() error {
	return NewExitError("Failed to parse data: expected JSON.")
}

func PrintHeader(header string) { Stdio.PrintHeader(header) }

// PrintHeader writes header to s.ErrOut, above the data s.Out carries.
func (s *IOStreams) PrintHeader(header string) {
	_, _ = fmt.Fprintln(s.ErrOut, s.Blue(header))
}

// camelToWords converts PascalCase/camelCase to space-separated words.
// e.g., "RequestedAt" → "Requested At", "IsLdapUser" → "Is Ldap User", "GID" → "GID"
func camelToWords(s string) string {
	if s == "" {
		return s
	}

	var words []string
	start := 0
	runes := []rune(s)

	for i := 1; i < len(runes); i++ {
		if unicode.IsUpper(runes[i]) {
			if unicode.IsLower(runes[i-1]) {
				// "requestedAt" → split before "A"
				words = append(words, string(runes[start:i]))
				start = i
			} else if i+1 < len(runes) && unicode.IsLower(runes[i+1]) {
				// "HTMLParser" → split "HTM" and "L..."
				words = append(words, string(runes[start:i]))
				start = i
			}
		}
	}
	words = append(words, string(runes[start:]))

	return strings.Join(words, " ")
}

func PrettyJSON(data []byte) (*bytes.Buffer, error) {
	var prettyJSON bytes.Buffer
	if err := json.Indent(&prettyJSON, data, "", "\t"); err != nil {
		return nil, err
	}

	return &prettyJSON, nil
}
