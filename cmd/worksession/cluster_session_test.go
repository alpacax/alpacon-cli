package worksession

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/alpacax/alpacon-cli/api/kubernetes"
	wsapi "github.com/alpacax/alpacon-cli/api/worksession"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateClusterSession(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		scopes  []string
		flags   clusterSessionFlags
		want    []string
		wantErr string
	}{
		{name: "kube_read", scopes: []string{"kube_read"}, want: []string{"kube_read"}},
		{name: "kube_read and kube_exec", scopes: []string{"kube_exec", "kube_read"}, want: []string{"kube_read", "kube_exec"}},
		{name: "kube_exec implies kube_read", scopes: []string{"kube_exec"}, want: []string{"kube_read", "kube_exec"}},
		{name: "kube_write implies kube_read", scopes: []string{"kube_write"}, want: []string{"kube_read", "kube_write"}},
		{name: "kube_read and kube_write", scopes: []string{"kube_read", "kube_write"}, want: []string{"kube_read", "kube_write"}},
		{name: "kube_write and kube_exec imply kube_read", scopes: []string{"kube_exec", "kube_write"}, want: []string{"kube_read", "kube_write", "kube_exec"}},
		{name: "repeated scope", scopes: []string{"kube_write", "kube_write"}, want: []string{"kube_read", "kube_write"}},
		{name: "no scope", scopes: nil, wantErr: "needs the kube_read scope"},
		{name: "a server scope", scopes: []string{"kube_read", "command"}, wantErr: "not command"},
		{name: "account", scopes: []string{"kube_read"}, flags: clusterSessionFlags{accountSet: true}, wantErr: "--account cannot be combined with --cluster"},
		{name: "sudo", scopes: []string{"kube_read", "sudo"}, flags: clusterSessionFlags{sudoSet: true}, wantErr: "--sudo cannot be combined with --cluster"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := validateClusterSession(tt.scopes, tt.flags)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// An agent session cannot hold kube_exec, the same way it cannot hold websh,
// but may hold kube_write.
func TestValidateAgentScopesRefusesKubeExec(t *testing.T) {
	t.Parallel()
	require.Error(t, ValidateAgentScopes("agent", []string{"kube_read", "kube_exec"}))
	require.Error(t, ValidateAgentScopes("agent", []string{"kube_read", "kube_write", "kube_exec"}))
	assert.NoError(t, ValidateAgentScopes("agent", []string{"kube_read"}))
	assert.NoError(t, ValidateAgentScopes("agent", []string{"kube_read", "kube_write"}))
	assert.NoError(t, ValidateAgentScopes("user", []string{"kube_read", "kube_exec"}))
}

func TestValidateServerScopes(t *testing.T) {
	t.Parallel()
	assert.NoError(t, validateServerScopes([]string{"command", "websh"}))
	assert.NoError(t, validateServerScopes(nil))
	for _, scope := range []string{"kube_read", "kube_write", "kube_exec"} {
		err := validateServerScopes([]string{"command", scope})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "pass --cluster instead of --server")
	}
}

func TestTargetErrorHint(t *testing.T) {
	t.Parallel()
	tests := []struct {
		code string
		want string
	}{
		{utils.WorkSessionMixedTargets, "never both"},
		{utils.WorkSessionNoServers, "pass --server or --cluster"},
		{utils.WorkSessionTooManyClusters, "one cluster at most"},
		{utils.WorkSessionInvalidScope, "a cluster session always includes kube_read and may also include kube_write and kube_exec"},
		{utils.ClusterNotFound, "'alpacon kube ls'"},
		{utils.WorkSessionTargetAccountNotApplicable, "can't specify an account"},
		{utils.WorkSessionExpiresExceedsMaxTTL, "shorter"},
		{utils.SudoPolicyPatternHasSudoPrefix, "remove the leading sudo from each pattern and run it again"},
		{utils.WorkSessionScopeNotAllowed, ""},
	}
	for _, tt := range tests {
		t.Run(tt.code, func(t *testing.T) {
			t.Parallel()
			hint := TargetErrorHint(&testCodedError{code: tt.code, msg: "refused"})
			if tt.want == "" {
				assert.Empty(t, hint)
				return
			}
			assert.Contains(t, hint, tt.want)
		})
	}
	assert.Empty(t, TargetErrorHint(errors.New("connection refused")))
}

// A list NormalizeClusterScopes accepted fits a cluster and holds kube_read, so
// the server's refusal of one means the server predates the scope.
func TestClusterTargetErrorHint(t *testing.T) {
	t.Parallel()
	const invalidScope = `{"code":"work_session_invalid_scope","field_errors":{"scopes":[{"code":"work_session_invalid_scope","message":"Invalid input."}]}}`
	tests := []struct {
		name   string
		status int
		body   string
		scopes []string
		want   string
	}{
		{name: "invalid scope with kube_write", status: http.StatusBadRequest, body: invalidScope, scopes: []string{"kube_read", "kube_write"}, want: olderServerScopeHint},
		{name: "unknown choice under scopes", status: http.StatusBadRequest, body: `{"code":"invalid_choice","field_errors":{"scopes.0":[{"code":"invalid_choice","message":"Invalid input."}]}}`, scopes: []string{"kube_read", "kube_write", "kube_exec"}, want: olderServerScopeHint},
		{name: "invalid scope with kube_read alone", status: http.StatusBadRequest, body: invalidScope, scopes: []string{"kube_read"}, want: olderServerScopeHint},
		{name: "invalid scope for server scopes", status: http.StatusBadRequest, body: invalidScope, scopes: []string{"command"}, want: "the scopes do not match the target"},
		{name: "another field error under scopes", status: http.StatusBadRequest, body: `{"code":"required","field_errors":{"scopes":[{"code":"required","message":"Invalid input."}]}}`, scopes: []string{"kube_read", "kube_write"}},
		{name: "same code on another field", status: http.StatusBadRequest, body: `{"code":"invalid_choice","field_errors":{"requester_type":[{"code":"invalid_choice","message":"Invalid input."}]}}`, scopes: []string{"kube_read", "kube_write"}},
		{name: "another target refusal", status: http.StatusBadRequest, body: `{"code":"cluster_not_found"}`, scopes: []string{"kube_read", "kube_write"}, want: "'alpacon kube ls'"},
		{name: "not a 400", status: http.StatusForbidden, body: `{"code":"work_session_invalid_scope"}`, scopes: []string{"kube_read", "kube_write"}, want: "the scopes do not match the target"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(*http.Request) (int, string) {
				return tt.status, tt.body
			})}
			_, err := wsapi.CreateWorkSession(ac, wsapi.WorkSessionCreateRequest{Scopes: tt.scopes, Clusters: []string{"6a3f1c2e-0000-4000-8000-000000000001"}})
			require.Error(t, err)
			hint := ClusterTargetErrorHint(err, tt.scopes)
			if tt.want == "" {
				assert.Empty(t, hint)
				return
			}
			assert.Contains(t, hint, tt.want)
		})
	}
}

