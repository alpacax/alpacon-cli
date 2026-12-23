package client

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

func forbiddenServer(t *testing.T, body string) (*AlpaconClient, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(ts.Close)
	return &AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}, &requests
}

func TestABlockedAgentsClientSendsNothingAfterTheRefusal(t *testing.T) {
	t.Parallel()
	for body, hint := range map[string]string{
		testutil.AgentBlockedBody:           testutil.AgentBlockedHint,
		testutil.WorkspaceAgentsBlockedBody: testutil.WorkspaceAgentsBlockedHint,
	} {
		ac, requests := forbiddenServer(t, body)
		require.NoError(t, ac.AgentBlock())
		assert.False(t, isClosed(ac.AgentBlocked()))

		_, first := ac.SendGetRequest("/api/servers/servers/")
		_, get := ac.SendGetRequest("/api/iam/users/")
		_, post := ac.SendPostRequest("/api/events/commands/", map[string]string{"line": "id"})
		_, del := ac.SendDeleteRequest("/api/events/sessions/session/")

		for _, err := range []error{first, get, post, del, ac.AgentBlock()} {
			require.Error(t, err)
			assert.True(t, utils.IsAgentBlocked(err), "%v", err)
			assert.Equal(t, hint, utils.RefusalHint(err))
		}
		assert.Equal(t, int32(1), requests.Load())
		assert.True(t, isClosed(ac.AgentBlocked()))
	}
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func TestAnotherRefusalDoesNotStopTheClient(t *testing.T) {
	t.Parallel()
	for name, body := range testutil.OtherForbiddenBodies {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ac, requests := forbiddenServer(t, body)

			for range 2 {
				_, err := ac.SendGetRequest("/api/servers/servers/")
				require.Error(t, err)
				assert.False(t, utils.IsAgentBlocked(err))
			}

			require.NoError(t, ac.AgentBlock())
			assert.False(t, isClosed(ac.AgentBlocked()))
			assert.Equal(t, int32(2), requests.Load())
		})
	}
}

func TestAnotherHostsRefusalDoesNotStopTheClient(t *testing.T) {
	t.Parallel()
	other, _ := forbiddenServer(t, testutil.AgentBlockedBody)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.BaseURL+"/elsewhere/", http.StatusFound)
	}))
	t.Cleanup(ts.Close)
	ac := &AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	_, err := ac.SendGetRequest("/api/servers/servers/")

	require.Error(t, err)
	assert.NoError(t, ac.AgentBlock())
}

func TestANilClientIsNotBlocked(t *testing.T) {
	t.Parallel()
	var ac *AlpaconClient
	require.NoError(t, ac.AgentBlock())
	assert.False(t, isClosed(ac.AgentBlocked()))
}
