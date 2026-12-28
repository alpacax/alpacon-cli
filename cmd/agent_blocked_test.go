package cmd

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/config"
	"github.com/alpacax/alpacon-cli/pkg/aiagent"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Serial: HOME is redirected so no command reads this machine's login.
func TestABlockedAgentsCommandSendsOneRequestAndExits1(t *testing.T) {
	setTestHome(t, t.TempDir())
	const id = "550e8400-e29b-41d4-a716-446655440000"
	local := filepath.Join(t.TempDir(), "file.txt")
	require.NoError(t, os.WriteFile(local, []byte("text"), 0o600))
	commands := [][]string{
		{"approval", "ls"},
		{"cp", local, "web:/tmp/"},
		{"cp", local, local, "web:/tmp/"},
		{"cp", "web:/tmp/a", filepath.Dir(local)},
		{"event", "wait", "--type", "work_session", "--target", id, "--timeout", "30s"},
		{"event", "watch", "--type", "work_session", "--target", id},
		{"exec", "--detach", "web", "--", "id"},
		{"exec", "--wait", "web", "--", "id"},
		{"exec", "logs", id},
		{"exec", "logs", "--wait", id},
		{"exec", "ls"},
		{"exec", "web", "--", "id"},
		{"kube", "ls"},
		{"server", "ls"},
		{"websh", "web", "id"},
		{"work-session", "complete", id},
		{"work-session", "create", "--purpose", "check", "--scope", "command", "--server", "web", "--expires-in", "1h", "--wait"},
		{"work-session", "ls"},
	}
	refusals := []struct{ code, body, hint string }{
		{utils.AgentBlocked, testutil.AgentBlockedBody, testutil.AgentBlockedHint},
		{utils.WorkspaceAgentsBlocked, testutil.WorkspaceAgentsBlockedBody, testutil.WorkspaceAgentsBlockedHint},
	}
	for _, refusal := range refusals {
		for _, args := range commands {
			for _, format := range []string{utils.OutputFormatTable, utils.OutputFormatJSON} {
				t.Run(refusal.code+"/"+format+"/"+strings.Join(args[:min(3, len(args))], " "), func(t *testing.T) {
					var requests atomic.Int32
					ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						requests.Add(1)
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusForbidden)
						_, _ = w.Write([]byte(refusal.body))
					}))
					defer ts.Close()

					_, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command {
						_ = ios.SetOutputFormat(format)
						return newRootCmd(cmdtest.ClientFactory(ts), ios)
					}, append([]string{args[0]}, withOutput(args, format)...)...)

					assert.Equal(t, int32(1), requests.Load(), "stderr: %s", stderr)
					assert.Equal(t, utils.ExitCodeGeneralError, code, "stderr: %s", stderr)
					if format == utils.OutputFormatTable {
						assert.Equal(t, 1, strings.Count(stderr, refusal.hint), "stderr: %s", stderr)
						return
					}
					for _, field := range []string{`"error_code":"` + refusal.code + `"`, `"gate":"block"`, `"missing":"unblock"`, `"hint":"` + refusal.hint + `"`} {
						assert.Contains(t, stderr, field)
					}
					// The hint is the one next step.
					assert.NotContains(t, stderr, `"command":`)
					assert.LessOrEqual(t, strings.Count(stderr, `{"description":`), 1, "stderr: %s", stderr)
				})
			}
		}
	}
}

// withOutput is args after the command's name, led by --output format.
func withOutput(args []string, format string) []string {
	return append([]string{"--output", format}, args[1:]...)
}

// Serial: HOME is redirected so no command reads this machine's login. alpacon api prints the body
// as the server sent it, so the hint is on stdout.
func TestABlockedAgentsAPICallPrintsTheRefusalAsSent(t *testing.T) {
	setTestHome(t, t.TempDir())
	fake := cmdtest.Server(t, map[string]cmdtest.Reply{"GET /api/servers/servers/": {Status: http.StatusForbidden, Body: testutil.AgentBlockedBody}})

	stdout, _, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command {
		return newRootCmd(fake.Factory(), ios)
	}, "api", "/api/servers/servers/")

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	assert.Contains(t, stdout, testutil.AgentBlockedHint)
	assert.Equal(t, 1, fake.Hits("GET /api/servers/servers/"))
}

