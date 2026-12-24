package cmd

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/alpacax/alpacon-cli/pkg/aiagent"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

const (
	loginClusterID = "6a3f1c2e-0000-4000-8000-000000000001"
	loginWSID      = "0b5d7e9a-0000-4000-8000-000000000002"
	serverWSID     = "0b5d7e9a-0000-4000-8000-0000000000f0" // a server session
	loginToken     = "login-channel-token"
)

// kubeLoginServer answers the requests 'kube login' makes. Its fields set
// how the work session and the kube session come out.
type kubeLoginServer struct {
	wsCreateStatus string // status of a created work session
	wsPollStatus   string // status a read of it returns
	wsList         string // JSON array of the caller's sessions for the cluster
	kubeCreateCode string // code refusing the kube session, if any
	pendingReads   int    // reads of the session that answer pending before wsPollStatus
	kubeClosed     bool   // a read of the kube session answers it closed
	kubeReadRefuse string // body of a 403 a read of the kube session answers, if any
	requesterType  string // requester_type the session list must filter on; default user
	clusters       string // JSON array the cluster lookup answers; default prod-east
	surfaceOff     bool   // the cluster lookup answers 404
	rbacDrift      string // rbac_drift_warning of the created kube session as raw JSON; "" leaves it out
	wsCreateRefuse string // body of a 400 the work session create answers, if any
	wsScopes       string // JSON array of the work session's scopes; default those created, else ["kube_read"]
	pollScopes     string // JSON array a read of it returns; default wsScopes
	firstRead      string // the work session the first read answers, as JSON; "" answers wsPollStatus

	mu       sync.Mutex
	requests []string
	wsBody   map[string]any
	kubeBody map[string]any
	closed   []string
}

func (s *kubeLoginServer) workSession(status string) string {
	return s.workSessionWith(status, s.wsScopes)
}

func (s *kubeLoginServer) workSessionWith(status, scopes string) string {
	if scopes == "" {
		scopes = `["kube_read"]`
	}
	requester := s.requesterType
	if requester == "" {
		requester = "user"
	}
	return fmt.Sprintf(`{"id":%q,"status":%q,"requester_type":%q,"scopes":%s,
		"clusters":[{"id":%q,"name":"prod-east"}],"servers":[],"approval_request_id":"apr-1",
		"expires_at":"2099-01-01T00:00:00Z"}`, loginWSID, status, requester, scopes, loginClusterID)
}

func (s *kubeLoginServer) start(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.requests = append(s.requests, r.Method+" "+r.URL.Path)
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		decode := func() map[string]any {
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Errorf("request body of %s: %v", r.URL.Path, err)
			}
			return body
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/kubernetes/clusters/":
			if s.surfaceOff {
				http.Error(w, `{"detail":"Not found."}`, http.StatusNotFound)
				return
			}
			clusters := s.clusters
			if clusters == "" {
				clusters = fmt.Sprintf(`[{"id":%q,"name":"prod-east"}]`, loginClusterID)
			}
			_, _ = fmt.Fprintf(w, `{"count":1,"results":%s}`, clusters)
		case r.Method == http.MethodGet && r.URL.Path == "/api/iam/users/-/":
			_, _ = w.Write([]byte(`{"id":"u-1","username":"alice"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/work-sessions/sessions/":
			if got := r.URL.Query().Get("cluster"); got != loginClusterID {
				t.Errorf("session list filtered by cluster %q", got)
			}
			if got := r.URL.Query().Get("status"); got != "active,approved,pending" {
				t.Errorf("session list filtered by status %q", got)
			}
			// Only the caller's own sessions may be reused or waited on.
			if got := r.URL.Query().Get("assigned_user"); got != "u-1" {
				t.Errorf("session list filtered by assigned_user %q", got)
			}
			wantRequester := s.requesterType
			if wantRequester == "" {
				wantRequester = "user"
			}
			if got := r.URL.Query().Get("requester_type"); got != wantRequester {
				t.Errorf("session list filtered by requester_type %q, want %q", got, wantRequester)
			}
			list := s.wsList
			if list == "" {
				list = "[]"
			}
			_, _ = fmt.Fprintf(w, `{"count":0,"results":%s}`, list)
		case r.Method == http.MethodPost && r.URL.Path == "/api/work-sessions/sessions/":
			body := decode()
			s.mu.Lock()
			s.wsBody = body
			if s.wsScopes == "" {
				created, _ := json.Marshal(body["scopes"])
				s.wsScopes = string(created)
			}
			session := s.workSession(s.wsCreateStatus)
			s.mu.Unlock()
			if s.wsCreateRefuse != "" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(s.wsCreateRefuse))
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(session))
		case r.Method == http.MethodGet && r.URL.Path == "/api/work-sessions/sessions/"+serverWSID+"/":
			_, _ = fmt.Fprintf(w, `{"id":%q,"status":"active","requester_type":"user","scopes":["command"],
				"servers":[{"id":"s-1","name":"web-01"}],"clusters":[],"expires_at":"2099-01-01T00:00:00Z"}`, serverWSID)
		case r.Method == http.MethodGet && r.URL.Path == "/api/work-sessions/sessions/"+loginWSID+"/":
			s.mu.Lock()
			if first := s.firstRead; first != "" {
				s.firstRead = ""
				s.mu.Unlock()
				_, _ = w.Write([]byte(first))
				return
			}
			status := s.wsPollStatus
			if s.pendingReads > 0 {
				s.pendingReads--
				status = "pending"
			}
			scopes := s.pollScopes
			if scopes == "" {
				scopes = s.wsScopes
			}
			s.mu.Unlock()
			_, _ = w.Write([]byte(s.workSessionWith(status, scopes)))
		case r.Method == http.MethodPost && r.URL.Path == "/api/kubernetes/sessions/":
			body := decode()
			s.mu.Lock()
			s.kubeBody = body
			s.mu.Unlock()
			if s.kubeCreateCode != "" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = fmt.Fprintf(w, `{"code":%q}`, s.kubeCreateCode)
				return
			}
			warning := ""
			if s.rbacDrift != "" {
				warning = `"rbac_drift_warning":` + s.rbacDrift + `,`
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"id":"7c1e0000-0000-4000-8000-000000000003","cluster":%q,"channel_token":%q,%s
				"token_expired_at":"2099-01-01T00:00:00Z","proxy_url":"https://ws.example.com/kube/%s"}`, loginClusterID, loginToken, warning, loginClusterID)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/kubernetes/sessions/"):
			closedAt := "null"
			s.mu.Lock()
			closed, refuse := s.kubeClosed, s.kubeReadRefuse
			s.mu.Unlock()
			if refuse != "" {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(refuse))
				return
			}
			if closed {
				closedAt = `"2026-10-22T09:00:00Z"`
			}
			_, _ = fmt.Fprintf(w, `{"id":"7c1e0000-0000-4000-8000-000000000003","token_expired_at":"2099-01-02T00:00:00Z","closed_at":%s}`, closedAt)
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/kubernetes/sessions/") && strings.HasSuffix(r.URL.Path, "/close/"):
			s.mu.Lock()
			s.closed = append(s.closed, r.URL.Path)
			s.mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.String())
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(ts.Close)
	return ts
}

func (s *kubeLoginServer) bodies() (workSession, kubeSession map[string]any, closed []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.wsBody, s.kubeBody, append([]string(nil), s.closed...)
}

func (s *kubeLoginServer) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.requests...)
}

