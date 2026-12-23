package worksession

import (
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	wsapi "github.com/alpacax/alpacon-cli/api/worksession"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
)

func TestWaitForApproval_ABlockedAgentIsNotStillPending(t *testing.T) {
	t.Parallel()
	for name, answersAfter := range map[string]time.Duration{"in time": 0, "past the deadline": 2 * time.Minute} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var requests atomic.Int32
				ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(*http.Request) (int, string) {
					requests.Add(1)
					time.Sleep(answersAfter)
					return http.StatusForbidden, testutil.AgentBlockedBody
				})}
				ios, _, errOut := utils.TestIOStreams()

				_, err := WaitForApproval(ios, ac, "ws-1", false, time.Second, time.Minute)
				exitErr := WaitExitError(ios, opCreate, &wsapi.WorkSession{ID: "ws-1"}, eventWaitAction("ws-1"), utils.NextAction{}, err)

				assert.True(t, utils.IsAgentBlocked(exitErr), "%v", exitErr)
				assert.Empty(t, errOut.String(), "no pending notice")
				assert.Equal(t, int32(1), requests.Load())
			})
		})
	}
}
