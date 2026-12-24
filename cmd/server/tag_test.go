package server

import (
	"io"
	"net/http"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/utils"
)

const (
	tagServerList  = "GET /api/servers/servers/"
	tagServerPatch = "PATCH /api/servers/servers/550e8400-e29b-41d4-a716-446655440000/tags/"
	tagTokenList   = "GET /api/servers/registration-tokens/"
	tagTokenPatch  = "PATCH /api/servers/registration-tokens/550e8400-e29b-41d4-a716-446655440000/tags/"
	tagServerPage  = `{"results":[{"id":"550e8400-e29b-41d4-a716-446655440000","name":"my-server","tags":{"team":"ops","env":"prod","empty":""}}]}`
	tagTokenPage   = `{"results":[{"name":"my-token-2"},{"id":"550e8400-e29b-41d4-a716-446655440000","name":"my-token","tags":{"team":"ops"}}]}`
)

func TestTagEdit(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name                                                string
		args                                                []string
		list, page, patch, query, target, request, response string
	}{
		{"set server", []string{"tag", "set", "my-server", "team=a=b,c"}, tagServerList, tagServerPage, tagServerPatch, "name", "my-server",
			`{"set":{"team":"a=b,c"},"expected":{"team":"ops"}}`, `{"tags":{"team":"a=b,c","env":"qa","empty":""}}`},
		{"remove empty server value", []string{"tag", "delete", "my-server", "empty"}, tagServerList, tagServerPage, tagServerPatch, "name", "my-server",
			`{"remove":["empty"],"expected":{"empty":""}}`, `{"tags":{"team":"ops","env":"prod"}}`},
		{"set absent token key", []string{"token", "tag", "set", "my-token", "cloud:region="}, tagTokenList, tagTokenPage, tagTokenPatch, "search", "my-token",
			`{"set":{"cloud:region":""},"expected":{"cloud:region":null}}`, `{"tags":{"team":"ops","cloud:region":""}}`},
		{"remove token key", []string{"token", "tag", "rm", "my-token", "team"}, tagTokenList, tagTokenPage, tagTokenPatch, "search", "my-token",
			`{"remove":["team"],"expected":{"team":"ops"}}`, `{"tags":{}}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := cmdtest.Server(t, map[string]cmdtest.Reply{
				tt.list: {Status: http.StatusOK, Body: tt.page, Inspect: func(r *http.Request) {
					assert.Equal(t, tt.target, r.URL.Query().Get(tt.query))
				}},
				tt.patch: {Status: http.StatusOK, Body: tt.response, Inspect: func(r *http.Request) {
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Errorf("read tag patch body: %v", err)
						return
					}
					assert.JSONEq(t, tt.request, string(body))
				}},
			})
			out, stderr, code := cmdtest.RunJSON(func(ios *utils.IOStreams) *cobra.Command { return NewServerCmd(ts.Factory(), ios) }, tt.args...)
			require.Equal(t, 0, code, stderr)
			assert.JSONEq(t, tt.response, out)
			assert.Empty(t, stderr)
			assert.Equal(t, 1, ts.Hits(tt.patch))
		})
	}
}

func TestTagRefusal(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name                 string
		status               int
		body, want, guidance string
	}{
		{"concurrent edit", 409, `{"code":"server_tags_stale","keys":["team"],"current":{"team":"dev"}}`, "changed", "team"},
		{"policy key", 403, `{"code":"server_tags_policy_key_console_only","detail":"Policy tag change denied.","hint":"Edit this tag in the web console."}`, "Policy tag change denied.", "Edit this tag in the web console."},
		{"policy key without hint", 403, `{"code":"server_tags_policy_key_console_only"}`, "web console", "policy authority"},
		{"policy conflict without detail", 409, `{"code":"server_tags_policy_value_loosens","policies":[]}`, "approval", "policy"},
		{"policy conflict", 409, `{"code":"server_tags_policy_value_loosens","detail":"Change the approval rules first."}`, "Change the approval rules first.", ""},
		{"missing route", 404, `{"detail":"Not found."}`, "Not found.", "older"},
		{"method unavailable", 405, `{"detail":"Method not allowed."}`, "Method not allowed.", "older"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := cmdtest.Server(t, map[string]cmdtest.Reply{
				tagServerList:  {Status: 200, Body: tagServerPage},
				tagServerPatch: {Status: tt.status, Body: tt.body},
			})
			build := func(ios *utils.IOStreams) *cobra.Command { return NewServerCmd(ts.Factory(), ios) }
			args := []string{"tag", "set", "my-server", "team=qa"}
			out, stderr, code := cmdtest.RunCaptured(build, args...)
			assert.Empty(t, out)
			assert.Equal(t, 1, code)
			assert.Contains(t, stderr, tt.want)
			if tt.guidance != "" {
				assert.Contains(t, stderr, tt.guidance)
			}
			assert.Equal(t, 1, ts.Hits(tagServerPatch))
			out, stderr, code = cmdtest.RunJSON(build, args...)
			assert.Empty(t, out)
			assert.Equal(t, 1, code)
			assert.Contains(t, stderr, tt.want)
			if tt.guidance != "" {
				assert.Contains(t, stderr, tt.guidance)
			}
			if tt.name == "concurrent edit" {
				assert.Contains(t, stderr, `"error_code":"server_tags_stale"`)
				assert.Contains(t, stderr, `"current":{"team":"dev"}`)
			}
			assert.Equal(t, 2, ts.Hits(tagServerPatch))
		})
	}
}

func TestTagUsage(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		args []string
	}{
		{"missing value", []string{"tag", "set", "my-server", "env"}},
		{"blank key", []string{"tag", "set", "my-server", "=prod"}},
		{"blank name", []string{"token", "tag", "delete", " ", "team"}},
		{"assignment for deletion", []string{"tag", "delete", "my-server", "env=prod"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			out, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command { return NewServerCmd(cmdtest.NoClient, ios) }, tt.args...)
			assert.Empty(t, out)
			assert.Equal(t, utils.ExitCodeUsageError, code, stderr)
		})
	}
}

func TestTagLookupStopsBeforePatch(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, page, want string
	}{
		{"ambiguous name", `{"results":[{"name":"my-token","id":"first","tags":{}},{"name":"my-token","id":"second","tags":{}}]}`, "more than one"},
		{"no exact match", `{"results":[{"name":"my-token-2","id":"other","tags":{}}]}`, "no registration token found"},
		{"missing tags", `{"results":[{"name":"my-token","id":"first"}]}`, "did not return tags"},
		{"bad id", `{"results":[{"name":"my-token","id":"../other","tags":{}}]}`, "unusable registration token ID"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := cmdtest.Server(t, map[string]cmdtest.Reply{
				tagTokenList: {Status: http.StatusOK, Body: tt.page},
			})
			out, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command {
				return NewServerCmd(ts.Factory(), ios)
			}, "token", "tag", "set", "my-token", "env=prod")
			assert.Empty(t, out)
			assert.Equal(t, 1, code)
			assert.Contains(t, stderr, tt.want)
		})
	}
}
