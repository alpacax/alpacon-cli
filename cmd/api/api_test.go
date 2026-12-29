package apicmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/config"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type apiRoundTripFunc func(*http.Request) (*http.Response, error)

func (f apiRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func apiTestClient(fn apiRoundTripFunc) *client.AlpaconClient {
	ac := &client.AlpaconClient{BaseURL: "https://workspace.example", HTTPClient: &http.Client{Transport: fn}, UserAgent: "alpacon-test"}
	ac.SetAccessToken("secret-token")
	return ac
}

func apiTestResponse(status int, contentType, body string) *http.Response {
	return &http.Response{Status: strings.TrimSpace(strings.Join([]string{strconv.Itoa(status), http.StatusText(status)}, " ")), StatusCode: status, Proto: "HTTP/1.1", Header: http.Header{"Content-Type": []string{contentType}, "X-Trace": []string{"trace-1"}}, Body: io.NopCloser(strings.NewReader(body))}
}

func apiTestClientFactory(fn apiRoundTripFunc) func() (*client.AlpaconClient, error) {
	return func() (*client.AlpaconClient, error) { return apiTestClient(fn), nil }
}

// executeAPI runs the api command in process and prints its ExitError the way cmd.Execute does.
func executeAPI(newClient func() (*client.AlpaconClient, error), stdin string, args ...string) (stdout, stderr string, err error) {
	var outBuf, errBuf bytes.Buffer
	command := NewAPICmd(newClient)
	command.SetArgs(args)
	command.SetIn(strings.NewReader(stdin))
	command.SetOut(&outBuf)
	command.SetErr(&errBuf)
	err = command.Execute()
	if exitErr, ok := errors.AsType[*utils.ExitError](err); ok {
		utils.FprintExitError(&errBuf, exitErr)
	}
	return outBuf.String(), errBuf.String(), err
}

// noClient stands in for a factory a usage error must never reach.
func noClient() (*client.AlpaconClient, error) { return nil, errors.New("no client in this test") }

// exitCodeOf is the exit cmd.Execute would take for err: 0 for nil.
func exitCodeOf(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		return 0
	}
	exitErr, ok := errors.AsType[*utils.ExitError](err)
	require.True(t, ok, "want a utils.ExitError, got %v", err)
	return exitErr.Code
}

// runAPITest chains prepareRequest and runAPI the way the command's Run does.
func runAPITest(ac *client.AlpaconClient, opts options, stdout, stderr io.Writer, stdin io.Reader) (int, error) {
	request, code, err := prepareRequest(opts, stdin)
	if err != nil {
		return code, err
	}
	return runAPI(ac, opts, request, stdout, stderr)
}

// runAPIInBubble runs runAPITest on synctest's fake clock, so the MFA wait's
// one-second retries pass at once; mfaTestServer's transport holds no socket.
func runAPIInBubble(t *testing.T, ac *client.AlpaconClient, opts options, stdout, stderr io.Writer) (code int, err error) {
	t.Helper()
	synctest.Test(t, func(*testing.T) {
		code, err = runAPITest(ac, opts, stdout, stderr, strings.NewReader(""))
	})
	return code, err
}

func TestRunAPI_MethodAndFieldRouting(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		opts       options
		wantMethod string
		wantQuery  string
		wantBody   string
	}{
		{"default get", options{Endpoint: "api/v1/x"}, "GET", "", ""},
		{"field post", options{Endpoint: "/api/v1/x", Fields: []fieldInput{{"name=one", false}}}, "POST", "", `{"name":"one"}`},
		{"explicit get", options{Endpoint: "/api/v1/x", Method: "GET", MethodSet: true, Fields: []fieldInput{{"name=one", false}}}, "GET", "name=one", ""},
		{"head query", options{Endpoint: "/api/v1/x", Method: "HEAD", MethodSet: true, Fields: []fieldInput{{"n=2", true}}}, "HEAD", "n=2", ""},
		{"input post", options{Endpoint: "/api/v1/x", Input: "-"}, "POST", "", "input"},
		{"input with query", options{Endpoint: "/api/v1/x", Input: "-", Fields: []fieldInput{{"n=2", true}}}, "POST", "n=2", "input"},
		{"existing query preserved", options{Endpoint: "/api/v1/x?q=hello%20world"}, "GET", "q=hello%20world", ""},
		{"existing query with field", options{Endpoint: "/api/v1/x?q=hello%20world", Method: "GET", MethodSet: true, Fields: []fieldInput{{"n=2", true}}}, "GET", "q=hello%20world&n=2", ""},
		{"gh nested query", options{Endpoint: "/api/v1/x", Method: "GET", MethodSet: true, Fields: []fieldInput{{"filter[name]=one", false}}}, "GET", "filter%5Bname%5D=one", ""},
		{"gh null query", options{Endpoint: "/api/v1/x", Method: "GET", MethodSet: true, Fields: []fieldInput{{"none=null", true}}}, "GET", "none=", ""},
		{"gh empty array query", options{Endpoint: "/api/v1/x", Method: "GET", MethodSet: true, Fields: []fieldInput{{"names[]", false}}}, "GET", "", ""},
		{"gh array query", options{Endpoint: "/api/v1/x", Method: "GET", MethodSet: true, Fields: []fieldInput{{"names[]=one", false}, {"names[]=two", false}}}, "GET", "names%5B%5D=one&names%5B%5D=two", ""},
		{"nested map query preserves parent", options{Endpoint: "/api/v1/x", Method: "GET", MethodSet: true, Fields: []fieldInput{{"filter[name]=demo", false}}}, "GET", "filter%5Bname%5D=demo", ""},
		{"nested array query preserves parent", options{Endpoint: "/api/v1/x", Method: "GET", MethodSet: true, Fields: []fieldInput{{"tags[]=one", false}, {"tags[]=two", false}}}, "GET", "tags%5B%5D=one&tags%5B%5D=two", ""},
		{"nested array of objects query preserves parent", options{Endpoint: "/api/v1/x", Method: "GET", MethodSet: true, Fields: []fieldInput{{"items[][name]=one", false}}}, "GET", "items%5B%5D%5Bname%5D=one", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			requests := 0
			ac := apiTestClient(func(r *http.Request) (*http.Response, error) {
				requests++
				assert.Equal(t, tc.wantMethod, r.Method)
				assert.Equal(t, "/api/v1/x", r.URL.Path)
				assert.Equal(t, tc.wantQuery, r.URL.RawQuery)
				var body []byte
				if r.Body != nil {
					body, _ = io.ReadAll(r.Body)
				}
				if strings.HasPrefix(tc.wantBody, "{") {
					assert.JSONEq(t, tc.wantBody, string(body))
				} else {
					assert.Equal(t, tc.wantBody, string(body))
				}
				return apiTestResponse(http.StatusNoContent, "", ""), nil
			})
			var stdout, stderr bytes.Buffer

			code, err := runAPITest(ac, tc.opts, &stdout, &stderr, strings.NewReader("input"))

			require.NoError(t, err)
			assert.Equal(t, 0, code)
			assert.Equal(t, 1, requests)
		})
	}
}

func TestRunAPI_HeaderOverridesDefaultContentType(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		want string
	}{
		{"nonempty", "text/plain"},
		{"empty", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ac := apiTestClient(func(r *http.Request) (*http.Response, error) {
				assert.Equal(t, tc.want, r.Header.Get("Content-Type"))
				return apiTestResponse(http.StatusNoContent, "", ""), nil
			})
			var stdout, stderr bytes.Buffer

			code, err := runAPITest(ac, options{Endpoint: "/x", Fields: []fieldInput{{"name=one", false}}, Headers: []string{"Content-Type: " + tc.want}}, &stdout, &stderr, strings.NewReader(""))

			require.NoError(t, err)
			assert.Equal(t, 0, code)
		})
	}
}

func TestRunAPI_HeaderOverridesDefaultContentTypeWithInputBody(t *testing.T) {
	t.Parallel()
	ac := apiTestClient(func(r *http.Request) (*http.Response, error) {
		assert.Equal(t, "text/csv", r.Header.Get("Content-Type"))
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		assert.Equal(t, "a,b\n1,2\n", string(body))
		return apiTestResponse(http.StatusNoContent, "", ""), nil
	})
	var stdout, stderr bytes.Buffer

	code, err := runAPITest(ac, options{Endpoint: "/x", Input: "-", Headers: []string{"Content-Type: text/csv"}}, &stdout, &stderr, strings.NewReader("a,b\n1,2\n"))

	require.NoError(t, err)
	assert.Equal(t, 0, code)
}

func TestRunAPI_HeaderOutputStripsTerminalControls(t *testing.T) {
	t.Parallel()
	ac := apiTestClient(func(r *http.Request) (*http.Response, error) {
		response := apiTestResponse(http.StatusOK, "text/plain", "body")
		response.Header.Set("X-Trace", "\x1b[31mtrace\x1b[0m")
		return response, nil
	})
	var stdout, stderr bytes.Buffer

	code, err := runAPITest(ac, options{Endpoint: "/x", Include: true, Verbose: true, Headers: []string{"X-Request: safe"}}, &stdout, &stderr, strings.NewReader(""))

	require.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.NotContains(t, stdout.String(), "\x1b")
	assert.NotContains(t, stderr.String(), "\x1b")
}

