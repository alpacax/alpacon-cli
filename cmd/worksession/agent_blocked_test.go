package worksession

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	wsapi "github.com/alpacax/alpacon-cli/api/worksession"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

// Serial: it replaces stdin and the config.
func TestOfferEndsOnABlock(t *testing.T) {
	const (
		listRoute   = "GET /api/work-sessions/sessions/"
		createRoute = "POST /api/work-sessions/sessions/"
		readRoute   = "GET /api/work-sessions/sessions/reuse-session/"
	)
	list, err := json.Marshal(map[string]any{"count": 1, "results": []wsapi.WorkSession{activeServerSession("reuse-session", time.Now())}})
	require.NoError(t, err)
	for name, tt := range map[string]struct{ refused, input, list, other string }{
		"looking up sessions": {listRoute, "", "", "Could not look up your WorkSessions"},
		"creating one":        {createRoute, "y\nrelease investigation\n\n", `{"count":0,"results":[]}`, "Could not create a WorkSession"},
		"checking the chosen": {readRoute, "y\n", string(list), "Could not verify WorkSession"},
	} {
		for _, body := range []string{testutil.AgentBlockedBody, testutil.OtherForbiddenBodies["detail only"]} {
			blocked := body == testutil.AgentBlockedBody
			t.Run(fmt.Sprintf("%s/blocked=%t", name, blocked), func(t *testing.T) {
				setupTmpConfig(t)
				read := replaceStdin(t, tt.input)
				defer func() { _ = read.Close() }()
				routes := map[string]cmdtest.Reply{
					"GET /api/iam/users/-/":     {Status: http.StatusOK, Body: `{"id":"user-1"}`},
					"GET /api/servers/servers/": {Status: http.StatusOK, Body: `{"count":1,"results":[{"id":"server-1","name":"web-1"}]}`},
					listRoute:                   {Status: http.StatusOK, Body: tt.list},
				}
				routes[tt.refused] = cmdtest.Reply{Status: http.StatusForbidden, Body: body}
				fake := cmdtest.Server(t, routes)
				ios, _, errOut := utils.TestIOStreams()
				selection := &Selection{id: "old-session", source: SourceConfig, need: Need{Operation: Command, Server: "web-1"}, ios: ios, ac: newTestClient(fake.Server)}

				resend, failure := selection.handleRefusal("web-1", selectionCodedError{code: utils.WorkSessionExpired})

				assert.False(t, resend)
				assert.Equal(t, 1, fake.Hits(tt.refused))
				assert.Equal(t, blocked, utils.IsAgentBlocked(failure), "%v", failure)
				if blocked {
					assert.NotContains(t, errOut.String(), tt.other)
				} else {
					require.NoError(t, failure)
					assert.Contains(t, errOut.String(), tt.other)
				}
			})
		}
	}
}

func TestTimelineWarnsWhenABlockKeepsTheServerNames(t *testing.T) {
	t.Parallel()
	for _, body := range []string{testutil.AgentBlockedBody, testutil.OtherForbiddenBodies["detail only"]} {
		read := make(chan struct{})
		newClient := func() (*client.AlpaconClient, error) {
			return &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
				switch r.Method + " " + r.URL.Path {
				case "GET /api/work-sessions/sessions/ses-1/timeline/":
					close(read)
					return http.StatusOK, `{"next":null,"results":[]}`
				case "GET /api/work-sessions/sessions/ses-1/":
					<-read // a block refuses requests not yet sent, so the timeline goes first
					return http.StatusForbidden, body
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					return http.StatusInternalServerError, `{}`
				}
			})}, nil
		}

		_, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command { return newWorkSessionTimelineCmd(newClient, ios) }, "ses-1")

		assert.Equal(t, 0, code, stderr)
		assert.Equal(t, body == testutil.AgentBlockedBody, strings.Contains(stderr, testutil.AgentBlockedHint), stderr)
	}
}
