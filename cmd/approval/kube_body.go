package approval

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	approvalapi "github.com/alpacax/alpacon-cli/api/approval"
	"github.com/alpacax/alpacon-cli/utils"
)

const (
	foldAnnotationOver        = 256
	lastAppliedAnnotation     = "kubectl.kubernetes.io/last-applied-configuration"
	maxDuplicateKeyWarnings   = 5
	kubeBodyUnavailableReason = "The server includes it only for readers who can decide the request or open its work session, and clears it after a while"
)

func kubeBodyKind(isChange *bool) string {
	switch {
	case isChange == nil:
		return ""
	case *isChange:
		return "change set"
	default:
		return "whole object"
	}
}

func printKubeBody(out *approvalOutput, id string, kr *approvalapi.KubeRequest) error {
	_, _ = fmt.Fprintln(out)
	if kr.Body == nil {
		_, _ = fmt.Fprintf(out, "Body: not included in this response. %s.\n", kubeBodyUnavailableReason)
		return out.err
	}

	sent := *kr.Body
	result := foldKubeBody(sent)
	shown := result.body
	if result.formatted {
		shown = escapeInvisibleJSONRunes(result.body)
	}
	body, altered := sanitizeScript(shown)
	if altered {
		warnAboutAlteredDescribeText(out)
	}
	warning := "Kubernetes may apply only the last value"
	if rejectsRepeatedKeys(kr) {
		warning = "with fieldValidation=Strict, Kubernetes rejects the request"
	}
	warned := min(len(result.duplicateKeys), maxDuplicateKeyWarnings)
	for _, key := range result.duplicateKeys[:warned] {
		_, _ = fmt.Fprintf(out, "Warning: the body repeats the key %q in one object; %s.\n", key, warning)
	}
	if more := len(result.duplicateKeys) - warned; more > 0 {
		_, _ = fmt.Fprintf(out, "Warning: and %d more repeated keys.\n", more)
	}

	details := []string{kubeBodyKind(kr.IsChange), utils.SanitizeTerminalOneLine(kr.ContentType)}
	if result.reindented {
		details = append(details, "formatted")
	}
	if shown != result.body {
		details = append(details, "invisible characters escaped")
	}
	// JSON strings cannot hold a raw CR, so in formatted JSON a CRLF is always layout.
	if strings.Contains(sent, "\r\n") {
		details = append(details, "CRLF line endings shown as LF")
	}
	if result.folded > 0 {
		details = append(details, "folded "+lastAppliedAnnotation)
	}
	details = append(details, fmt.Sprintf("%d bytes as sent", len(sent)))
	_, _ = fmt.Fprintf(out, "Body (%s):\n%s", joinNonEmpty(details, ", "), body)
	if !strings.HasSuffix(body, "\n") {
		_, _ = fmt.Fprintln(out)
	}
	if differsFromSent(body, sent) {
		_, _ = fmt.Fprintln(out, saveExactBodyHint(id))
	}
	return out.err
}

// rejectsRepeatedKeys reports whether the API server refuses a body that
// repeats a key. Strict validation covers create, update and every patch type;
// the server reads the first fieldValidation value, matched case-sensitively,
// and delete takes no fieldValidation at all.
func rejectsRepeatedKeys(kr *approvalapi.KubeRequest) bool {
	switch kr.Verb {
	case "create", "update", "patch":
	default:
		return false
	}
	values := kr.Query["fieldValidation"]
	return len(values) > 0 && values[0] == "Strict"
}

// differsFromSent reports whether shown, once the printer ends it with a
// newline, is anything other than the bytes sent. That final newline alone
// does not count, since it only ends the output.
func differsFromSent(shown, sent string) bool {
	core := strings.TrimSuffix(shown, "\n")
	return sent != core && (!strings.HasSuffix(sent, "\n") || sent[:len(sent)-1] != core)
}

func saveExactBodyHint(id string) string {
	return fmt.Sprintf("Run 'alpacon approval describe %s --body > FILE' to save the body exactly as sent.", utils.SanitizeTerminalOneLine(id))
}