// clusterCreateServer answers a cluster lookup and records the create body.
type clusterCreateServer struct {
	status   string
	clusters string // JSON array the cluster lookup answers; default prod-east
	notFound bool   // the cluster lookup answers 404, as with the surface off
	refusal  string // a 400 body the create answers with, when set

	mu       sync.Mutex
	body     map[string]any
	requests int
}

func (s *clusterCreateServer) start(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.requests++
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/kubernetes/clusters/":
			if r.URL.Query().Get("name") != "prod-east" {
				t.Errorf("cluster lookup by %q", r.URL.Query().Get("name"))
			}
			if s.notFound {
				http.Error(w, `{"detail":"Not found."}`, http.StatusNotFound)
				return
			}
			clusters := s.clusters
			if clusters == "" {
				clusters = `[{"id":"6a3f1c2e-0000-4000-8000-000000000001","name":"prod-east"}]`
			}
			_, _ = w.Write([]byte(`{"count":1,"results":` + clusters + `}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/work-sessions/sessions/":
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Errorf("create body: %v", err)
			}
			s.mu.Lock()
			s.body = body
			s.mu.Unlock()
			if s.refusal != "" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(s.refusal))
				return
			}
			_, _ = w.Write([]byte(`{"id":"ses-k","status":"` + s.status + `","approval_request_id":"apr-1","expires_at":"2026-06-01T12:00:00Z",
				"clusters":[{"id":"6a3f1c2e-0000-4000-8000-000000000001","name":"prod-east"}],"servers":[]}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected", http.StatusInternalServerError)
		}
	}))
	t.Cleanup(ts.Close)
	return ts
}

