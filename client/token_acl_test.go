package client

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCommandTokenACLCodes(t *testing.T) {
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

func TestCommandTokenACLRefusals(t *testing.T) {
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
			err := withStatus(checkAuthStatus(http.StatusForbidden, []byte(body)), http.StatusForbidden)
			require.Error(t, err)
			var exit *utils.ExitError
			require.ErrorAs(t, utils.NewEnvelopeExitError("command", err, "%s", err), &exit)
			ios, _, stderr := utils.TestIOStreams()
			ios.PrintExitError(exit)
			assert.Equal(t, "Error: "+tt.message+"\n", stderr.String())

			stderr.Reset()
			require.NoError(t, ios.SetExplicitOutputFormat(utils.OutputFormatJSON))
			ios.PrintExitError(exit)
			assert.JSONEq(t, fmt.Sprintf(`{"ok":false,"exit_code":1,"error_code":%q,"message":%q,
				"context":{"operation":"command"},"http_status":403,"server":{%s}}`, tt.code, tt.message, tt.fields), stderr.String())

			hinted := fmt.Sprintf(`{"code":%q,%s,"hint":"Check the token rules."}`, tt.code, tt.fields)
			err = checkAuthStatus(http.StatusForbidden, []byte(hinted))
			require.EqualError(t, err, tt.message)
			assert.Equal(t, []utils.NextAction{{Description: "Check the token rules."}}, utils.RefusalNextActions(err))
			assert.EqualError(t, checkAuthStatus(http.StatusUnauthorized, []byte(body)), "request denied by server")
		})
	}
}
