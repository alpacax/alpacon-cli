package kube

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alpacax/alpacon-cli/api/kubernetes"
	wsapi "github.com/alpacax/alpacon-cli/api/worksession"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/cmd/worksession"
	"github.com/alpacax/alpacon-cli/pkg/aiagent"
	"github.com/alpacax/alpacon-cli/pkg/kubeconfig"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseKubeScopes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		raw     []string
		want    []string
		wantErr string
	}{
		{name: "kube", raw: []string{"kube"}, want: []string{"kube"}},
		{name: "both", raw: []string{"kube_exec", "kube"}, want: []string{"kube", "kube_exec"}},
		{name: "kube_exec implies kube", raw: []string{"kube_exec"}, want: []string{"kube", "kube_exec"}},
		{name: "kube_write implies kube", raw: []string{"kube_write"}, want: []string{"kube", "kube_write"}},
		{name: "every kube scope", raw: []string{"kube_exec", "kube_write", "kube"}, want: []string{"kube", "kube_write", "kube_exec"}},
		{name: "repeated", raw: []string{"kube", " kube "}, want: []string{"kube"}},
		{name: "typo", raw: []string{"kube", "kube-exec"}, wantErr: "holds only kube, kube_write and kube_exec, not kube-exec"},
		{name: "server scope", raw: []string{"command"}, wantErr: "not command"},
		{name: "blank", raw: []string{" "}, wantErr: "needs the kube scope"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseKubeScopes(tt.raw)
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

func TestChooseWorkSessionRejectsAnEmptyClusterID(t *testing.T) {
	t.Parallel()

	choice, err := chooseWorkSession(&utils.IOStreams{}, nil, kubeLoginInput{}, " \t", nil)

	require.EqualError(t, err, "cluster ID is required")
	assert.Empty(t, choice)
}

func TestReadKubeLoginInput(t *testing.T) {
	t.Parallel()
	agent := aiagent.Detection{Name: "claude-code", Markers: []string{"CLAUDECODE"}}
	tests := []struct {
		name     string
		cluster  string
		flags    kubeLoginFlagValues
		set      []string
		env      string
		detected aiagent.Detection
		check    func(t *testing.T, in kubeLoginInput)
		wantErr  string
	}{
		{
			name: "defaults",
			check: func(t *testing.T, in kubeLoginInput) {
				t.Helper()
				assert.Equal(t, "user", in.requesterType)
				assert.Equal(t, 5*time.Minute, in.waitTimeout)
				assert.Nil(t, in.scopes)
				assert.Empty(t, in.workSession)
			},
		},
		{
			name:  "new session flags",
			flags: kubeLoginFlagValues{purpose: " debug ", scopes: []string{"kube_exec"}, duration: "2h", waitApproval: "30m", proxyPort: 18443},
			set:   []string{"purpose", "scope", "duration", "wait-approval", "proxy-port"},
			check: func(t *testing.T, in kubeLoginInput) {
				t.Helper()
				assert.Equal(t, "debug", in.purpose)
				assert.Equal(t, []string{"kube", "kube_exec"}, in.scopes)
				assert.Equal(t, 2*time.Hour, in.duration)
				assert.Equal(t, 30*time.Minute, in.waitTimeout)
				assert.Equal(t, 18443, in.proxyPort)
			},
		},
		{
			name:  "flag outranks the environment",
			flags: kubeLoginFlagValues{workSession: "ws-flag"},
			set:   []string{"work-session"},
			env:   "ws-env",
			check: func(t *testing.T, in kubeLoginInput) {
				t.Helper()
				assert.Equal(t, "ws-flag", in.workSession)
				assert.Empty(t, in.envSession)
			},
		},
		{
			name: "environment offers a session",
			env:  " ws-env ",
			check: func(t *testing.T, in kubeLoginInput) {
				t.Helper()
				assert.Empty(t, in.workSession, "a session from the environment is not used as given")
				assert.Equal(t, "ws-env", in.envSession)
			},
		},
		{
			name:  "environment with new session flags",
			flags: kubeLoginFlagValues{duration: "1h"},
			set:   []string{"duration"},
			env:   "ws-env",
			check: func(t *testing.T, in kubeLoginInput) { t.Helper(); assert.Equal(t, time.Hour, in.duration) },
		},
		{
			name:     "agent gets an agent session",
			detected: agent,
			check:    func(t *testing.T, in kubeLoginInput) { t.Helper(); assert.Equal(t, "agent", in.requesterType) },
		},
		{name: "agent with kube_exec", flags: kubeLoginFlagValues{scopes: []string{"kube", "kube_exec"}}, set: []string{"scope"}, detected: agent, wantErr: `"kube_exec" is not allowed for agent sessions`},
		{name: "agent with kube_write and kube_exec", flags: kubeLoginFlagValues{scopes: []string{"kube_write", "kube_exec"}}, set: []string{"scope"}, detected: agent, wantErr: `"kube_exec" is not allowed for agent sessions`},
		{
			name:     "agent with kube_write",
			flags:    kubeLoginFlagValues{scopes: []string{"kube_write"}},
			set:      []string{"scope"},
			detected: agent,
			check: func(t *testing.T, in kubeLoginInput) {
				t.Helper()
				assert.Equal(t, "agent", in.requesterType)
				assert.Equal(t, []string{"kube", "kube_write"}, in.scopes)
			},
		},
		{name: "blank cluster", cluster: "  ", wantErr: "CLUSTER must name a cluster"},
		{name: "empty work session", set: []string{"work-session"}, wantErr: "--work-session must name"},
		{name: "bad wait", flags: kubeLoginFlagValues{waitApproval: "soon"}, set: []string{"wait-approval"}, wantErr: "invalid --wait-approval value"},
		{name: "empty purpose", set: []string{"purpose"}, wantErr: "--purpose cannot be empty"},
		{name: "bad duration", flags: kubeLoginFlagValues{duration: "-1h"}, set: []string{"duration"}, wantErr: "must be a positive duration"},
		{name: "bad port", flags: kubeLoginFlagValues{proxyPort: 0}, set: []string{"proxy-port"}, wantErr: "--proxy-port must be a port number"},
		{name: "session and scope", flags: kubeLoginFlagValues{workSession: "ws-1", scopes: []string{"kube"}}, set: []string{"work-session", "scope"}, wantErr: "cannot be combined with --work-session"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			changed := func(name string) bool { return slices.Contains(tt.set, name) }
			cluster := tt.cluster
			if cluster == "" {
				cluster = "prod-east"
			}
			in, err := readKubeLoginInput(cluster, tt.flags, changed, tt.env, tt.detected)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "prod-east", in.cluster)
			tt.check(t, in)
		})
	}
}