func (s *clusterCreateServer) sent() (map[string]any, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.body, s.requests
}

func TestWorkSessionCreateClusterSendsOnlyTheCluster(t *testing.T) {
	srv := &clusterCreateServer{status: "active"}
	ts := srv.start(t)
	setupWorkSessionCommandConfig(t, ts.URL)
	clearWorkSessionAgentEnvironment(t)
	cmd := newWorkSessionCreateCmd(client.NewAlpaconAPIClient, utils.Stdio)
	require.NoError(t, cmd.ParseFlags([]string{"--purpose", "debug api pods", "--scope", "kube_read,kube_exec", "--cluster", "prod-east", "--expires-in", "1h"}))

	var runErr error
	_, stderr := testutil.CaptureOutput(t, func() {
		runErr = cmd.RunE(cmd, nil)
	})
	require.NoError(t, runErr)

	body, _ := srv.sent()
	require.NotNil(t, body)
	assert.Equal(t, []any{"6a3f1c2e-0000-4000-8000-000000000001"}, body["clusters"])
	assert.Equal(t, []any{"kube_read", "kube_exec"}, body["scopes"])
	assert.NotContains(t, body, "servers")
	assert.NotContains(t, body, "target_account_username")
	assert.NotContains(t, body, "sudo_policies")
	assert.Contains(t, stderr, "Next: alpacon kube login prod-east --work-session ses-k")
	assert.NotContains(t, stderr, "work-session update")
}

func TestWorkSessionCreateClusterSendsKubeReadWithKubeWrite(t *testing.T) {
	tests := []struct {
		name  string
		scope string
		agent bool
		want  []any
	}{
		{name: "kube_write alone", scope: "kube_write", want: []any{"kube_read", "kube_write"}},
		{name: "every kube scope", scope: "kube_exec,kube_write", want: []any{"kube_read", "kube_write", "kube_exec"}},
		{name: "agent with kube_write", scope: "kube_read,kube_write", agent: true, want: []any{"kube_read", "kube_write"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := &clusterCreateServer{status: "active"}
			ts := srv.start(t)
			args := []string{"create", "--purpose", "roll out api v2", "--scope", tt.scope, "--cluster", "prod-east", "--expires-in", "1h"}
			if tt.agent {
				args = append(args, "--requester-type", "agent")
			}

			_, stderr, exitCode := runWorkSessionHelperWithEnv(t, agentHelperEnv(), utils.OutputFormatTable, ts.URL, args...)

			assert.Zero(t, exitCode, "stderr: %s", stderr)
			body, _ := srv.sent()
			require.NotNil(t, body)
			assert.Equal(t, tt.want, body["scopes"])
		})
	}
}

// A server that predates kube_read refuses it; the message says so rather
// than that the scopes are wrong.
func TestWorkSessionCreateClusterNamesAnOlderServer(t *testing.T) {
	srv := &clusterCreateServer{refusal: `{"code":"work_session_invalid_scope","field_errors":{"scopes":[{"code":"work_session_invalid_scope","message":"Invalid input."}]}}`}
	ts := srv.start(t)

	stdout, stderr, exitCode := runWorkSessionHelperWithEnv(t, agentHelperEnv(), utils.OutputFormatJSON, ts.URL,
		"create", "--purpose", "roll out api v2", "--scope", "kube_read,kube_write", "--cluster", "prod-east", "--expires-in", "1h")

	assert.Equal(t, utils.ExitCodeGeneralError, exitCode, "stderr: %s", stderr)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, `"message":"Failed to create work session: `+olderServerScopeHint+`."`)
	assert.Contains(t, stderr, `"error_code":"work_session_invalid_scope"`)
}