func TestRunAPI_VerboseRedactsSensitiveRequestAndResponseHeaders(t *testing.T) {
	t.Parallel()
	ac := apiTestClient(func(r *http.Request) (*http.Response, error) {
		response := apiTestResponse(http.StatusOK, "text/plain", "body")
		response.Header.Set("Set-Cookie", "session=response-secret")
		response.Header.Set("Proxy-Authorization", "Basic response-proxy-secret")
		response.Header.Set("Cookie", "session=response-cookie-secret")
		return response, nil
	})
	var stdout, stderr bytes.Buffer

	code, err := runAPITest(ac, options{Endpoint: "/x", Verbose: true, Headers: []string{
		"Proxy-Authorization: Basic proxy-secret",
		"Cookie: session=request-secret",
		"Set-Cookie: session=request-cookie-secret",
	}}, &stdout, &stderr, strings.NewReader(""))

	require.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Contains(t, stderr.String(), "Proxy-Authorization: [REDACTED]\n")
	assert.Contains(t, stderr.String(), "Cookie: [REDACTED]\n")
	assert.Contains(t, stderr.String(), "Set-Cookie: [REDACTED]\n")
	assert.NotContains(t, stderr.String(), "proxy-secret")
	assert.NotContains(t, stderr.String(), "request-secret")
	assert.NotContains(t, stderr.String(), "request-cookie-secret")
	assert.NotContains(t, stderr.String(), "response-secret")
	assert.NotContains(t, stderr.String(), "response-proxy-secret")
	assert.NotContains(t, stderr.String(), "response-cookie-secret")
}

func TestRunAPI_IncludeRedactsSensitiveResponseHeader(t *testing.T) {
	t.Parallel()
	ac := apiTestClient(func(r *http.Request) (*http.Response, error) {
		response := apiTestResponse(http.StatusOK, "text/plain", "body")
		response.Header.Set("Set-Cookie", "session=response-secret")
		response.Header.Set("Authorization", "Bearer response-auth-secret")
		response.Header.Set("Proxy-Authorization", "Basic response-proxy-secret")
		response.Header.Set("Cookie", "session=response-cookie-secret")
		return response, nil
	})
	var stdout, stderr bytes.Buffer

	code, err := runAPITest(ac, options{Endpoint: "/x", Include: true}, &stdout, &stderr, strings.NewReader(""))

	require.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Contains(t, stdout.String(), "Set-Cookie: [REDACTED]\n")
	assert.Contains(t, stdout.String(), "Authorization: [REDACTED]\n")
	assert.Contains(t, stdout.String(), "Proxy-Authorization: [REDACTED]\n")
	assert.Contains(t, stdout.String(), "Cookie: [REDACTED]\n")
	assert.NotContains(t, stdout.String(), "response-secret")
	assert.NotContains(t, stdout.String(), "response-auth-secret")
	assert.NotContains(t, stdout.String(), "response-proxy-secret")
	assert.NotContains(t, stdout.String(), "response-cookie-secret")
}

func TestRunAPI_VerboseHostLineUsesParsedHostOnly(t *testing.T) {
	t.Parallel()
	ac := apiTestClient(func(r *http.Request) (*http.Response, error) {
		return apiTestResponse(http.StatusNoContent, "", ""), nil
	})
	ac.BaseURL = "https://workspace.example/api/v1"
	var stdout, stderr bytes.Buffer

	code, err := runAPITest(ac, options{Endpoint: "/x", Verbose: true}, &stdout, &stderr, strings.NewReader(""))

	require.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Contains(t, stderr.String(), "Host: workspace.example\n")
}

func TestRunAPI_VerboseShowsDefaultRequestContentType(t *testing.T) {
	t.Parallel()
	ac := apiTestClient(func(r *http.Request) (*http.Response, error) {
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		return apiTestResponse(http.StatusNoContent, "", ""), nil
	})
	var stdout, stderr bytes.Buffer

	code, err := runAPITest(ac, options{Endpoint: "/x", Input: "-", Verbose: true}, &stdout, &stderr, strings.NewReader("input"))

	require.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Contains(t, stderr.String(), "Content-Type: application/json\n")
}

func TestRunAPI_VerboseShowsFinalUserAgentOnce(t *testing.T) {
	t.Parallel()
	ac := apiTestClient(func(r *http.Request) (*http.Response, error) {
		assert.Equal(t, "custom-agent", r.Header.Get("User-Agent"))
		return apiTestResponse(http.StatusNoContent, "", ""), nil
	})
	var stdout, stderr bytes.Buffer

	code, err := runAPITest(ac, options{Endpoint: "/x", Verbose: true, Headers: []string{"User-Agent: custom-agent"}}, &stdout, &stderr, strings.NewReader(""))

	require.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Equal(t, 1, strings.Count(stderr.String(), "User-Agent:"))
	assert.Contains(t, stderr.String(), "User-Agent: custom-agent\n")
	assert.NotContains(t, stderr.String(), "User-Agent: alpacon-test\n")
}

func TestRunAPI_SanitizesResponseBodyOnlyWhenStdoutIsTerminal(t *testing.T) {
	previous := isStdoutTerminal
	t.Cleanup(func() { isStdoutTerminal = previous })
	cases := []struct {
		name string
		ct   string
		body string
	}{
		{"json esc", "application/json", "{\"note\":\"\x1b[31mred\x1b[0m\"}"},
		{"text c1", "text/plain", "before\u009bafter"},
		{"text del", "text/plain", "before\x7fafter"},
		{"text bidi", "text/plain", "before\u202eafter"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ac := apiTestClient(func(r *http.Request) (*http.Response, error) {
				return apiTestResponse(http.StatusOK, tc.ct, tc.body), nil
			})

			isStdoutTerminal = func() bool { return true }
			var ttyOut, pipeErr bytes.Buffer
			_, err := runAPITest(ac, options{Endpoint: "/x"}, &ttyOut, &pipeErr, strings.NewReader(""))
			require.NoError(t, err)

			isStdoutTerminal = func() bool { return false }
			var pipeOut, ttyErr bytes.Buffer
			_, err = runAPITest(ac, options{Endpoint: "/x"}, &pipeOut, &ttyErr, strings.NewReader(""))
			require.NoError(t, err)

			assert.NotContains(t, ttyOut.String(), "\x1b")
			assert.NotContains(t, ttyOut.String(), "\u009b")
			assert.NotContains(t, ttyOut.String(), "\x7f")
			assert.NotContains(t, ttyOut.String(), "\u202e")
			assert.Equal(t, tc.body, pipeOut.String())
		})
	}
}

func TestRunAPI_TerminalBodyKeepsTabsWhileStrippingControls(t *testing.T) {
	previous := isStdoutTerminal
	t.Cleanup(func() { isStdoutTerminal = previous })
	isStdoutTerminal = func() bool { return true }

	cases := []struct {
		name string
		body string
		want string
	}{
		{"tsv body keeps tabs", "id\tname\n1\tweb\n", "id\tname\n1\tweb\n"},
		{"ansi escape inside tab segment", "a\x1b[31mb\tc", "ab\tc"},
		{"leading tab", "\tafter", "\tafter"},
		{"trailing tab", "before\t", "before\t"},
		{"consecutive tabs", "a\t\tb", "a\t\tb"},
		{"tab directly after escape", "\x1b\tx", "\tx"},
		{"other c0 controls stripped", "a\rb\x07c\x00d", "abcd"},
		{"newlines preserved", "line1\nline2\n", "line1\nline2\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ac := apiTestClient(func(r *http.Request) (*http.Response, error) {
				return apiTestResponse(http.StatusOK, "text/plain", tc.body), nil
			})
			var out bytes.Buffer
			_, err := runAPITest(ac, options{Endpoint: "/x"}, &out, &bytes.Buffer{}, strings.NewReader(""))
			require.NoError(t, err)
			assert.Equal(t, tc.want, out.String())
		})
	}
}

func TestRunAPI_FormatsJSONOnlyOnTerminalAndLeavesPipedOutputByteForByte(t *testing.T) {
	previous := isStdoutTerminal
	t.Cleanup(func() { isStdoutTerminal = previous })
	body := `{"a":1,"b":2}`
	ac := apiTestClient(func(r *http.Request) (*http.Response, error) {
		return apiTestResponse(http.StatusOK, "application/json", body), nil
	})

	isStdoutTerminal = func() bool { return true }
	var ttyOut bytes.Buffer
	_, err := runAPITest(ac, options{Endpoint: "/x"}, &ttyOut, &bytes.Buffer{}, strings.NewReader(""))
	require.NoError(t, err)
	assert.Equal(t, "{\n  \"a\": 1,\n  \"b\": 2\n}\n", ttyOut.String())

	isStdoutTerminal = func() bool { return false }
	var pipeOut bytes.Buffer
	_, err = runAPITest(ac, options{Endpoint: "/x"}, &pipeOut, &bytes.Buffer{}, strings.NewReader(""))
	require.NoError(t, err)
	assert.Equal(t, body, pipeOut.String())
}

