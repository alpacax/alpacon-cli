package kube

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alpacax/alpacon-cli/pkg/kubeconfig"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// A first Ctrl+C reaches the command at once, even while its notice cannot be
// written, so a stderr that blocks does not hold up the cancellation. stop
// still returns only once the notice is out: the command's caller takes
// stderr back after it returns.
// Serial: watchInterrupt registers for the process's own signals.
func TestWatchInterruptReportsAtOnceAndStopWaitsForTheNotice(t *testing.T) {
	testutil.StartSignalLoop()
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var written, stopped atomic.Bool
		ios, _, _ := utils.TestIOStreams()
		ios.ErrOut = writerFunc(func(p []byte) (int, error) {
			<-release
			written.Store(true)
			return len(p), nil
		})
		watch := watchInterrupt(ios, "Interrupted.", func() { t.Error("a first Ctrl+C must not quit") })

		watch.signals <- os.Interrupt
		synctest.Wait()
		select {
		case <-watch.first:
		default:
			t.Error("the interrupt waited on the notice's write")
		}
		assert.True(t, watch.fired.Load(), "the first Ctrl+C must mark the watch fired")

		go func() {
			watch.stop()
			stopped.Store(true)
		}()
		synctest.Wait()
		assert.False(t, stopped.Load(), "stop returned while the notice was still being written")

		close(release)
		synctest.Wait()
		assert.True(t, written.Load(), "the notice was never written")
		assert.True(t, stopped.Load(), "stop must return once the notice is out")
	})
}

// A kube config or login that ends while its first Ctrl+C notice cannot be
// written still lets go of the kubeconfig lock: kubectl's own writes must not
// wait on a blocked stderr.
// Serial: watchInterrupt registers for the process's own signals.
func TestHeldKubeconfigDoneReleasesTheLockBeforeWaitingForTheNotice(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	hold, err := openKubeconfigHold(path)
	require.NoError(t, err)
	release := make(chan struct{})
	ios, _, _ := utils.TestIOStreams()
	ios.ErrOut = writerFunc(func(p []byte) (int, error) {
		<-release
		return len(p), nil
	})
	held := &heldKubeconfig{hold: hold, interrupt: watchInterrupt(ios, "Interrupted.", func() { t.Error("a first Ctrl+C must not quit") })}
	held.interrupt.signals <- os.Interrupt
	<-held.interrupt.first

	finished := make(chan struct{})
	go func() {
		held.done()
		close(finished)
	}()

	var editor *kubeconfig.Editor
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if editor, err = kubeconfig.Open(path); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(release)
	<-finished
	require.NoError(t, err, "the lock was still held while the notice's write was blocked")
	_ = editor.Close()
}