// kube login refuses an API token, so the steps for an older server name the
// login before the command that opens the session.
func TestOlderServerScopeHintNamesTheLoginFirst(t *testing.T) {
	t.Parallel()

	_, afterLogin, found := strings.Cut(olderServerScopeHint, "'alpacon login' without -t")

	require.True(t, found, "hint: %s", olderServerScopeHint)
	assert.Contains(t, afterLogin, "'alpacon kube login CLUSTER --work-session SESSION_ID'")
}

// Only a personal API token turns a person's session into an agent's, so a
// login refused kube_exec is not told it used one.
func TestWorkSessionCreateClusterLeavesALoginsRefusalToTheServer(t *testing.T) {
	srv := &clusterCreateServer{refusal: `{"code":"work_session_scope_not_allowed"}`}
	ts := srv.start(t)

	_, stderr, exitCode := runWorkSessionHelperWithEnv(t, agentHelperEnv(), utils.OutputFormatJSON, ts.URL,
		"create", "--purpose", "debug api pods", "--scope", "kube_exec", "--cluster", "prod-east", "--expires-in", "1h")

	assert.Equal(t, utils.ExitCodeGeneralError, exitCode, "stderr: %s", stderr)
	assert.Contains(t, stderr, `"error_code":"work_session_scope_not_allowed"`)
	assert.NotContains(t, stderr, tokenKubeExecHint)
}

// A personal API token creates an agent session, so a refused kube_exec is
// named as such. An older server refuses kube_read before it looks at
// kube_exec, so its refusal is not blamed on the token.
func TestWorkSessionCreateClusterNamesKubeExecUnderAToken(t *testing.T) {
	const invalidScope = `{"code":"work_session_invalid_scope"}`
	const notAllowed = `{"code":"work_session_scope_not_allowed"}`
	tests := []struct {
		name    string
		token   bool
		scope   string
		refusal string
		want    string
	}{
		{name: "personal API token", token: true, scope: "kube_exec", refusal: notAllowed, want: tokenKubeExecHint},
		{name: "personal API token asking for kube_write too", token: true, scope: "kube_write,kube_exec", refusal: notAllowed, want: tokenKubeExecHint},
		{name: "personal API token on an older server", token: true, scope: "kube_exec", refusal: invalidScope, want: olderServerScopeHint},
		{name: "personal API token on an older server naming the choice", token: true, scope: "kube_write,kube_exec", refusal: `{"code":"validation_error","field_errors":{"scopes.0":[{"code":"invalid_choice"}]}}`, want: olderServerScopeHint},
		{name: "login on an older server", scope: "kube_write,kube_exec", refusal: invalidScope, want: olderServerScopeHint},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := &clusterCreateServer{refusal: tt.refusal}
			ts := srv.start(t)
			newClient := func() (*client.AlpaconClient, error) {
				ac, err := client.NewAlpaconAPIClient()
				if err == nil && tt.token {
					ac.SetAccessToken("")
					ac.Token = "personal-token"
				}
				return ac, err
			}

			stdout, stderr, exitCode := runWorkSessionTree(t, NewWorkSessionCmd(newClient, utils.Stdio), agentHelperEnv(), utils.OutputFormatJSON, ts.URL,
				"create", "--purpose", "debug api pods", "--scope", tt.scope, "--cluster", "prod-east", "--expires-in", "1h")

			assert.Equal(t, utils.ExitCodeGeneralError, exitCode, "stderr: %s", stderr)
			assert.Empty(t, stdout)
			assert.Contains(t, stderr, `"message":"Failed to create work session: `+tt.want+`."`)
		})
	}
}

