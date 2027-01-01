package apicmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/alpacax/alpacon-cli/api/mfa"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/aiagent"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

var (
	isStdoutTerminal = func() bool { return term.IsTerminal(int(os.Stdout.Fd())) }
)

type options struct {
	Endpoint  string
	Method    string
	MethodSet bool
	Fields    []fieldInput
	Headers   []string
	Input     string
	Include   bool
	Silent    bool
	Verbose   bool
}

type httpStatusError struct {
	status     int
	location   string
	body       []byte
	retryAfter time.Duration
	cause      error // a response read error or the MFA handling that ended on this response
	writeErr   error

	outcomeUnknown bool
}

// mfaRequiredError is a response refused for MFA; status and retryAfter let a 429 among them be
// waited out rather than resent.
type mfaRequiredError struct {
	hint       string
	status     int
	retryAfter time.Duration
}

func newMFARequiredError(response *client.RawResponse) mfaRequiredError {
	return mfaRequiredError{
		hint:       utils.ParseRefusalHint(response.Body, response.StatusCode),
		status:     response.StatusCode,
		retryAfter: utils.RetryAfterFromHeader(response.Header),
	}
}

// unprocessedResponseError marks a retried response the server did not act on
// (429 or 503), so the MFA wait rides through it.
type unprocessedResponseError struct {
	status     int
	retryAfter time.Duration
}

type fieldFlag struct {
	fields *[]fieldInput
	typed  bool
}

// preparedRequest is everything runAPI needs to send: request preparation and
// local validation are done, so the client is built only for a request that
// is already known to be well formed.
type preparedRequest struct {
	Method  string
	Path    string
	Body    []byte
	Headers http.Header
}

func newHTTPStatusError(response *client.RawResponse) *httpStatusError {
	statusErr := &httpStatusError{
		status:     response.StatusCode,
		body:       response.Body,
		retryAfter: utils.RetryAfterFromHeader(response.Header),

		outcomeUnknown: response.OutcomeUnknown,
	}
	if response.StatusCode >= http.StatusMultipleChoices && response.StatusCode < http.StatusBadRequest {
		statusErr.location = utils.RedactURL(safeTerminal(response.Header.Get("Location")))
	}
	return statusErr
}

func (e *httpStatusError) Error() string { return fmt.Sprintf("HTTP %d", e.status) }
func (e *httpStatusError) Unwrap() error { return e.cause }

func (e *httpStatusError) report(message string) error {
	if e.outcomeUnknown {
		return utils.MarkOutcomeUnknown(errors.New(message))
	}
	return errors.New(message)
}

func (e *httpStatusError) exitError() error {
	var cause error
	if e.outcomeUnknown {
		cause = utils.MarkOutcomeUnknown(e)
	}
	exit := utils.NewFailureExitErrorFunc(utils.ExitCodeGeneralError, e.failure, e.printTable, cause)
	return utils.WithOutputError(exit, e.writeErr)
}

func (e *httpStatusError) errorCode() string {
	if body, ok := utils.DecodeErrorObject(e.body); ok {
		if code, ok := body["code"].(string); ok && utils.IsServerErrorCode(code) {
			return code
		}
	}
	return utils.HTTPErrorCode(e.status)
}

func (e *httpStatusError) failure() utils.Failure {
	message := e.Error()
	if e.location != "" {
		message += "; redirect to " + e.location + " not followed"
	}
	if e.cause != nil {
		message = e.cause.Error()
	}
	report := e.cause
	if !utils.IsOutcomeUnknown(report) {
		report = e.report(message)
	}
	return utils.Failure{
		ErrorCode:   e.errorCode(),
		Err:         report,
		Message:     report.Error(),
		Operation:   "api",
		HTTPStatus:  e.status,
		RetryAfter:  e.retryAfter,
		NextActions: utils.RefusalNextActions(e.cause),
	}
}