func TestFormatExpiry(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 21, 9, 0, 0, 0, time.Local)
	assert.Equal(t, "18:40", formatExpiry(time.Date(2026, 10, 21, 18, 40, 0, 0, time.Local), now))
	assert.Equal(t, "2026-10-22 01:10", formatExpiry(time.Date(2026, 10, 22, 1, 10, 0, 0, time.Local), now))
}

func TestCredentialPluginNamesTheCluster(t *testing.T) {
	t.Parallel()
	exec := credentialPlugin("prod-east")
	assert.Equal(t, "alpacon", exec.Command)
	assert.Equal(t, []string{"kube", "credentials", "--cluster", "prod-east"}, exec.Args)
}

// kube logout without CLUSTER reads the cluster back out of what kube login
// writes, so the two shapes must agree.
func TestLogoutReadsTheClusterKubeLoginWrites(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config")
	ed, err := kubeconfig.Open(path)
	require.NoError(t, err)
	ed.Apply(kubeconfig.Entry{Name: "alpacon-prod-east", Server: prodServer, Exec: credentialPlugin("prod-east")})
	require.NoError(t, ed.Save())
	require.NoError(t, ed.Close())

	targets := kubeconfig.ContextTargets([]string{path}, "alpacon-prod-east")
	require.Len(t, targets, 1)
	assert.Equal(t, "prod-east", targets[0].PluginCluster)
}

