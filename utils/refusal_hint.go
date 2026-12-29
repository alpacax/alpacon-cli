package utils

import (
	"fmt"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// MaxServerHintBytes is the most a server hint may take: the server keeps its
// own hints within it, and the CLI cuts anything longer, since nothing between
// the server and this process is trusted to have kept it.
const MaxServerHintBytes = 256

// MaxWaitHintBytes bounds the hint of a command that waits for approval, which can join
// general guidance and specific advice and so runs longer than a refusal's.
const MaxWaitHintBytes = 1024

// hintCarrier is implemented by an error that carries the "hint" a coded
// 402/403/405/429 refusal sent beside "code": one sentence or two from the
// server saying what the caller can do next.
type hintCarrier interface {
	ErrorHint() string
}

// nextActionCarrier is an error that names its own next step, such as an MFA link.
type nextActionCarrier interface{ ErrorNextAction() NextAction }

// SanitizeServerHint makes a server hint safe to print on one terminal line:
// escape sequences, format characters and control characters (newlines
// included) are removed, surrounding space is trimmed, and the result is cut
// to MaxServerHintBytes without splitting a character.
func SanitizeServerHint(hint string) string {
	clean, _ := SanitizeServerHintWithTruncation(hint)
	return clean
}

// SanitizeServerHintWithTruncation sanitizes a hint and reports whether the byte limit shortened it.
func SanitizeServerHintWithTruncation(hint string) (string, bool) {
	return sanitizeHint(hint, MaxServerHintBytes)
}

// SanitizeWaitHint is SanitizeServerHint for a command that waits for approval, cut to MaxWaitHintBytes.
func SanitizeWaitHint(hint string) string {
	clean, _ := sanitizeHint(hint, MaxWaitHintBytes)
	return clean
}

func sanitizeHint(hint string, limit int) (string, bool) {
	clean := strings.TrimSpace(SanitizeTerminalText(strings.ToValidUTF8(hint, "")))
	if len(clean) <= limit {
		return clean, false
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(clean[cut]) {
		cut--
	}
	return strings.TrimSpace(clean[:cut]), true
}

// IsRefusalStatus reports whether statusCode is one the server answers a
// coded refusal with, the only responses whose "hint" is the server's
// guidance rather than a request field of that name.
func IsRefusalStatus(statusCode int) bool {
	switch statusCode {
	case http.StatusPaymentRequired, http.StatusForbidden, http.StatusMethodNotAllowed, http.StatusTooManyRequests:
		return true
	}
	return false
}

// IsRefusalResponse reports whether a response with statusCode and the decoded
// body fields is a coded refusal: any refusal status, or a 409 whose body
// carries a string "reason_class", the held answer to a command sent before the
// previous step of its execution plan finished. Any other 409 is a conflict
// whose fields are request fields.
func IsRefusalResponse(statusCode int, fields map[string]any) bool {
	if IsRefusalStatus(statusCode) {
		return true
	}
	if statusCode != http.StatusConflict {
		return false
	}
	_, ok := fields["reason_class"].(string)
	return ok
}

// ParseRefusalHint returns the "hint" string a refusal body (IsRefusalResponse)
// carries, sanitized (SanitizeServerHint), or "" when there is none or nothing
// printable is left of it. A server that predates the field sends none. A
// request that does not go through the shared client reads its refusal's
// hint here, so its error can carry one too.
func ParseRefusalHint(body []byte, statusCode int) string {
	parsed, ok := DecodeErrorObject(body)
	if !ok || !IsRefusalResponse(statusCode, parsed) {
		return ""
	}
	value, _ := parsed["hint"].(string)
	return SanitizeServerHint(value)
}

// RefusalHint returns the sanitized hint the first error in err's chain that
// carries one holds, or "" when none does.
func RefusalHint(err error) string {
	if hints := refusalHints(err); len(hints) > 0 {
		return hints[0]
	}
	return ""
}

// KeepsOwnWording reports whether a caller must print err as it is and not reword it by its code:
// it carries the server's hint, or it warns that a write may have landed.
func KeepsOwnWording(err error) bool { return IsOutcomeUnknown(err) || RefusalHint(err) != "" }

// refusalHints returns every distinct sanitized hint in err's chain, in chain
// order. An error that joins several refusals, such as a batch in which more
// than one item was refused, can carry more than one; the same hint on several
// of them counts once.
func refusalHints(err error) []string {
	var hints []string
	seen := map[string]bool{}
	leaf := func(e error) bool { return isOutcomeMark(e) || isHintReplaced(e) }
	for e := range walkErrors(err, leaf) {
		carrier, ok := e.(hintCarrier)
		if !ok {
			continue
		}
		if hint := SanitizeServerHint(carrier.ErrorHint()); hint != "" && !seen[hint] {
			seen[hint] = true
			hints = append(hints, hint)
		}
	}
	return hints
}

const refusalNextDescription = "Where the server says to check on this refusal"

// GatePlan is the "gate" of a plan refusal, whose own message already states
// when its limit resets, so no Retry-After action is added for it.
const GatePlan = "plan"

// nextCarrier is implemented by an error that carries a refusal's "next" path.
type nextCarrier interface {
	ErrorNext() string
}

// tokenNextCarrier is implemented by an error whose request went out under an
// API token, which the path "next" names may refuse.
type tokenNextCarrier interface {
	ErrorNextUnderAPIToken() bool
}

// apiPathArgumentPattern matches a path whose every segment is plain characters that
// no shell, terminal or URL parser reads differently, with no "." or ".." segment.
var apiPathArgumentPattern = regexp.MustCompile(`^(/[A-Za-z0-9_~-][A-Za-z0-9_.~-]*)+/?$`)

// isSafeAPIPathArgument reports whether path is safe to hand to `alpacon api` as
// one shell word: within MaxServerHintBytes and matching apiPathArgumentPattern.
func isSafeAPIPathArgument(path string) bool {
	return len(path) <= MaxServerHintBytes && apiPathArgumentPattern.MatchString(path)
}

// ParseRefusalNext returns the "next" string a refusal body (IsRefusalResponse)
// carries, or "" on any other response, where a field of that name is a request field.
func ParseRefusalNext(body []byte, statusCode int) string {
	parsed, ok := DecodeErrorObject(body)
	if !ok || !IsRefusalResponse(statusCode, parsed) {
		return ""
	}
	next, _ := parsed["next"].(string)
	return next
}

// refusalNext returns the first "next" in err's chain and whether its request
// used an API token, or "" when there is none or it is not a path safe to hand
// to `alpacon api` as one shell word.
func refusalNext(err error) (next string, underAPIToken bool) {
	for e := range answerChain(err) {
		carrier, ok := e.(nextCarrier)
		if !ok {
			continue
		}
		next := carrier.ErrorNext()
		if next == "" {
			continue
		}
		if !isSafeAPIPathArgument(next) {
			return "", false
		}
		tokenCarrier, ok := e.(tokenNextCarrier)
		return next, ok && tokenCarrier.ErrorNextUnderAPIToken()
	}
	return "", false
}

// RefusalNextActions returns server hints, status paths, retry delays, held approvals and local follow-up actions.
// A refusal's "next" is text only under an API token because that path may reject it.
func RefusalNextActions(err error) []NextAction {
	if outcome := refusalOutcome(err); outcome.executable() {
		return []NextAction{outcome.action(false)}
	}
	return legacyRefusalNextActions(err)
}

func legacyRefusalNextActions(err error) []NextAction {
	var actions []NextAction
	for _, hint := range refusalHints(err) {
		actions = append(actions, NextAction{Description: hint})
	}
	switch next, underAPIToken := refusalNext(err); {
	case next == "":
	case underAPIToken:
		actions = append(actions, NextAction{Description: refusalNextDescription + ", which an API token cannot read: " + next})
	default:
		actions = append(actions, NextAction{Command: "alpacon api " + next, Description: refusalNextDescription})
	}
	gate, _ := ParseErrorGateAndMissing(err)
	if wait := RetryAfter(err); wait > 0 && gate != "" && gate != GatePlan && !IsOutcomeUnknown(err) {
		actions = append(actions, NextAction{Description: fmt.Sprintf("Retry after %ds", retryAfterSeconds(wait))})
	}
	actions = append(actions, heldNextActions(err)...)
	for cause := range errorChain(err) {
		if carrier, ok := cause.(nextActionCarrier); ok {
			action := carrier.ErrorNextAction()
			if fresh, ok := carrier.(mfaFresh); ok {
				action = MFAFreshAction(err, RetryAfter(fresh.error)) // err may name the rerun step outside it
			}
			if !slices.ContainsFunc(actions, action.equal) {
				actions = append(actions, action)
			}
		}
	}
	return actions
}

// CarriesNextAction reports whether any error in err's chain, a joined one's included, names its
// own next step, which a caller rewording the failure would drop.
func CarriesNextAction(err error) bool {
	for cause := range errorChain(err) {
		if _, ok := cause.(nextActionCarrier); ok {
			return true
		}
	}
	return false
}

// Reword returns an error that reads as message and keeps err in its chain,
// for a call site that words a failure itself: the Cli* error helpers still
// find err's server hint and print it under message, and err's code still
// reads through ParseErrorResponse.
func Reword(err error, message string) error {
	return &rewordedError{message: message, err: err}
}

type rewordedError struct {
	message string
	err     error
}

func (e *rewordedError) Error() string { return e.message }
func (e *rewordedError) Unwrap() error { return e.err }

// ReplaceHint returns an error that reads as message in place of err's server
// hint, which neither output format shows. The rest of err still reads through
// the chain. Use it only where the hint the server sends for a code names a
// step this route refuses; Reword keeps the hint.
func ReplaceHint(err error, message string) error {
	return &hintReplacedError{rewordedError{message: message, err: err}}
}

type hintReplacedError struct{ rewordedError }

func (e *hintReplacedError) ErrorFields() map[string]any {
	fields := maps.Clone(serverErrorFields(e.err))
	delete(fields, "hint")
	return fields
}

func isHintReplaced(err error) bool {
	_, ok := err.(*hintReplacedError)
	return ok
}

// PrintRefusalHints writes err's refusal guidance to w, one "Hint:" line per
// RefusalNextActions entry, for output written outside the Cli* helpers.
func PrintRefusalHints(w io.Writer, err error) { Stdio.PrintRefusalHints(w, err) }

// PrintRefusalHints is the package-level PrintRefusalHints in s's color.
func (s *IOStreams) PrintRefusalHints(w io.Writer, err error) { s.printRefusalNextActions(w, err) }

// HintOnly returns an error that reads as message and carries refusal's hint,
// sanitized, and nothing else of it: no code, no status, no wrapped error. A
// timeout uses it to keep the guidance of the refusal its last poll got while
// staying a timeout to everything that classifies errors, such as the
// work-session gate or an MFA retry. Without a hint on refusal it is a plain
// error.
func HintOnly(message string, refusal error) error {
	return &hintOnlyError{message: message, hint: RefusalHint(refusal)}
}

type hintOnlyError struct {
	message, hint string
}

func (e *hintOnlyError) Error() string     { return e.message }
func (e *hintOnlyError) ErrorHint() string { return e.hint }

// RawTerminalHintLines renders err's refusal guidance for a terminal that may
// be in raw mode, where a bare newline leaves the cursor where it stood: one
// "Hint:" line per RefusalNextActions entry, each ending in \r\n.
func RawTerminalHintLines(err error) string { return Stdio.RawTerminalHintLines(err) }

// RawTerminalHintLines is the package-level RawTerminalHintLines in s's color.
func (s *IOStreams) RawTerminalHintLines(err error) string {
	var sb strings.Builder
	s.printRefusalLines(&sb, err, "\r\n")
	return sb.String()
}

// refusalErrorIn returns the first argument that is an error carrying refusal
// guidance, so the Cli* error helpers can print it under the line they render
// that error into.
func refusalErrorIn(args []any) error {
	for _, arg := range args {
		if err, ok := arg.(error); ok && (HasRefusalOutcome(err) || len(RefusalNextActions(err)) > 0) {
			return err
		}
	}
	return nil
}

// printRefusalNextActions writes err's refusal guidance, one "Hint:" line per
// action. Nothing is written for an error that carries none.
func (s *IOStreams) printRefusalNextActions(w io.Writer, err error) {
	s.printRefusalLines(w, err, "\n")
}

func (s *IOStreams) printRefusalLines(w io.Writer, err error, newline string) {
	outcome := refusalOutcome(err)
	if outcome.executable() {
		for _, hint := range refusalHints(err) {
			_, _ = fmt.Fprintf(w, "%s %s%s", s.Yellow("Hint:"), hint, newline)
		}
	} else {
		for _, action := range legacyRefusalNextActions(err) {
			_, _ = fmt.Fprintf(w, "%s %s%s", s.Yellow("Hint:"), action.PlainText(), newline)
		}
	}
	s.refusalOutcomeLines(w, outcome, newline)
}
