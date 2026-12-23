package kube

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alpacax/alpacon-cli/api/kubernetes"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Each read that settles the WorkSession is best effort, so another refusal goes on to the create,
// which a run with no terminal and no --purpose ends as a usage error.
func TestKubeLoginEndsOnABlockWhereverItMeetsIt(t *testing.T) {
	t.Parallel()
	const (
		userRoute = "GET /api/iam/users/-/"
		listRoute = "GET /api/work-sessions/sessions/"
		readRoute = "GET /api/work-sessions/sessions/w-1/"
	)
	user := cmdtest.Reply{Status: http.StatusOK, Body: `{"id":"u-1","username":"alice"}`}
	none := cmdtest.Reply{Status: http.StatusOK, Body: `{"count":0,"results":[]}`}
	for name, tt := range map[string]struct {
		refusedAt string
		in        kubeLoginInput
		previous  *kubeSessionRecord
	}{
		"session the environment names": {refusedAt: readRoute, in: kubeLoginInput{envSession: "w-1"}},
		"session of the last login":     {refusedAt: readRoute, previous: &kubeSessionRecord{WorkSessionID: "w-1"}},
		"current user":                  {refusedAt: userRoute},
		"session list":                  {refusedAt: listRoute},
	} {
		for _, body := range []string{testutil.AgentBlockedBody, testutil.OtherForbiddenBodies["role gate"]} {
			blocked := body == testutil.AgentBlockedBody
			t.Run(name+map[bool]string{true: "/blocked", false: "/other refusal"}[blocked], func(t *testing.T) {
				t.Parallel()
				routes := map[string]cmdtest.Reply{userRoute: user, listRoute: none}
				routes[tt.refusedAt] = cmdtest.Reply{Status: http.StatusForbidden, Body: body}
				fake := cmdtest.Server(t, routes)
				ac, err := fake.Factory()()
				require.NoError(t, err)
				ios, _, warnings := utils.TestIOStreams()
				in := tt.in
				in.cluster, in.requesterType = "prod-east", "user"

				_, err = chooseWorkSession(ios, ac, in, "c-1", tt.previous)

				var failure strings.Builder
				code := reportExit(&failure, err)
				assert.Equal(t, 1, fake.Hits(tt.refusedAt))
				if !blocked {
					assert.False(t, utils.IsAgentBlocked(err), "%v", err)
					assert.Equal(t, utils.ExitCodeUsageError, code, failure.String())
					return
				}
				assert.Equal(t, utils.ExitCodeGeneralError, code, failure.String())
				assert.Equal(t, 1, strings.Count(failure.String(), testutil.AgentBlockedHint), failure.String())
				assert.Empty(t, warnings.String())
			})
		}
	}
}

func TestKubeSessionOpenReportsABlockTheUsernameReadMet(t *testing.T) {
	t.Parallel()
	const createRoute, userRoute = "POST /api/kubernetes/sessions/", "GET /api/iam/users/-/"
	for _, body := range []string{testutil.AgentBlockedBody, testutil.OtherForbiddenBodies["role gate"]} {
		fake := cmdtest.Server(t, map[string]cmdtest.Reply{
			createRoute: {Status: http.StatusBadRequest, Body: `{"code":"` + utils.KubeSessionPrincipalNotSupported + `"}`},
			userRoute:   {Status: http.StatusForbidden, Body: body},
		})
		ac := &client.AlpaconClient{HTTPClient: fake.Client(), BaseURL: fake.URL}
		hold := &kubeconfigHold{path: filepath.Join(t.TempDir(), "config")}

		_, err := createKubeSession(ac, hold, kubeConfigOptions{clusterName: "prod-east"}, kubernetes.KubeSessionCreateRequest{Cluster: "c-1"})

		assert.Equal(t, body == testutil.AgentBlockedBody, utils.IsAgentBlocked(err), "%v", err)
		assert.Equal(t, 1, fake.Hits(userRoute))
	}
}