func testKey(cluster string) recordKey {
	return recordKey{workspaceURL: "https://ws.example.com", cluster: cluster}
}

func testRecord(cluster string) kubeSessionRecord {
	return kubeSessionRecord{
		Cluster:        cluster,
		ClusterID:      "c-1",
		WorkspaceName:  "ws",
		WorkspaceURL:   "https://ws.example.com",
		KubeSessionID:  "k-1",
		WorkSessionID:  "w-1",
		ChannelToken:   "tok",
		TokenExpiredAt: time.Date(2026, 10, 21, 18, 0, 0, 0, time.UTC),
		ProxyURL:       "https://ws.example.com/kube/c-1",
		SavedAt:        time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC),
	}
}

func TestKubeSessionStoreRoundTrip(t *testing.T) {
	t.Parallel()
	store := kubeSessionStore{dir: filepath.Join(t.TempDir(), ".alpacon", "kube")}

	got, err := store.read(testKey("prod-east"))
	require.NoError(t, err)
	assert.Nil(t, got, "no record yet")

	require.NoError(t, store.write(testRecord("prod-east")))
	got, err = store.read(testKey("prod-east"))
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, testRecord("prod-east"), *got)

	other, err := store.read(testKey("prod-west"))
	require.NoError(t, err)
	assert.Nil(t, other, "each cluster has its own record")
}

func TestKubeSessionStoreRestore(t *testing.T) {
	t.Parallel()
	store := kubeSessionStore{dir: t.TempDir()}
	previous := testRecord("prod-east")
	require.NoError(t, store.write(previous))
	replaced := testRecord("prod-east")
	replaced.KubeSessionID = "k-2"
	require.NoError(t, store.write(replaced))

	require.NoError(t, store.restore(testKey("prod-east"), &previous))
	got, err := store.read(testKey("prod-east"))
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "k-1", got.KubeSessionID)

	require.NoError(t, store.restore(testKey("prod-east"), nil))
	got, err = store.read(testKey("prod-east"))
	require.NoError(t, err)
	assert.Nil(t, got, "with no previous record the new one is removed")
	require.NoError(t, store.restore(testKey("prod-east"), nil), "removing a missing record is not an error")
}

// A record stored under the file another name hashes to is not taken for
// that name's record.
func TestKubeSessionStoreIgnoresARecordForAnotherName(t *testing.T) {
	t.Parallel()
	store := kubeSessionStore{dir: t.TempDir()}
	require.NoError(t, store.write(testRecord("prod-east")))
	require.NoError(t, os.Rename(store.recordPath(testKey("prod-east")), store.recordPath(testKey("prod-west"))))

	got, err := store.read(testKey("prod-west"))
	require.NoError(t, err)
	assert.Nil(t, got)
}

func TestKubeSessionStoreLockIsExclusive(t *testing.T) {
	t.Parallel()
	store := kubeSessionStore{dir: t.TempDir()}
	lock, err := store.lock(testKey("prod-east"))
	require.NoError(t, err)
	_, err = store.lock(testKey("prod-east"))
	require.ErrorIs(t, err, errStoreLocked)
	other, err := store.lock(testKey("prod-west"))
	require.NoError(t, err, "another cluster has its own lock")
	require.NoError(t, other.Release())
	require.NoError(t, lock.Release())
	again, err := store.lock(testKey("prod-east"))
	require.NoError(t, err)
	require.NoError(t, again.Release())
}

func TestKubeSessionStoreIsOwnerOnly(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no Unix modes")
	}
	dir := filepath.Join(t.TempDir(), "kube")
	require.NoError(t, os.MkdirAll(dir, 0755))
	store := kubeSessionStore{dir: dir}
	path := store.recordPath(testKey("prod-east"))
	require.NoError(t, os.WriteFile(path, []byte("{}"), 0644))

	require.NoError(t, store.write(testRecord("prod-east")))

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0600), info.Mode().Perm(), "a wider file left before is replaced owner-only")
	info, err = os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0700), info.Mode().Perm())
}

