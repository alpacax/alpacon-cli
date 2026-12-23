package websh

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRedial_KeepsTheRefusalOfABlockedAgent(t *testing.T) {
	t.Parallel()
	redialAgainst := func(t *testing.T, body string) error {
		t.Helper()
		var attempts atomic.Int32
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			attempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(ts.Close)
		wsClient := newTestReconnectClient(ts.URL)

		assert.False(t, wsClient.redial())
		assertReported(t, wsClient)
		assert.Equal(t, int32(1), attempts.Load())
		return wsClient.err
	}

	for body, hint := range map[string]string{
		testutil.AgentBlockedBody:           testutil.AgentBlockedHint,
		testutil.WorkspaceAgentsBlockedBody: testutil.WorkspaceAgentsBlockedHint,
	} {
		err := redialAgainst(t, body)
		assert.True(t, utils.IsAgentBlocked(err), "%v", err)
		assert.Equal(t, hint, utils.RefusalHint(err))
	}
	for name, body := range testutil.OtherForbiddenBodies {
		require.ErrorIs(t, redialAgainst(t, body), ErrSessionGone, name)
	}
}
