package kube

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	wsapi "github.com/alpacax/alpacon-cli/api/worksession"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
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
		{name: "reuse active session", flags: []string{"--work-session", id, "--reference", "SEC-482"}, reuse: true, notice: "Reused an existing WorkSession. The change information was not sent.\n"},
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

func TestChooseWorkSessionWarnsBeforeWaitingOnReusedSession(t *testing.T) {
	t.Parallel()
	const (
		id      = "550e8400-e29b-41d4-a716-446655440000"
		warning = "Reused an existing WorkSession. The change information was not sent."
		update  = "run 'alpacon work-session update " + id + "' with the same change information flags."
	)
	for _, tt := range []struct {
		name, initialStatus, pollStatus string
		wantTimeout                     bool
	}{
		{name: "pending then active", initialStatus: wsapi.StatusPending, pollStatus: wsapi.StatusActive},
		{name: "pending until timeout", initialStatus: wsapi.StatusPending, pollStatus: wsapi.StatusPending, wantTimeout: true},
		{name: "approved then active", initialStatus: wsapi.StatusApproved, pollStatus: wsapi.StatusActive},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var reads atomic.Int32
				server := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodGet || r.URL.Path != "/api/work-sessions/sessions/"+id+"/" {
						t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					status := tt.pollStatus
					if reads.Add(1) == 1 {
						status = tt.initialStatus
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprintf(w, `{"id":%q,"status":%q,"requester_type":"agent","clusters":[%s],"scopes":["kube_read"]}`, id, status, prodCluster)
				}))
				ac := &client.AlpaconClient{HTTPClient: server.Client(), BaseURL: server.URL}
				in := kubeLoginInput{
					cluster: "prod-east", requesterType: "agent", workSession: id, waitTimeout: time.Second,
					changeInfo: wsapi.ChangeInfoInput{Reference: new("OPS-42")},
				}
				ios, _, errOut := utils.TestIOStreams()
				choice, err := chooseWorkSession(ios, ac, in, "c-prod", nil)
				stderr := errOut.String()

				if tt.wantTimeout {
					var exitErr *utils.ExitError
					require.ErrorAs(t, err, &exitErr)
					assert.Equal(t, utils.ExitCodePendingApproval, exitErr.Code)
					assert.Contains(t, stderr, "timed out waiting")
				} else {
					require.NoError(t, err)
					assert.Equal(t, id, choice.id)
					assert.False(t, choice.created)
				}
				assert.GreaterOrEqual(t, reads.Load(), int32(2))
				require.Contains(t, stderr, "waiting up to")
				require.Contains(t, stderr, warning)
				assert.Less(t, strings.Index(stderr, warning), strings.Index(stderr, "waiting up to"))
				assert.Equal(t, 1, strings.Count(stderr, warning), stderr)
				if tt.initialStatus == wsapi.StatusPending {
					assert.Contains(t, stderr, update)
				} else {
					assert.NotContains(t, stderr, "work-session update")
				}
			})
		})
	}
}