func (e *httpStatusError) printTable(w io.Writer, s *utils.IOStreams) {
	status := error(e)
	if !utils.IsOutcomeUnknown(e.cause) { // a marked cause states the warning on its own line
		status = e.report(e.Error())
	}
	_, _ = fmt.Fprintln(w, status)
	if e.location != "" {
		_, _ = fmt.Fprintf(w, "redirect to %s not followed\n", e.location)
	}
	if e.cause == nil {
		return
	}
	causeErr, _ := utils.NewExitErrorWithCode(utils.ExitCodeGeneralError, "%s", e.cause).(*utils.ExitError)
	s.FprintExitError(w, causeErr)
}

func (e unprocessedResponseError) Error() string       { return fmt.Sprintf("HTTP %d", e.status) }
func (e unprocessedResponseError) HTTPStatusCode() int { return e.status }

// RetryAfter is the delay the response asked for; the MFA wait honors it, bounded.
func (e unprocessedResponseError) RetryAfter() time.Duration { return e.retryAfter }

func (mfaRequiredError) Error() string       { return "MFA required" }
func (mfaRequiredError) ErrorCode() string   { return utils.AuthMFARequired }
func (mfaRequiredError) ErrorSource() string { return "" }

// ErrorHint is the server's own guidance; an agent gets the MFA link after it.
func (e mfaRequiredError) ErrorHint() string { return e.hint }

func (e mfaRequiredError) HTTPStatusCode() int { return e.status }

func (e mfaRequiredError) RetryAfter() time.Duration { return e.retryAfter }

func (f *fieldFlag) String() string { return "" }
func (f *fieldFlag) Type() string   { return "field" }
func (f *fieldFlag) Set(value string) error {
	*f.fields = append(*f.fields, fieldInput{Raw: value, Typed: f.typed})
	return nil
}

func NewAPICmd(newAPIClient func() (*client.AlpaconClient, error)) *cobra.Command {
	var opts options
	cmd := &cobra.Command{
		Use:   "api ENDPOINT",
		Short: "Send a request to the Alpacon API",
		Long: "Send a request to the Alpacon API. ENDPOINT is a path on the current workspace—an absolute URL is refused.\n" +
			"Without -X, the method is POST with -f, -F, or --input and GET otherwise.\n" +
			"Use -X GET to send fields in the query string. The same applies to HEAD and requests with --input.\n" +
			"Otherwise, fields form the JSON body.\n\n" +
			"A non-2xx response's body is still printed to stdout, while `HTTP <code>` (an error envelope under --output json)\n" +
			"goes to stderr and the command exits 1.\n" +
			"An MFA-required response opens the workspace MFA link and retries once MFA completes, like other commands—unless\n" +
			"the request carries its own -H Authorization header.",
		Example: `  alpacon api /api/iam/users/
  alpacon api -i /api/iam/users/-/

  # Use -X GET to filter by name
  alpacon api -X GET -f name=my-server /api/servers/servers/

  # Without -X, fields imply POST
  alpacon api -F name=my-server /api/servers/servers/`,
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 {
				return utils.NewUsageExitError("expected one ENDPOINT")
			}
			opts.Endpoint = args[0]
			opts.MethodSet = cmd.Flags().Changed("method")
			request, code, err := prepareRequest(opts, cmd.InOrStdin())
			if err != nil {
				return utils.NewExitErrorWithCode(code, "%s", err)
			}
			ac, err := newAPIClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s", err)
			}
			code, err = runAPI(ac, opts, request, cmd.OutOrStdout(), cmd.ErrOrStderr())
			if err != nil {
				if exitErr, ok := errors.AsType[*utils.ExitError](err); ok {
					return exitErr
				}
				if statusErr, ok := errors.AsType[*httpStatusError](err); ok {
					return statusErr.exitError()
				}
				return utils.NewExitErrorWithCode(code, "%s", err)
			}
			return nil
		}),
	}
	cmd.Flags().StringVarP(&opts.Method, "method", "X", "", "HTTP method (POST with -f, -F, or --input, otherwise GET)")
	cmd.Flags().VarP(&fieldFlag{fields: &opts.Fields}, "raw-field", "f", "String field (key=value)")
	cmd.Flags().VarP(&fieldFlag{fields: &opts.Fields, typed: true}, "field", "F", "Typed field (key=value)")
	cmd.Flags().StringArrayVarP(&opts.Headers, "header", "H", nil, "Request header (key:value; Host, Transfer-Encoding, Trailer, Content-Length unsupported)")
	cmd.Flags().StringVar(&opts.Input, "input", "", "Request body file (- for stdin)")
	cmd.Flags().BoolVarP(&opts.Include, "include", "i", false, "Include response headers")
	cmd.Flags().BoolVar(&opts.Silent, "silent", false, "Suppress response body")
	cmd.Flags().BoolVar(&opts.Verbose, "verbose", false, "Print request and response headers to stderr")
	return cmd
}

