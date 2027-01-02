package ftp

import (
	"testing"

	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
)

func TestMain(m *testing.M) {
	// The runtime's signal goroutine must start outside a synctest bubble, or it dies on the bubble's channels.
	utils.OnFirstSignal(func() {})()
	testutil.LocalSignalTestMain(m)
}