// Serial: it sets the home directory. The block arrives after the server answered the command's
// earlier requests, at one the command words its own failure for or can do without.
func TestABlockMetPartwayIsWhatTheCommandReports(t *testing.T) {
	for _, name := range aiagent.Variables() { // an agent's shell refuses --use
		t.Setenv(name, "")
	}
	const (
		id          = "550e8400-e29b-41d4-a716-446655440000"
		sessionPath = "/api/work-sessions/sessions/" + id + "/"
		userRoute   = "GET /api/iam/users/-/"
		groupsRoute = "GET /api/iam/memberships/"
	)
	user := cmdtest.Reply{Status: http.StatusOK, Body: `{"id": "` + id + `", "username": "alice"}`}
	groups := cmdtest.Reply{Status: http.StatusOK, Body: `{"count": 0, "results": []}`}
	tests := []struct {
		name      string
		args      []string
		answers   map[string]cmdtest.Reply
		refused   string // the route refused with 403
		otherCode int    // the exit code of another refusal there, and what stderr says then
		other     string
	}{
		{name: "whoami user", args: []string{"whoami"}, refused: userRoute, other: "Could not fetch user info"},
		{name: "whoami groups", args: []string{"whoami"},
			answers: map[string]cmdtest.Reply{userRoute: user, "GET " + sessionPath: {Status: http.StatusOK, Body: `{"id": "` + id + `", "status": "active"}`}},
			refused: groupsRoute, other: "Could not fetch group memberships"},
		{name: "whoami work session", args: []string{"whoami"}, answers: map[string]cmdtest.Reply{userRoute: user, groupsRoute: groups},
			refused: "GET " + sessionPath, other: "Could not fetch active work-session"},
		{name: "use after create", args: []string{"work-session", "create", "--purpose", "check", "--scope", "command", "--server", "web", "--expires-in", "1h", "--use"},
			answers: map[string]cmdtest.Reply{
				"GET /api/servers/servers/":         {Status: http.StatusOK, Body: `{"count": 1, "results": [{"id": "` + id + `", "name": "web"}]}`},
				"POST /api/work-sessions/sessions/": {Status: http.StatusCreated, Body: `{"id": "` + id + `", "status": "active"}`},
			},
			refused: "GET " + sessionPath, otherCode: utils.ExitCodeGeneralError, other: "to retry"},
		{name: "read behind an update's scope hint", args: []string{"work-session", "update", id, "--scope", "kube_read,kube_write"},
			answers: map[string]cmdtest.Reply{"PATCH " + sessionPath: {Status: http.StatusBadRequest, Body: `{"code": "` + utils.WorkSessionInvalidScope + `"}`}},
			refused: "GET " + sessionPath, otherCode: utils.ExitCodeGeneralError, other: "the kube scopes apply only to a session that targets a cluster"},
		{name: "read behind an ended session", args: []string{"work-session", "complete", id},
			answers: map[string]cmdtest.Reply{"POST " + sessionPath + "complete/": {Status: http.StatusBadRequest, Body: `{"code": "` + utils.WorkSessionNotActive + `"}`}},
			refused: "GET " + sessionPath, otherCode: utils.ExitCodeGeneralError, other: utils.WorkSessionNotActive},
	}
	for _, tt := range tests {
		for _, body := range []string{testutil.AgentBlockedBody, testutil.OtherForbiddenBodies["detail only"]} {
			for _, format := range []string{utils.OutputFormatTable, utils.OutputFormatJSON} {
				blocked := body == testutil.AgentBlockedBody
				t.Run(tt.name+"/"+map[bool]string{true: "blocked", false: "other refusal"}[blocked]+"/"+format, func(t *testing.T) {
					routes := map[string]cmdtest.Reply{tt.refused: {Status: http.StatusForbidden, Body: body}}
					maps.Copy(routes, tt.answers)
					fake := cmdtest.Server(t, routes)
					whoamiLogin(t, fake.URL)
					require.NoError(t, config.SetActiveWorkSession(id))
					ac, err := fake.Factory()()
					require.NoError(t, err)
					ac.WorkspaceName = "my-workspace"

					stdout, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command {
						_ = ios.SetOutputFormat(format)
						return newRootCmd(func() (*client.AlpaconClient, error) { return ac, nil }, ios)
					}, append([]string{tt.args[0]}, withOutput(tt.args, format)...)...)

					assert.Equal(t, 1, fake.Hits(tt.refused))
					if !blocked {
						assert.Equal(t, tt.otherCode, code, stderr)
						assert.Contains(t, stderr, tt.other)
						return
					}
					assert.Equal(t, utils.ExitCodeGeneralError, code, stderr)
					assert.Empty(t, stdout)
					assert.NotContains(t, stderr, "to retry")
					if format == utils.OutputFormatTable {
						assert.Equal(t, 1, strings.Count(stderr, testutil.AgentBlockedHint), stderr)
						return
					}
					assert.Contains(t, stderr, `"error_code":"`+utils.AgentBlocked+`"`)
					assert.Contains(t, stderr, `"gate":"block"`)
					assert.NotContains(t, stderr, `"command":`)
				})
			}
		}
	}
}

