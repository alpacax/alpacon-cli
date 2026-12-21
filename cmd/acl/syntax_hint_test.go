package acl

import (
	"net/http"
	"testing"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEntryListSyntaxHints(t *testing.T) {
	installSeams(t, &sessionSeams{cfg: loggedIn("cached"), env: ledgerEnv()})
	signer := cmdtest.Server(t, map[string]cmdtest.Reply{
		"GET /api/acl/me/": {Status: http.StatusOK, Body: adminOfWorkspace},
		"GET /api/acl/entries/": {Status: http.StatusOK, Body: `{"count":3,"results":[
			{"id":"a","principal_type":"api_token","principal_id":"old","command_pattern":"echo a; echo b","syntax_hint":"Use one command."},
			{"id":"b","principal_type":"api_token","principal_id":"old","command_pattern":"uptime"},
			{"id":"c","principal_type":"api_token","principal_id":"old","command_pattern":"echo '*'","syntax_hint":"Name the argument."}]}`},
	})
	t.Setenv(client.SignerURLEnvVar, signer.URL)

	out, notes, code := cmdtest.RunCaptured(newEntryListCmd)
	require.Zero(t, code, notes)
	assert.Contains(t, out, "[1] echo a; echo b")
	assert.Contains(t, out, "[2] echo '*'")
	assert.NotContains(t, out, "] uptime")
	assert.NotContains(t, out, "SYNTAX HINT")
	assert.Equal(t, "[1] Use one command.\n[2] Name the argument.\n", notes)

	out, notes, code = cmdtest.RunJSON(newEntryListCmd)
	require.Zero(t, code, notes)
	assert.Empty(t, notes)
	assert.JSONEq(t, `[
		{"id":"a","principal":"old (api_token)","command_pattern":"echo a; echo b","syntax_hint":"Use one command.","username":"","groupname":"","servers":"all servers","enabled":false,"expires_at":null,"created_by":""},
		{"id":"b","principal":"old (api_token)","command_pattern":"uptime","username":"","groupname":"","servers":"all servers","enabled":false,"expires_at":null,"created_by":""},
		{"id":"c","principal":"old (api_token)","command_pattern":"echo '*'","syntax_hint":"Name the argument.","username":"","groupname":"","servers":"all servers","enabled":false,"expires_at":null,"created_by":""}
	]`, out)
}