func TestWorkSessionCreateClusterPendingPointsAtKubeLogin(t *testing.T) {
	srv := &clusterCreateServer{status: "pending"}
	ts := srv.start(t)

	stdout, stderr, exitCode := runWorkSessionHelperWithEnv(t, agentHelperEnv(), utils.OutputFormatJSON, ts.URL,
		"create", "--purpose", "debug", "--scope", "kube_read", "--cluster", "prod-east", "--expires-in", "1h")

	assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stderr: %s", stderr)
	assert.Contains(t, stdout, `"command": "alpacon kube login prod-east --work-session ses-k"`)
	assert.NotContains(t, stdout, "work-session use")
	assert.NotContains(t, stdout+stderr, "work-session update")
}

func TestWorkSessionCreateClusterRefusesFlagsBeforeAnyRequest(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		message string
	}{
		{
			name:    "account",
			args:    []string{"--scope", "kube_read", "--cluster", "prod-east", "--account", "root"},
			message: "--account cannot be combined with --cluster",
		},
		{
			name:    "sudo",
			args:    []string{"--scope", "kube_read", "--cluster", "prod-east", "--sudo", "systemctl restart nginx"},
			message: "--sudo cannot be combined with --cluster",
		},
		{
			name:    "server scope on a cluster",
			args:    []string{"--scope", "kube_read,command", "--cluster", "prod-east"},
			message: "a cluster session supports only kube_read, kube_write and kube_exec",
		},
		{
			name:    "the read scope's former name",
			args:    []string{"--scope", "kube", "--cluster", "prod-east"},
			message: "Invalid --scope: the kube scope is now kube_read; use kube_read instead",
		},
		{
			name:    "kube scope on servers",
			args:    []string{"--scope", "kube_read", "--server", "web-01"},
			message: "pass --cluster instead of --server",
		},
		{
			name:    "blank cluster",
			args:    []string{"--scope", "kube_read", "--cluster", " "},
			message: "--cluster must name a cluster",
		},
		{
			name:    "use",
			args:    []string{"--scope", "kube_read", "--cluster", "prod-east", "--use"},
			message: "--use cannot be combined with --cluster",
		},
		{
			name:    "agent with kube_exec",
			args:    []string{"--scope", "kube_read,kube_exec", "--cluster", "prod-east", "--requester-type", "agent"},
			message: `"kube_exec" is not allowed for agent sessions`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := &clusterCreateServer{status: "active"}
			ts := srv.start(t)
			args := append([]string{"create", "--purpose", "debug", "--expires-in", "1h"}, tt.args...)

			_, stderr, exitCode := runWorkSessionHelperWithEnv(t, agentHelperEnv(), utils.OutputFormatTable, ts.URL, args...)

			assert.Equal(t, utils.ExitCodeUsageError, exitCode, "stderr: %s", stderr)
			assert.Contains(t, stderr, tt.message)
			_, requests := srv.sent()
			assert.Zero(t, requests)
		})
	}
}

// Cobra refuses the pair itself, so it exits 2 like any other flag error.
func TestWorkSessionCreateRefusesServerWithCluster(t *testing.T) {
	srv := &clusterCreateServer{status: "active"}
	ts := srv.start(t)

	_, stderr, exitCode := runWorkSessionHelperWithEnv(t, agentHelperEnv(), utils.OutputFormatTable, ts.URL,
		"create", "--purpose", "debug", "--expires-in", "1h", "--scope", "kube_read", "--server", "web-01", "--cluster", "prod-east")

	assert.Equal(t, utils.ExitCodeUsageError, exitCode, "stderr: %s", stderr)
	assert.Contains(t, stderr, "[cluster server]")
	_, requests := srv.sent()
	assert.Zero(t, requests)
}