func TestAPICommand_SilentPrintsNoBodyButStillReportsStatusOnError(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		status     int
		wantCode   int
		wantStderr string
	}{
		{"not found exits one with status line, no body", http.StatusNotFound, 1, fmt.Sprintf("HTTP %d\n", http.StatusNotFound)},
		{"ok prints nothing", http.StatusOK, 0, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			newClient := apiTestClientFactory(func(r *http.Request) (*http.Response, error) {
				return apiTestResponse(tc.status, "application/json", `{"detail":"body"}`), nil
			})

			stdout, stderr, err := executeAPI(newClient, "", "--silent", "/x")

			assert.Equal(t, tc.wantCode, exitCodeOf(t, err))
			assert.Empty(t, stdout)
			assert.Equal(t, tc.wantStderr, stderr)
		})
	}
}

func TestAddFieldsToQuery_EmptyArrayKeepsQueryMarker(t *testing.T) {
	t.Parallel()
	path, err := addFieldsToQuery("/x", map[string]any{"empty": []any{}})

	require.NoError(t, err)
	assert.Equal(t, "/x?", path)
}

func TestAddFieldsToQuery_SpaceValueIsEncodedNotRaw(t *testing.T) {
	t.Parallel()
	path, err := addFieldsToQuery("/x", map[string]any{"search": "admin user"})

	require.NoError(t, err)
	assert.Equal(t, "/x?search=admin+user", path)
	assert.NotContains(t, path, " ")

	normalized, err := client.NormalizeRawEndpoint(path)
	require.NoError(t, err)
	assert.Equal(t, path, normalized)
}

func TestRunAPI_RejectsMalformedHeader(t *testing.T) {
	t.Parallel()
	for _, header := range []string{"broken", "Bad Name: value", "Bad@Name: value", "X-Test: value\r\nX-Evil: yes", "X-Test: bad\x00value", "X-Test: bad\x1bvalue", "X-Test: bad\x7fvalue", "X-Test: bad\x01value"} {
		t.Run(header, func(t *testing.T) {
			t.Parallel()
			requests := 0
			ac := apiTestClient(func(r *http.Request) (*http.Response, error) {
				requests++
				return apiTestResponse(http.StatusOK, "application/json", `{}`), nil
			})
			var stdout, stderr bytes.Buffer

			code, err := runAPITest(ac, options{Endpoint: "/x", Headers: []string{header}}, &stdout, &stderr, strings.NewReader(""))

			require.Error(t, err)
			assert.Equal(t, 2, code)
			assert.Equal(t, 0, requests)
		})
	}
}

func TestRunAPI_RejectsUnsupportedSpecialHeaders(t *testing.T) {
	t.Parallel()
	for _, header := range []string{"Host: other.example", "Transfer-Encoding: chunked", "Trailer: X-Checksum"} {
		t.Run(header, func(t *testing.T) {
			t.Parallel()
			requests := 0
			ac := apiTestClient(func(r *http.Request) (*http.Response, error) {
				requests++
				return apiTestResponse(http.StatusNoContent, "", ""), nil
			})
			var stdout, stderr bytes.Buffer

			code, err := runAPITest(ac, options{Endpoint: "/x", Headers: []string{header}, Verbose: true}, &stdout, &stderr, strings.NewReader(""))

			require.Error(t, err)
			assert.Equal(t, 2, code)
			assert.Equal(t, 0, requests)
			assert.Empty(t, stderr.String())
		})
	}
}

func TestRunAPI_RejectsContentLengthOverrideBeforeRequest(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		noInput bool
		headers []string
	}{
		{name: "matching value", headers: []string{"Content-Length: 5"}},
		{name: "zero with no body", noInput: true, headers: []string{"Content-Length: 0"}},
		{name: "post zero", headers: []string{"Content-Length: 0"}},
		{name: "mismatched value", headers: []string{"Content-Length: 4"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			requests := 0
			ac := apiTestClient(func(r *http.Request) (*http.Response, error) {
				requests++
				return apiTestResponse(http.StatusNoContent, "", ""), nil
			})
			var stdout, stderr bytes.Buffer
			opts := options{Endpoint: "/x", Headers: tc.headers, Verbose: true}
			if !tc.noInput {
				opts.Input = "-"
			}

			code, err := runAPITest(ac, opts, &stdout, &stderr, strings.NewReader("hello"))

			require.ErrorContains(t, err, "Content-Length")
			assert.Equal(t, 2, code)
			assert.Equal(t, 0, requests)
			assert.Empty(t, stderr.String())
		})
	}
}

func TestRunAPI_RejectsExternalEndpoints(t *testing.T) {
	t.Parallel()
	for _, endpoint := range []string{"https://evil.example/x", "//evil.example/x", "http:/x"} {
		t.Run(endpoint, func(t *testing.T) {
			t.Parallel()
			requests := 0
			ac := apiTestClient(func(r *http.Request) (*http.Response, error) {
				requests++
				return apiTestResponse(http.StatusOK, "application/json", `{}`), nil
			})
			var stdout, stderr bytes.Buffer

			code, err := runAPITest(ac, options{Endpoint: endpoint}, &stdout, &stderr, strings.NewReader(""))

			require.Error(t, err)
			assert.Equal(t, 2, code)
			assert.Equal(t, 0, requests)
		})
	}
}

func TestRunAPI_ResponseOutput(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		opts       options
		status     int
		ct         string
		body       string
		wantStdout string
		wantStderr string
		wantCode   int
	}{
		{"json error", options{Endpoint: "/x"}, http.StatusNotFound, "application/json", `{"detail":"missing"}`, `{"detail":"missing"}`, "", 1},
		{"include", options{Endpoint: "/x", Include: true}, http.StatusOK, "text/csv", "a,b\n", "HTTP/1.1 200 OK\nContent-Type: text/csv\nX-Trace: trace-1\n\na,b\n", "", 0},
		{"silent", options{Endpoint: "/x", Silent: true}, http.StatusNotFound, "text/plain", "hidden", "", "", 1},
		{"verbose", options{Endpoint: "/x", Verbose: true}, http.StatusOK, "text/plain", "raw", "raw", "GET /x HTTP/1.1", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ac := apiTestClient(func(r *http.Request) (*http.Response, error) { return apiTestResponse(tc.status, tc.ct, tc.body), nil })
			var stdout, stderr bytes.Buffer

			code, err := runAPITest(ac, tc.opts, &stdout, &stderr, strings.NewReader(""))

			if tc.wantCode != 0 {
				require.EqualError(t, err, "HTTP "+strconv.Itoa(tc.status))
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.wantCode, code)
			assert.Equal(t, tc.wantStdout, stdout.String())
			if tc.wantStderr != "" {
				assert.Contains(t, stderr.String(), tc.wantStderr)
			}
			assert.NotContains(t, stderr.String(), "secret-token")
		})
	}
}

func TestAPICommand_HTTPErrorPrintsExactLineAndExitsOne(t *testing.T) {
	t.Parallel()
	newClient := apiTestClientFactory(func(r *http.Request) (*http.Response, error) {
		return apiTestResponse(http.StatusNotFound, "application/json", `{"detail":"missing"}`), nil
	})

	stdout, stderr, err := executeAPI(newClient, "", "/x")

	assert.Equal(t, 1, exitCodeOf(t, err))
	assert.JSONEq(t, `{"detail":"missing"}`, stdout)
	assert.Equal(t, fmt.Sprintf("HTTP %d\n", http.StatusNotFound), stderr)
}

func TestAPICommand_RedirectLinePrintsOnlyForRedirectWithLocation(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		status   int
		location string
		want     string
	}{
		{name: "found with location", status: http.StatusFound, location: "https://evil.example/x", want: "HTTP 302\nredirect to https://evil.example/x not followed\n"},
		{name: "not modified without location", status: http.StatusNotModified, want: "HTTP 304\n"},
		{name: "bad request with location", status: http.StatusBadRequest, location: "https://evil.example/x", want: "HTTP 400\n"},
		{name: "unauthorized with location", status: http.StatusUnauthorized, location: "https://evil.example/x", want: "HTTP 401\n"},
		{name: "not found with location", status: http.StatusNotFound, location: "https://evil.example/x", want: "HTTP 404\n"},
		{name: "server error with location", status: http.StatusInternalServerError, location: "https://evil.example/x", want: "HTTP 500\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			newClient := apiTestClientFactory(func(r *http.Request) (*http.Response, error) {
				response := apiTestResponse(tc.status, "text/plain", "")
				if tc.location != "" {
					response.Header.Set("Location", tc.location)
				}
				return response, nil
			})

			_, stderr, err := executeAPI(newClient, "", "/x")

			assert.Equal(t, 1, exitCodeOf(t, err))
			assert.Equal(t, tc.want, stderr)
		})
	}
}

