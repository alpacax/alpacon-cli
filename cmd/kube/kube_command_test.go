package kube

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/config"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// logoutScene is a saved login of prod-east: its record in the store and its
// context in the kubeconfig. Serial: it sets HOME and KUBECONFIG.
type logoutScene struct {
	kubeconfig string
	store      kubeSessionStore
	record     kubeSessionRecord
}

// runKubeCommand runs a fresh kube tree in process and returns what cmd.Execute would print and exit with.
// Serial: it swaps os.Stdout and os.Stderr and sets utils.OutputFormat.
func runKubeCommand(t *testing.T, outputFormat string, args ...string) (stdout, stderr string, exitCode int) {
	t.Helper()
	return runKubeCommandWith(t, client.NewAlpaconAPIClient, outputFormat, args...)
}

func runKubeCommandWith(t *testing.T, newClient clientFactory, outputFormat string, args ...string) (stdout, stderr string, exitCode int) {
	t.Helper()
	return runKubeCommandAround(t, func(run func()) { run() }, newClient, outputFormat, args...)
}

func runKubeCommandInBubble(t *testing.T, newClient clientFactory, outputFormat string, args ...string) (stdout, stderr string, exitCode int) {
	t.Helper()
	// signal.Notify starts a process-wide goroutine on first use; start it outside the bubble.
	warmUp := make(chan os.Signal, 1)
	signal.Notify(warmUp, os.Interrupt)
	signal.Stop(warmUp)
	return runKubeCommandAround(t, func(run func()) { synctest.Test(t, func(*testing.T) { run() }) }, newClient, outputFormat, args...)
}

func runKubeCommandAround(t *testing.T, around func(run func()), newClient clientFactory, outputFormat string, args ...string) (stdout, stderr string, exitCode int) {
	t.Helper()
	withOutputFormat(t, outputFormat)
	cmd := NewKubeCmd(newClient, utils.Stdio)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true // as the root is
	utils.MarkHookErrors(cmd)
	cmd.SetArgs(args)
	var err error
	stdout, stderr = testutil.CaptureOutput(t, func() { around(func() { err = cmd.Execute() }) })
	var failure strings.Builder
	exitCode = reportExit(&failure, err)
	return stdout, stderr + failure.String(), exitCode
}

// apiClientTo builds clients for ts, so a test needs no login in HOME.
func apiClientTo(ts *httptest.Server) clientFactory {
	return func() (*client.AlpaconClient, error) {
		return &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}, nil
	}
}

// reportExit prints err as cmd.Execute does and returns its exit code.
func reportExit(w io.Writer, err error) int {
	if err == nil {
		return 0
	}
	if exitErr, ok := errors.AsType[*utils.ExitError](err); ok {
		utils.FprintExitError(w, exitErr)
		return exitErr.Code
	}
	_, _ = fmt.Fprintln(w, err)
	if utils.IsHookError(err) && !utils.IsUsageError(err) {
		return utils.ExitCodeGeneralError // cmd.Execute exits 1 on a hook's own unmarked error
	}
	return utils.ExitCodeUsageError // a Cobra error or a usage-marked hook error
}

func newLogoutScene(t *testing.T, workspaceURL string) logoutScene {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	path := kubeconfigWith(t, "alpacon-prod-east", [2]string{"prod-east", prodServer})
	t.Setenv("KUBECONFIG", path)
	store, err := defaultKubeSessionStore()
	require.NoError(t, err)
	record := testRecord("prod-east")
	record.WorkspaceURL = workspaceURL
	record.KubeSessionID = "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47"
	require.NoError(t, store.write(record))
	return logoutScene{kubeconfig: path, store: store, record: record}
}