func TestWorkSessionCreateClusterLookupFailures(t *testing.T) {
	tests := []struct {
		name    string
		srv     *clusterCreateServer
		message string
	}{
		{name: "surface off", srv: &clusterCreateServer{notFound: true}, message: kubernetes.SurfaceNotEnabledMessage},
		{name: "unknown cluster", srv: &clusterCreateServer{clusters: "[]"}, message: "Failed to find the cluster: no cluster found with the given name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := tt.srv.start(t)

			_, stderr, exitCode := runWorkSessionHelperWithEnv(t, agentHelperEnv(), utils.OutputFormatTable, ts.URL,
				"create", "--purpose", "debug", "--expires-in", "1h", "--scope", "kube_read", "--cluster", "prod-east")

			assert.Equal(t, utils.ExitCodeGeneralError, exitCode, "stderr: %s", stderr)
			assert.Contains(t, stderr, tt.message)
			body, requests := tt.srv.sent()
			assert.Nil(t, body, "no session is created")
			assert.Equal(t, 1, requests)
		})
	}
}

// update cannot turn a server session into a cluster one, so a kube scope
// sent with --server is refused before any request.
func TestWorkSessionUpdateRefusesAKubeScopeWithServers(t *testing.T) {
	srv := &clusterCreateServer{status: "active"}
	ts := srv.start(t)

	_, stderr, exitCode := runWorkSessionHelperWithEnv(t, agentHelperEnv(), utils.OutputFormatTable, ts.URL,
		"update", "0b5d7e9a-0000-4000-8000-000000000002", "--scope", "kube_read", "--server", "web-01")

	assert.Equal(t, utils.ExitCodeUsageError, exitCode, "stderr: %s", stderr)
	assert.Contains(t, stderr, "pass --cluster instead of --server")
	_, requests := srv.sent()
	assert.Zero(t, requests)
}

// update sends kube_read with kube_write or kube_exec, as create does, and refuses
// a list that mixes kube and server scopes before any request.
func TestWorkSessionUpdateNormalizesKubeScopes(t *testing.T) {
	t.Parallel()
	const sessionRoute = "/api/work-sessions/sessions/550e8400-e29b-41d4-a716-446655440000/"
	tests := []struct {
		name     string
		scope    string
		want     []any
		wantCode int
		wantText string
	}{
		{name: "kube_write alone", scope: "kube_write", want: []any{"kube_read", "kube_write"}},
		{name: "kube_exec and kube_write", scope: "kube_exec,kube_write", want: []any{"kube_read", "kube_write", "kube_exec"}},
		{name: "server scopes untouched", scope: "websh,command", want: []any{"websh", "command"}},
		{name: "the read scope's former name", scope: "kube", wantCode: utils.ExitCodeUsageError, wantText: "Invalid --scope: the kube scope is now kube_read; use kube_read instead"},
		{name: "mixed", scope: "kube_write,command", wantCode: utils.ExitCodeUsageError, wantText: "a cluster session supports only kube_read, kube_write and kube_exec, not command; pass --scope kube_read to read, kube_read,kube_write to also change resources, and add kube_exec to exec into pods; a session that targets servers takes no kube scope."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var sent []any
			ts := cmdtest.Server(t, map[string]cmdtest.Reply{
				"PATCH " + sessionRoute: {Status: http.StatusOK, Body: `{"id":"550e8400-e29b-41d4-a716-446655440000","status":"active","scopes":["kube_read","kube_write"]}`, Inspect: func(r *http.Request) {
					var body map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Errorf("update body: %v", err)
						return
					}
					sent, _ = body["scopes"].([]any)
				}},
			})
			build := func(ios *utils.IOStreams) *cobra.Command { return newWorkSessionUpdateCmd(ts.Factory(), ios) }

			_, stderr, code := cmdtest.RunJSON(build, "550e8400-e29b-41d4-a716-446655440000", "--scope", tt.scope)

			assert.Equal(t, tt.wantCode, code, "stderr: %s", stderr)
			if tt.wantCode != 0 {
				assert.Contains(t, stderr, tt.wantText)
				assert.Zero(t, ts.Hits("PATCH "+sessionRoute))
				return
			}
			assert.Equal(t, tt.want, sent)
		})
	}
}

