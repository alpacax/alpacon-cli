package server

import (
	"net/http"
	"strings"
	"testing"

	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServerListPrintsWhatTheServerReturned(t *testing.T) {
	t.Parallel()
	ts := cmdtest.Server(t, map[string]cmdtest.Reply{
		"GET /api/servers/servers/": {Status: http.StatusOK, Body: `{"count": 1, "results": [{"id": "550e8400-e29b-41d4-a716-446655440000", "name": "my-server", "remote_ip": "10.0.0.5", "is_connected": true, "os_name": "Ubuntu", "os_version": "24.04"}]}`},
	})

	stdout, stderr, code := cmdtest.RunJSON(func(ios *utils.IOStreams) *cobra.Command { return newServerListCmd(ts.Factory(), ios) })

	assert.Equal(t, 0, code, stderr)
	assert.Contains(t, stdout, `"my-server"`)
	assert.Contains(t, stdout, `"10.0.0.5"`)
	assert.Contains(t, stdout, `"Ubuntu 24.04"`)
}

func TestServerListTagFilters(t *testing.T) {
	t.Parallel()
	ts := cmdtest.Server(t, map[string]cmdtest.Reply{
		"GET /api/servers/servers/": {
			Status: http.StatusOK,
			Body:   `{"count":1,"results":[{"name":"web-1","tags":{"cloud:region":"us1","team":"R&D","env":"prod"}}]}`,
			Inspect: func(r *http.Request) {
				assert.Equal(t, []string{"env,team:R&D,cloud:region:us-east-1,ref:a:b=c,empty:"}, r.URL.Query()["tag"])
			},
		},
	})
	build := func(ios *utils.IOStreams) *cobra.Command { return newServerListCmd(ts.Factory(), ios) }
	args := []string{"--tag", "env", "--tag", "team=R&D", "--tag", "cloud:region=us-east-1", "--tag", "ref=a:b=c", "--tag", "empty="}
	out, stderr, code := cmdtest.RunCaptured(build, args...)
	require.Equal(t, 0, code, stderr)
	assert.Contains(t, out, "env=prod, team=R&D +1")
	out, stderr, code = cmdtest.RunJSON(build, args...)
	require.Equal(t, 0, code, stderr)
	assert.JSONEq(t, `[{"id":"","name":"web-1","ip":"","os":" ","platform":"","connected":false}]`, out)
}

func TestServerListArguments(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		args []string
		code int
	}{
		{"positional argument", []string{"my-server"}, utils.ExitCodeUsageError},
		{"positional argument after tag", []string{"--tag", "env=prod", "team=ops"}, utils.ExitCodeUsageError},
		{"repeated tags", []string{"--tag", "env=prod", "--tag", "team=ops"}, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			const route = "GET /api/servers/servers/"
			ts := cmdtest.Server(t, map[string]cmdtest.Reply{
				route: {
					Status: http.StatusOK,
					Body:   `{"count":0,"results":[]}`,
					Inspect: func(r *http.Request) {
						assert.Equal(t, []string{"env:prod,team:ops"}, r.URL.Query()["tag"])
					},
				},
			})
			out, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command {
				return newServerListCmd(ts.Factory(), ios)
			}, tt.args...)
			assert.Equal(t, tt.code, code, stderr)
			if tt.code == 0 {
				assert.Equal(t, 1, ts.Hits(route))
				return
			}
			assert.Zero(t, ts.Hits(route))
			assert.Empty(t, out)
			assert.Contains(t, stderr, "Repeat --tag for each condition")
		})
	}
}

func TestServerListRejectsInvalidTagsBeforeLogin(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ name, filter, want string }{
		{"empty key", "=ops", "KEY"},
		{"blank condition", "", "KEY"},
		{"bare colon key", "cloud:region", "colon"},
		{"colon key with no value", "cloud:region=", "colon"},
		{"comma in value", "team=ops,env=prod", "comma"},
		{"comma in key", "team,env=prod", "comma"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			out, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command {
				return newServerListCmd(cmdtest.NoClient, ios)
			}, "--tag", "env=prod", "--tag", tt.filter)
			assert.Empty(t, out)
			assert.Equal(t, utils.ExitCodeUsageError, code)
			assert.Contains(t, stderr, tt.want)
		})
	}
}

func TestServerDescribeKeepsFullTags(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", 255)
	body := `{"name":"web-1","tags":{"cloud:region":"us1","team":"ops","description":"` + long + `"},"extra":true}`
	ts := cmdtest.Server(t, map[string]cmdtest.Reply{
		"GET /api/servers/servers/":                                      {Status: http.StatusOK, Body: `{"results":[{"id":"550e8400-e29b-41d4-a716-446655440000","name":"web-1"}]}`},
		"GET /api/servers/servers/550e8400-e29b-41d4-a716-446655440000/": {Status: http.StatusOK, Body: body},
	})
	build := func(ios *utils.IOStreams) *cobra.Command { return newServerDetailCmd(ts.Factory(), ios) }
	out, stderr, code := cmdtest.RunJSON(build, "web-1")
	require.Equal(t, 0, code, stderr)
	assert.JSONEq(t, body, out)
	out, stderr, code = cmdtest.RunCaptured(build, "web-1")
	require.Equal(t, 0, code, stderr)
	assert.JSONEq(t, body, out)
}

func TestServerListFailsWithExit1(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		status  int
		noLogin bool
		want    string
	}{
		{name: "no login", noLogin: true, want: "Connection to Alpacon API failed: not logged in"},
		{name: "server error", status: http.StatusInternalServerError, want: "Failed to retrieve the servers"},
		{name: "forbidden", status: http.StatusForbidden, want: "Failed to retrieve the servers"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			newClient := cmdtest.NoClient
			if !tt.noLogin {
				newClient = cmdtest.Server(t, map[string]cmdtest.Reply{
					"GET /api/servers/servers/": {Status: tt.status, Body: `{"code": "permission_denied", "detail": "denied"}`},
				}).Factory()
			}

			failure, code := cmdtest.Run(newServerListCmd(newClient, utils.Stdio))

			assert.Equal(t, utils.ExitCodeGeneralError, code)
			assert.Contains(t, failure, tt.want)
		})
	}
}