func closeServer(t *testing.T, status int, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		want := "/api/kubernetes/sessions/3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47/close/"
		if r.Method != http.MethodPost || r.URL.Path != want {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(ts.Close)
	return ts
}

func TestKubeLogoutCommandClosesTheSession(t *testing.T) {
	var calls atomic.Int32
	ts := closeServer(t, http.StatusOK, &calls)
	scene := newLogoutScene(t, ts.URL)
	require.NoError(t, config.CreateConfig(ts.URL, "ws", "token", "", "", "", "", 0, false))

	stdout, stderr, code := runKubeCommand(t, utils.OutputFormatJSON, "logout", "prod-east")

	require.Equal(t, 0, code, stderr)
	assert.JSONEq(t, fmt.Sprintf(`{"cluster":"prod-east","context":"alpacon-prod-east","found":true,"kubeconfigs":[%q],
		"current_context_cleared":true,"effective_context":"",
		"sessions":[{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","workspace":%q,"closed":true,"not_found":false}]}`, scene.kubeconfig, ts.URL), stdout)
	assert.Equal(t, int32(1), calls.Load())
	assertGone(t, scene.kubeconfig, "alpacon-prod-east")
	assert.NoFileExists(t, scene.store.recordPath(scene.record.key()))
	assert.NoFileExists(t, scene.kubeconfig+".lock")
}

func TestKubeLogoutCommandFailedCloseStillExitsZero(t *testing.T) {
	var calls atomic.Int32
	ts := closeServer(t, http.StatusForbidden, &calls)
	scene := newLogoutScene(t, ts.URL)
	require.NoError(t, config.CreateConfig(ts.URL, "ws", "token", "", "", "", "", 0, false))

	_, stderr, code := runKubeCommand(t, utils.OutputFormatTable, "logout")

	require.Equal(t, 0, code, stderr)
	assert.Equal(t, int32(1), calls.Load())
	assert.Contains(t, stderr, "Failed to close the kube session 3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47")
	assertGone(t, scene.kubeconfig, "alpacon-prod-east")
	assert.NoFileExists(t, scene.store.recordPath(scene.record.key()))
}

func TestKubeLogoutCommandWorksLoggedOut(t *testing.T) {
	scene := newLogoutScene(t, logoutWorkspace)

	_, stderr, code := runKubeCommand(t, utils.OutputFormatTable, "logout", "prod-east")

	require.Equal(t, 0, code, stderr)
	assert.Contains(t, stderr, "was not closed")
	assertGone(t, scene.kubeconfig, "alpacon-prod-east")
	assert.NoFileExists(t, scene.store.recordPath(scene.record.key()))
}

func TestKubeLogoutCommandExitCodes(t *testing.T) {
	tests := []struct {
		name       string
		kubeconfig string
		args       []string
		wantCode   int
		wantStderr string
	}{
		{name: "current context is not ours", kubeconfig: "current-context: minikube\n", args: []string{"logout"}, wantCode: utils.ExitCodeUsageError, wantStderr: "not written by alpacon"},
		{name: "blank cluster", kubeconfig: "", args: []string{"logout", " "}, wantCode: utils.ExitCodeUsageError, wantStderr: "CLUSTER must name a cluster"},
		{name: "too many arguments", kubeconfig: "", args: []string{"logout", "a", "b"}, wantCode: utils.ExitCodeUsageError, wantStderr: "accepts at most 1 arg(s)"},
		{name: "a broken file naming the context", kubeconfig: "clusters: 1\n# alpacon-prod-east\n", args: []string{"logout", "prod-east"}, wantCode: utils.ExitCodeGeneralError, wantStderr: "did not finish"},
		{name: "nothing to log out of", kubeconfig: "", args: []string{"logout", "prod-east"}, wantCode: 0, wantStderr: "No kube login for prod-east was found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			path := filepath.Join(t.TempDir(), "config")
			require.NoError(t, os.WriteFile(path, []byte(tt.kubeconfig), 0600))
			t.Setenv("KUBECONFIG", path)

			_, stderr, code := runKubeCommand(t, utils.OutputFormatTable, tt.args...)

			assert.Equal(t, tt.wantCode, code, stderr)
			assert.Contains(t, stderr, tt.wantStderr)
		})
	}
}