// escapeInvisibleJSONRunes uses equivalent JSON string escapes for control and
// format runes, keeping distinct keys visible and safe to print. Indentation
// newlines remain as structural whitespace.
func escapeInvisibleJSONRunes(s string) string {
	var escaped strings.Builder
	escaped.Grow(len(s))
	for len(s) > 0 {
		r, size := utf8.DecodeRuneInString(s)
		needsEscape := r != '\n' && (utils.IsControlRune(r) || unicode.Is(unicode.Cf, r))
		switch {
		case !needsEscape:
			// Copy the original bytes so the sanitizer can still detect invalid UTF-8.
			escaped.WriteString(s[:size])
		case r <= 0xffff:
			_, _ = fmt.Fprintf(&escaped, "\\u%04x", r)
		default:
			high, low := utf16.EncodeRune(r)
			_, _ = fmt.Fprintf(&escaped, "\\u%04x\\u%04x", high, low)
		}
		s = s[size:]
	}
	return escaped.String()
}

// writeKubeBody writes the original body on redirected stdout and sanitizes it
// on a terminal, naming the redirect on stderr when the printed text differs.
func writeKubeBody(ios *utils.IOStreams, id, body string, terminal bool) error {
	if !terminal {
		_, err := io.WriteString(ios.Out, body)
		return err
	}
	clean, altered := sanitizeScript(body)
	if altered {
		ios.WarnTerminalTextAltered(ios.ErrOut, "")
	}
	if !strings.HasSuffix(clean, "\n") {
		clean += "\n"
	}
	if _, err := io.WriteString(ios.Out, clean); err != nil {
		return err
	}
	if differsFromSent(clean, body) {
		_, _ = fmt.Fprintln(ios.ErrOut, saveExactBodyHint(id))
	}
	return nil
}

var lastAppliedPath = [...]string{"metadata", "annotations", lastAppliedAnnotation}

type annotationSpan struct {
	start, end int
	// prefixNeeded counts the path segments that must come from a patch pointer.
	prefixNeeded int
}

type kubeBodyResult struct {
	body   string
	folded int
	// formatted reports that the body parsed as JSON and was indented;
	// reindented, that the layout alone (indentation or surrounding
	// whitespace) changed the text sent.
	formatted     bool
	reindented    bool
	duplicateKeys []string
}

type kubeBodyWalker struct {
	body           string
	dec            *json.Decoder
	spans          []annotationSpan
	duplicateKeys  []string
	reportedKeys   map[string]bool
	preventFolding bool
}

// foldKubeBody indents JSON, reports repeated keys, and folds eligible annotation strings in place.
func foldKubeBody(body string) kubeBodyResult {
	original := kubeBodyResult{body: body}
	w := kubeBodyWalker{
		body:         body,
		dec:          json.NewDecoder(strings.NewReader(body)),
		reportedKeys: make(map[string]bool),
	}
	w.dec.UseNumber()
	token, err := w.dec.Token()
	if err != nil {
		return original
	}
	// The root marker prevents a partial match outside a patch value.
	if err := w.walk(token, 0, []string{""}, true); err != nil {
		return original
	}

	if w.preventFolding {
		w.spans = nil
	}
	var replaced bytes.Buffer
	offset := 0
	for _, span := range w.spans {
		replaced.WriteString(body[offset:span.start])
		_, _ = fmt.Fprintf(&replaced, `"<folded: %d bytes>"`, span.end-span.start-2)
		offset = span.end
	}
	replaced.WriteString(body[offset:])
	var indented bytes.Buffer
	if err := json.Indent(&indented, replaced.Bytes(), "", "  "); err != nil {
		return original
	}
	formatted := strings.TrimRight(indented.String(), " \t\r\n")
	return kubeBodyResult{
		body:      formatted,
		folded:    len(w.spans),
		formatted: true,
		// A fold swaps whole string tokens, so comparing against the folded
		// input isolates what the layout changed.
		reindented:    differsFromSent(formatted, replaced.String()),
		duplicateKeys: w.duplicateKeys,
	}
}