// checkSingleStdinConsumer refuses more than one reader of stdin: two `-F
// k=@-` fields, or a `-F k=@-` field together with `--input -`. Stdin can
// only be read once, so a second consumer would silently see nothing.
func checkSingleStdinConsumer(opts options) error {
	consumers := 0
	for _, field := range opts.Fields {
		if !field.Typed {
			continue
		}
		_, value, hasValue := strings.Cut(field.Raw, "=")
		if hasValue && value == "@-" {
			consumers++
		}
	}
	if opts.Input == "-" {
		consumers++
	}
	if consumers > 1 {
		return fmt.Errorf("only one field can be read from standard input")
	}
	return nil
}

// prepareRequest runs every check and read that needs no client: endpoint,
// header, and field validation, the @file/@- and --input reads, and the
// Content-Length check. It fails before newAPIClient can make a network call
// or refresh a token, so a usage error never constructs a client.
func prepareRequest(opts options, stdin io.Reader) (preparedRequest, int, error) {
	path, err := client.NormalizeRawEndpoint(opts.Endpoint)
	if err != nil {
		return preparedRequest{}, utils.ExitCodeUsageError, err
	}
	if err := checkSingleStdinConsumer(opts); err != nil {
		return preparedRequest{}, utils.ExitCodeUsageError, err
	}
	fields, err := parseFields(opts.Fields, stdin)
	if err != nil {
		return preparedRequest{}, utils.ExitCodeUsageError, err
	}
	method := strings.ToUpper(opts.Method)
	if method == "" {
		method = http.MethodGet
	}
	if !opts.MethodSet && (len(opts.Fields) > 0 || opts.Input != "") {
		method = http.MethodPost
	}
	if !isToken(method) {
		return preparedRequest{}, utils.ExitCodeUsageError, fmt.Errorf("invalid method")
	}
	var body []byte // read whole so a stale-401 renewal can replay it
	if opts.Input != "" {
		if opts.Input == "-" {
			body, err = io.ReadAll(stdin)
		} else {
			body, err = os.ReadFile(opts.Input)
		}
		if err != nil {
			return preparedRequest{}, utils.ExitCodeUsageError, err
		}
	}
	queryFields := method == http.MethodGet || method == http.MethodHead || opts.Input != ""
	if queryFields && len(fields) > 0 {
		path, err = addFieldsToQuery(path, fields)
		if err != nil {
			return preparedRequest{}, utils.ExitCodeUsageError, err
		}
	} else if len(fields) > 0 {
		body, err = json.Marshal(fields)
		if err != nil {
			return preparedRequest{}, utils.ExitCodeUsageError, err
		}
	}
	requestHeaders, err := parseHeaders(opts.Headers)
	if err != nil {
		return preparedRequest{}, utils.ExitCodeUsageError, err
	}
	if err := client.ValidateRawRequestHeaders(method, requestHeaders); err != nil {
		return preparedRequest{}, utils.ExitCodeUsageError, err
	}
	_, contentTypeSet := requestHeaders["Content-Type"]
	if len(fields) > 0 && !queryFields && !contentTypeSet {
		requestHeaders.Set("Content-Type", "application/json")
	}
	return preparedRequest{Method: method, Path: path, Body: body, Headers: requestHeaders}, 0, nil
}