func TestKubeSessionStoreReplacesASymlinkRatherThanWritingThroughIt(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("creating a symlink needs privileges on Windows")
	}
	store := kubeSessionStore{dir: t.TempDir()}
	target := filepath.Join(t.TempDir(), "elsewhere")
	require.NoError(t, os.WriteFile(target, []byte("keep"), 0644))
	require.NoError(t, os.Symlink(target, store.recordPath(testKey("prod-east"))))

	require.NoError(t, store.write(testRecord("prod-east")))

	data, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, "keep", string(data))
	info, err := os.Lstat(store.recordPath(testKey("prod-east")))
	require.NoError(t, err)
	assert.True(t, info.Mode().IsRegular(), "the record is a plain file now: %v", info.Mode())
}

// A kubeconfig that cannot be written leaves the store as it was before the
// login and closes the session it opened.
func TestOpenKubeSessionRestoresTheRecordWhenTheWriteFails(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("a read-only directory does not stop a write on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	srv := newSessionServer()
	ac := srv.start(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "config")
	hold := openHold(t, path)
	require.NoError(t, os.Chmod(dir, 0500))
	t.Cleanup(func() { _ = os.Chmod(dir, 0700) })

	store := kubeSessionStore{dir: t.TempDir()}
	previous := testRecord("prod-east")
	require.NoError(t, store.write(previous))
	writer := kubeSessionWriter{
		exec: credentialPlugin("prod-east"),
		persist: func(session *kubernetes.KubeSessionResponse) (func() error, error) {
			record := testRecord("prod-east")
			record.KubeSessionID = session.ID
			if err := store.write(record); err != nil {
				return nil, err
			}
			return func() error { return store.restore(testKey("prod-east"), &previous) }, nil
		},
	}

	_, err := openKubeSession(ac, hold, kubeConfigOptions{clusterName: "prod-east", kubeconfig: path}, "c-prod", writer)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to write "+path)
	assert.Equal(t, 1, srv.closes())
	got, err := store.read(testKey("prod-east"))
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, previous, *got)
}

// A session the store could not keep is closed before any context points at it.
func TestOpenKubeSessionClosesTheSessionWhenItCannotBeKept(t *testing.T) {
	t.Parallel()
	srv := newSessionServer()
	ac := srv.start(t)
	path := filepath.Join(t.TempDir(), "config")
	hold := openHold(t, path)
	writer := kubeSessionWriter{
		exec: credentialPlugin("prod-east"),
		persist: func(*kubernetes.KubeSessionResponse) (func() error, error) {
			return nil, errors.New("disk full")
		},
	}

	_, err := openKubeSession(ac, hold, kubeConfigOptions{clusterName: "prod-east", kubeconfig: path}, "c-prod", writer)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "disk full")
	assert.Equal(t, 1, srv.closes())
	assert.NoFileExists(t, path)
}

// A cluster of the same name in another workspace keeps its own record, so a
// login to one never hands its token to a context of the other.
func TestKubeSessionStoreKeepsWorkspacesApart(t *testing.T) {
	t.Parallel()
	store := kubeSessionStore{dir: t.TempDir()}
	here := testRecord("prod-east")
	there := testRecord("prod-east")
	there.WorkspaceURL = "https://other.example.com"
	there.ChannelToken = "other-token"
	require.NoError(t, store.write(here))
	require.NoError(t, store.write(there))

	got, err := store.read(testKey("prod-east"))
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "tok", got.ChannelToken)
	got, err = store.read(there.key())
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "other-token", got.ChannelToken)
}

func TestResumeActionKeepsTheKubeconfigAndProxy(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   kubeLoginInput
		want string
	}{
		{name: "defaults", in: kubeLoginInput{cluster: "prod-east"}, want: "alpacon kube login prod-east --work-session ws-1"},
		{
			name: "file and proxy",
			in:   kubeLoginInput{cluster: "prod-east", kubeconfig: "/home/alice/kube configs/alpacon", proxyPort: 18443},
			want: "alpacon kube login prod-east --work-session ws-1 --kubeconfig '/home/alice/kube configs/alpacon' --proxy-port 18443",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if runtime.GOOS == "windows" {
				t.Skip("quoting follows the platform's shell")
			}
			assert.Equal(t, tt.want, resumeAction(tt.in, "ws-1").Command)
		})
	}
}

