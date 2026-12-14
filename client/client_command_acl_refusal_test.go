package client

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCommandACLCodeOnlyRefusal(t *testing.T) {
	t.Parallel()
	for _, code := range []string{
		utils.APITokenServerACLNotAllowed,
		utils.APITokenDependencyACLNotAllowed,
		utils.APITokenUpstreamCommandACLNotAllowed,
	} {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			err := sendRefusal(t, http.StatusForbidden, fmt.Sprintf(`{"code":%q}`, code))
			require.EqualError(t, err, "permission denied (HTTP 403, code: "+code+")")
			assert.Equal(t, code, utils.StructuredErrorCode(err))
			assert.Empty(t, utils.RefusalNextActions(err))
		})
	}
}

func TestCommandACLRefusalWithMissingOnly(t *testing.T) {
	t.Parallel()
	const code = utils.APITokenUpstreamCommandACLNotAllowed
	err := sendRefusal(t, http.StatusForbidden, `{"code":"api_token_upstream_command_acl_not_allowed","missing":"command_preapproval"}`)
	require.EqualError(t, err, "permission denied (HTTP 403, code: "+code+"): missing command_preapproval")
	assert.Equal(t, code, utils.StructuredErrorCode(err))
	gate, missing := utils.ParseErrorGateAndMissing(err)
	assert.Empty(t, gate)
	assert.Equal(t, []string{"command_preapproval"}, missing)
}

func TestCommandACLRefusalWithGate(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		code    string
		fields  string
		message string
	}{
		{
			code:    utils.APITokenServerACLNotAllowed,
			fields:  `"gate":"server_reach"`,
			message: "permission denied by the server_reach gate (HTTP 403, code: api_token_server_acl_not_allowed)",
		},
		{
			code:    utils.APITokenDependencyACLNotAllowed,
			fields:  `"gate":"server_reach"`,
			message: "permission denied by the server_reach gate (HTTP 403, code: api_token_dependency_acl_not_allowed)",
		},
		{
			code:    utils.APITokenUpstreamCommandACLNotAllowed,
			fields:  `"gate":"command_acl","missing":"command_preapproval"`,
			message: "permission denied by the command_acl gate (HTTP 403, code: api_token_upstream_command_acl_not_allowed): missing command_preapproval",
		},
	} {
		t.Run(tt.code, func(t *testing.T) {
			t.Parallel()
			body := fmt.Sprintf(`{"code":%q,%s}`, tt.code, tt.fields)
			err := sendRefusal(t, http.StatusForbidden, body)
			text, envelope := renderCommandACLRefusal(t, err)
			assert.Equal(t, "Error: "+tt.message+"\n", text)
			assert.JSONEq(t, fmt.Sprintf(`{"ok":false,"exit_code":1,"error_code":%q,"message":%q,
				"context":{"operation":"command"},"http_status":403,"server":{%s}}`, tt.code, tt.message, tt.fields), envelope)

			hinted := fmt.Sprintf(`{"code":%q,%s,"hint":"Check the token rules."}`, tt.code, tt.fields)
			err = sendRefusal(t, http.StatusForbidden, hinted)
			require.EqualError(t, err, tt.message)
			assert.Equal(t, []utils.NextAction{{Description: "Check the token rules."}}, utils.RefusalNextActions(err))

			text, envelope = renderCommandACLRefusal(t, err)
			assert.Equal(t, "Error: "+tt.message+"\nHint: Check the token rules.\n", text)
			assert.JSONEq(t, fmt.Sprintf(`{"ok":false,"exit_code":1,"error_code":%q,"message":%q,
				"context":{"operation":"command"},"http_status":403,"server":{%s,"hint":"Check the token rules."},
				"next_actions":[{"description":"Check the token rules."}]}`, tt.code, tt.message, tt.fields), envelope)
			assert.EqualError(t, checkAuthStatus(http.StatusUnauthorized, []byte(body)), "request denied by server")
		})
	}
}

func renderCommandACLRefusal(t *testing.T, err error) (text, envelope string) {
	t.Helper()
	var exit *utils.ExitError
	require.ErrorAs(t, utils.NewEnvelopeExitError("command", err, "%s", err), &exit)
	ios, _, stderr := utils.TestIOStreams()
	ios.PrintExitError(exit)
	text = stderr.String()
	stderr.Reset()
	require.NoError(t, ios.SetExplicitOutputFormat(utils.OutputFormatJSON))
	ios.PrintExitError(exit)
	return text, stderr.String()
}