func runAPI(ac *client.AlpaconClient, opts options, request preparedRequest, stdout, stderr io.Writer) (int, error) {
	response, err := sendAPIRequest(ac, opts, request, stderr)
	if err != nil {
		return utils.ExitCodeGeneralError, err
	}

	if mfaRequired, _ := refusalForMFA(response); mfaRequired && !response.OutcomeUnknown && request.Headers.Get("Authorization") == "" {
		// The MFA wait retries the request once a second for minutes. Under -v only
		// the attempt that ends it is shown: the refused ones in between repeat the
		// first exchange, which is already on stderr.
		var lastAttempt bytes.Buffer
		// An attempt with no complete response must not render the response held
		// from an earlier attempt.
		var noResponse bool
		retry := func() error {
			lastAttempt.Reset()
			retried, sendErr := sendAPIRequest(ac, opts, request, &lastAttempt)
			noResponse = sendErr != nil
			if sendErr != nil {
				return utils.MarkSubmission(sendErr)
			}
			response = retried
			if response.OutcomeUnknown {
				return utils.MarkOutcomeUnknown(newHTTPStatusError(response))
			}
			mfaRequired, issuedStep := refusalForMFA(response)
			// A complete 429 or 503 arrives without an error. Tag the status so the wait can ride
			// through it; an agent has no wait, so its MFA refusal stays one and keeps its hint.
			unprocessed := response.StatusCode == http.StatusTooManyRequests || response.StatusCode == http.StatusServiceUnavailable
			if unprocessed && (!mfaRequired || !utils.Stdio.AgentMode()) {
				return utils.MarkSubmission(unprocessedResponseError{status: response.StatusCode, retryAfter: utils.RetryAfterFromHeader(response.Header)})
			}
			if issuedStep {
				return newHTTPStatusError(response)
			}
			if mfaRequired {
				return utils.MarkSubmission(newMFARequiredError(response))
			}
			return nil
		}
		refusal := newMFARequiredError(response)
		handleErr := utils.HandleCommonErrors(utils.MarkSubmission(refusal), "", mfa.WorkspaceErrorCallbacks(ac, retry))
		if exitErr, ok := errors.AsType[*utils.ExitError](handleErr); ok {
			return exitErr.Code, exitErr
		}
		if _, err := stderr.Write(lastAttempt.Bytes()); err != nil {
			return utils.ExitCodeGeneralError, err
		}
		// A wait that ended on the server's own 429 or 503 reports that response
		// the way any other non-2xx answer is reported, below.
		if handleErr != nil && noResponse {
			return utils.ExitCodeGeneralError, handleErr
		}
		_, unprocessed := errors.AsType[unprocessedResponseError](handleErr)
		_, issuedRefusal := errors.AsType[*httpStatusError](handleErr)
		if handleErr != nil && !unprocessed && !issuedRefusal {
			statusErr := newHTTPStatusError(response)
			statusErr.cause = handleErr
			statusErr.writeErr = writeAPIResponse(opts, response, stdout)
			return utils.ExitCodeGeneralError, statusErr
		}
	}

	if !response.OutcomeUnknown { // the body answers a redirect hop, not the write
		utils.SignalResponse(response.StatusCode, response.Body, ac)
	}
	writeErr := writeAPIResponse(opts, response, stdout)
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices || (writeErr != nil && response.OutcomeUnknown) {
		statusErr := newHTTPStatusError(response)
		statusErr.writeErr = writeErr
		return utils.ExitCodeGeneralError, statusErr
	}
	if writeErr != nil && response.WriteRequest {
		writeErr = utils.MutationOutputError(writeErr, utils.Failure{
			Operation: "api",
			Message:   fmt.Sprintf("The server returned HTTP %d for the %s request", response.StatusCode, request.Method),
		})
	}
	if response.WriteRequest && !response.OutcomeUnknown {
		if pending := utils.ParsePendingWrite(ac, response.StatusCode, response.Body); pending != nil {
			noticeErr := pending.WriteNotice(stderr, pending.Error())
			if writeErr != nil {
				return utils.ExitCodeGeneralError, utils.WithOutputError(writeErr, noticeErr)
			}
			return utils.ExitCodePendingApproval, utils.WithOutputError(utils.NewSilentExitError(utils.ExitCodePendingApproval), noticeErr)
		}
	}
	if writeErr != nil {
		return utils.ExitCodeGeneralError, writeErr
	}
	return 0, nil
}