// walk visits a value; a nil path disables folding but still checks for duplicate keys.
func (w *kubeBodyWalker) walk(token json.Token, before int, path []string, root bool) error {
	switch token {
	case json.Delim('{'):
		return w.object(path, false)
	case json.Delim('['):
		if path != nil {
			// An array index cannot match any segment in the annotation path.
			path = append(path, "")
		}
		for w.dec.More() {
			before := int(w.dec.InputOffset())
			child, err := w.dec.Token()
			if err != nil {
				return err
			}
			if root && child == json.Delim('{') {
				err = w.object(nil, true)
			} else {
				err = w.walk(child, before, path, false)
			}
			if err != nil {
				return err
			}
		}
		_, err := w.dec.Token()
		return err
	default:
		if _, isString := token.(string); isString && path != nil {
			w.collectSpan(before, path)
		}
		return nil
	}
}

func (w *kubeBodyWalker) collectSpan(before int, path []string) {
	matched := min(len(path), len(lastAppliedPath))
	needed := len(lastAppliedPath) - matched
	if !slices.Equal(path[len(path)-matched:], lastAppliedPath[needed:]) {
		return
	}

	end := int(w.dec.InputOffset())
	// The offset before a value can include separators and whitespace.
	start := before + strings.IndexByte(w.body[before:end], '"')
	if end-start-2 > foldAnnotationOver {
		w.spans = append(w.spans, annotationSpan{start, end, needed})
	}
}

// object checks keys and resolves patch value spans after reading the full operation.
func (w *kubeBodyWalker) object(path []string, patchOp bool) error {
	seen := make(map[string]bool)
	firstSpan := len(w.spans)
	var pointer []string
	var ambiguousValue bool
	for w.dec.More() {
		token, err := w.dec.Token()
		if err != nil {
			return err
		}
		key := token.(string)
		repeated := seen[key]
		if repeated && !w.reportedKeys[key] {
			w.reportedKeys[key] = true
			w.duplicateKeys = append(w.duplicateKeys, key)
		}
		seen[key] = true

		before := int(w.dec.InputOffset())
		value, err := w.dec.Token()
		if err != nil {
			return err
		}
		var valuePath []string
		if path != nil {
			valuePath = append(path, key)
		}
		if patchOp {
			valueText, isString := value.(string)
			switch key {
			case "path":
				if isString {
					pointer = jsonPointerSegments(valueText)
				}
				ambiguousValue = ambiguousValue || repeated
			case "value":
				valuePath = []string{}
				ambiguousValue = ambiguousValue || repeated
			case "op":
				// A copy or move can expose a folded annotation through any ancestor.
				w.preventFolding = w.preventFolding || valueText == "copy" || valueText == "move"
			}
		}
		if err := w.walk(value, before, valuePath, false); err != nil {
			return err
		}
	}
	if _, err := w.dec.Token(); err != nil {
		return err
	}
	if patchOp {
		// Filter in place to keep spans in the order the decoder visited them.
		kept := slices.DeleteFunc(w.spans[firstSpan:], func(span annotationSpan) bool {
			needed := span.prefixNeeded
			return ambiguousValue || pointer == nil || len(pointer) < needed ||
				!slices.Equal(pointer[len(pointer)-needed:], lastAppliedPath[:needed])
		})
		w.spans = w.spans[:firstSpan+len(kept)]
	}
	return nil
}

var pointerUnescaper = strings.NewReplacer("~1", "/", "~0", "~")

func jsonPointerSegments(pointer string) []string {
	if pointer == "" {
		return []string{}
	}
	path, valid := strings.CutPrefix(pointer, "/")
	if !valid {
		return nil
	}
	segments := strings.Split(path, "/")
	for i, segment := range segments {
		for rest := segment; ; {
			_, after, found := strings.Cut(rest, "~")
			if !found {
				break
			}
			if after == "" || (after[0] != '0' && after[0] != '1') {
				return nil
			}
			rest = after[1:]
		}
		segments[i] = pointerUnescaper.Replace(segment)
	}
	return segments
}