// An expected refusal under --output json is one envelope on stderr, with
// nothing on stdout and no "report an issue" footer.
func TestKubeLogoutCommandRefusesWhileTheSessionIsInUse(t *testing.T) {
	scene := newLogoutScene(t, logoutWorkspace)
	held, err := scene.store.lock(scene.record.key())
	require.NoError(t, err)
	defer func() { _ = held.Release() }()

	stdout, stderr, code := runKubeCommand(t, utils.OutputFormatJSON, "logout", "prod-east")

	assert.Equal(t, utils.ExitCodeGeneralError, code, stderr)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, `"operation":"kube_logout"`)
	assert.Contains(t, stderr, "another alpacon command is using the saved kube session")
	assert.NotContains(t, stderr, "report on")
	assertHolds(t, scene.kubeconfig, "alpacon-prod-east")
}

// What a logout that failed partway did is still reported: the result on
// stdout, the failure as an envelope on stderr.
func TestKubeLogoutCommandReportsWhatItDidBeforeAFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a directory mode cannot refuse a delete on Windows")
	}
	scene := newLogoutScene(t, logoutWorkspace)
	lock, err := scene.store.lock(scene.record.key())
	require.NoError(t, err)
	require.NoError(t, lock.Release())
	require.NoError(t, os.Chmod(scene.store.dir, 0500))
	t.Cleanup(func() { _ = os.Chmod(scene.store.dir, storeDirPerm) })

	stdout, stderr, code := runKubeCommand(t, utils.OutputFormatJSON, "logout", "prod-east")

	assert.Equal(t, utils.ExitCodeGeneralError, code, stderr)
	var result kubeLogoutResult
	require.NoError(t, json.Unmarshal([]byte(stdout), &result), stdout)
	assert.Equal(t, []string{scene.kubeconfig}, result.Kubeconfigs)
	assert.Contains(t, stderr, "the saved token for prod-east was not deleted")
}

// A first Ctrl+C while the server is closing the session gives up on the
// close, and the command still prints its result and exits 0: everything on
// this machine is already gone.
func TestKubeLogoutCommandFirstInterruptDuringTheClose(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("os.Process.Signal cannot send an interrupt on Windows")
	}
	asked := make(chan struct{}, 1)
	release := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked <- struct{}{}
		<-release
	}))
	t.Cleanup(ts.Close)
	t.Cleanup(func() { close(release) })
	scene := newLogoutScene(t, ts.URL)
	require.NoError(t, config.CreateConfig(ts.URL, "ws", "token", "", "", "", "", 0, false))

	// The watcher has taken SIGINT by the time the close is sent, so the
	// signal reaches it rather than ending the test binary.
	go func() {
		select {
		case <-asked:
			self, err := os.FindProcess(os.Getpid())
			if err == nil {
				err = self.Signal(os.Interrupt)
			}
			if err != nil {
				t.Errorf("interrupt: %v", err)
			}
		case <-t.Context().Done():
		}
	}()
	stdout, stderr, code := runKubeCommand(t, utils.OutputFormatJSON, "logout", "prod-east")

	require.Equal(t, 0, code, stderr)
	var result kubeLogoutResult
	require.NoError(t, json.Unmarshal([]byte(stdout), &result), stdout)
	assert.Equal(t, []loggedOutSession{{ID: scene.record.KubeSessionID, Workspace: ts.URL, CloseError: "interrupted"}}, result.Sessions)
	assert.Contains(t, stderr, "Could not confirm that the kube session "+scene.record.KubeSessionID+" closed: interrupted.")
	assertGone(t, scene.kubeconfig, "alpacon-prod-east")
	assert.NoFileExists(t, scene.store.recordPath(scene.record.key()))
}