func TestAPICommandReportsAnUnfollowedRedirectOfAWriteAsOutcomeUnknownInEachFormat(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		json       bool
		wantStderr string
	}{
		{name: "table", wantStderr: "HTTP 302; the request was not resent: the server may already have acted on it\nredirect to https://other.example/y not followed\n"},
		{name: "json", json: true, wantStderr: `{"ok":false,"exit_code":1,"error_code":"http_302","outcome_unknown":true,"message":"HTTP 302; redirect to https://other.example/y not followed; the request was not resent: the server may already have acted on it","context":{"operation":"api"},"http_status":302}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var posts atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				posts.Add(1)
				http.Redirect(w, r, "https://other.example/y", http.StatusFound)
			}))
			defer ts.Close()
			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL, WorkspaceName: "my-workspace"}
			ac.SetAccessToken("token")
			build := func(_ *utils.IOStreams) *cobra.Command {
				return NewAPICmd(func() (*client.AlpaconClient, error) { return ac, nil })
			}
			run := cmdtest.RunCaptured
			if tt.json {
				run = cmdtest.RunJSON
			}

			_, stderr, code := run(build, "-X", "POST", "/x")

			assert.Equal(t, 1, code)
			if tt.json {
				assert.JSONEq(t, tt.wantStderr, stderr)
			} else {
				assert.Equal(t, tt.wantStderr, stderr)
			}
			assert.Equal(t, int32(1), posts.Load())
		})
	}
}

type failingAPIWriter struct{ err error }

func (w failingAPIWriter) Write([]byte) (int, error) { return 0, w.err }

func TestAPICommandReportsOutcomeUnknownWhenWritingTheResponseFails(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		format  string
		include bool
	}{
		{name: "table headers", format: utils.OutputFormatTable, include: true},
		{name: "table body", format: utils.OutputFormatTable},
		{name: "json headers", format: utils.OutputFormatJSON, include: true},
		{name: "json body", format: utils.OutputFormatJSON},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var posts atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					t.Errorf("unexpected request method %s", r.Method)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				posts.Add(1)
				w.Header().Set("Location", "https://other.example/y")
				w.WriteHeader(http.StatusFound)
				_, _ = io.WriteString(w, "redirect response")
			}))
			defer ts.Close()
			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL, WorkspaceName: "my-workspace"}
			ac.SetAccessToken("token")
			writeErr := errors.New("stdout write failed")
			ios, _, stderr := utils.TestIOStreams()
			require.NoError(t, ios.SetOutputFormat(tt.format))
			command := NewAPICmd(func() (*client.AlpaconClient, error) { return ac, nil })
			command.SilenceErrors, command.SilenceUsage = true, true
			command.SetOut(failingAPIWriter{err: writeErr})
			command.SetErr(stderr)
			args := []string{"-X", "POST", "/x"}
			if tt.include {
				args = append(args, "-i")
			}
			command.SetArgs(args)

			err := command.Execute()

			var exitErr *utils.ExitError
			require.ErrorAs(t, err, &exitErr)
			ios.PrintExitError(exitErr)
			assert.Equal(t, 1, exitErr.Code)
			require.ErrorIs(t, err, writeErr)
			assert.Contains(t, stderr.String(), "the server may already have acted on it")
			assert.Contains(t, stderr.String(), writeErr.Error())
			if tt.format == utils.OutputFormatJSON {
				assert.Contains(t, stderr.String(), `"outcome_unknown":true`)
			}
			assert.Equal(t, int32(1), posts.Load())
		})
	}
}

func TestHTTPStatusErrorWithAnOutcomeUnknownCauseStatesTheWarningOnceInEachFormat(t *testing.T) {
	t.Parallel()
	statusErr := newHTTPStatusError(&client.RawResponse{StatusCode: http.StatusTooManyRequests, OutcomeUnknown: true})
	statusErr.cause = utils.MarkOutcomeUnknown(io.ErrUnexpectedEOF)

	failure := statusErr.failure()
	ios, _, _ := utils.TestIOStreams()
	var table bytes.Buffer
	statusErr.printTable(&table, ios)

	assert.Equal(t, "unexpected EOF; the request was not resent: the server may already have acted on it", failure.Message)
	assert.True(t, utils.IsOutcomeUnknown(failure.Err), "error: %v", failure.Err)
	assert.Equal(t, 1, strings.Count(table.String(), "the request was not resent"), "table: %s", table.String())
}

func TestAPICommand_FlagErrorKeepsCobraErrorLineAndUsage(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		args       []string
		wantStderr string
	}{
		{name: "unknown flag", args: []string{"--bogus", "/x"}, wantStderr: "Error: unknown flag: --bogus\n"},
		{name: "flag without a value", args: []string{"/x", "-X"}, wantStderr: "Error: flag needs an argument: 'X' in -X\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var exitErr *utils.ExitError

			stdout, stderr, err := executeAPI(noClient, "", tc.args...)

			require.Error(t, err)
			assert.NotErrorAs(t, err, &exitErr)
			assert.Equal(t, tc.wantStderr, stderr)
			assert.Contains(t, stdout, "Usage:\n  api ENDPOINT [flags]")
		})
	}
}

func TestAPICommand_HelpExplainsMethodDefaults(t *testing.T) {
	t.Parallel()
	stdout, stderr, code := cmdtest.RunCaptured(func(*utils.IOStreams) *cobra.Command {
		return NewAPICmd(cmdtest.NoClient)
	}, "--help")

	require.Zero(t, code, stderr)
	assert.Contains(t, stdout, "Without -X, the method is POST with -f, -F, or --input and GET otherwise.")
	assert.Contains(t, stdout, "Use -X GET to send fields in the query string.")
	assert.Contains(t, stdout, "HTTP method (POST with -f, -F, or --input, otherwise GET)")
	assert.NotContains(t, stdout, `(default "GET")`)
	assert.Contains(t, stdout, "alpacon api -X GET -f name=my-server /api/servers/servers/")
	assert.Contains(t, stdout, "# Without -X, fields imply POST\n  alpacon api -F name=my-server /api/servers/servers/")
}

func TestAPICommand_FlagsReachTheRequest(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		args       []string
		stdin      string
		wantMethod string
		wantQuery  string
		wantBody   string
		wantHeader string
	}{
		{name: "method and raw field", args: []string{"-X", "PUT", "-f", "count=2", "/x"}, wantMethod: "PUT", wantBody: `{"count":"2"}`},
		{name: "typed field posts", args: []string{"-F", "count=2", "/x"}, wantMethod: "POST", wantBody: `{"count":2}`},
		{name: "field on get goes to query", args: []string{"-X", "GET", "-f", "q=one", "/x"}, wantMethod: "GET", wantQuery: "q=one"},
		{name: "header", args: []string{"-H", "X-Test: yes", "/x"}, wantMethod: "GET", wantHeader: "yes"},
		{name: "input from stdin", args: []string{"--input", "-", "/x"}, stdin: "hello", wantMethod: "POST", wantBody: "hello"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var gotMethod, gotQuery, gotBody, gotHeader string
			newClient := apiTestClientFactory(func(r *http.Request) (*http.Response, error) {
				gotMethod, gotQuery, gotHeader = r.Method, r.URL.RawQuery, r.Header.Get("X-Test")
				if r.Body != nil {
					body, err := io.ReadAll(r.Body)
					if err != nil {
						return nil, err
					}
					gotBody = string(body)
				}
				return apiTestResponse(http.StatusOK, "application/json", `{}`), nil
			})

			_, _, err := executeAPI(newClient, tc.stdin, tc.args...)

			require.NoError(t, err)
			assert.Equal(t, tc.wantMethod, gotMethod)
			assert.Equal(t, tc.wantQuery, gotQuery)
			assert.Equal(t, tc.wantBody, gotBody)
			assert.Equal(t, tc.wantHeader, gotHeader)
		})
	}
}

func TestAPICommand_UsageErrorsExitTwoBeforeBuildingClient(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		args       []string
		stdin      string
		wantStderr string
	}{
		{name: "no endpoint", args: []string{}, wantStderr: "expected one ENDPOINT"},
		{name: "malformed header", args: []string{"-H", "X-Test: bad\x1bvalue", "/x"}, wantStderr: "invalid header"},
		{name: "method with a space", args: []string{"-X", "GET /x", "/x"}, wantStderr: "invalid method"},
		{name: "absolute endpoint", args: []string{"http://evil.example/x"}, wantStderr: "endpoint must be a path on the current workspace"},
		{name: "field without equals", args: []string{"-f", "noequals", "/x"}, wantStderr: "noequals"},
		{name: "missing field file", args: []string{"-F", "a=@/nonexistent-file-for-test", "/x"}, wantStderr: "nonexistent-file-for-test"},
		{name: "missing input file", args: []string{"--input", "/nonexistent-input-for-test", "/x"}, wantStderr: "nonexistent-input-for-test"},
		{name: "content length override", args: []string{"-H", "Content-Length: 4", "--input", "-", "/x"}, stdin: "hello", wantStderr: "Content-Length"},
		{name: "two stdin fields", args: []string{"-F", "a=@-", "-F", "b=@-", "/x"}, wantStderr: "only one field can be read from standard input"},
		{name: "stdin field with stdin input", args: []string{"-F", "a=@-", "--input", "-", "/x"}, wantStderr: "only one field can be read from standard input"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			clientBuilt := false
			newClient := func() (*client.AlpaconClient, error) {
				clientBuilt = true
				return noClient()
			}

			_, stderr, err := executeAPI(newClient, tc.stdin, tc.args...)

			assert.Equal(t, utils.ExitCodeUsageError, exitCodeOf(t, err))
			assert.Contains(t, stderr, tc.wantStderr)
			assert.False(t, clientBuilt, "a usage error must stop before the client is built")
		})
	}
}

func TestAPICommand_MalformedHeaderDoesNotLeakValue(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		header string
	}{
		{"authorization cr", "Authorization: Bearer secret-marker\r"},
		{"authorization lf", "authorization: Bearer secret-marker\n"},
		{"authorization esc", "AUTHORIZATION: Bearer secret-marker\x1b"},
		{"authorization nul", "Authorization: Bearer secret-marker\x00"},
		{"authorization del", "aUtHoRiZaTiOn: Bearer secret-marker\x7f"},
		{"authorization no colon", "Authorization Bearer secret-marker"},
		{"other invalid name", "X Bad: secret-marker"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			stdout, stderr, err := executeAPI(noClient, "", "-H", tc.header, "/x")

			assert.Equal(t, utils.ExitCodeUsageError, exitCodeOf(t, err))
			assert.Contains(t, stderr, "invalid header")
			assert.NotContains(t, stdout+stderr, "secret-marker")
		})
	}
}

// mfaTestServer points HOME at a temp dir holding a refresh token, so its caller must stay serial.
func mfaTestServer(t *testing.T, endpointResponses func(callCount int) (int, string, string)) (*client.AlpaconClient, *atomic.Int32) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ALPACON_NO_BROWSER", "1")

	require.NoError(t, config.CreateConfig(
		"https://workspace.example", "my-workspace",
		"", "", "old-token", "refresh-token", "", 0, false,
	))

	var endpointCalls atomic.Int32
	ac := &client.AlpaconClient{
		BaseURL:       "https://workspace.example",
		WorkspaceName: "my-workspace",
		HTTPClient: &http.Client{Transport: apiRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/x":
				n := int(endpointCalls.Add(1))
				status, ct, body := endpointResponses(n)
				if status == 0 {
					// No response at all: the connection was refused.
					return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
				}
				return apiTestResponse(status, ct, body), nil
			case "/api/auth0/mfa/":
				return apiTestResponse(http.StatusOK, "application/json", `{"mfa_url": "https://example.com/mfa"}`), nil
			case "/api/auth/env/":
				return apiTestResponse(http.StatusOK, "application/json", `{"auth0": {"domain": "auth0.example", "client_id": "cid", "audience": "aud", "schema_name": "acme"}}`), nil
			case "/oauth/token/":
				return apiTestResponse(http.StatusOK, "application/json", `{"access_token": "new-token", "expires_in": 3600, "token_type": "Bearer"}`), nil
			default:
				t.Fatalf("unexpected request to %s", r.URL.Path)
				return nil, nil
			}
		})},
	}
	ac.SetAccessToken("old-token")
	return ac, &endpointCalls
}

func TestRunAPI_MFARequiredOpensLinkAndRetriesOnce(t *testing.T) {
	ac, calls := mfaTestServer(t, func(n int) (int, string, string) {
		if n == 1 {
			return http.StatusUnauthorized, "application/json", `{"code":"auth_mfa_required"}`
		}
		return http.StatusOK, "application/json", `{"ok":true}`
	})
	var stdout, stderr bytes.Buffer

	code, err := runAPIInBubble(t, ac, options{Endpoint: "/x"}, &stdout, &stderr)

	require.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.JSONEq(t, `{"ok":true}`, stdout.String())
	assert.Equal(t, int32(2), calls.Load(), "the endpoint must be hit exactly twice")
}

func TestRunAPI_AgentMFARefusalCarriesTheLinkInTheEnvelope(t *testing.T) {
	const hint = "Finish MFA in the web console, then retry."
	const linkAction = `{"url":"https://example.com/mfa","description":"Ask a person to complete MFA at this link"}`
	tests := []struct {
		name     string
		status   int
		body     string
		wantNext string
	}{
		{name: "link alone", status: http.StatusUnauthorized, body: `{"code":"auth_mfa_required"}`, wantNext: `"next_actions":[` + linkAction + `]`},
		{name: "server hint kept beside the link", status: http.StatusForbidden, body: `{"code":"auth_mfa_required","hint":"` + hint + `"}`, wantNext: `"next_actions":[{"description":"` + hint + `"},` + linkAction + `]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ac, calls := mfaTestServer(t, func(int) (int, string, string) {
				return tt.status, "application/json", tt.body
			})
			original := utils.Stdio
			t.Cleanup(func() { utils.Stdio = original })
			utils.Stdio, _, _ = utils.TestIOStreams()
			utils.Stdio.SetOutputDefaults("", true)
			var stdout, stderr bytes.Buffer

			_, err := runAPITest(ac, options{Endpoint: "/x"}, &stdout, &stderr, strings.NewReader(""))

			statusErr, ok := errors.AsType[*httpStatusError](err)
			require.True(t, ok, "want an HTTP status failure, got %v", err)
			exitErr, ok := statusErr.exitError().(*utils.ExitError)
			require.True(t, ok, "want *utils.ExitError, got %T", statusErr.exitError())
			ios, _, errOut := utils.TestIOStreams()
			ios.SetOutputDefaults("", true)
			ios.FprintExitError(errOut, exitErr)
			assert.Contains(t, errOut.String(), tt.wantNext)
			assert.Equal(t, int32(1), calls.Load(), "an agent must not wait and retry")
		})
	}
}

