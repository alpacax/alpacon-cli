//go:build unix

package websh

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const sigpipeHelperEnv = "ALPACON_TEST_SIGPIPE_HELPER"

// Go dies of SIGPIPE only on a write to descriptor 1 or 2, so a child process does the write.
func TestNotifySignals_AClosedStdoutFailsTheWriteInsteadOfKillingTheProcess(t *testing.T) {
	read, write, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() { _ = write.Close() })
	require.NoError(t, read.Close())
	var stderr bytes.Buffer
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestNotifySignalsHelper$")
	child.Env = append(os.Environ(), sigpipeHelperEnv+"=1")
	child.Stdout = write
	child.Stderr = &stderr

	err = child.Run()

	require.NoError(t, err, "stderr: %s", stderr.String())
	assert.Equal(t, "EPIPE", stderr.String())
}

func TestNotifySignalsHelper(t *testing.T) {
	if os.Getenv(sigpipeHelperEnv) == "" {
		t.Skip("runs only as a child process")
	}
	_, stop := notifySignals()
	defer stop()

	_, err := os.Stdout.WriteString("output")
	if !errors.Is(err, syscall.EPIPE) {
		os.Exit(1)
	}
	_, _ = os.Stderr.WriteString("EPIPE")
	os.Exit(0) // the test framework would write its own result to the closed stdout
}
