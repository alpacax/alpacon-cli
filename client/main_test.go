//go:debug x509usefallbackroots=1

package client

import (
	"os"
	"testing"

	"github.com/alpacax/alpacon-cli/pkg/testutil"
)

func TestMain(m *testing.M) {
	testutil.TrustTestServers()
	os.Exit(m.Run())
}