// A 429 refused for MFA is the caller's to wait out: an agent gets the link, or with MFA already
// fresh the rerun after Retry-After, and the request is never sent again.
func TestRunAPI_AgentThrottledMFARefusalNamesItsStepWithoutResending(t *testing.T) {
	tests := []struct {
		name     string
		fresh    bool
		wantNext string
	}{
		{name: "link", wantNext: `"next_actions":[{"url":"https://example.com/mfa","description":"Ask a person to complete MFA at this link"}]`},
		{name: "MFA already fresh", fresh: true, wantNext: `"next_actions":[{"description":"` + utils.MFAFreshDescription + ` after 7s"}]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ac, calls := mfaTestServer(t, func(int) (int, string, string) {
				return http.StatusTooManyRequests, "application/json", `{"code":"auth_mfa_required"}`
			})
			inner := ac.HTTPClient.Transport
			ac.HTTPClient.Transport = apiRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case tt.fresh && r.URL.Path == "/api/auth0/mfa/":
					return apiTestResponse(http.StatusOK, "application/json", `{}`), nil
				case r.URL.Path == "/api/auth0/mfa/completion/":
					return apiTestResponse(http.StatusOK, "application/json", `{"completed":true}`), nil
				}
				resp, err := inner.RoundTrip(r)
				if err == nil && resp.StatusCode == http.StatusTooManyRequests {
					resp.Header.Set("Retry-After", "7")
				}
				return resp, err
			})
			original := utils.Stdio
			t.Cleanup(func() { utils.Stdio = original })
			utils.Stdio, _, _ = utils.TestIOStreams()
			utils.Stdio.SetOutputDefaults("", true)
			var stdout, stderr bytes.Buffer

			_, err := runAPITest(ac, options{Endpoint: "/x"}, &stdout, &stderr, strings.NewReader(""))

			statusErr, ok := errors.AsType[*httpStatusError](err)
			require.True(t, ok, "want an HTTP status failure, got %v", err)
			exitErr, ok := statusErr.exitError().(*utils.ExitError)
			require.True(t, ok, "want *utils.ExitError, got %T", statusErr.exitError())
			ios, _, errOut := utils.TestIOStreams()
			ios.SetOutputDefaults("", true)
			ios.FprintExitError(errOut, exitErr)
			assert.Contains(t, errOut.String(), `"http_status":429`)
			assert.Contains(t, errOut.String(), tt.wantNext)
			assert.Equal(t, int32(1), calls.Load(), "a throttled request must not be resent")
		})
	}
}

func TestRunAPI_AgentResendThrottledForMFAKeepsTheServerHint(t *testing.T) {
	const hint = "Finish MFA in the web console, then retry."
	ac, calls := mfaTestServer(t, func(call int) (int, string, string) {
		if call == 1 {
			return http.StatusForbidden, "application/json", `{"code":"auth_mfa_required"}`
		}
		return http.StatusTooManyRequests, "application/json", `{"code":"auth_mfa_required","hint":"` + hint + `"}`
	})
	inner := ac.HTTPClient.Transport
	ac.HTTPClient.Transport = apiRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/api/auth0/mfa/":
			return apiTestResponse(http.StatusOK, "application/json", `{}`), nil
		case "/api/auth0/mfa/completion/":
			return apiTestResponse(http.StatusOK, "application/json", `{"completed":true}`), nil
		}
		return inner.RoundTrip(r)
	})
	original := utils.Stdio
	t.Cleanup(func() { utils.Stdio = original })
	utils.Stdio, _, _ = utils.TestIOStreams()
	utils.Stdio.SetOutputDefaults("", true)
	var stdout, stderr bytes.Buffer

	_, err := runAPITest(ac, options{Endpoint: "/x"}, &stdout, &stderr, strings.NewReader(""))

	statusErr, ok := errors.AsType[*httpStatusError](err)
	require.True(t, ok, "want an HTTP status failure, got %v", err)
	var exitErr *utils.ExitError
	require.ErrorAs(t, statusErr.exitError(), &exitErr)
	ios, _, errOut := utils.TestIOStreams()
	ios.SetOutputDefaults("", true)
	ios.FprintExitError(errOut, exitErr)
	assert.Contains(t, errOut.String(), `"http_status":429`)
	assert.Contains(t, errOut.String(), `"next_actions":[{"description":"`+hint+`"}]`)
	assert.Equal(t, int32(2), calls.Load(), "the request must be resent once")
}

// The MFA wait is the retried request itself: it keeps going while the endpoint
// still refuses for MFA and ends on the first answer that is not that refusal.
// mfaTestServer fails any completion probe as an unexpected request.
func TestRunAPI_MFARequiredRetriesUntilTheEndpointStopsRefusing(t *testing.T) {
	ac, calls := mfaTestServer(t, func(n int) (int, string, string) {
		if n <= 2 {
			return http.StatusForbidden, "application/json", `{"code":"auth_mfa_required"}`
		}
		return http.StatusOK, "application/json", `{"ok":true}`
	})
	var stdout, stderr bytes.Buffer

	code, err := runAPIInBubble(t, ac, options{Endpoint: "/x"}, &stdout, &stderr)

	require.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.JSONEq(t, `{"ok":true}`, stdout.String())
	assert.Equal(t, int32(3), calls.Load(), "the first call, one refused retry, and the one that passes")
}

// Under -v the refused attempts in between are not printed: stderr shows the
// first exchange and the one that ended the wait.
func TestRunAPI_MFAVerboseShowsOnlyTheFirstAndLastAttempt(t *testing.T) {
	ac, calls := mfaTestServer(t, func(n int) (int, string, string) {
		if n <= 2 {
			return http.StatusForbidden, "application/json", `{"code":"auth_mfa_required"}`
		}
		return http.StatusOK, "application/json", `{"ok":true}`
	})
	var stdout, stderr bytes.Buffer

	code, err := runAPIInBubble(t, ac, options{Endpoint: "/x", Verbose: true}, &stdout, &stderr)

	require.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Equal(t, int32(3), calls.Load())
	assert.Equal(t, 2, strings.Count(stderr.String(), "GET /x HTTP/1.1"), stderr.String())
}

// A 503 while the user is still in the browser does not end the MFA wait.
func TestRunAPI_MFAWaitRidesThroughA503(t *testing.T) {
	ac, calls := mfaTestServer(t, func(n int) (int, string, string) {
		switch n {
		case 1:
			return http.StatusForbidden, "application/json", `{"code":"auth_mfa_required"}`
		case 2:
			return http.StatusServiceUnavailable, "application/json", `{"detail":"unavailable"}`
		default:
			return http.StatusOK, "application/json", `{"ok":true}`
		}
	})
	var stdout, stderr bytes.Buffer

	code, err := runAPIInBubble(t, ac, options{Endpoint: "/x"}, &stdout, &stderr)

	require.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.JSONEq(t, `{"ok":true}`, stdout.String())
	assert.Equal(t, int32(3), calls.Load())
}

// A wait that runs out on 503s reports the last one like any non-2xx answer:
// its body on stdout and its status as the error, printed once.
func TestRunAPI_MFAWaitEndingOn503sReportsTheResponse(t *testing.T) {
	ac, calls := mfaTestServer(t, func(n int) (int, string, string) {
		if n == 1 {
			return http.StatusForbidden, "application/json", `{"code":"auth_mfa_required"}`
		}
		return http.StatusServiceUnavailable, "application/json", `{"detail":"unavailable"}`
	})
	var stdout, stderr bytes.Buffer

	code, err := runAPIInBubble(t, ac, options{Endpoint: "/x"}, &stdout, &stderr)

	require.EqualError(t, err, fmt.Sprintf("HTTP %d", http.StatusServiceUnavailable))
	assert.Equal(t, 1, code)
	assert.JSONEq(t, `{"detail":"unavailable"}`, stdout.String())
	assert.NotContains(t, stderr.String(), "HTTP 503", "the caller prints the status, not runAPI")
	assert.Equal(t, int32(1+utils.MaxConsecutivePollFailures), calls.Load())
}

// A wait that ends on an attempt with no response at all reports that failure
// alone: the MFA refusal held from the first attempt answered another request
// and is not printed as this one's.
func TestRunAPI_MFAWaitEndingWithoutAResponsePrintsNoStaleResponse(t *testing.T) {
	ac, calls := mfaTestServer(t, func(n int) (int, string, string) {
		if n == 1 {
			return http.StatusForbidden, "application/json", `{"code":"auth_mfa_required"}`
		}
		return 0, "", ""
	})
	var stdout, stderr bytes.Buffer

	code, err := runAPIInBubble(t, ac, options{Endpoint: "/x"}, &stdout, &stderr)

	require.ErrorContains(t, err, "connection refused")
	assert.Equal(t, 1, code)
	assert.Empty(t, stdout.String())
	assert.NotContains(t, stderr.String(), "HTTP 403")
	assert.Equal(t, int32(1+utils.MaxConsecutivePollFailures), calls.Load())
}

func runAPICommandUntilMFATimesOut(t *testing.T, run func(cmdtest.Build, ...string) (string, string, int)) (stdout, stderr string, code int) {
	t.Helper()
	ac, _ := mfaTestServer(t, func(int) (int, string, string) {
		return http.StatusForbidden, "application/json", `{"code":"auth_mfa_required"}`
	})
	build := func(*utils.IOStreams) *cobra.Command {
		return NewAPICmd(func() (*client.AlpaconClient, error) { return ac, nil })
	}
	synctest.Test(t, func(*testing.T) {
		stdout, stderr, code = run(build, "/x")
	})
	return stdout, stderr, code
}

func TestAPICommandJSONReportsAnMFATimeoutInOneEnvelope(t *testing.T) {
	stdout, stderr, code := runAPICommandUntilMFATimesOut(t, cmdtest.RunJSON)

	assert.Equal(t, 1, code)
	assert.JSONEq(t, `{"code":"auth_mfa_required"}`, stdout)
	assert.JSONEq(t, `{"ok":false,"exit_code":1,"error_code":"auth_mfa_required","message":"MFA timed out after 3m0s","context":{"operation":"api"},"http_status":403}`, stderr)
}

func TestAPICommandTableReportsAnMFATimeoutUnderTheStatusLine(t *testing.T) {
	stdout, stderr, code := runAPICommandUntilMFATimesOut(t, cmdtest.RunCaptured)

	assert.Equal(t, 1, code)
	assert.JSONEq(t, `{"code":"auth_mfa_required"}`, stdout)
	assert.Equal(t, "HTTP 403\nError: MFA timed out after 3m0s\n", stderr)
}

func TestRunAPI_CallerAuthorizationHeaderSkipsMFA(t *testing.T) {
	ac, calls := mfaTestServer(t, func(int) (int, string, string) {
		return http.StatusUnauthorized, "application/json", `{"code":"auth_mfa_required"}`
	})
	var stdout, stderr bytes.Buffer
	opts := options{Endpoint: "/x", Headers: []string{"Authorization: Bearer caller-token"}}
	request, code, err := prepareRequest(opts, strings.NewReader(""))
	require.NoError(t, err)
	require.Zero(t, code)

	code, err = runAPI(ac, opts, request, &stdout, &stderr)

	require.EqualError(t, err, fmt.Sprintf("HTTP %d", http.StatusUnauthorized))
	assert.Equal(t, 1, code)
	assert.JSONEq(t, `{"code":"auth_mfa_required"}`, stdout.String())
	assert.Equal(t, int32(1), calls.Load(), "the endpoint must be hit exactly once")
}

func TestRunAPI_DifferentCodeSkipsMFA(t *testing.T) {
	ac, calls := mfaTestServer(t, func(int) (int, string, string) {
		return http.StatusUnauthorized, "application/json", `{"code":"auth_authentication_failed"}`
	})
	var stdout, stderr bytes.Buffer

	code, err := runAPITest(ac, options{Endpoint: "/x"}, &stdout, &stderr, strings.NewReader(""))

	require.EqualError(t, err, fmt.Sprintf("HTTP %d", http.StatusUnauthorized))
	assert.Equal(t, 1, code)
	assert.JSONEq(t, `{"code":"auth_authentication_failed"}`, stdout.String())
	assert.Equal(t, int32(1), calls.Load(), "the endpoint must be hit exactly once")
}

// A 429 during the MFA wait waits the Retry-After the response carried before
// the next attempt, not the usual one-second interval.
func TestRunAPI_MFAWaitHonorsRetryAfterOn429(t *testing.T) {
	const job = "5f0c6c1e-8f4a-4d7e-9a51-2b7c1d3e4f60"
	for _, tc := range []struct {
		name, body string
		truncated  bool
	}{
		{name: "plain", body: `{"code":"api_rate_limited"}`},
		{name: "rate stop", body: `{"code":"api_rate_limited","reason_class":"rate","next_step":{"kind":"stop"}}`},
		{name: "validated command wait", body: `{"code":"api_rate_limited","reason_class":"execution_order","next_step":{"kind":"wait_for_command","command":"` + job + `","status_path":"/api/events/commands/` + job + `/"}}`},
		{name: "malformed JSON", body: `{"code":`},
		{name: "truncated framing", body: `{"code":"api_rate_limited"}`, truncated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ac, calls := mfaTestServer(t, func(n int) (int, string, string) {
				switch n {
				case 1:
					return http.StatusForbidden, "application/json", `{"code":"auth_mfa_required"}`
				case 2:
					return http.StatusTooManyRequests, "application/json", tc.body
				default:
					return http.StatusOK, "application/json", `{"ok":true}`
				}
			})
			inner := ac.HTTPClient.Transport
			ac.HTTPClient.Transport = apiRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				resp, err := inner.RoundTrip(r)
				if err == nil && resp.StatusCode == http.StatusTooManyRequests {
					resp.Header.Set("Retry-After", "7")
					if tc.truncated {
						resp.Body = io.NopCloser(io.MultiReader(resp.Body, iotest.ErrReader(io.ErrUnexpectedEOF)))
					}
				}
				return resp, err
			})
			var stdout, stderr bytes.Buffer
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				code, err := runAPITest(ac, options{Endpoint: "/x"}, &stdout, &stderr, strings.NewReader(""))
				require.NoError(t, err)
				assert.Zero(t, code)
				assert.Equal(t, 8*time.Second, time.Since(start))
			})
			assert.Equal(t, int32(3), calls.Load())
			assert.JSONEq(t, `{"ok":true}`, stdout.String())
		})
	}
}

func TestRunAPI_MFAWaitStopsOnIssuedStepAndPreservesResponseFields(t *testing.T) {
	const job = "5f0c6c1e-8f4a-4d7e-9a51-2b7c1d3e4f60"
	const step = `"next_step":{"kind":"wait_for_command","command":"` + job + `","status_path":"/api/events/commands/` + job + `/","fixture_number":1e400}`
	for _, tc := range []struct{ name, body string }{
		{"plan stop", `{"code":"workspace_plan_update_required","gate":"plan","reason_class":"plan","next_step":{"kind":"stop"}}`},
		{"complete outcome", `{"code":"workspace_plan_update_required","reason_class":"execution_order",` + step + `}`},
		{"wait step", `{"code":"workspace_plan_update_required",` + step + `}`},
		{"invalid class", `{"code":"workspace_plan_update_required","reason_class":"Not an identifier",` + step + `}`},
		{"wait step without a code", `{` + step + `}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ac, calls := mfaTestServer(t, func(n int) (int, string, string) {
				switch n {
				case 1:
					return http.StatusForbidden, "application/json", `{"code":"auth_mfa_required"}`
				case 2:
					return http.StatusPaymentRequired, "application/json", tc.body
				default:
					t.Errorf("unexpected request after issued step, attempt %d", n)
					return http.StatusInternalServerError, "application/json", `{}`
				}
			})
			var stdout, stderr bytes.Buffer
			_, progress := testutil.CaptureOutput(t, func() {
				synctest.Test(t, func(t *testing.T) {
					code, err := runAPITest(ac, options{Endpoint: "/x", Method: http.MethodPost, MethodSet: true}, &stdout, &stderr, strings.NewReader(""))
					require.EqualError(t, err, "HTTP 402")
					assert.Equal(t, 1, code)
				})
			})
			assert.Equal(t, int32(2), calls.Load())
			want, valid := utils.DecodeErrorObject([]byte(tc.body))
			require.True(t, valid, "invalid fixture: %s", tc.body)
			got, valid := utils.DecodeErrorObject(stdout.Bytes())
			require.True(t, valid, "invalid response: %s", stdout.String())
			assert.Equal(t, want, got)
			assert.NotContains(t, progress, "MFA completed")
			assert.NotContains(t, stderr.String(), "exec logs")
		})
	}
}