// sendAPIRequest writes nothing to stdout, so an MFA retry never prints two bodies.
func sendAPIRequest(ac *client.AlpaconClient, opts options, request preparedRequest, stderr io.Writer) (*client.RawResponse, error) {
	if opts.Verbose {
		if err := printRequest(stderr, ac, request.Method, request.Path, request.Headers); err != nil {
			return nil, err
		}
	}
	var reader io.Reader
	if request.Body != nil {
		reader = bytes.NewReader(request.Body)
	}
	response, err := ac.SendRawRequest(request.Method, request.Path, reader, request.Headers)
	if err != nil {
		if response != nil {
			statusErr := newHTTPStatusError(response)
			statusErr.cause = err
			if response.OutcomeUnknown {
				return nil, utils.MarkOutcomeUnknown(statusErr) // so no retry loop resends the write
			}
			return nil, statusErr
		}
		return nil, err
	}
	if opts.Verbose {
		if err := printResponseHeaders(stderr, response); err != nil {
			return nil, err
		}
	}
	return response, nil
}

func refusalForMFA(response *client.RawResponse) (required, issuedStep bool) {
	if response.StatusCode >= http.StatusOK && response.StatusCode < http.StatusMultipleChoices {
		return false, false
	}
	parsed, ok := utils.DecodeErrorObject(response.Body)
	if !ok {
		return false, false
	}
	code, _ := parsed["code"].(string)
	issuedStep = utils.ParseRefusalOutcome(parsed, response.StatusCode).HasStep()
	return code == utils.AuthMFARequired && !issuedStep, issuedStep
}

func writeAPIResponse(opts options, response *client.RawResponse, stdout io.Writer) error {
	stdout = utils.TrackOutput(stdout)
	if opts.Include {
		if err := printResponseHeaders(stdout, response); err != nil {
			return err
		}
	}
	if !opts.Silent && len(response.Body) > 0 {
		output := response.Body
		if isStdoutTerminal() {
			contentType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
			if contentType == "application/json" || strings.HasSuffix(contentType, "+json") {
				var formatted bytes.Buffer
				if json.Indent(&formatted, output, "", "  ") == nil {
					formatted.WriteByte('\n')
					output = formatted.Bytes()
				}
			}
			output = []byte(utils.SanitizeTerminalBlockKeepingTabs(string(output)))
		}
		if _, err := stdout.Write(output); err != nil {
			return err
		}
	}
	return nil
}

func parseHeaders(raw []string) (http.Header, error) {
	result := make(http.Header)
	for _, entry := range raw {
		name, value, ok := strings.Cut(entry, ":")
		if !ok || !isToken(name) || !validHeaderValue(value) {
			return nil, fmt.Errorf("invalid header")
		}
		result.Add(name, strings.TrimSpace(value))
	}
	return result, nil
}

// isToken checks the RFC 7230 token grammar shared by a header name and an
// HTTP method: net/http applies the same rule to both.
func isToken(name string) bool {
	if name == "" {
		return false
	}
	for i := range len(name) {
		char := name[i]
		if (char >= 'A' && char <= 'Z') || (char >= 'a' && char <= 'z') || (char >= '0' && char <= '9') || strings.ContainsRune("!#$%&'*+-.^_`|~", rune(char)) {
			continue
		}
		return false
	}
	return true
}

func validHeaderValue(value string) bool {
	for i := range len(value) {
		char := value[i]
		if (char < 0x20 && char != '\t') || char == 0x7f {
			return false
		}
	}
	return true
}