func TestWaitForWorkSessionReturnsARefusalInsteadOfExiting(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		body     string
		wantCode int
		wantText string
	}{
		{name: "rejected", status: http.StatusOK, body: `{"id":"550e8400-e29b-41d4-a716-446655440000","status":"rejected"}`, wantCode: utils.ExitCodeNotApproved, wantText: "work session was rejected"},
		{name: "polling_failed", status: http.StatusBadRequest, body: `{"detail":"bad"}`, wantCode: utils.ExitCodeGeneralError, wantText: "polling failed"},
	}
	const describe = "alpacon work-session describe 550e8400-e29b-41d4-a716-446655440000" // the session outlives either failure
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer ts.Close()
			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
			ws := &wsapi.WorkSession{ID: "550e8400-e29b-41d4-a716-446655440000", Status: "pending"}
			in := kubeLoginInput{cluster: "prod-east", waitTimeout: time.Minute}

			var err error
			ios, _, errOut := utils.TestIOStreams()
			_, err = waitForWorkSession(ios, ac, in, ws, true, worksession.Want{})
			stderr := errOut.String()

			var exitErr *utils.ExitError
			require.ErrorAs(t, err, &exitErr)
			assert.Equal(t, tc.wantCode, exitErr.Code)
			var failure strings.Builder
			utils.FprintExitError(&failure, exitErr)
			assert.Contains(t, stderr+failure.String(), tc.wantText) // what cmd.Execute leaves on stderr
			assert.Contains(t, stderr+failure.String(), describe)
		})
	}
}

func TestWaitForWorkSessionTimeoutNamesTheSessionInsteadOfRerunningWithWait(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		sessionID string
		wantLine  string
	}{
		{
			name:      "renderable ID",
			sessionID: "550e8400-e29b-41d4-a716-446655440000",
			wantLine:  "  alpacon kube login prod-east --work-session 550e8400-e29b-41d4-a716-446655440000  # waits until the session is active, then writes the kubeconfig\n",
		},
		{
			name:      "unrenderable ID",
			sessionID: "550e8400'e29b",
			wantLine:  "  run alpacon kube login prod-east with this session's ID in --work-session; it waits until the session is active, then writes the kubeconfig\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]string{"id": tt.sessionID, "status": "pending"})
			}))
			defer ts.Close()
			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
			ws := &wsapi.WorkSession{ID: tt.sessionID, Status: "pending"}
			in := kubeLoginInput{cluster: "prod-east", waitTimeout: 10 * time.Millisecond}
			ios, _, errOut := utils.TestIOStreams()

			_, err := waitForWorkSession(ios, ac, in, ws, true, worksession.Want{})

			var exitErr *utils.ExitError
			require.ErrorAs(t, err, &exitErr)
			assert.Equal(t, utils.ExitCodePendingApproval, exitErr.Code)
			stderr := errOut.String()
			assert.Contains(t, stderr, tt.wantLine)
			assert.NotContains(t, stderr, "only when passed on the first run")
		})
	}
}