// A refusal of kube_read on a cluster session comes from a server that does
// not know the scope; on a server session the scope does not fit the target.
// Only such a refusal reads the session again.
func TestWorkSessionUpdateWordsARefusedKubeRead(t *testing.T) {
	t.Parallel()
	const sessionRoute = "/api/work-sessions/sessions/550e8400-e29b-41d4-a716-446655440000/"
	const invalidScope = `{"code":"work_session_invalid_scope"}`
	const clusterSession = `{"id":"550e8400-e29b-41d4-a716-446655440000","status":"active","scopes":["kube_read"],"clusters":[{"id":"6a3f1c2e-0000-4000-8000-000000000001","name":"prod-east"}]}`
	const agentClusterSession = `{"id":"550e8400-e29b-41d4-a716-446655440000","status":"active","requester_type":"agent","scopes":["kube_read"],"clusters":[{"id":"6a3f1c2e-0000-4000-8000-000000000001","name":"prod-east"}]}`
	tests := []struct {
		name     string
		scope    string
		refusal  cmdtest.Reply
		session  cmdtest.Reply
		want     string
		wantRead bool
	}{
		{name: "cluster session", scope: "kube_read,kube_write", refusal: cmdtest.Reply{Status: http.StatusBadRequest, Body: invalidScope}, session: cmdtest.Reply{Status: http.StatusOK, Body: clusterSession}, want: "Failed to update work session: " + olderServerScopeHint + ".", wantRead: true},
		{name: "server session", scope: "kube_read,kube_write", refusal: cmdtest.Reply{Status: http.StatusBadRequest, Body: invalidScope}, session: cmdtest.Reply{Status: http.StatusOK, Body: `{"id":"550e8400-e29b-41d4-a716-446655440000","status":"active","scopes":["command"],"servers":[{"id":"0b5d7e9a-0000-4000-8000-000000000002","name":"web-01"}]}`}, want: "Failed to update work session: the scopes do not match the target", wantRead: true},
		{name: "server session refusing an unknown choice", scope: "kube_read,kube_write", refusal: cmdtest.Reply{Status: http.StatusBadRequest, Body: `{"code":"validation_error","field_errors":{"scopes.0":[{"code":"invalid_choice"}]}}`}, session: cmdtest.Reply{Status: http.StatusOK, Body: `{"id":"550e8400-e29b-41d4-a716-446655440000","status":"active","scopes":["command"],"servers":[{"id":"0b5d7e9a-0000-4000-8000-000000000002","name":"web-01"}]}`}, want: "Failed to update work session: " + scopeTargetHint + ".", wantRead: true},
		{name: "unreadable session", scope: "kube_read,kube_write", refusal: cmdtest.Reply{Status: http.StatusBadRequest, Body: invalidScope}, session: cmdtest.Reply{Status: http.StatusInternalServerError, Body: `{"detail":"boom"}`}, want: "Failed to update work session: the kube scopes apply only to a session that targets a cluster; if this one does, " + olderServerScopeHint + ".", wantRead: true},
		{name: "agent cluster session with kube_exec", scope: "kube_write,kube_exec", refusal: cmdtest.Reply{Status: http.StatusBadRequest, Body: `{"code":"work_session_scope_not_allowed"}`}, session: cmdtest.Reply{Status: http.StatusOK, Body: agentClusterSession}, want: "Failed to update work session: " + agentKubeExecHint + "."},
		{name: "agent cluster session with kube_exec on an older server", scope: "kube_write,kube_exec", refusal: cmdtest.Reply{Status: http.StatusBadRequest, Body: `{"code":"validation_error","field_errors":{"scopes.0":[{"code":"invalid_choice"}]}}`}, session: cmdtest.Reply{Status: http.StatusOK, Body: agentClusterSession}, want: "Failed to update work session: " + olderServerScopeHint + ".", wantRead: true},
		{name: "cluster session with kube_exec", scope: "kube_exec", refusal: cmdtest.Reply{Status: http.StatusBadRequest, Body: invalidScope}, session: cmdtest.Reply{Status: http.StatusOK, Body: clusterSession}, want: "Failed to update work session: " + olderServerScopeHint + ".", wantRead: true},
		{name: "refusal of server scopes", scope: "command,websh", refusal: cmdtest.Reply{Status: http.StatusBadRequest, Body: invalidScope}, session: cmdtest.Reply{Status: http.StatusOK, Body: clusterSession}, want: "Failed to update work session: the scopes do not match the target"},
		{name: "server scope an agent cannot hold", scope: "websh", refusal: cmdtest.Reply{Status: http.StatusBadRequest, Body: `{"code":"work_session_scope_not_allowed"}`}, session: cmdtest.Reply{Status: http.StatusOK, Body: agentClusterSession}, want: "work_session_scope_not_allowed"},
		{name: "refusal that is not a 400", scope: "kube_read,kube_write", refusal: cmdtest.Reply{Status: http.StatusForbidden, Body: `{"code":"permission_denied","detail":"Denied."}`}, session: cmdtest.Reply{Status: http.StatusOK, Body: clusterSession}, want: "Denied."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := cmdtest.Server(t, map[string]cmdtest.Reply{
				"GET " + sessionRoute:   tt.session,
				"PATCH " + sessionRoute: tt.refusal,
			})
			build := func(ios *utils.IOStreams) *cobra.Command { return newWorkSessionUpdateCmd(ts.Factory(), ios) }

			_, stderr, code := cmdtest.RunCaptured(build, "550e8400-e29b-41d4-a716-446655440000", "--scope", tt.scope)

			assert.Equal(t, utils.ExitCodeGeneralError, code)
			assert.Contains(t, stderr, tt.want)
			assert.Equal(t, tt.wantRead, ts.Hits("GET "+sessionRoute) > 0)
		})
	}
}