func TestKubeSessionsCommandRefusals(t *testing.T) {
	t.Parallel()
	const notEnabled = "Kubernetes support is not enabled"
	tests := []struct {
		name       string
		clusters   int // status of the cluster lookup
		sessions   int // status of the session list
		args       []string
		wantCode   int
		wantStderr string
	}{
		{name: "surface off on the list", sessions: http.StatusNotFound, args: []string{"sessions"}, wantCode: 1, wantStderr: notEnabled},
		{name: "surface off on the lookup", clusters: http.StatusNotFound, args: []string{"sessions", "--cluster", "prod-east"}, wantCode: 1, wantStderr: notEnabled},
		{name: "a bad filter", sessions: http.StatusBadRequest, args: []string{"sessions"}, wantCode: 1, wantStderr: "Failed to retrieve the kube sessions"},
		{name: "unknown cluster", clusters: http.StatusOK, args: []string{"sessions", "--cluster", "missing"}, wantCode: 1, wantStderr: "Failed to find the cluster"},
		{name: "blank cluster", args: []string{"sessions", "--cluster", " "}, wantCode: utils.ExitCodeUsageError, wantStderr: "--cluster must name a cluster"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/kubernetes/clusters/":
					w.WriteHeader(tt.clusters)
					_, _ = fmt.Fprint(w, `{"count":0,"current":1,"next":null,"previous":null,"last":1,"results":[]}`)
				case "/api/kubernetes/sessions/":
					w.WriteHeader(tt.sessions)
					_, _ = fmt.Fprint(w, `{"code":"invalid"}`)
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					w.WriteHeader(http.StatusInternalServerError)
				}
			}))
			defer ts.Close()

			_, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command {
				return NewKubeCmd(apiClientTo(ts), ios)
			}, tt.args...)

			assert.Equal(t, tt.wantCode, code, stderr)
			assert.Contains(t, stderr, tt.wantStderr)
		})
	}
}

// Serial: it sets HOME.
func TestCloseSavedSessionRefusesAMovedLogin(t *testing.T) {
	var calls atomic.Int32
	ts := closeServer(t, http.StatusOK, &calls)
	setupKubeCommandConfig(t, ts.URL)
	record := testRecord("prod-east")
	record.WorkspaceURL = "https://elsewhere.example.com"

	err := closeSavedSession(client.NewAlpaconAPIClient, record, nil)

	require.ErrorContains(t, err, "moved to another workspace")
	assert.Zero(t, calls.Load())
}

func TestClosePreviousSessionSaysWhetherTheCloseIsKnownToHaveFailed(t *testing.T) {
	t.Parallel()
	const id = "550e8400-e29b-41d4-a716-446655440000"
	const unconfirmed = "Could not confirm that the previous kube session " + id + " closed: "
	tests := []struct {
		name    string
		handler func(w http.ResponseWriter, r *http.Request, block <-chan struct{})
		want    string
		wantFor time.Duration
	}{
		{name: "no_answer_in_time", wantFor: closeTimeout, handler: func(_ http.ResponseWriter, _ *http.Request, block <-chan struct{}) { <-block }, want: unconfirmed + "no answer within 5s. " + checkClosedAdvice},
		{name: "answer_lost", handler: func(w http.ResponseWriter, r *http.Request, _ <-chan struct{}) { testutil.DropAfterReading(w, r) }, want: checkClosedAdvice},
		{name: "gateway_timeout", handler: func(w http.ResponseWriter, _ *http.Request, _ <-chan struct{}) {
			w.WriteHeader(http.StatusGatewayTimeout)
		}, want: unconfirmed},
		{name: "refused", handler: func(w http.ResponseWriter, _ *http.Request, _ <-chan struct{}) { w.WriteHeader(http.StatusForbidden) }, want: "Failed to close the previous kube session " + id},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				block := make(chan struct{})
				ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { tt.handler(w, r, block) }))
				defer close(block)
				ios, stdout, stderr := utils.TestIOStreams()
				previous := kubeSessionRecord{KubeSessionID: id}
				start := time.Now()

				closePreviousSession(ios, &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}, &previous, "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47")

				assert.Empty(t, stdout.String())
				assert.Contains(t, stderr.String(), tt.want)
				assert.Equal(t, tt.wantFor, time.Since(start))
			})
		})
	}
}