// kubeLoginHome is a home logged in through the browser, with the surface on.
// extra adds config keys, such as an active work session.
func kubeLoginHome(t *testing.T, workspaceURL string, extra ...map[string]any) string {
	t.Helper()
	cfg := map[string]any{
		"workspace_url": workspaceURL, "workspace_name": "ws", "kubernetes_surface": true,
		"access_token": "jwt", "access_token_expires_at": "2099-01-01T00:00:00Z",
	}
	for _, e := range extra {
		maps.Copy(cfg, e)
	}
	return writeKubeGateConfig(t, cfg)
}

// writeKubeRecord leaves a saved kube session for prod-east of the workspace
// at workspaceURL under home, and returns its path.
func writeKubeRecord(t *testing.T, home, workspaceURL string, record map[string]any) string {
	t.Helper()
	dir := filepath.Join(home, ".alpacon", "kube")
	require.NoError(t, os.MkdirAll(dir, 0700))
	sum := sha256.Sum256([]byte(workspaceURL + "\n" + "prod-east"))
	data, err := json.Marshal(record)
	require.NoError(t, err)
	path := filepath.Join(dir, hex.EncodeToString(sum[:])[:16]+".json")
	require.NoError(t, os.WriteFile(path, data, 0600))
	return path
}

func (s *kubeLoginServer) count(request string) int {
	n := 0
	for _, r := range s.seen() {
		if r == request {
			n++
		}
	}
	return n
}

// runKubeLogin runs the command in a child with no AI agent in its
// environment, so the session it asks for is a person's.
func runKubeLogin(t *testing.T, home string, args ...string) (stdout, stderr string, exitCode int) {
	t.Helper()
	return runKubeLoginWithEnv(t, home, nil, args...)
}

// runKubeLoginWithEnv appends extra ("KEY=value") last, so it overrides.
func runKubeLoginWithEnv(t *testing.T, home string, extra []string, args ...string) (stdout, stderr string, exitCode int) {
	t.Helper()
	env := []string{"GO_WANT_KUBE_GATE_HELPER=1", homeEnvVar() + "=" + home, "ALPACON_WORK_SESSION="}
	for _, name := range aiagent.Variables() {
		env = append(env, name+"=")
	}
	env = append(env, extra...)
	return runHelperProcess(t, "TestKubeGateHelperProcess", "kube-gate-helper", append([]string{"kube", "login"}, args...), env...)
}

func TestKubeLoginCreatesAClusterSessionAndWritesTheExecContext(t *testing.T) {
	t.Parallel()
	srv := &kubeLoginServer{wsCreateStatus: "active"}
	ts := srv.start(t)
	home := kubeLoginHome(t, ts.URL)
	path := filepath.Join(t.TempDir(), "config")

	stdout, stderr, exitCode := runKubeLogin(t, home, "prod-east", "--kubeconfig", path,
		"--purpose", "debug api pods", "--scope", "kube_exec", "--duration", "90m")

	require.Equal(t, 0, exitCode, "stderr: %s", stderr)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, `Context "alpacon-prod-east" ready (session expires `)
	assert.NotContains(t, stdout+stderr, loginToken)

	wsBody, kubeBody, _ := srv.bodies()
	assert.Equal(t, map[string]any{
		"description":    "debug api pods",
		"requester_type": "user",
		"scopes":         []any{"kube_read", "kube_exec"},
		"clusters":       []any{loginClusterID},
		"duration":       "01:30:00",
	}, wsBody, "no servers, no account and no absolute expiry")
	assert.Equal(t, loginWSID, kubeBody["work_session"])

	var cfg struct {
		Users []struct {
			Name string         `yaml:"name"`
			User map[string]any `yaml:"user"`
		} `yaml:"users"`
	}
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(data, &cfg))
	require.Len(t, cfg.Users, 1)
	assert.Equal(t, map[string]any{"exec": map[string]any{
		"apiVersion":         "client.authentication.k8s.io/v1",
		"command":            "alpacon",
		"args":               []any{"kube", "credentials", "--cluster", "prod-east"},
		"interactiveMode":    "Never",
		"provideClusterInfo": true,
	}}, cfg.Users[0].User)
	assert.NotContains(t, string(data), loginToken)

	records, err := filepath.Glob(filepath.Join(home, ".alpacon", "kube", "*.json"))
	require.NoError(t, err)
	require.Len(t, records, 1)
	var record map[string]any
	raw, err := os.ReadFile(records[0])
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &record))
	assert.Equal(t, "prod-east", record["cluster"])
	assert.Equal(t, loginToken, record["channel_token"])
	assert.Equal(t, loginWSID, record["work_session_id"])
	assert.Equal(t, "7c1e0000-0000-4000-8000-000000000003", record["kube_session_id"])
	if runtime.GOOS != "windows" {
		info, err := os.Stat(records[0])
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0600), info.Mode().Perm())
	}
}

// A second login reuses the session the first one used, opens a new kube
// session, and closes the one the first login opened.
func TestKubeLoginAgainReusesTheSessionAndClosesThePreviousKubeSession(t *testing.T) {
	t.Parallel()
	srv := &kubeLoginServer{wsCreateStatus: "active", wsPollStatus: "active"}
	ts := srv.start(t)
	home := kubeLoginHome(t, ts.URL)
	path := filepath.Join(t.TempDir(), "config")
	args := []string{"prod-east", "--kubeconfig", path, "--purpose", "x", "--scope", "kube_read", "--duration", "1h"}
	_, stderr, exitCode := runKubeLogin(t, home, args...)
	require.Equal(t, 0, exitCode, "stderr: %s", stderr)

	// The kube session id comes back the same, so the record names another.
	records, err := filepath.Glob(filepath.Join(home, ".alpacon", "kube", "*.json"))
	require.NoError(t, err)
	require.Len(t, records, 1)
	raw, err := os.ReadFile(records[0])
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(records[0], []byte(strings.Replace(string(raw),
		"7c1e0000-0000-4000-8000-000000000003", "7c1e0000-0000-4000-8000-0000000000aa", 1)), 0600))

	_, stderr, exitCode = runKubeLogin(t, home, "prod-east", "--kubeconfig", path)
	require.Equal(t, 0, exitCode, "stderr: %s", stderr)
	assert.Contains(t, stderr, "Using WorkSession "+loginWSID)
	creates := 0
	for _, r := range srv.seen() {
		if r == "POST /api/work-sessions/sessions/" {
			creates++
		}
	}
	assert.Equal(t, 1, creates, "the second login creates no work session")
	_, _, closed := srv.bodies()
	assert.Equal(t, []string{"/api/kubernetes/sessions/7c1e0000-0000-4000-8000-0000000000aa/close/"}, closed)
}

func TestKubeLoginRefusesBadInputBeforeAnyRequest(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		args    []string
		message string
	}{
		{name: "unknown scope", args: []string{"--scope", "kube_read,exec"}, message: "holds only kube_read, kube_write and kube_exec, not exec"},
		{name: "the read scope's former name", args: []string{"--scope", "kube"}, message: "the kube scope is now kube_read; use kube_read instead."},
		{name: "the former name beside kube_write", args: []string{"--scope", "kube,kube_write"}, message: "the kube scope is now kube_read; use kube_read instead."},
		{name: "bad duration", args: []string{"--duration", "soon"}, message: "invalid --duration value"},
		{name: "zero wait", args: []string{"--wait-approval", "0s"}, message: "invalid --wait-approval value"},
		{name: "bad port", args: []string{"--proxy-port", "70000"}, message: "--proxy-port must be a port number"},
		{name: "session and purpose", args: []string{"--work-session", loginWSID, "--purpose", "x"}, message: "cannot be combined with --work-session"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := &kubeLoginServer{}
			ts := srv.start(t)
			home := kubeLoginHome(t, ts.URL)

			_, stderr, exitCode := runKubeLogin(t, home, append([]string{"prod-east", "--kubeconfig", filepath.Join(t.TempDir(), "config")}, tt.args...)...)

			assert.Equal(t, utils.ExitCodeUsageError, exitCode, "stderr: %s", stderr)
			assert.Contains(t, stderr, tt.message)
			assert.Empty(t, srv.seen())
		})
	}
}