func TestWorkSessionUseRefusesAClusterSessionAsAUsageError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/work-sessions/sessions/ses-k/" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"ses-k","status":"active","requester_type":"user","scopes":["kube_read"],"clusters":[{"id":"c-1","name":"prod-east"}]}`))
	}))
	t.Cleanup(ts.Close)

	_, stderr, exitCode := runWorkSessionHelperWithEnv(t, agentHelperEnv(), utils.OutputFormatTable, ts.URL, "use", "ses-k")

	assert.Equal(t, utils.ExitCodeUsageError, exitCode, "stderr: %s", stderr)
	assert.Contains(t, stderr, "alpacon kube login prod-east --work-session ses-k")
}

func TestTargetErrorHintLeavesAnUnknownOutcomeToItsWarning(t *testing.T) {
	t.Parallel()
	marked := utils.MarkOutcomeUnknown(&testCodedError{code: utils.WorkSessionNoServers, msg: "request refused"})

	hint := TargetErrorHint(marked)

	assert.Empty(t, hint)
}

// A refusal whose write may have landed keeps its own warning even when its
// code reads as an older server's refusal of the scopes.
func TestClusterTargetErrorHintLeavesAnUnknownOutcomeToItsWarning(t *testing.T) {
	t.Parallel()
	ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(*http.Request) (int, string) {
		return http.StatusBadRequest, `{"code":"work_session_invalid_scope"}`
	})}
	scopes := []string{ScopeKubeRead}
	_, err := wsapi.CreateWorkSession(ac, wsapi.WorkSessionCreateRequest{Scopes: scopes})
	require.Error(t, err)
	require.Equal(t, olderServerScopeHint, ClusterTargetErrorHint(err, scopes))

	assert.Empty(t, ClusterTargetErrorHint(utils.MarkOutcomeUnknown(err), scopes))
}

func TestRefusedAgentKubeExecLeavesAnUnknownOutcomeToItsWarning(t *testing.T) {
	t.Parallel()
	ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(*http.Request) (int, string) {
		return http.StatusBadRequest, `{"code":"work_session_scope_not_allowed"}`
	})}
	scopes := []string{ScopeKubeRead, ScopeKubeExec}
	_, err := wsapi.CreateWorkSession(ac, wsapi.WorkSessionCreateRequest{Scopes: scopes})
	require.Error(t, err)
	require.True(t, refusedAgentKubeExec(err, scopes))

	assert.False(t, refusedAgentKubeExec(utils.MarkOutcomeUnknown(err), scopes))
}