func TestAPICommandDoesNotResendAWriteWhoseRedirectTargetRequiresMFA(t *testing.T) {
	const refusal = `{"code":"auth_mfa_required"}`
	tests := []struct {
		name         string
		refusedPosts int32
		wantPosts    int32
	}{
		{name: "first_attempt_redirected", wantPosts: 1},
		{name: "attempt_after_mfa_redirected", refusedPosts: 1, wantPosts: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("ALPACON_NO_BROWSER", "1")
			synctest.Test(t, func(t *testing.T) {
				var posts atomic.Int32
				ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch {
					case r.URL.Path == "/api/auth0/mfa/":
						_, _ = io.WriteString(w, `{"mfa_url":"https://example.com/mfa"}`)
					case r.Method == http.MethodPost && posts.Add(1) > tt.refusedPosts:
						http.Redirect(w, r, "/x/result/", http.StatusSeeOther)
					default:
						w.WriteHeader(http.StatusForbidden)
						_, _ = io.WriteString(w, refusal)
					}
				}))
				ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL, WorkspaceName: "my-workspace"}
				ac.SetAccessToken("token")
				build := func(_ *utils.IOStreams) *cobra.Command {
					return NewAPICmd(func() (*client.AlpaconClient, error) { return ac, nil })
				}

				stdout, stderr, code := cmdtest.RunJSON(build, "-X", "POST", "/x")

				assert.Equal(t, 1, code)
				assert.JSONEq(t, refusal, stdout)
				assert.JSONEq(t, `{"ok":false,"exit_code":1,"error_code":"auth_mfa_required","outcome_unknown":true,"message":"HTTP 403; the request was not resent: the server may already have acted on it","context":{"operation":"api"},"http_status":403}`, stderr)
				assert.Equal(t, tt.wantPosts, posts.Load())
			})
		})
	}
}