func TestKubeLoginWithoutPurposeNonInteractivelyIsAUsageError(t *testing.T) {
	t.Parallel()
	srv := &kubeLoginServer{}
	ts := srv.start(t)
	home := kubeLoginHome(t, ts.URL)

	_, stderr, exitCode := runKubeLogin(t, home, "prod-east", "--kubeconfig", filepath.Join(t.TempDir(), "config"))

	assert.Equal(t, utils.ExitCodeUsageError, exitCode, "stderr: %s", stderr)
	assert.Contains(t, stderr, "Non-interactive mode requires --purpose, --scope and --duration")
	assert.NotContains(t, srv.seen(), "POST /api/work-sessions/sessions/")
}

func TestKubeLoginRefusesATokenLogin(t *testing.T) {
	t.Parallel()
	srv := &kubeLoginServer{}
	ts := srv.start(t)
	home := kubeEnabledHome(t, ts.URL)

	_, stderr, exitCode := runKubeLogin(t, home, "prod-east", "--kubeconfig", filepath.Join(t.TempDir(), "config"),
		"--purpose", "x", "--scope", "kube_read", "--duration", "1h")

	assert.Equal(t, utils.ExitCodeGeneralError, exitCode)
	assert.Contains(t, stderr, "cannot open a kube session")
	assert.Empty(t, srv.seen(), "a token never creates a work session it cannot use")
}

func TestKubeLoginApprovalOutcomes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		poll     string
		exitCode int
		message  string
	}{
		{name: "still pending", poll: "pending", exitCode: utils.ExitCodePendingApproval, message: "alpacon kube login prod-east --work-session " + loginWSID},
		{name: "rejected", poll: "rejected", exitCode: utils.ExitCodeNotApproved, message: "work session was rejected"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := &kubeLoginServer{wsCreateStatus: "pending", wsPollStatus: tt.poll}
			ts := srv.start(t)
			home := kubeLoginHome(t, ts.URL)
			path := filepath.Join(t.TempDir(), "config")

			_, stderr, exitCode := runKubeLogin(t, home, "prod-east", "--kubeconfig", path,
				"--purpose", "x", "--scope", "kube_read", "--duration", "1h", "--wait-approval", "1s")

			assert.Equal(t, tt.exitCode, exitCode, "stderr: %s", stderr)
			assert.Contains(t, stderr, tt.message)
			assert.NotContains(t, srv.seen(), "POST /api/kubernetes/sessions/")
			assert.NoFileExists(t, path)
		})
	}
}

// A login cut short while its session waited on approval comes back to that
// session instead of filing a second one.
func TestKubeLoginResumesAPendingSessionForTheCluster(t *testing.T) {
	t.Parallel()
	srv := &kubeLoginServer{wsPollStatus: "active"}
	srv.wsList = "[" + srv.workSession("pending") + "]"
	ts := srv.start(t)
	home := kubeLoginHome(t, ts.URL)

	_, stderr, exitCode := runKubeLogin(t, home, "prod-east", "--kubeconfig", filepath.Join(t.TempDir(), "config"))

	require.Equal(t, 0, exitCode, "stderr: %s", stderr)
	assert.NotContains(t, srv.seen(), "POST /api/work-sessions/sessions/")
	_, kubeBody, _ := srv.bodies()
	assert.Equal(t, loginWSID, kubeBody["work_session"])
}

func TestKubeLoginGateRefusalExitsWithTheGateCode(t *testing.T) {
	t.Parallel()
	srv := &kubeLoginServer{kubeCreateCode: utils.WorkSessionClusterNotAllowed}
	ts := srv.start(t)
	home := kubeLoginHome(t, ts.URL)
	path := filepath.Join(t.TempDir(), "config")

	_, stderr, exitCode := runKubeLogin(t, home, "prod-east", "--kubeconfig", path, "--work-session", loginWSID)

	assert.Equal(t, utils.ExitCodeWorkSessionDenied, exitCode, "stderr: %s", stderr)
	assert.Contains(t, stderr, "target cluster is not in this session")
	assert.Contains(t, stderr, "target cluster: prod-east")
	assert.NoFileExists(t, path)
	assert.NoFileExists(t, path+".lock")
	records, err := filepath.Glob(filepath.Join(home, ".alpacon", "kube", "*.json"))
	require.NoError(t, err)
	assert.Empty(t, records)
}

// The command the wait prints to resume names the session, so naming a
// session still pending waits on it rather than failing at the gate.
func TestKubeLoginWaitsOnANamedPendingSession(t *testing.T) {
	t.Parallel()
	srv := &kubeLoginServer{wsPollStatus: "active", pendingReads: 1}
	ts := srv.start(t)
	home := kubeLoginHome(t, ts.URL)

	_, stderr, exitCode := runKubeLogin(t, home, "prod-east", "--kubeconfig", filepath.Join(t.TempDir(), "config"), "--work-session", loginWSID)

	require.Equal(t, 0, exitCode, "stderr: %s", stderr)
	assert.Contains(t, stderr, "is pending; waiting up to 5m0s")
	_, kubeBody, _ := srv.bodies()
	assert.Equal(t, loginWSID, kubeBody["work_session"])
}

// Without --scope an agent asks for kube_read alone, and it may ask for kube_write.
func TestKubeLoginAgentScopes(t *testing.T) {
	t.Parallel()
	const note = "pass --scope kube_read,kube_write when the work changes resources"
	tests := []struct {
		name     string
		args     []string
		want     []any
		wantNote bool
	}{
		{name: "no scope", want: []any{"kube_read"}, wantNote: true},
		{name: "kube_write", args: []string{"--scope", "kube_read,kube_write"}, want: []any{"kube_read", "kube_write"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := &kubeLoginServer{wsCreateStatus: "active", requesterType: "agent"}
			ts := srv.start(t)
			home := kubeLoginHome(t, ts.URL)
			args := append([]string{"prod-east", "--kubeconfig", filepath.Join(t.TempDir(), "config"), "--purpose", "x", "--duration", "1h"}, tt.args...)

			_, stderr, exitCode := runKubeLoginWithEnv(t, home, []string{"AI_AGENT=test-agent"}, args...)

			require.Equal(t, 0, exitCode, "stderr: %s", stderr)
			wsBody, _, _ := srv.bodies()
			assert.Equal(t, "agent", wsBody["requester_type"])
			assert.Equal(t, tt.want, wsBody["scopes"])
			assert.Equal(t, tt.wantNote, strings.Contains(stderr, note), "stderr: %s", stderr)
		})
	}
}

func TestKubeLoginFailuresAreEnvelopesUnderJSON(t *testing.T) {
	t.Parallel()
	srv := &kubeLoginServer{}
	ts := srv.start(t)
	home := kubeEnabledHome(t, ts.URL)

	stdout, stderr, exitCode := runKubeGate(t, home, "--output", "json", "kube", "login", "prod-east",
		"--kubeconfig", filepath.Join(t.TempDir(), "config"))

	assert.Equal(t, utils.ExitCodeGeneralError, exitCode)
	assert.Empty(t, stdout)
	var envelope map[string]any
	require.NoError(t, json.Unmarshal([]byte(stderr), &envelope), "stderr: %s", stderr)
	assert.Equal(t, false, envelope["ok"])
	assert.InDelta(t, utils.ExitCodeGeneralError, envelope["exit_code"], 0)
	assert.Contains(t, envelope["message"], "cannot open a kube session")
}

