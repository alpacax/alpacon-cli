package cmd

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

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