// Serial: the pause banner goes to the process stderr.
func TestAPICommandAnnouncesAPauseOnlyWhenItAnswersTheRequestItself(t *testing.T) {
	tests := []struct {
		name       string
		redirect   bool
		wantBanner bool
	}{
		{name: "direct", wantBanner: true},
		{name: "redirected", redirect: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tt.redirect && r.Method == http.MethodPost {
					http.Redirect(w, r, "/x/result/", http.StatusSeeOther)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `{"code":"session_paused"}`)
			}))
			defer ts.Close()
			build := func(_ *utils.IOStreams) *cobra.Command { return NewAPICmd(cmdtest.ClientFactory(ts)) }

			var code int
			_, stderr := testutil.CaptureOutput(t, func() { _, _, code = cmdtest.RunCaptured(build, "-X", "POST", "/x") })

			assert.Equal(t, utils.ExitCodeGeneralError, code)
			assert.Equal(t, tt.wantBanner, strings.Contains(stderr, "==== ALPACON"), "stderr: %s", stderr)
		})
	}
}

func TestAPICommandDoesNotResendAWriteWhoseRedirectTargetThrottlesWithACutShortBody(t *testing.T) {
	t.Setenv("ALPACON_NO_BROWSER", "1")
	synctest.Test(t, func(t *testing.T) {
		var posts atomic.Int32
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/api/auth0/mfa/":
				_, _ = io.WriteString(w, `{"mfa_url":"https://example.com/mfa"}`)
			case r.Method == http.MethodPost && posts.Add(1) > 1:
				http.Redirect(w, r, "/x/result/", http.StatusSeeOther)
			case r.Method == http.MethodPost:
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `{"code":"auth_mfa_required"}`)
			default:
				w.Header().Set("Content-Length", "100") // more than is sent, so the body read fails
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"code":`)
			}
		}))
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL, WorkspaceName: "my-workspace"}
		ac.SetAccessToken("token")
		build := func(_ *utils.IOStreams) *cobra.Command {
			return NewAPICmd(func() (*client.AlpaconClient, error) { return ac, nil })
		}

		stdout, stderr, code := cmdtest.RunJSON(build, "-X", "POST", "/x")

		assert.Equal(t, 1, code)
		assert.Empty(t, stdout)
		assert.JSONEq(t, `{"ok":false,"exit_code":1,"error_code":"http_429","outcome_unknown":true,"message":"unexpected EOF; the request was not resent: the server may already have acted on it","context":{"operation":"api"},"http_status":429}`, stderr)
		assert.Equal(t, int32(2), posts.Load())
	})
}

func TestAPICommandReportsTheLastTruncatedThrottle(t *testing.T) {
	ac, calls := mfaTestServer(t, func(n int) (int, string, string) {
		if n == 1 {
			return http.StatusForbidden, "application/json", `{"code":"auth_mfa_required"}`
		}
		return http.StatusTooManyRequests, "application/json", `{"code":"api_rate_limited"}`
	})
	inner := ac.HTTPClient.Transport
	ac.HTTPClient.Transport = apiRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		resp, err := inner.RoundTrip(r)
		if err == nil && resp.StatusCode == http.StatusTooManyRequests {
			resp.Header.Set("Retry-After", "7")
			resp.Body = io.NopCloser(io.MultiReader(resp.Body, iotest.ErrReader(io.ErrUnexpectedEOF)))
		}
		return resp, err
	})
	build := func(_ *utils.IOStreams) *cobra.Command {
		return NewAPICmd(func() (*client.AlpaconClient, error) { return ac, nil })
	}
	synctest.Test(t, func(t *testing.T) {
		stdout, stderr, code := cmdtest.RunJSON(build, "/x")
		assert.Equal(t, 1, code)
		assert.Empty(t, stdout)
		assert.JSONEq(t, `{"ok":false,"exit_code":1,"error_code":"api_rate_limited","message":"unexpected EOF","context":{"operation":"api"},"http_status":429,"retry_after":7}`, stderr)
	})
	assert.Equal(t, int32(1+utils.MaxConsecutivePollFailures), calls.Load())
}

func TestAPICommandJSONReportsHTTPFailureAndPreservesTheBody(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		status     int
		body       string
		location   string
		retryAfter string
		errorCode  string
		message    string
		extra      string
	}{
		{name: "coded object", status: 403, body: `{"code":"permission_denied","detail":"refused"}`, errorCode: "permission_denied", message: "HTTP 403"},
		{name: "plain body", status: 500, body: "unavailable", errorCode: "http_500", message: "HTTP 500"},
		{name: "malformed code", status: 502, body: `{"code":"Bad Gateway"}`, errorCode: "http_502", message: "HTTP 502"},
		{name: "redirect", status: 302, body: "moved", location: "https://other.example/\u202ex", errorCode: "http_302", message: "HTTP 302; redirect to https://other.example/x not followed"},
		{name: "retry after", status: 429, body: `{"code":"throttled"}`, retryAfter: "12", errorCode: "throttled", message: "HTTP 429", extra: `,"retry_after":12`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Location", tt.location)
				w.Header().Set("Retry-After", tt.retryAfter)
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			t.Cleanup(ts.Close)
			factory := cmdtest.ClientFactory(ts)
			build := func(_ *utils.IOStreams) *cobra.Command { return NewAPICmd(factory) }

			stdout, stderr, code := cmdtest.RunJSON(build, "/x")

			assert.Equal(t, 1, code)
			if json.Valid([]byte(tt.body)) {
				assert.JSONEq(t, tt.body, stdout)
			} else {
				assert.Equal(t, tt.body, stdout)
			}
			assert.JSONEq(t, fmt.Sprintf(`{"ok":false,"exit_code":1,"error_code":%q,"message":%q,"context":{"operation":"api"},"http_status":%d%s}`, tt.errorCode, tt.message, tt.status, tt.extra), stderr)
		})
	}
}

func TestAPICommandHidesTheQueryOfARedirectItDidNotFollowInEachFormat(t *testing.T) {
	t.Parallel()
	const trigger = "/api/webftp/uploads/550e8400-e29b-41d4-a716-446655440000/upload/"
	tests := []struct {
		name     string
		run      func(cmdtest.Build, ...string) (string, string, int)
		location string
	}{
		{name: "upload_trigger_table", run: cmdtest.RunCaptured, location: trigger},
		{name: "upload_trigger_json", run: cmdtest.RunJSON, location: trigger},
		{name: "another_origin_table", run: cmdtest.RunCaptured, location: "https://other.example/y"},
		{name: "another_origin_json", run: cmdtest.RunJSON, location: "https://other.example/y"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var triggers atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == trigger {
					triggers.Add(1)
					return
				}
				w.Header().Set("Location", tt.location+"?token=VALUE")
				w.WriteHeader(http.StatusFound)
			}))
			defer ts.Close()

			_, stderr, code := tt.run(func(*utils.IOStreams) *cobra.Command { return NewAPICmd(cmdtest.ClientFactory(ts)) }, "/x")

			assert.Equal(t, 1, code)
			assert.Contains(t, stderr, "redirect to "+tt.location+" not followed")
			assert.NotContains(t, stderr, "VALUE")
			assert.Zero(t, triggers.Load())
		})
	}
}

func TestPendingAPIWrite(t *testing.T) {
	t.Parallel()
	const id = "550e8400-e29b-41d4-a716-446655440000"
	const review = "https://workspace.example/approvals?selected=" + id
	const pending = `{"status":"pending_approval","approval_request_id":"` + id + `","review_url":"` + review + `","resource":null}`
	for _, tc := range []struct {
		name, method, body string
		status, code       int
		notice             string
	}{
		{"held change", "POST", pending, 202, 4, review},
		{"held without details", "PATCH", `{"status":"pending_approval"}`, 202, 4, "Approvals"},
		{"untrusted link", "PUT", `{"status":"pending_approval","review_url":"https://elsewhere.example/","approval_request_id":"bad\\nline"}`, 202, 4, "Approvals"},
		{"scope expansion", "PATCH", `{"status":"pending_approval","approval_request_id":"` + id + `","requested_scopes":["server:read"],"added_scopes":["server:read"]}`, 202, 4, "Part of this change is waiting for approval."},
		{"ordinary accepted", "PATCH", `{"status":"running"}`, 202, 0, ""},
		{"ordinary success", "POST", pending, 200, 0, ""},
		{"read", "GET", pending, 202, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			factory := apiTestClientFactory(func(*http.Request) (*http.Response, error) {
				return apiTestResponse(tc.status, "application/json", tc.body), nil
			})
			stdout, stderr, err := executeAPI(factory, "", "-X", tc.method, "/api/example/")
			assert.JSONEq(t, tc.body, stdout)
			if tc.code == 0 {
				require.NoError(t, err)
				assert.Empty(t, stderr)
				return
			}
			var exit *utils.ExitError
			require.ErrorAs(t, err, &exit)
			assert.Equal(t, tc.code, exit.Code)
			assert.Contains(t, stderr, tc.notice)
			assert.NotContains(t, stderr, "elsewhere")
			assert.NotContains(t, stderr, "bad")
			if tc.name == "scope expansion" {
				assert.NotContains(t, stderr, "not been applied")
				assert.Contains(t, stderr, id)
			} else {
				assert.Contains(t, stderr, "not been applied")
			}
		})
	}
}

func TestPendingAPIWriteOutputFlags(t *testing.T) {
	t.Parallel()
	const body = `{"status":"pending_approval","resource":{"key":"example-once"}}`
	factory := apiTestClientFactory(func(*http.Request) (*http.Response, error) {
		return apiTestResponse(http.StatusAccepted, "application/json", body), nil
	})
	stdout, stderr, err := executeAPI(factory, "", "-X", "POST", "--silent", "--include", "/api/servers/registration-tokens/")
	var exit *utils.ExitError
	require.ErrorAs(t, err, &exit)
	assert.Equal(t, 4, exit.Code)
	assert.Contains(t, stdout, "202 Accepted")
	assert.NotContains(t, stdout, "example-once")
	assert.NotContains(t, stderr, "example-once")
	assert.Contains(t, stderr, "waiting for approval")
}

func TestPendingAPIWriteFailedStdout(t *testing.T) {
	t.Parallel()
	const id = "550e8400-e29b-41d4-a716-446655440000"
	const review = "https://workspace.example/approvals?selected=" + id
	ac := apiTestClient(func(*http.Request) (*http.Response, error) {
		return apiTestResponse(http.StatusAccepted, "application/json", `{"status":"pending_approval","approval_request_id":"`+id+`","review_url":"`+review+`"}`), nil
	})
	var stderr bytes.Buffer
	opts := options{Endpoint: "/api/example/", Method: http.MethodPost, MethodSet: true}
	code, err := runAPITest(ac, opts, failingAPIWriter{err: io.ErrClosedPipe}, &stderr, strings.NewReader(""))
	require.ErrorIs(t, err, io.ErrClosedPipe)
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr.String(), "waiting for approval")
	assert.Contains(t, stderr.String(), "Request ID: "+id)
	assert.Contains(t, stderr.String(), review)
}