// The active slot holds only a server session, which no kube session opens
// under, so it is not read: a fitting session comes from the list or is created.
func TestKubeLoginIgnoresTheActiveWorkSession(t *testing.T) {
	t.Parallel()
	srv := &kubeLoginServer{wsCreateStatus: "active"}
	ts := srv.start(t)
	home := kubeLoginHome(t, ts.URL, map[string]any{"active_work_sessions": map[string]string{"ws": serverWSID}})

	_, stderr, exitCode := runKubeLogin(t, home, "prod-east", "--kubeconfig", filepath.Join(t.TempDir(), "config"),
		"--purpose", "x", "--scope", "kube_read", "--duration", "1h")

	require.Equal(t, 0, exitCode, "stderr: %s", stderr)
	assert.Zero(t, srv.count("GET /api/work-sessions/sessions/"+serverWSID+"/"))
	assert.Equal(t, 1, srv.count("POST /api/work-sessions/sessions/"))
}

// ALPACON_WORK_SESSION is used when it serves the cluster, waited on while it
// is pending, and passed over for a lookup when it names a server session.
func TestKubeLoginWithTheWorkSessionVariable(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		srv     *kubeLoginServer
		env     string
		args    []string
		message string
		creates int
	}{
		{name: "usable", srv: &kubeLoginServer{wsPollStatus: "active"}, env: loginWSID,
			message: "Using WorkSession " + loginWSID + " from ALPACON_WORK_SESSION"},
		{name: "pending", srv: &kubeLoginServer{wsPollStatus: "active", pendingReads: 1}, env: loginWSID,
			message: "is pending; waiting up to 5m0s"},
		{name: "a server session", srv: &kubeLoginServer{wsCreateStatus: "active"}, env: serverWSID,
			args:    []string{"--purpose", "x", "--scope", "kube_read", "--duration", "1h"},
			message: "ALPACON_WORK_SESSION names a WorkSession that does not serve prod-east", creates: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := tt.srv.start(t)
			home := kubeLoginHome(t, ts.URL)

			_, stderr, exitCode := runKubeLoginWithEnv(t, home, []string{"ALPACON_WORK_SESSION=" + tt.env},
				append([]string{"prod-east", "--kubeconfig", filepath.Join(t.TempDir(), "config")}, tt.args...)...)

			require.Equal(t, 0, exitCode, "stderr: %s", stderr)
			assert.Contains(t, stderr, tt.message)
			assert.Equal(t, tt.creates, tt.srv.count("POST /api/work-sessions/sessions/"))
			_, kubeBody, _ := tt.srv.bodies()
			assert.Equal(t, loginWSID, kubeBody["work_session"])
		})
	}
}

func TestKubeLoginClusterLookupFailures(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		srv     *kubeLoginServer
		message string
	}{
		{name: "surface off", srv: &kubeLoginServer{surfaceOff: true}, message: "Kubernetes support is not enabled on this workspace"},
		{name: "unknown cluster", srv: &kubeLoginServer{clusters: "[]"}, message: "Failed to find the cluster: no cluster found with the given name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := tt.srv.start(t)
			home := kubeLoginHome(t, ts.URL)

			_, stderr, exitCode := runKubeLogin(t, home, "prod-east", "--kubeconfig", filepath.Join(t.TempDir(), "config"),
				"--purpose", "x", "--scope", "kube_read", "--duration", "1h")

			assert.Equal(t, utils.ExitCodeGeneralError, exitCode, "stderr: %s", stderr)
			assert.Contains(t, stderr, tt.message)
			assert.Equal(t, []string{"GET /api/kubernetes/clusters/"}, tt.srv.seen(), "no WorkSession is looked up or created")
		})
	}
}

// A --work-session that is not one path segment never reaches a request path.
func TestKubeLoginRefusesAnUnusableWorkSessionID(t *testing.T) {
	t.Parallel()
	srv := &kubeLoginServer{}
	ts := srv.start(t)
	home := kubeLoginHome(t, ts.URL)

	_, stderr, exitCode := runKubeLogin(t, home, "prod-east", "--kubeconfig", filepath.Join(t.TempDir(), "config"), "--work-session", "../x")

	assert.Equal(t, utils.ExitCodeUsageError, exitCode, "stderr: %s", stderr)
	assert.Contains(t, stderr, "Invalid --work-session")
	assert.Equal(t, []string{"GET /api/kubernetes/clusters/"}, srv.seen())
}

func TestKubeLoginPicksAnActiveSessionFromTheList(t *testing.T) {
	t.Parallel()
	srv := &kubeLoginServer{}
	srv.wsList = "[" + srv.workSession("active") + "]"
	ts := srv.start(t)
	home := kubeLoginHome(t, ts.URL)

	_, stderr, exitCode := runKubeLogin(t, home, "prod-east", "--kubeconfig", filepath.Join(t.TempDir(), "config"))

	require.Equal(t, 0, exitCode, "stderr: %s", stderr)
	assert.Zero(t, srv.count("POST /api/work-sessions/sessions/"))
	assert.Zero(t, srv.count("GET /api/work-sessions/sessions/"+loginWSID+"/"), "an active session from the list is not waited on")
}

// A login that names no scope still needs kube_read, so it passes over a
// session that lacks it and, with no purpose to create another, stops.
func TestKubeLoginWithoutScopeSkipsASessionWithoutKubeRead(t *testing.T) {
	t.Parallel()
	srv := &kubeLoginServer{wsScopes: `["kube"]`}
	srv.wsList = "[" + srv.workSession("active") + "]"
	ts := srv.start(t)
	home := kubeLoginHome(t, ts.URL)

	_, stderr, exitCode := runKubeLogin(t, home, "prod-east", "--kubeconfig", filepath.Join(t.TempDir(), "config"))

	assert.Equal(t, utils.ExitCodeUsageError, exitCode, "stderr: %s", stderr)
	assert.Zero(t, srv.count("POST /api/kubernetes/sessions/"))
}

// A login that asks for kube_write passes over a read-only session, whether the
// list or the previous login offers it, and creates one that holds the scope.
func TestKubeLoginAskingForWritesSkipsAReadOnlySession(t *testing.T) {
	t.Parallel()
	srv := &kubeLoginServer{wsCreateStatus: "active", wsPollStatus: "active"}
	srv.wsList = "[" + srv.workSession("active") + "]"
	ts := srv.start(t)
	home := kubeLoginHome(t, ts.URL)
	path := filepath.Join(t.TempDir(), "config")

	_, stderr, exitCode := runKubeLogin(t, home, "prod-east", "--kubeconfig", path)
	require.Equal(t, 0, exitCode, "stderr: %s", stderr)
	require.Zero(t, srv.count("POST /api/work-sessions/sessions/"), "a login that names no scope reuses the read-only session")

	_, stderr, exitCode = runKubeLogin(t, home, "prod-east", "--kubeconfig", path,
		"--purpose", "roll out api v2", "--scope", "kube_write", "--duration", "1h")

	require.Equal(t, 0, exitCode, "stderr: %s", stderr)
	assert.Equal(t, 1, srv.count("POST /api/work-sessions/sessions/"))
	wsBody, _, _ := srv.bodies()
	assert.Equal(t, []any{"kube_read", "kube_write"}, wsBody["scopes"])
}