// kube login on a workspace requiring MFA for kube exec prints the step-up
// link once, then opens and saves the session.
// Serial: it sets HOME and env and swaps stdio.
func TestKubeLoginStepsUpOnceWhenTheOpenNeedsMFA(t *testing.T) {
	t.Setenv("ALPACON_NO_BROWSER", "1")
	srv := newSessionServer()
	srv.mfaCreates = 1
	ac := srv.startInMemory(t)
	ac.SetAccessToken("access-token")
	setupKubeCommandConfig(t, ac.BaseURL)
	path := filepath.Join(t.TempDir(), "config")

	_, stderr, code := runKubeCommandInBubble(t, func() (*client.AlpaconClient, error) { return ac, nil }, utils.OutputFormatTable,
		"login", "prod-east", "--work-session", "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47", "--kubeconfig", path)

	require.Equal(t, 0, code, stderr)
	assert.Contains(t, stderr, "MFA authentication required. Please visit:")
	assert.Contains(t, stderr, "https://auth.example.com/mfa?ticket=t-1")
	assert.Len(t, srv.mfaLinkQueries(), 1)
	assert.Equal(t, 2, srv.creates())
	assert.Equal(t, 0, srv.closes())

	store, err := defaultKubeSessionStore()
	require.NoError(t, err)
	record, err := store.read(recordKey{workspaceURL: ac.BaseURL, cluster: "prod-east"})
	require.NoError(t, err)
	require.NotNil(t, record)
	assert.Equal(t, testSessionID, record.KubeSessionID)
	assert.Len(t, readKubeconfig(t, path).Contexts, 1)
	assert.NoFileExists(t, path+".lock")
}

func TestWaitForWorkSession_AnIDWithNoResumeCommandIsDescribedNotRun(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   kubeLoginInput
		want string
	}{
		{"defaults", kubeLoginInput{cluster: "prod-east"}, "press Ctrl+C and once the session is active, run alpacon kube login prod-east with this session's ID in --work-session."},
		{"file and proxy", kubeLoginInput{cluster: "prod-east", kubeconfig: "/home/alice/alpacon", proxyPort: 18443}, "press Ctrl+C and once the session is active, run alpacon kube login prod-east --kubeconfig /home/alice/alpacon --proxy-port 18443 with this session's ID in --work-session."},
		{"file only", kubeLoginInput{cluster: "prod-east", kubeconfig: "/home/alice/alpacon"}, "press Ctrl+C and once the session is active, run alpacon kube login prod-east --kubeconfig /home/alice/alpacon with this session's ID in --work-session."},
		{"proxy only", kubeLoginInput{cluster: "prod-east", proxyPort: 18443}, "press Ctrl+C and once the session is active, run alpacon kube login prod-east --proxy-port 18443 with this session's ID in --work-session."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"ws'1","status":"rejected"}`))
			}))
			defer ts.Close()
			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
			ws := &wsapi.WorkSession{ID: `ws'1`, Status: "pending"}
			in := tt.in
			in.waitTimeout = time.Minute
			ios, _, errOut := utils.TestIOStreams()

			_, err := waitForWorkSession(ios, ac, in, ws, true, worksession.Want{})

			require.Error(t, err)
			assert.NotContains(t, errOut.String(), "run ''")
			assert.Contains(t, errOut.String(), tt.want)
		})
	}
}

func TestResumeActionOnWindowsNamesAPathPowerShellWouldExpandAsProse(t *testing.T) {
	t.Parallel()
	const id = "550e8400-e29b-41d4-a716-446655440000"
	tests := []struct {
		name        string
		in          kubeLoginInput
		wantCommand string
		wantProse   string
	}{
		{
			name:        "plain path stays a command",
			in:          kubeLoginInput{cluster: "prod-east", kubeconfig: `C:\Users\alice\config`, proxyPort: 18443},
			wantCommand: `alpacon kube login prod-east --work-session ` + id + ` --kubeconfig C:\Users\alice\config --proxy-port 18443`,
		},
		{
			name:      "dollar in the path",
			in:        kubeLoginInput{cluster: "prod-east", kubeconfig: `C:\Team $Name\config`, proxyPort: 18443},
			wantProse: `once the session is active, run alpacon kube login for the cluster named prod-east, with --kubeconfig set to the path C:\Team $Name\config, --proxy-port 18443, and this session's ID in --work-session`,
		},
		{
			name:      "percent in the cluster",
			in:        kubeLoginInput{cluster: "prod%east"},
			wantProse: `once the session is active, run alpacon kube login for the cluster named prod%east, and this session's ID in --work-session`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			action := resumeActionFor("windows", tt.in, id)
			assert.Equal(t, tt.wantCommand, action.Command)
			if tt.wantProse != "" {
				assert.Equal(t, tt.wantProse, action.Description)
			}
		})
	}
}
