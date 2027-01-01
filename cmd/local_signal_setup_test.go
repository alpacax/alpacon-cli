//go:debug x509usefallbackroots=1

package cmd

import (
	"testing"

	"github.com/alpacax/alpacon-cli/pkg/testutil"
)

func TestMain(m *testing.M) {
	testutil.TrustTestServers()
	testutil.LocalSignalTestMain(m)
}