// A login that asks for kube_write reuses a session that already holds it,
// and opens a kube session on one that keeps it through approval.
func TestKubeLoginAskingForWritesUsesAWriteSession(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		srv     *kubeLoginServer
		list    bool
		creates int
	}{
		{name: "reused from the list", srv: &kubeLoginServer{wsScopes: `["kube_read","kube_write"]`}, list: true},
		{name: "approved with it", srv: &kubeLoginServer{wsCreateStatus: "pending", wsPollStatus: "active"}, creates: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if tt.list {
				tt.srv.wsList = "[" + tt.srv.workSession("active") + "]"
			}
			ts := tt.srv.start(t)
			home := kubeLoginHome(t, ts.URL)
			path := filepath.Join(t.TempDir(), "config")

			_, stderr, exitCode := runKubeLogin(t, home, "prod-east", "--kubeconfig", path,
				"--purpose", "roll out api v2", "--scope", "kube_read,kube_write", "--duration", "1h")

			require.Equal(t, 0, exitCode, "stderr: %s", stderr)
			assert.Equal(t, tt.creates, tt.srv.count("POST /api/work-sessions/sessions/"))
			_, kubeBody, _ := tt.srv.bodies()
			assert.Equal(t, loginWSID, kubeBody["work_session"])
			assert.FileExists(t, path)
		})
	}
}

// A session named with --work-session is waited on whatever its read scope is
// called, since an older server's console still creates it with kube.
func TestKubeLoginWaitsOnANamedSessionOfAnOlderServer(t *testing.T) {
	t.Parallel()
	for _, requester := range []string{"user", "agent"} {
		t.Run(requester, func(t *testing.T) {
			t.Parallel()
			srv := &kubeLoginServer{wsPollStatus: "active", pendingReads: 1, requesterType: requester, wsScopes: `["kube"]`}
			ts := srv.start(t)
			home := kubeLoginHome(t, ts.URL)
			var env []string
			if requester == "agent" {
				env = []string{"AI_AGENT=test-agent"}
			}

			_, stderr, exitCode := runKubeLoginWithEnv(t, home, env, "prod-east", "--kubeconfig", filepath.Join(t.TempDir(), "config"), "--work-session", loginWSID)

			require.Equal(t, 0, exitCode, "stderr: %s", stderr)
			assert.Equal(t, 2, srv.count("GET /api/work-sessions/sessions/"+loginWSID+"/"), "one read, then one poll that finds it active")
			assert.Equal(t, 1, srv.count("POST /api/kubernetes/sessions/"))
		})
	}
}

// A login that asks only to read, as an agent without --scope does, passes over
// a session that holds kube_write and creates a read-only one.
func TestKubeLoginReadingSkipsAWriteSession(t *testing.T) {
	t.Parallel()
	const writeSession = `{"id":"9b2d4c6e-0000-4000-8000-000000000003","status":"active","requester_type":%q,"scopes":["kube_read","kube_write"],"clusters":[{"id":%q,"name":"prod-east"}],"servers":[],"expires_at":"2099-01-01T00:00:00Z"}`
	tests := []struct {
		name          string
		env           []string
		requesterType string
		args          []string
	}{
		{name: "read scope", requesterType: "user", args: []string{"--scope", "kube_read"}},
		{name: "agent without scope", env: []string{"AI_AGENT=test-agent"}, requesterType: "agent"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := &kubeLoginServer{wsCreateStatus: "active", requesterType: tt.requesterType}
			srv.wsList = "[" + fmt.Sprintf(writeSession, tt.requesterType, loginClusterID) + "]"
			ts := srv.start(t)
			home := kubeLoginHome(t, ts.URL)
			args := append([]string{"prod-east", "--kubeconfig", filepath.Join(t.TempDir(), "config"), "--purpose", "read pod logs", "--duration", "1h"}, tt.args...)

			_, stderr, exitCode := runKubeLoginWithEnv(t, home, tt.env, args...)

			require.Equal(t, 0, exitCode, "stderr: %s", stderr)
			assert.Equal(t, 1, srv.count("POST /api/work-sessions/sessions/"))
			wsBody, kubeBody, _ := srv.bodies()
			assert.Equal(t, []any{"kube_read"}, wsBody["scopes"])
			assert.Equal(t, loginWSID, kubeBody["work_session"])
		})
	}
}

// A session that turns active without the kube_write a login asked for opens
// for what was granted, exits 0 and warns that writes were not granted.
func TestKubeLoginOpensWithoutWritesNotGranted(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		srv   *kubeLoginServer
		env   []string
		scope string
		want  []any
	}{
		{name: "created active without it", srv: &kubeLoginServer{wsCreateStatus: "active", wsScopes: `["kube_read"]`}, scope: "kube_write", want: []any{"kube_read"}},
		{name: "approved without it", srv: &kubeLoginServer{wsCreateStatus: "pending", wsPollStatus: "active", wsScopes: `["kube_read","kube_write"]`, pollScopes: `["kube_read"]`}, scope: "kube_read,kube_write", want: []any{"kube_read"}},
		{name: "approved with pod access and without it", srv: &kubeLoginServer{wsCreateStatus: "pending", wsPollStatus: "active", pollScopes: `["kube_read","kube_exec"]`}, scope: "kube_write,kube_exec", want: []any{"kube_read", "kube_exec"}},
		{name: "agent approved without it", srv: &kubeLoginServer{wsCreateStatus: "pending", wsPollStatus: "active", requesterType: "agent", pollScopes: `["kube_read"]`}, env: []string{"AI_AGENT=test-agent"}, scope: "kube_write", want: []any{"kube_read"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := tt.srv.start(t)
			home := kubeLoginHome(t, ts.URL)
			path := filepath.Join(t.TempDir(), "config")

			stdout, stderr, exitCode := runKubeLoginWithEnv(t, home, tt.env, "prod-east", "--output", "json", "--kubeconfig", path,
				"--purpose", "roll out api v2", "--scope", tt.scope, "--duration", "1h")

			require.Equal(t, 0, exitCode, "stderr: %s", stderr)
			assert.Contains(t, stderr, "Warning: Writes were not granted: WorkSession "+loginWSID+" became active without kube_write, so Alpacon does not allow create, update, patch and delete on it.")
			var result map[string]any
			require.NoError(t, json.Unmarshal([]byte(stdout), &result), "stdout: %s", stdout)
			assert.Equal(t, tt.want, result["scopes"])
			assert.Equal(t, 1, tt.srv.count("POST /api/kubernetes/sessions/"))
			assert.FileExists(t, path)
		})
	}
}

// A pending session the login found, rather than created, opens the same way
// when it is approved without kube_write.
func TestKubeLoginOpensAFoundSessionWithoutWritesNotGranted(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		list bool
		env  []string
	}{
		{name: "from the list", list: true},
		{name: "from ALPACON_WORK_SESSION", env: []string{"ALPACON_WORK_SESSION=" + loginWSID}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := &kubeLoginServer{wsPollStatus: "active", wsScopes: `["kube_read"]`}
			pending := srv.workSessionWith("pending", `["kube_read","kube_write"]`)
			if tt.list {
				srv.wsList = "[" + pending + "]"
			} else {
				srv.firstRead = pending
			}
			ts := srv.start(t)
			home := kubeLoginHome(t, ts.URL)

			_, stderr, exitCode := runKubeLoginWithEnv(t, home, tt.env, "prod-east", "--kubeconfig", filepath.Join(t.TempDir(), "config"), "--scope", "kube_write")

			require.Equal(t, 0, exitCode, "stderr: %s", stderr)
			assert.Contains(t, stderr, "Writes were not granted")
			assert.Zero(t, srv.count("POST /api/work-sessions/sessions/"))
			assert.Equal(t, 1, srv.count("POST /api/kubernetes/sessions/"))
		})
	}
}

