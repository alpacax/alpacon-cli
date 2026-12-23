package server

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
)

func TestBusyGuardMessage(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		force       bool
		wantContain string
		wantAbsent  string
	}{
		{
			name:        "without force suggests --force",
			force:       false,
			wantContain: "pass --force to override",
			wantAbsent:  "despite --force",
		},
		{
			name:        "with force does not re-suggest --force",
			force:       true,
			wantContain: "despite --force",
			wantAbsent:  "pass --force to override",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg := busyGuardMessage("my-server", tt.force)
			assert.Contains(t, msg, "my-server")
			assert.Contains(t, msg, tt.wantContain)
			assert.NotContains(t, msg, tt.wantAbsent)
		})
	}
}

func TestDisruptiveActionRedirectedToABusyRefusalReportsTheOutcomeAsUnknown(t *testing.T) {
	t.Parallel()
	for name, run := range map[string]func(cmdtest.Build, ...string) (string, string, int){"table": cmdtest.RunCaptured, "json": cmdtest.RunJSON} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var posts atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodPost:
					posts.Add(1)
					http.Redirect(w, r, "/result/", http.StatusSeeOther)
				case r.URL.Path == "/result/":
					w.WriteHeader(http.StatusConflict)
					_, _ = w.Write([]byte(`{"code":"server_busy_with_user_work"}`))
				default:
					_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"550e8400-e29b-41d4-a716-446655440000","name":"my-server"}]}`))
				}
			}))
			defer ts.Close()
			build := func(ios *utils.IOStreams) *cobra.Command {
				return &cobra.Command{RunE: utils.WithExitError(func(*cobra.Command, []string) error {
					return RunDisruptiveServerAction(ios, cmdtest.ClientFactory(ts), "my-server", "restart", "", "", "Failed to restart", true, false)
				})}
			}

			_, stderr, code := run(build)

			assert.Equal(t, utils.ExitCodeGeneralError, code)
			assert.Contains(t, stderr, "the server may already have acted on it")
			assert.NotContains(t, stderr, "--force")
			assert.Equal(t, int32(1), posts.Load())
		})
	}
}
