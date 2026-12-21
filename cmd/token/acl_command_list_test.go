package token

import (
	"net/http"
	"testing"

	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCommandACLListSyntaxHints(t *testing.T) {
	t.Parallel()
	const tokenID = "550e8400-e29b-41d4-a716-446655440000"
	for _, tt := range []struct{ name, field, command, notes string }{
		{"with hint", `,"syntax_hint":"Use one command."`, "[1] echo a; echo b", "[1] Use one command.\n"},
		{"older server", "", "echo a; echo b", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rows := `[{"id":"a","token_name":"my-token","command":"echo a; echo b","username":"","groupname":""` + tt.field + `}]`
			server := cmdtest.Server(t, map[string]cmdtest.Reply{
				"GET /api/security/command-acl/": {Status: http.StatusOK, Body: `{"count":1,"results":` + rows + `}`},
			})
			build := func(ios *utils.IOStreams) *cobra.Command { return newACLCommandListCmd(server.Factory(), ios) }
			out, notes, code := cmdtest.RunCaptured(build, tokenID)
			require.Zero(t, code, notes)
			assert.Contains(t, out, tt.command)
			assert.Equal(t, tt.notes, notes)

			out, notes, code = cmdtest.RunJSON(build, tokenID)
			require.Zero(t, code, notes)
			assert.Empty(t, notes)
			assert.JSONEq(t, rows, out)
		})
	}
}
