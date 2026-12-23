package client

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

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

// stallingServer answers /refused/ with a block. It holds every other answer until release closes, /body/ after
// sending the first bytes, and reports each held request on held.
func stallingServer(t *testing.T) (ac *AlpaconClient, held <-chan string, release chan struct{}) {
	t.Helper()
	arrived := make(chan string, 1)
	release = make(chan struct{})
	ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/refused/" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(testutil.AgentBlockedBody))
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		if r.URL.Path == "/body/" {
			_, _ = w.Write([]byte(`{"id":`))
			_ = http.NewResponseController(w).Flush()
		}
		arrived <- r.URL.Path
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		if r.URL.Path != "/body/" {
			_, _ = w.Write([]byte(`{"id":`))
		}
		_, _ = w.Write([]byte(`"1"}`))
	}))
	return &AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}, arrived, release
}

type answer struct {
	body []byte
	err  error
}

func TestABlockEndsTheReadsInFlight(t *testing.T) {
	t.Parallel()
	resize := map[string]int{"rows": 1}
	for name, tt := range map[string]struct {
		send func(ac *AlpaconClient) ([]byte, error)
		ends bool
	}{
		"read":                    {ends: true, send: func(ac *AlpaconClient) ([]byte, error) { return ac.SendGetRequest("/headers/") }},
		"read of a response body": {ends: true, send: func(ac *AlpaconClient) ([]byte, error) { return ac.SendGetRequest("/body/") }},
		"write that opts in": {ends: true, send: func(ac *AlpaconClient) ([]byte, error) {
			return ac.SendPatchRequestWithContext(EndOnAgentBlock(context.Background()), "/size/", resize)
		}},
		"write":                {send: func(ac *AlpaconClient) ([]byte, error) { return ac.SendPostRequest("/headers/", resize) }},
		"read of another host": {send: func(ac *AlpaconClient) ([]byte, error) { return ac.SendGetRequestToURL("http://other.test/headers/") }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) { // which also fails a goroutine left behind
				ac, held, release := stallingServer(t)
				done := make(chan answer, 1)
				go func() {
					body, err := tt.send(ac)
					done <- answer{body, err}
				}()
				<-held

				_, refused := ac.SendGetRequest("/refused/")
				require.True(t, utils.IsAgentBlocked(refused), "%v", refused)
				synctest.Wait()

				if tt.ends {
					require.Len(t, done, 1, "the request outlived the block")
					got := <-done
					assert.Equal(t, refused, got.err)
					return
				}
				require.Empty(t, done, "the request was cut off")
				close(release)
				got := <-done
				require.NoError(t, got.err)
				assert.JSONEq(t, `{"id":"1"}`, string(got.body))
			})
		})
	}
}

func TestACallersOwnEndingKeepsItsError(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"/headers/", "/body/"} {
		synctest.Test(t, func(t *testing.T) {
			ac, _, _ := stallingServer(t)

			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			_, err := ac.SendGetRequestWithContext(ctx, path)

			require.ErrorIs(t, err, context.DeadlineExceeded)
			assert.False(t, utils.IsAgentBlocked(err))
		})
		synctest.Test(t, func(t *testing.T) {
			ac, held, _ := stallingServer(t)

			ctx, cancel := context.WithCancel(t.Context())
			go func() { <-held; cancel() }()
			_, err := ac.SendGetRequestWithContext(ctx, path)

			require.ErrorIs(t, err, context.Canceled)
			assert.False(t, utils.IsAgentBlocked(err))
		})
	}
}
