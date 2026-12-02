package tunnel

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/cmd/worksession"
	tunnelruntime "github.com/alpacax/alpacon-cli/pkg/tunnel/runtime"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeRunRuntime struct {
	done chan struct{}

	causeMu sync.RWMutex
	cause   error

	closeCalls atomic.Int32
	closeOnce  sync.Once
}

func newFakeRunRuntime() *fakeRunRuntime {
	return &fakeRunRuntime{
		done: make(chan struct{}),
	}
}

func (f *fakeRunRuntime) LocalAddress() string {
	return "127.0.0.1:49152"
}

func (f *fakeRunRuntime) RemoteAddress() string {
	return "my-server:443"
}

func (f *fakeRunRuntime) CheckReady() error {
	return nil
}

func (f *fakeRunRuntime) Done() <-chan struct{} {
	return f.done
}

func (f *fakeRunRuntime) Cause() error {
	f.causeMu.RLock()
	defer f.causeMu.RUnlock()
	return f.cause
}

func (f *fakeRunRuntime) Close(cause error) {
	f.closeCalls.Add(1)
	if cause != nil {
		f.setCause(cause)
	}
	f.closeOnce.Do(func() { close(f.done) })
}

func (f *fakeRunRuntime) triggerRemoteClose(cause error) {
	if cause != nil {
		f.setCause(cause)
	}
	f.closeOnce.Do(func() { close(f.done) })
}

func (f *fakeRunRuntime) setCause(cause error) {
	f.causeMu.Lock()
	defer f.causeMu.Unlock()
	if f.cause == nil {
		f.cause = cause
	}
}

func runHelperCommand(mode string) *exec.Cmd {
	args := []string{"-test.run=TestRunHelperProcess", "--", "run-helper", mode}
	return exec.Command(os.Args[0], args...)
}

func parseRunHelperInvocation(args []string) (mode string, ok bool) {
	for i := range args {
		if args[i] == "run-helper" && i+1 < len(args) {
			return args[i+1], true
		}
	}
	return "", false
}

func TestExtractRunInvocation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		args      []string
		dashIndex int
		wantSrv   string
		wantCmd   []string
		wantErr   bool
	}{
		{
			name:      "valid invocation",
			args:      []string{"prod-db", "psql", "-c", "select 1"},
			dashIndex: 1,
			wantSrv:   "prod-db",
			wantCmd:   []string{"psql", "-c", "select 1"},
		},
		{
			name:      "missing dash separator",
			args:      []string{"prod-db", "psql"},
			dashIndex: -1,
			wantErr:   true,
		},
		{
			name:      "missing server",
			args:      []string{"psql"},
			dashIndex: 0,
			wantErr:   true,
		},
		{
			name:      "missing local command",
			args:      []string{"prod-db"},
			dashIndex: 1,
			wantErr:   true,
		},
		{
			name:      "too many values before dash",
			args:      []string{"prod-db", "extra", "psql"},
			dashIndex: 2,
			wantErr:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotSrv, gotCmd, err := extractRunInvocation(tt.args, tt.dashIndex)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected an error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if gotSrv != tt.wantSrv {
				t.Fatalf("server = %q, want %q", gotSrv, tt.wantSrv)
			}
			if !reflect.DeepEqual(gotCmd, tt.wantCmd) {
				t.Fatalf("command = %#v, want %#v", gotCmd, tt.wantCmd)
			}
		})
	}
}

func TestExtractRunInvocationLegacyRunSubcommandRemoved(t *testing.T) {
	t.Parallel()
	_, _, err := extractRunInvocation([]string{"run", "prod-db", "psql"}, 2)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "`alpacon tunnel run` has been removed") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestExitCodeFromProcessError(t *testing.T) {
	t.Parallel()
	if code := exitCodeFromProcessError(nil); code != 0 {
		t.Fatalf("nil error exit code = %d, want 0", code)
	}

	cmd := exec.Command(os.Args[0], "-test.run=TestExitCodeFromProcessErrorHelperProcess")
	cmd.Env = append(os.Environ(), "GO_WANT_HELPER_PROCESS=1")
	err := cmd.Run()
	if err == nil {
		t.Fatal("expected exit error")
	}

	if code := exitCodeFromProcessError(err); code != 7 {
		t.Fatalf("exit code = %d, want 7", code)
	}
}

// Serial: the child process reaches an os.Exit, and the parent's own run returns at once.
func TestExitCodeFromProcessErrorHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "1" {
		return
	}
	os.Exit(7)
}