func TestWithin(t *testing.T) {
	t.Parallel()
	t.Run("gives up at the timeout", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			block := make(chan struct{})
			defer close(block)
			start := time.Now()
			_, err := within(closeTimeout, nil, func() (int, error) { <-block; return 0, nil })
			require.ErrorIs(t, err, errNoAnswer)
			assert.Equal(t, closeTimeout, time.Since(start))
		})
	})
	t.Run("gives up once cancelled", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			block, cancel := make(chan struct{}), make(chan struct{})
			defer close(block)
			start := time.Now()
			go func() { time.Sleep(time.Second); close(cancel) }()
			_, err := within(closeTimeout, cancel, func() (int, error) { <-block; return 0, nil })
			require.ErrorIs(t, err, errCallInterrupted)
			assert.Equal(t, time.Second, time.Since(start))
		})
	})
	t.Run("returns the answer", func(t *testing.T) {
		t.Parallel()
		want := errors.New("refused")
		got, err := within(closeTimeout, nil, func() (int, error) { return 7, want })
		require.ErrorIs(t, err, want)
		assert.Equal(t, 7, got)
	})
}

func TestReportExit_ExitsLikeExecute(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		args     []string
		err      error
		wantCode int
	}{
		{name: "plain RunE error exits 1", err: errors.New("boom"), wantCode: utils.ExitCodeGeneralError},
		{name: "usage-marked RunE error exits 2", err: utils.MarkUsageError(errors.New("bad flag")), wantCode: utils.ExitCodeUsageError},
		{name: "Cobra argument error exits 2", args: []string{"extra"}, wantCode: utils.ExitCodeUsageError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			probe := &cobra.Command{Use: "probe", Args: cobra.NoArgs, SilenceErrors: true, SilenceUsage: true,
				RunE: func(*cobra.Command, []string) error { return tc.err }}
			utils.MarkHookErrors(probe)
			probe.SetArgs(append([]string{}, tc.args...)) // never nil, or Cobra reads os.Args[1:]
			probe.SetOut(io.Discard)
			probe.SetErr(io.Discard)

			code := reportExit(io.Discard, probe.Execute())

			assert.Equal(t, tc.wantCode, code)
		})
	}
}

func TestCloseSavedSessionClosesThroughTheFactory(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		noLogin   bool
		wantErr   string
		wantCalls int32
	}{
		{name: "closes the saved session", wantCalls: 1},
		{name: "no login", noLogin: true, wantErr: "not logged in"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			ts := closeServer(t, http.StatusOK, &calls)
			newClient := apiClientTo(ts)
			if tt.noLogin {
				newClient = func() (*client.AlpaconClient, error) { return nil, errors.New("not logged in") }
			}
			record := testRecord("prod-east")
			record.WorkspaceURL = ts.URL
			record.KubeSessionID = "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47"

			err := closeSavedSession(newClient, record, nil)

			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.wantErr)
			}
			assert.Equal(t, tt.wantCalls, calls.Load())
		})
	}
}

// countingFactory builds clients for ts and counts the builds, so a test sees
// whether a command went through the factory it was given.
func countingFactory(ts *httptest.Server, builds *atomic.Int32) clientFactory {
	newClient := apiClientTo(ts)
	return func() (*client.AlpaconClient, error) {
		builds.Add(1)
		return newClient()
	}
}

