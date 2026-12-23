package client

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnvironmentRefusalMessage(t *testing.T) {
	t.Parallel()
	for _, code := range []string{"command_dangerous_env", "command_invalid_env"} {
		for _, topLevel := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/top_level_%t", code, topLevel), func(t *testing.T) {
				t.Parallel()
				message := "The command environment policy refuses `PATH`, `LD_PRELOAD`: these variables can change which program runs. Remove them, or set them inside the command (`env NAME=value cmd`)."
				body := fmt.Sprintf(`{"code":%q,"field_errors":{"non_field_errors":[{"code":%q,"message":%q}]}}`, code, code, message)
				if topLevel {
					message = "The command environment policy refuses `PATH`: remove it."
					body = fmt.Sprintf(`{"code":%q,"message":%q,"field_errors":{"non_field_errors":[{"code":%q,"message":"Invalid input."}],"env":[{"message":"must not expose this field"}]}}`, code, message, code)
				}
				err := parseAPIError([]byte(body), http.StatusBadRequest)
				require.EqualError(t, err, message)
				assert.Equal(t, code, utils.StructuredErrorCode(err))
			})
		}
	}
}

func TestCodedClientErrorsOmitBugReport(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		footer bool
	}{
		{"dangerous environment", 400, `{"code":"command_dangerous_env","field_errors":{"non_field_errors":[{"code":"command_dangerous_env","message":"Remove PATH."}]}}`, false},
		{"invalid environment", 400, `{"code":"command_invalid_env","field_errors":{"non_field_errors":[{"code":"command_invalid_env","message":"Remove PATH."}]}}`, false},
		{"permission refusal", 403, `{"code":"permission_denied"}`, false},
		{"server failure", 500, `{"code":"command_dangerous_env"}`, true},
		{"unparseable response", 400, `<html>Bad request</html>`, true},
		{"uncoded response", 400, `{"detail":"Bad request"}`, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := withStatus(parseAPIError([]byte(tc.body), tc.status), tc.status)
			_, stderr := testutil.CaptureOutput(t, func() { utils.CliError("failed: %s", fmt.Errorf("request: %w", err)) })
			if tc.footer {
				assert.Contains(t, stderr, "For issues,")
			} else {
				assert.NotContains(t, stderr, "For issues,")
			}
		})
	}
}

func TestEnvironmentRefusalNamesRefusedKeys(t *testing.T) {
	t.Parallel()
	const fallback = "The server refused environment variables that can change which program runs. Remove them, or set them inside the command (env NAME=value cmd)."
	tests := []struct {
		name    string
		message string // the server's; empty sends none
		keys    string // the raw refused_keys value; empty omits the field
		want    string
	}{
		{"no list", "", "", fallback},
		{"empty list", "", `[]`, fallback},
		{"names added to the CLI sentence", "", `["PATH","LD_PRELOAD"]`, fallback + " Refused variables: PATH, LD_PRELOAD."},
		{"name matching a word of the example is still added", "", `["NAME","cmd"]`, fallback + " Refused variables: NAME, cmd."},
		{"name matching a word of the CLI sentence is still added", "", `["variables","which"]`, fallback + " Refused variables: variables, which."},
		{"name matching a word of the server message is still added", "Refused these values.", `["values"]`, "Refused these values. Refused variables: values."},
		{"server message names them all", "Refused `PATH`, `LD_PRELOAD`.", `["PATH","LD_PRELOAD"]`, "Refused `PATH`, `LD_PRELOAD`."},
		{"server message names one", "Refused `PATH`.", `["PATH","LD_PRELOAD"]`, "Refused `PATH`. Also refused: LD_PRELOAD."},
		{"part of a longer name does not count", "Refused `LD_PATH`.", `["PATH"]`, "Refused `LD_PATH`. Refused variables: PATH."},
		{"repeated name is listed once", "Refused.", `["PATH","PATH"]`, "Refused. Refused variables: PATH."},
		{"message without a period", "Refused", `["PATH"]`, "Refused. Refused variables: PATH."},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := fmt.Sprintf(`{"code":"command_dangerous_env","message":%q`, tc.message)
			if tc.keys != "" {
				body += `,"refused_keys":` + tc.keys
			}
			require.EqualError(t, parseAPIError([]byte(body+"}"), http.StatusBadRequest), tc.want)
		})
	}
}

func TestEnvironmentRefusalRefusedKeysValidation(t *testing.T) {
	t.Parallel()
	longest := strings.Repeat("A", 128)
	list := func(n int) string {
		names := make([]string, n)
		for i := range names {
			names[i] = fmt.Sprintf(`"V%d"`, i)
		}
		return "[" + strings.Join(names, ",") + "]"
	}
	tests := []struct {
		name  string
		keys  string
		valid bool
	}{
		{"names", `["PATH","_x1"]`, true},
		{"longest name", `["` + longest + `"]`, true},
		{"most names", list(64), true},
		{"too long a name", `["` + longest + `A"]`, false},
		{"too many names", list(65), false},
		{"empty list", `[]`, false},
		{"not a list", `"PATH"`, false},
		{"an object", `{"PATH":"/tmp/x"}`, false},
		{"a non-string entry", `["PATH",1]`, false},
		{"an assignment", `["PATH=/tmp/x"]`, false},
		{"a leading digit", `["1A"]`, false},
		{"a blank name", `[""]`, false},
		{"a trailing newline", `["PATH\n"]`, false},
		{"a control sequence", `["\u001b[2J"]`, false},
	}
	for _, code := range []string{"command_dangerous_env", "command_invalid_env"} {
		for _, tc := range tests {
			t.Run(code+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				body := fmt.Sprintf(`{"code":%q,"message":"Refused.","refused_keys":%s}`, code, tc.keys)
				err := withStatus(parseAPIError([]byte(body), http.StatusBadRequest), http.StatusBadRequest)
				var apiErr *apiError
				require.ErrorAs(t, err, &apiErr)
				keys, carried := apiErr.ErrorFields()["refused_keys"]
				assert.Equal(t, tc.valid, carried)
				if !tc.valid {
					assert.EqualError(t, err, "Refused.")
					return
				}
				sent, marshalErr := json.Marshal(keys)
				require.NoError(t, marshalErr)
				assert.JSONEq(t, tc.keys, string(sent))
			})
		}
	}
}