func TestMonitorLocalCommandClosesRuntimeOnProcessExit(t *testing.T) {
	runtime := newFakeRunRuntime()
	localCmd := runHelperCommand("exit0")
	if err := localCmd.Start(); err != nil {
		t.Fatalf("failed to start helper command: %v", err)
	}

	exitCode, err := monitorLocalCommand(utils.Stdio, runtime, localCmd, make(chan os.Signal))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if exitCode != 0 {
		t.Fatalf("exitCode = %d, want 0", exitCode)
	}

	if got := runtime.closeCalls.Load(); got != 1 {
		t.Fatalf("runtime.Close called %d times, want 1", got)
	}
	select {
	case <-runtime.Done():
	default:
		t.Fatal("runtime should be closed")
	}
}

func TestMonitorLocalCommandReturnsErrorWhenTunnelCloses(t *testing.T) {
	runtime := newFakeRunRuntime()
	localCmd := runHelperCommand("wait-sigint")
	if err := localCmd.Start(); err != nil {
		t.Fatalf("failed to start helper command: %v", err)
	}

	go func() {
		time.Sleep(100 * time.Millisecond)
		runtime.triggerRemoteClose(errors.New("session closed by remote"))
	}()

	exitCode, err := monitorLocalCommand(utils.Stdio, runtime, localCmd, make(chan os.Signal))
	if err == nil {
		t.Fatal("expected error when tunnel closes")
	}
	if !strings.Contains(err.Error(), "tunnel connection lost") {
		t.Fatalf("unexpected error: %v", err)
	}
	if exitCode == 0 {
		t.Fatalf("exitCode = %d, want non-zero", exitCode)
	}
}

func TestExecuteTunnelRunWithInvocationInvalidRemotePort(t *testing.T) {
	t.Parallel()
	flags := tunnelFlagValues{localPort: "5432", remotePort: "invalid"}

	exitCode, err := executeTunnelRunWithInvocation(utils.Stdio, &client.AlpaconClient{}, flags, "prod-db", []string{"psql"})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "invalid remote port") {
		t.Fatalf("unexpected error: %v", err)
	}
	if exitCode != 1 {
		t.Fatalf("exitCode = %d, want 1", exitCode)
	}
}

func TestTunnelRunHandlesSignalsOnlyAfterRecoveryAndClosesCleanly(t *testing.T) {
	runtime := newFakeRunRuntime()
	originalStart, originalCommand, originalSignals := startTunnel, newLocalCommand, tunnelSignals
	t.Cleanup(func() {
		startTunnel, newLocalCommand, tunnelSignals = originalStart, originalCommand, originalSignals
	})
	var started atomic.Bool
	startTunnel = func(tunnelruntime.StartOptions) (tunnelCommandRuntime, error) {
		started.Store(true)
		return runtime, nil
	}
	signals := make(chan os.Signal, 1)
	tunnelSignals = func() (<-chan os.Signal, func()) {
		require.True(t, started.Load(), "signal handling must begin after tunnel creation and recovery")
		signals <- os.Interrupt
		return signals, func() {}
	}
	var localCmd *exec.Cmd
	newLocalCommand = func(string, ...string) *exec.Cmd {
		localCmd = runHelperCommand("wait-sigint")
		return localCmd
	}
	flags := tunnelFlagValues{sel: worksession.Fixed("session-1")}

	exitCode, err := executeTunnelRunWithInvocation(utils.Stdio, &client.AlpaconClient{}, flags, "prod-db", []string{"ignored"})

	require.NoError(t, err)
	assert.Equal(t, 1, exitCode)
	assert.Nil(t, localCmd.Process, "a queued interrupt must keep the local command from starting")
	assert.GreaterOrEqual(t, runtime.closeCalls.Load(), int32(1))
	select {
	case <-runtime.Done():
	default:
		t.Fatal("the tunnel runtime must close after the queued interrupt")
	}
}

// Serial: the child process reaches an os.Exit, and the parent's own run returns at once.
func TestRunHelperProcess(t *testing.T) {
	mode, ok := parseRunHelperInvocation(os.Args)
	if !ok {
		return
	}

	switch mode {
	case "exit0":
		os.Exit(0)
	case "wait-sigint":
		sigChan := make(chan os.Signal, 1)
		signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
		select {
		case <-sigChan:
			os.Exit(7)
		case <-time.After(10 * time.Second):
			os.Exit(8)
		}
	default:
		os.Exit(2)
	}
}