// Serial: it sets the home directory.
func TestATokenLoginEndsOnABlockedProfileRead(t *testing.T) {
	setTestHome(t, t.TempDir())
	for _, body := range []string{testutil.AgentBlockedBody, testutil.OtherForbiddenBodies["detail only"]} {
		fake := cmdtest.Server(t, map[string]cmdtest.Reply{"GET /api/iam/users/-/": {Status: http.StatusForbidden, Body: body}})
		ac, err := fake.Factory()()
		require.NoError(t, err)
		ios, _, _ := utils.TestIOStreams()

		err = verifyLoginLegacy(ios, ac, "api-token")

		if body != testutil.AgentBlockedBody {
			require.NoError(t, err)
			continue
		}
		exitErr, ok := errors.AsType[*utils.ExitError](err)
		require.True(t, ok, "%v", err)
		var failure strings.Builder
		utils.FprintExitError(&failure, exitErr)
		assert.Equal(t, utils.ExitCodeGeneralError, exitErr.Code)
		assert.Equal(t, 1, strings.Count(failure.String(), testutil.AgentBlockedHint), failure.String())
	}
}

// Serial: it sets the home directory.
func TestARefusedLoginOfABlockedAgentPrintsTheHintAlone(t *testing.T) {
	for name, tt := range map[string]struct {
		refused string
		args    []string
	}{
		"token":    {"GET /api/status/", []string{"-t", "api-token"}},
		"password": {"POST /api/auth/login/", []string{"-u", "alice", "-p", "secret"}},
	} {
		for _, body := range []string{testutil.AgentBlockedBody, testutil.OtherForbiddenBodies["detail only"]} {
			t.Run(fmt.Sprintf("%s/blocked=%t", name, body == testutil.AgentBlockedBody), func(t *testing.T) {
				setTestHome(t, t.TempDir())
				fake := cmdtest.Server(t, map[string]cmdtest.Reply{
					"GET /api/auth/env/": {Status: http.StatusOK, Body: `{"auth0": {"method": "local"}}`},
					tt.refused:           {Status: http.StatusForbidden, Body: body},
				})

				_, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command {
					return newRootCmd(fake.Factory(), ios)
				}, append([]string{"login", fake.URL}, tt.args...)...)

				assert.Equal(t, utils.ExitCodeGeneralError, code, stderr)
				if body == testutil.AgentBlockedBody {
					assert.Equal(t, 1, strings.Count(stderr, testutil.AgentBlockedHint), stderr)
				}
				assert.Equal(t, body != testutil.AgentBlockedBody, strings.Contains(stderr, "Please verify your username"), stderr)
			})
		}
	}
}