// A login whose kube session could not be opened does not say it opened one
// without writes.
func TestKubeLoginWarnsOfMissingWritesOnlyOnceOpen(t *testing.T) {
	t.Parallel()
	srv := &kubeLoginServer{wsCreateStatus: "active", wsScopes: `["kube_read"]`, kubeCreateCode: "cluster_not_connected"}
	ts := srv.start(t)
	home := kubeLoginHome(t, ts.URL)

	_, stderr, exitCode := runKubeLogin(t, home, "prod-east", "--kubeconfig", filepath.Join(t.TempDir(), "config"),
		"--purpose", "roll out api v2", "--scope", "kube_write", "--duration", "1h")

	assert.Equal(t, utils.ExitCodeGeneralError, exitCode, "stderr: %s", stderr)
	assert.NotContains(t, stderr, "Writes were not granted")
}

// A session that turns active with other scopes than the login asked for, a
// missing kube_write alone aside, opens no kube session and writes no
// kubeconfig. The step it names keeps the login's own flags.
func TestKubeLoginRefusesASessionWhoseScopesChanged(t *testing.T) {
	t.Parallel()
	const without = "became active without kube_exec, which this login asked for"
	const withoutBoth = "became active without kube_write, kube_exec, which this login asked for"
	const withoutWrites = "became active without kube_write, which this login asked for"
	const with = "became active with kube_write, which this login did not ask for"
	found := "[" + (&kubeLoginServer{}).workSessionWith("pending", `["kube_read","kube_write","kube_exec"]`) + "]"
	tests := []struct {
		name  string
		srv   *kubeLoginServer
		env   []string
		scope []string
		want  string
	}{
		{name: "created active without it", srv: &kubeLoginServer{wsCreateStatus: "active", wsScopes: `["kube_read"]`}, scope: []string{"--scope", "kube_read,kube_exec"}, want: without},
		{name: "approved without it", srv: &kubeLoginServer{wsCreateStatus: "pending", wsPollStatus: "active", wsScopes: `["kube_read","kube_exec"]`, pollScopes: `["kube_read"]`}, scope: []string{"--scope", "kube_read,kube_exec"}, want: without},
		{name: "approved without writes and pod access", srv: &kubeLoginServer{wsCreateStatus: "pending", wsPollStatus: "active", pollScopes: `["kube_read"]`}, scope: []string{"--scope", "kube_write,kube_exec"}, want: withoutBoth},
		{name: "created and approved with other scopes", srv: &kubeLoginServer{wsCreateStatus: "pending", wsPollStatus: "active", pollScopes: `["kube_read","kube_exec"]`}, scope: []string{"--scope", "kube_write"}, want: withoutWrites},
		{name: "found and approved with other scopes", srv: &kubeLoginServer{wsList: found, wsPollStatus: "active", pollScopes: `["kube_read","kube_exec"]`}, scope: []string{"--scope", "kube_write"}, want: withoutWrites},
		{name: "created active with it", srv: &kubeLoginServer{wsCreateStatus: "active", wsScopes: `["kube_read","kube_write"]`}, scope: []string{"--scope", "kube_read"}, want: with},
		{name: "approved with it", srv: &kubeLoginServer{wsCreateStatus: "pending", wsPollStatus: "active", wsScopes: `["kube_read"]`, pollScopes: `["kube_read","kube_write"]`}, scope: []string{"--scope", "kube_read"}, want: with},
		{name: "agent default approved with it", srv: &kubeLoginServer{wsCreateStatus: "pending", wsPollStatus: "active", requesterType: "agent", wsScopes: `["kube_read"]`, pollScopes: `["kube_read","kube_write"]`}, env: []string{"AI_AGENT=test-agent"}, want: with},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := tt.srv.start(t)
			home := kubeLoginHome(t, ts.URL)
			path := filepath.Join(t.TempDir(), "team config")
			args := append([]string{"prod-east", "--kubeconfig", path, "--proxy-port", "18443", "--purpose", "roll out api v2", "--duration", "1h"}, tt.scope...)

			_, stderr, exitCode := runKubeLoginWithEnv(t, home, tt.env, args...)

			assert.Equal(t, utils.ExitCodeGeneralError, exitCode, "stderr: %s", stderr)
			refusal := "WorkSession " + loginWSID + " " + tt.want + ", so no kube session was opened."
			_, line, found := strings.Cut(stderr, refusal)
			require.True(t, found, "stderr: %s", stderr)
			line, _, _ = strings.Cut(line, "\n")
			assert.Contains(t, line, "--proxy-port 18443")
			assert.Contains(t, line, filepath.Base(path))
			assert.Zero(t, tt.srv.count("POST /api/kubernetes/sessions/"))
			assert.NoFileExists(t, path)
		})
	}
}

// A session named with --work-session is waited on whatever its scopes, even
// by an agent that named none.
func TestKubeLoginAgentWaitsOnANamedWriteSession(t *testing.T) {
	t.Parallel()
	srv := &kubeLoginServer{wsPollStatus: "active", pendingReads: 1, requesterType: "agent", wsScopes: `["kube_read","kube_write"]`}
	ts := srv.start(t)
	home := kubeLoginHome(t, ts.URL)

	_, stderr, exitCode := runKubeLoginWithEnv(t, home, []string{"AI_AGENT=test-agent"}, "prod-east", "--kubeconfig", filepath.Join(t.TempDir(), "config"), "--work-session", loginWSID)

	require.Equal(t, 0, exitCode, "stderr: %s", stderr)
	assert.Equal(t, 2, srv.count("GET /api/work-sessions/sessions/"+loginWSID+"/"), "one read, then one poll that finds it active")
	_, kubeBody, _ := srv.bodies()
	assert.Equal(t, loginWSID, kubeBody["work_session"])
}

