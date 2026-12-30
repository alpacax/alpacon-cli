package kube

import (
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestKubeLoginChangeInfo(t *testing.T) {
	const (
		create = "POST /api/work-sessions/sessions/"
		id     = "550e8400-e29b-41d4-a716-446655440000"
		active = `{"id":"` + id + `","status":"active","scopes":["kube_read"]`
		advice = "Tell the approver what this session does"
	)
	for _, tt := range []struct {
		name           string
		flags          []string
		change         string
		returned       string
		reuse, refused bool
		notice         string
	}{
		{name: "sent on create", flags: []string{"--kind", "emergency-change", "--reference", "SEC-482", "--recovery", "Restore"}, change: `,"change_info":{"kind":"emergency_change","reference":"SEC-482","recovery":"Restore"}`, notice: "This server doesn't store change information yet"},
		{name: "detected agent", returned: `,"change_info":{"kind":null,"reference":"","recovery":""}`, notice: advice},
		{name: "detected agent on older server"},
		{name: "recovery required", flags: []string{"--kind", "change"}, change: `,"change_info":{"kind":"change"}`, refused: true, notice: "A change needs a recovery plan."},
		{name: "reuse", flags: []string{"--work-session", id, "--reference", "SEC-482"}, reuse: true, notice: "change information was not sent"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("USERPROFILE", t.TempDir())
			t.Setenv("AI_AGENT", "test")
			t.Setenv("ALPACON_WORK_SESSION", "")
			post := cmdtest.Reply{Status: http.StatusCreated, Body: active + tt.returned + "}", Inspect: func(r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read request: %v", err)
					return
				}
				assert.JSONEq(t, `{"requester_type":"agent","description":"Check pods","clusters":["c-prod"],"scopes":["kube_read"],"duration":"01:00:00"`+tt.change+"}", string(body))
			}}
			if tt.refused {
				post.Status = http.StatusBadRequest
				post.Body = `{"code":"work_session_recovery_required"}`
			}
			fake := cmdtest.Server(t, map[string]cmdtest.Reply{
				"GET /api/kubernetes/clusters/":               {Status: http.StatusOK, Body: `{"count":1,"results":[` + prodCluster + `]}`},
				"GET /api/iam/users/-/":                       {Status: http.StatusOK, Body: `{"id":"u-1","username":"alice"}`},
				"GET /api/work-sessions/sessions/":            {Status: http.StatusOK, Body: `{"count":0,"results":[]}`},
				"GET /api/work-sessions/sessions/" + id + "/": {Status: http.StatusOK, Body: active + "}"},
				create:                           post,
				"POST /api/kubernetes/sessions/": {Status: http.StatusCreated, Body: `{"id":"` + testSessionID + `","channel_token":"` + testToken + `","proxy_url":"` + testProxyURL + `","token_expired_at":"2030-01-01T00:00:00Z"}`},
			})
			setupKubeCommandConfig(t, fake.URL)
			ac, err := fake.Factory()()
			require.NoError(t, err)
			ac.SetAccessToken(testToken)
			args := []string{"prod-east", "--kubeconfig", filepath.Join(t.TempDir(), "config")}
			if !tt.reuse {
				args = append(args, "--purpose", "Check pods", "--scope", "kube_read", "--duration", "1h")
			}
			out, stderr, code := cmdtest.RunJSON(func(ios *utils.IOStreams) *cobra.Command {
				return newKubeLoginCmd(func() (*client.AlpaconClient, error) { return ac, nil }, ios)
			}, append(args, tt.flags...)...)
			if tt.notice == "" {
				assert.Equal(t, "Info: WorkSession "+id+" created for prod-east (status: active).\n", stderr)
			} else {
				assert.Equal(t, 1, strings.Count(stderr, tt.notice), stderr)
			}
			if tt.refused {
				assert.Equal(t, utils.ExitCodeGeneralError, code)
				assert.Empty(t, out)
				assert.Contains(t, stderr, "work_session_recovery_required")
				return
			}
			require.Zero(t, code, stderr)
			var result kubeLoginResult
			require.NoError(t, json.Unmarshal([]byte(out), &result))
			assert.Equal(t, !tt.reuse, result.WorkSessionCreated)
			if tt.reuse {
				assert.Zero(t, fake.Hits(create))
			} else {
				assert.Equal(t, 1, fake.Hits(create))
			}
		})
	}
}