func addFieldsToQuery(path string, fields map[string]any) (string, error) {
	parsed, err := url.Parse(path)
	if err != nil {
		return "", err
	}
	query := make(url.Values)
	for key, value := range fields {
		appendQueryField(query, key, value)
	}
	if parsed.RawQuery != "" {
		parsed.RawQuery += "&"
	}
	parsed.RawQuery += query.Encode()
	if parsed.RawQuery == "" {
		parsed.ForceQuery = true
	}
	return parsed.String(), nil
}

func appendQueryField(query url.Values, key string, value any) {
	switch typed := value.(type) {
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for name := range typed {
			keys = append(keys, name)
		}
		sort.Strings(keys)
		for _, name := range keys {
			appendQueryField(query, key+"["+name+"]", typed[name])
		}
	case []any:
		for _, item := range typed {
			appendQueryField(query, key+"[]", item)
		}
	case nil:
		query.Add(key, "")
	default:
		query.Add(key, fmt.Sprint(typed))
	}
}

func printRequest(w io.Writer, ac *client.AlpaconClient, method, path string, header http.Header) error {
	header = header.Clone()
	aiagent.FromEnvironment().SetHeaders(header)
	if _, hasContentType := header["Content-Type"]; !hasContentType && (method == http.MethodPost || method == http.MethodPatch || method == http.MethodPut) {
		header.Set("Content-Type", "application/json")
	}
	if _, err := fmt.Fprintf(w, "%s %s HTTP/1.1\n", safeTerminal(method), safeTerminal(path)); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "Host: %s\n", safeTerminal(baseURLHost(ac.BaseURL))); err != nil {
		return err
	}
	if ac.AccessToken() != "" || ac.Token != "" || header.Get("Authorization") != "" {
		if _, err := io.WriteString(w, "Authorization: [REDACTED]\n"); err != nil {
			return err
		}
	}
	_, userAgentOverridden := header["User-Agent"]
	if ac.UserAgent != "" && !userAgentOverridden {
		if _, err := fmt.Fprintf(w, "User-Agent: %s\n", safeTerminal(ac.UserAgent)); err != nil {
			return err
		}
	}
	for _, name := range sortedHeaderNames(header) {
		if strings.EqualFold(name, "Authorization") {
			continue
		}
		values := header.Values(name)
		if isSensitiveHeader(name) {
			values = []string{"[REDACTED]"}
		}
		for _, value := range values {
			if _, err := fmt.Fprintf(w, "%s: %s\n", safeTerminal(name), safeTerminal(value)); err != nil {
				return err
			}
		}
	}
	_, err := io.WriteString(w, "\n")
	return err
}

func baseURLHost(baseURL string) string {
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Host == "" {
		return baseURL
	}
	return parsed.Host
}

func printResponseHeaders(w io.Writer, response *client.RawResponse) error {
	status := response.Status
	if !strings.HasPrefix(status, strconv.Itoa(response.StatusCode)) {
		status = fmt.Sprintf("%d %s", response.StatusCode, status)
	}
	if _, err := fmt.Fprintf(w, "%s %s\n", safeTerminal(response.Proto), safeTerminal(status)); err != nil {
		return err
	}
	for _, name := range sortedHeaderNames(response.Header) {
		values := response.Header.Values(name)
		if isSensitiveHeader(name) {
			values = []string{"[REDACTED]"}
		}
		for _, value := range values {
			if _, err := fmt.Fprintf(w, "%s: %s\n", safeTerminal(name), safeTerminal(value)); err != nil {
				return err
			}
		}
	}
	_, err := io.WriteString(w, "\n")
	return err
}

// isSensitiveHeader is the redaction list for both request and response
// headers, under both --verbose and -i/--include.
func isSensitiveHeader(name string) bool {
	return strings.EqualFold(name, "Authorization") || strings.EqualFold(name, "Proxy-Authorization") || strings.EqualFold(name, "Cookie") || strings.EqualFold(name, "Set-Cookie")
}

func safeTerminal(value string) string {
	clean, _ := utils.SanitizeTerminalBlock(value)
	return clean
}

func sortedHeaderNames(header http.Header) []string {
	names := make([]string, 0, len(header))
	for name := range header {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