// A server that predates kube_read refuses it, and the message says the
// server is older rather than that the scopes are wrong.
func TestKubeLoginNamesAnOlderServer(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		refusal string
	}{
		{name: "invalid scope", refusal: `{"code":"work_session_invalid_scope"}`},
		{name: "unknown choice", refusal: `{"code":"validation_error","field_errors":{"scopes.0":[{"code":"invalid_choice"}]}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := &kubeLoginServer{wsCreateRefuse: tt.refusal}
			ts := srv.start(t)
			home := kubeLoginHome(t, ts.URL)

			_, stderr, exitCode := runKubeLogin(t, home, "prod-east", "--kubeconfig", filepath.Join(t.TempDir(), "config"),
				"--purpose", "read pod logs", "--scope", "kube_read", "--duration", "1h")

			assert.Equal(t, utils.ExitCodeGeneralError, exitCode, "stderr: %s", stderr)
			assert.Contains(t, stderr, "Failed to create a WorkSession: this workspace's Alpacon server is older and does not know the kube_read scope")
		})
	}
}

// A record another workspace left is neither reused nor closed: this login's
// credentials do not reach it.
func TestKubeLoginLeavesAnotherWorkspacesRecordAlone(t *testing.T) {
	t.Parallel()
	srv := &kubeLoginServer{wsCreateStatus: "active"}
	ts := srv.start(t)
	home := kubeLoginHome(t, ts.URL)
	other := writeKubeRecord(t, home, "https://other.example.com", map[string]any{
		"cluster": "prod-east", "workspace_name": "other", "workspace_url": "https://other.example.com",
		"kube_session_id": "7c1e0000-0000-4000-8000-0000000000bb", "work_session_id": "0b5d7e9a-0000-4000-8000-0000000000bb",
		"channel_token": "other-token",
	})
	before, err := os.ReadFile(other)
	require.NoError(t, err)

	_, stderr, exitCode := runKubeLogin(t, home, "prod-east", "--kubeconfig", filepath.Join(t.TempDir(), "config"),
		"--purpose", "x", "--scope", "kube_read", "--duration", "1h")

	require.Equal(t, 0, exitCode, "stderr: %s", stderr)
	assert.Zero(t, srv.count("GET /api/work-sessions/sessions/0b5d7e9a-0000-4000-8000-0000000000bb/"))
	_, _, closed := srv.bodies()
	assert.Empty(t, closed)
	after, err := os.ReadFile(other)
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after), "the other workspace keeps its token")
	records, err := filepath.Glob(filepath.Join(home, ".alpacon", "kube", "*.json"))
	require.NoError(t, err)
	assert.Len(t, records, 2)
}

func TestKubeLoginJSONResult(t *testing.T) {
	t.Parallel()
	srv := &kubeLoginServer{wsCreateStatus: "active"}
	ts := srv.start(t)
	home := kubeLoginHome(t, ts.URL)
	path := filepath.Join(t.TempDir(), "config")

	stdout, stderr, exitCode := runKubeLogin(t, home, "prod-east", "--output", "json",
		"--kubeconfig", path, "--purpose", "x", "--scope", "kube_read", "--duration", "1h")

	require.Equal(t, 0, exitCode, "stderr: %s", stderr)
	assert.JSONEq(t, fmt.Sprintf(`{
		"context": "alpacon-prod-east",
		"kubeconfig": %q,
		"kube_session_id": "7c1e0000-0000-4000-8000-000000000003",
		"cluster_id": %q,
		"work_session_id": %q,
		"proxy_url": "https://ws.example.com/kube/%s",
		"token_expires_at": "2099-01-01T00:00:00Z",
		"previous_context": "",
		"rbac_drift_warning": null,
		"work_session_created": true,
		"scopes": ["kube_read"]
	}`, path, loginClusterID, loginWSID, loginClusterID), stdout)
}

// A session that opened with an RBAC drift warning still logs in: the warning
// is one stderr line, the exit code stays 0, and --output json carries the
// server's object.
func TestKubeLoginWarnsWhenTheSessionOpenedOnADriftedCluster(t *testing.T) {
	t.Parallel()
	const warning = `{"cluster_external_grants":0,"namespaced_external_grants":3,"incomplete":false,"checked_at":"2026-11-10T09:00:00Z","policy":"warn_namespaced"}`
	const line = `Warning: Cluster "prod-east" has RBAC bindings made outside Alpacon that widen what this session's identity may do (external grants: 3 namespaced); the workspace policy allows the session anyway.`
	for _, format := range []string{"table", "json"} {
		t.Run(format, func(t *testing.T) {
			t.Parallel()
			srv := &kubeLoginServer{wsCreateStatus: "active", rbacDrift: warning}
			ts := srv.start(t)
			home := kubeLoginHome(t, ts.URL)

			stdout, stderr, exitCode := runKubeLogin(t, home, "prod-east", "--output", format,
				"--kubeconfig", filepath.Join(t.TempDir(), "config"), "--purpose", "x", "--scope", "kube_read", "--duration", "1h")

			require.Equal(t, 0, exitCode, "stderr: %s", stderr)
			assert.Equal(t, 1, strings.Count(stderr, "RBAC bindings"), "stderr: %s", stderr)
			assert.Contains(t, stderr, line+"\n")
			if format == "json" {
				var result map[string]json.RawMessage
				require.NoError(t, json.Unmarshal([]byte(stdout), &result))
				assert.JSONEq(t, warning, string(result["rbac_drift_warning"]))
			}
		})
	}
}

// The refusal a stricter policy answers is an ordinary failure: exit 1 with a
// sentence that says what is wrong, the server's code in the --output json
// envelope, and no context written.
func TestKubeLoginNamesTheRBACDriftRefusal(t *testing.T) {
	t.Parallel()
	for _, format := range []string{"table", "json"} {
		t.Run(format, func(t *testing.T) {
			t.Parallel()
			srv := &kubeLoginServer{wsCreateStatus: "active", kubeCreateCode: "cluster_rbac_drift"}
			ts := srv.start(t)
			home := kubeLoginHome(t, ts.URL)
			path := filepath.Join(t.TempDir(), "config")

			_, stderr, exitCode := runKubeLogin(t, home, "prod-east", "--output", format,
				"--kubeconfig", path, "--purpose", "x", "--scope", "kube_read", "--duration", "1h")

			assert.Equal(t, 1, exitCode)
			assert.NoFileExists(t, path)
			assert.NotContains(t, stderr, "report on https://github.com")
			if format == "table" {
				assert.Contains(t, stderr, "Failed to open a kube session: cluster prod-east has RBAC bindings outside Alpacon that grant sessions more than Alpacon does, and the workspace policy refuses new sessions on it until a cluster admin removes them.")
				return
			}
			var envelope struct {
				ErrorCode string `json:"error_code"`
				ExitCode  int    `json:"exit_code"`
			}
			lines := strings.Split(strings.TrimSpace(stderr), "\n")
			// Info lines from the work session step come first; the envelope is last.
			require.NoError(t, json.Unmarshal([]byte(lines[len(lines)-1]), &envelope), "stderr: %s", stderr)
			assert.Equal(t, "cluster_rbac_drift", envelope.ErrorCode)
			assert.Equal(t, 1, envelope.ExitCode)
		})
	}
}

func TestKubeLoginArgumentCountIsAUsageError(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{}, {"prod-east", "prod-west"}} {
		t.Run(fmt.Sprintf("%d_arguments", len(args)), func(t *testing.T) {
			t.Parallel()
			srv := &kubeLoginServer{}
			ts := srv.start(t)
			home := kubeLoginHome(t, ts.URL)

			stdout, stderr, exitCode := runKubeLogin(t, home, append(args, "--output", "json")...)

			assert.Equal(t, utils.ExitCodeUsageError, exitCode, "stderr: %s", stderr)
			assert.Empty(t, stdout)
			var envelope map[string]any
			require.NoError(t, json.Unmarshal([]byte(stderr), &envelope), "stderr: %s", stderr)
			assert.Equal(t, "usage_error", envelope["error_code"])
			assert.Empty(t, srv.seen())
		})
	}
}

// The command printed to come back to a pending session writes the same file
// through the same local proxy.
func TestKubeLoginResumeCommandKeepsItsFlags(t *testing.T) {
	t.Parallel()
	srv := &kubeLoginServer{wsCreateStatus: "pending", wsPollStatus: "pending"}
	ts := srv.start(t)
	home := kubeLoginHome(t, ts.URL)
	path := filepath.Join(t.TempDir(), "config")

	_, stderr, exitCode := runKubeLogin(t, home, "prod-east", "--kubeconfig", path, "--proxy-port", "18443",
		"--purpose", "x", "--scope", "kube_read", "--duration", "1h", "--wait-approval", "1s")

	assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stderr: %s", stderr)
	// How the path is quoted follows the platform's shell; a Windows temp path
	// carries a ~ and gets double quotes.
	assert.Contains(t, stderr, "--work-session "+loginWSID+" --kubeconfig ")
	assert.Contains(t, stderr, path)
	assert.Contains(t, stderr, " --proxy-port 18443")
}