func TestKubeLogoutCommandClosesThroughTheFactory(t *testing.T) {
	var calls, builds atomic.Int32
	ts := closeServer(t, http.StatusOK, &calls)
	scene := newLogoutScene(t, ts.URL)
	require.NoError(t, config.CreateConfig(ts.URL, "ws", "token", "", "", "", "", 0, false))

	_, stderr, code := runKubeCommandWith(t, countingFactory(ts, &builds), utils.OutputFormatJSON, "logout", "prod-east")

	require.Equal(t, 0, code, stderr)
	assert.Equal(t, int32(1), builds.Load())
	assert.Equal(t, int32(1), calls.Load())
	assert.NoFileExists(t, scene.store.recordPath(scene.record.key()))
}

func TestKubeCredentialsCommandChecksTheSessionThroughTheFactory(t *testing.T) {
	sessionRoute := "GET /api/kubernetes/sessions/3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47/"
	tests := []struct {
		name     string
		reply    cmdtest.Reply
		wantCode int
		wantOut  string
		wantErr  string
		blocked  bool // the refusal and its hint are all the command prints
	}{
		{
			name:     "agent blocked",
			reply:    cmdtest.Reply{Status: http.StatusForbidden, Body: testutil.AgentBlockedBody},
			wantCode: utils.ExitCodeGeneralError,
			wantErr:  testutil.AgentBlockedHint,
			blocked:  true,
		},
		{
			name:     "every agent in the workspace blocked",
			reply:    cmdtest.Reply{Status: http.StatusForbidden, Body: testutil.WorkspaceAgentsBlockedBody},
			wantCode: utils.ExitCodeGeneralError,
			wantErr:  testutil.WorkspaceAgentsBlockedHint,
			blocked:  true,
		},
		{
			name:     "another refused check",
			reply:    cmdtest.Reply{Status: http.StatusForbidden, Body: testutil.OtherForbiddenBodies["role gate"]},
			wantCode: utils.ExitCodeWorkSessionDenied,
			wantErr:  "The server refused to check the kube session for prod-east, so the saved token is not used",
		},
		{
			name:    "open session",
			reply:   cmdtest.Reply{Status: http.StatusOK, Body: `{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","token_expired_at":"2099-01-01T00:00:00Z","closed_at":null}`},
			wantOut: `{"apiVersion":"client.authentication.k8s.io/v1","kind":"ExecCredential","status":{"token":"tok","expirationTimestamp":"2099-01-01T00:00:00Z"}}`,
		},
		{
			name:     "ended session",
			reply:    cmdtest.Reply{Status: http.StatusNotFound, Body: `{"detail":"Not found."}`},
			wantCode: utils.ExitCodeWorkSessionDenied,
			wantErr:  "alpacon kube login",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := cmdtest.Server(t, map[string]cmdtest.Reply{sessionRoute: tt.reply})
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home) // os.UserHomeDir reads it on Windows
			t.Setenv("KUBERNETES_EXEC_INFO", "")
			store, err := defaultKubeSessionStore()
			require.NoError(t, err)
			record := testRecord("prod-east")
			record.WorkspaceURL = ts.URL
			record.KubeSessionID = "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47"
			record.TokenExpiredAt = time.Now().Add(time.Hour).UTC()
			require.NoError(t, store.write(record))
			require.NoError(t, config.CreateConfig(ts.URL, "ws", "token", "", "", "", "", 0, false))
			var builds atomic.Int32

			stdout, stderr, code := runKubeCommandWith(t, countingFactory(ts.Server, &builds), utils.OutputFormatTable, "credentials", "--cluster", "prod-east")

			assert.Equal(t, tt.wantCode, code, stderr)
			if tt.wantOut != "" {
				assert.JSONEq(t, tt.wantOut, stdout)
			}
			assert.Contains(t, stderr, tt.wantErr)
			if tt.blocked {
				assert.Empty(t, stdout)
				assert.Equal(t, 1, strings.Count(stderr, tt.wantErr), stderr)
				assert.NotContains(t, stderr, "kube login")
				assert.NotContains(t, stderr, "saved token")
			}
			assert.Equal(t, int32(1), builds.Load())
			assert.Equal(t, 1, ts.Hits(sessionRoute))
		})
	}
}