// runKubeCredentials runs the plugin the way kubectl does, with the cluster
// it is about to call in KUBERNETES_EXEC_INFO.
func runKubeCredentials(t *testing.T, home string) (stdout, stderr string, exitCode int) {
	t.Helper()
	info := fmt.Sprintf(`{"apiVersion":"client.authentication.k8s.io/v1","kind":"ExecCredential","spec":{"cluster":{"server":"https://ws.example.com/kube/%s"},"interactive":false}}`, loginClusterID)
	return runHelperProcess(t, "TestKubeGateHelperProcess", "kube-gate-helper",
		[]string{"kube", "credentials", "--cluster", "prod-east"},
		"GO_WANT_KUBE_GATE_HELPER=1", homeEnvVar()+"="+home, "KUBERNETES_EXEC_INFO="+info)
}

// The context kube login writes runs kube credentials, which hands kubectl
// the saved token with the expiry the server reports now.
func TestKubeCredentialsServesTheLoginToken(t *testing.T) {
	t.Parallel()
	srv := &kubeLoginServer{wsCreateStatus: "active"}
	ts := srv.start(t)
	home := kubeLoginHome(t, ts.URL)
	_, stderr, exitCode := runKubeLogin(t, home, "prod-east", "--kubeconfig", filepath.Join(t.TempDir(), "config"),
		"--purpose", "x", "--scope", "kube_read", "--duration", "1h")
	require.Equal(t, 0, exitCode, "stderr: %s", stderr)

	stdout, stderr, exitCode := runKubeCredentials(t, home)

	require.Equal(t, 0, exitCode, "stderr: %s", stderr)
	assert.JSONEq(t, `{
		"apiVersion": "client.authentication.k8s.io/v1",
		"kind": "ExecCredential",
		"status": {"token": "`+loginToken+`", "expirationTimestamp": "2099-01-02T00:00:00Z"}
	}`, stdout)
	assert.Contains(t, srv.seen(), "GET /api/kubernetes/sessions/7c1e0000-0000-4000-8000-000000000003/")
}

func TestKubeCredentialsEndsWithTheGateCodeForAClosedSession(t *testing.T) {
	t.Parallel()
	srv := &kubeLoginServer{wsCreateStatus: "active"}
	ts := srv.start(t)
	home := kubeLoginHome(t, ts.URL)
	_, stderr, exitCode := runKubeLogin(t, home, "prod-east", "--kubeconfig", filepath.Join(t.TempDir(), "config"),
		"--purpose", "x", "--scope", "kube_read", "--duration", "1h")
	require.Equal(t, 0, exitCode, "stderr: %s", stderr)
	srv.mu.Lock()
	srv.kubeClosed = true
	srv.mu.Unlock()

	stdout, stderr, exitCode := runKubeCredentials(t, home)

	assert.Equal(t, utils.ExitCodeWorkSessionDenied, exitCode, "stderr: %s", stderr)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "run 'alpacon kube login prod-east'")
	assert.NotContains(t, stderr, loginToken)
}

// A check the server refuses keeps the token back, but a new kube login would
// meet the same refusal, so the message names it along with the server's hint.
func TestKubeCredentialsNamesARefusedCheck(t *testing.T) {
	t.Parallel()
	srv := &kubeLoginServer{wsCreateStatus: "active"}
	ts := srv.start(t)
	home := kubeLoginHome(t, ts.URL)
	_, stderr, exitCode := runKubeLogin(t, home, "prod-east", "--kubeconfig", filepath.Join(t.TempDir(), "config"),
		"--purpose", "x", "--scope", "kube_read", "--duration", "1h")
	require.Equal(t, 0, exitCode, "stderr: %s", stderr)
	srv.mu.Lock()
	srv.kubeReadRefuse = `{"code":"auth_ip_not_allowed","detail":"Requests from this address are not allowed.","hint":"Connect from an allowed network."}`
	srv.mu.Unlock()

	stdout, stderr, exitCode := runKubeCredentials(t, home)

	assert.Equal(t, utils.ExitCodeWorkSessionDenied, exitCode, "stderr: %s", stderr)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "The server refused to check the kube session for prod-east, so the saved token is not used")
	assert.Contains(t, stderr, "Connect from an allowed network.")
	assert.NotContains(t, stderr, "has ended")
	assert.NotContains(t, stderr, loginToken)
}

func TestKubeCredentialsWithoutALoginEndsWithTheGateCode(t *testing.T) {
	t.Parallel()
	srv := &kubeLoginServer{}
	ts := srv.start(t)
	home := kubeLoginHome(t, ts.URL)

	stdout, stderr, exitCode := runKubeCredentials(t, home)

	assert.Equal(t, utils.ExitCodeWorkSessionDenied, exitCode, "stderr: %s", stderr)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "No kube session is saved for prod-east")
}

// --intent was the flag's first name and still reaches --purpose.
func TestKubeLoginTakesIntentAsPurpose(t *testing.T) {
	t.Parallel()
	srv := &kubeLoginServer{wsCreateStatus: "active"}
	ts := srv.start(t)
	home := kubeLoginHome(t, ts.URL)

	_, stderr, exitCode := runKubeLogin(t, home, "prod-east", "--kubeconfig", filepath.Join(t.TempDir(), "config"),
		"--intent", "debug api pods", "--scope", "kube_read", "--duration", "1h")

	require.Equal(t, 0, exitCode, "stderr: %s", stderr)
	wsBody, _, _ := srv.bodies()
	assert.Equal(t, "debug api pods", wsBody["description"])
}

// A kubeconfig kube login cannot write stops it before a WorkSession, and so
// an approval request, exists.
func TestKubeLoginChecksTheKubeconfigBeforeAnyWorkSession(t *testing.T) {
	t.Parallel()
	srv := &kubeLoginServer{wsCreateStatus: "active"}
	ts := srv.start(t)
	home := kubeLoginHome(t, ts.URL)
	path := filepath.Join(t.TempDir(), "config")
	require.NoError(t, os.WriteFile(path, []byte("clusters: [unclosed\n"), 0600))

	_, stderr, exitCode := runKubeLogin(t, home, "prod-east", "--kubeconfig", path,
		"--purpose", "x", "--scope", "kube_read", "--duration", "1h")

	assert.Equal(t, utils.ExitCodeGeneralError, exitCode, "stderr: %s", stderr)
	assert.Contains(t, stderr, "Failed to open the kubeconfig")
	assert.Empty(t, srv.seen(), "nothing is asked of the server for a login that cannot be written")
}

// A named session is read before it is used, so the result reports the
// scopes it grants like any other.
func TestKubeLoginJSONResultForANamedSession(t *testing.T) {
	t.Parallel()
	srv := &kubeLoginServer{wsPollStatus: "active"}
	ts := srv.start(t)
	home := kubeLoginHome(t, ts.URL)

	stdout, stderr, exitCode := runKubeLogin(t, home, "prod-east", "--output", "json",
		"--kubeconfig", filepath.Join(t.TempDir(), "config"), "--work-session", loginWSID)

	require.Equal(t, 0, exitCode, "stderr: %s", stderr)
	var result map[string]any
	require.NoError(t, json.Unmarshal([]byte(stdout), &result))
	assert.Equal(t, loginWSID, result["work_session_id"])
	assert.Equal(t, false, result["work_session_created"])
	assert.Equal(t, []any{"kube_read"}, result["scopes"])
}
