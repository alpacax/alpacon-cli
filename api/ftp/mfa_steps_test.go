package ftp

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alpacax/alpacon-cli/api"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stepStub accepts every create and refuses one named later request for MFA a
// set number of times before it answers normally, counting each request, so a
// test can tell a retried request from a recreated transfer.
type stepStub struct {
	refuseMethod string
	refusePath   string
	refusals     int32 // how many times the refused request is refused; negative: always

	creates, refusedHits, otherHits atomic.Int32
	blob                            string
	mfaFresh                        bool // the link request answers with no link and completion reads true
}

func (s *stepStub) client() *client.AlpaconClient {
	return &client.AlpaconClient{
		BaseURL:       testutil.StubBaseURL,
		WorkspaceName: "my-workspace",
		HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
			if r.Method == s.refuseMethod && r.URL.Path == s.refusePath {
				n := s.refusedHits.Add(1)
				if s.refusals < 0 || n <= s.refusals {
					return http.StatusForbidden, mfaRefusal
				}
			}
			switch {
			case r.URL.Path == "/api/auth0/mfa/" && s.mfaFresh:
				return http.StatusOK, `{}`
			case r.URL.Path == "/api/auth0/mfa/completion/":
				return http.StatusOK, `{"completed": true}`
			case r.URL.Path == "/api/auth0/mfa/":
				return http.StatusOK, `{"mfa_url": "https://example.com/mfa"}`
			case r.URL.Path == "/api/servers/servers/":
				return http.StatusOK, `{"count": 1, "results": [{"id": "srv-id", "name": "my-server"}]}`
			case r.Method == http.MethodPost && (r.URL.Path == uploadAPIURL || r.URL.Path == downloadAPIURL || r.URL.Path == downloadBulkAPIURL):
				s.creates.Add(1)
				return http.StatusCreated, `{"id": "t-1", "upload_url":"http://stub.invalid/put", "command": "cmd-1", "download_url": "http://stub.invalid/blob"}`
			case r.Method == http.MethodPost && r.URL.Path == uploadBulkAPIURL:
				s.creates.Add(1)
				return http.StatusCreated, `[{"id": "t-1","upload_url":"http://stub.invalid/put"}, {"id": "t-2","upload_url":"http://stub.invalid/put"}]`
			case r.URL.Path == "/api/events/commands/cmd-1/":
				return http.StatusOK, `{"id": "cmd-1", "status": "completed", "success": true}`
			case r.URL.Path == "/blob":
				if r.Method == s.refuseMethod && r.URL.Path == s.refusePath {
					return http.StatusOK, s.blob
				}
				s.otherHits.Add(1)
				return http.StatusOK, s.blob
			case r.URL.Path == "/api/webftp/uploads/t-1/status/", r.URL.Path == "/api/webftp/uploads/t-2/status/",
				r.URL.Path == "/api/webftp/downloads/t-1/status/":
				return http.StatusOK, `{"success": true, "message": "done"}`
			default:
				// Upload triggers.
				return http.StatusOK, `{}`
			}
		}),
	}
}

// useAgentStdio swaps the global utils.Stdio, so its callers stay serial.
func useAgentStdio(t *testing.T) {
	t.Helper()
	original := utils.Stdio
	t.Cleanup(func() { utils.Stdio = original })
	utils.Stdio, _, _ = utils.TestIOStreams()
	utils.Stdio.SetOutputDefaults("", true)
}

func TestTransfer_MFARefusalAfterTheCreateRetriesOnlyTheRefusedRequest(t *testing.T) {
	t.Setenv("ALPACON_NO_BROWSER", "1")
	t.Setenv("HOME", t.TempDir())

	tests := []struct {
		name     string
		stub     func(t *testing.T) *stepStub
		run      func(t *testing.T, ac *client.AlpaconClient) error
		wantHits int32
	}{
		{
			name: "upload trigger",
			stub: func(*testing.T) *stepStub {
				return &stepStub{refuseMethod: http.MethodGet, refusePath: "/api/webftp/uploads/t-1/upload/", refusals: 1}
			},
			run: func(t *testing.T, ac *client.AlpaconClient) error {
				t.Helper()
				return UploadLocalFileAs(ac, writeTempFile(t, "a.txt"), "my-server", "/home/alice/a.txt", "", "", "")
			},
			wantHits: 2,
		},
		{
			name: "upload status poll",
			stub: func(*testing.T) *stepStub {
				return &stepStub{refuseMethod: http.MethodGet, refusePath: "/api/webftp/uploads/t-1/status/", refusals: 1}
			},
			run: func(t *testing.T, ac *client.AlpaconClient) error {
				t.Helper()
				return UploadLocalFileAs(ac, writeTempFile(t, "a.txt"), "my-server", "/home/alice/a.txt", "", "", "")
			},
			wantHits: 3, // refused, the wait's one-request probe, then the poll
		},
		{
			name: "bulk upload trigger",
			stub: func(*testing.T) *stepStub {
				return &stepStub{refuseMethod: http.MethodPost, refusePath: uploadBulkTriggerURL, refusals: 1}
			},
			run: func(t *testing.T, ac *client.AlpaconClient) error {
				t.Helper()
				_, err := UploadFile(ac, []string{writeTempFile(t, "a.txt"), writeTempFile(t, "b.txt")}, "my-server:/home/alice/", "", "", false, "")
				return err
			},
			wantHits: 2,
		},
		{
			name: "download status poll",
			stub: func(*testing.T) *stepStub {
				return &stepStub{refuseMethod: http.MethodGet, refusePath: "/api/webftp/downloads/t-1/status/", refusals: 1, blob: "content"}
			},
			run: func(t *testing.T, ac *client.AlpaconClient) error {
				t.Helper()
				_, err := DownloadFileToPath(ac, "my-server", "/home/alice/a.txt", filepath.Join(t.TempDir(), "a.txt"), "", "", "")
				return err
			},
			wantHits: 3, // refused, the wait's one-request probe, then the poll
		},
		{
			name: "download fetch",
			stub: func(*testing.T) *stepStub {
				return &stepStub{refuseMethod: http.MethodGet, refusePath: "/blob", refusals: 1, blob: "content"}
			},
			run: func(t *testing.T, ac *client.AlpaconClient) error {
				t.Helper()
				_, err := DownloadFileToPath(ac, "my-server", "/home/alice/a.txt", filepath.Join(t.TempDir(), "a.txt"), "", "", "")
				return err
			},
			wantHits: 2,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stub := tc.stub(t)
			ac := stub.client()

			var err error
			synctest.Test(t, func(t *testing.T) {
				err = tc.run(t, ac)
			})

			require.NoError(t, err)
			assert.Equal(t, int32(1), stub.creates.Load(), "the transfer must be created once")
			assert.Equal(t, tc.wantHits, stub.refusedHits.Load(), "the refused request: once refused, once retried")
		})
	}
}

// A wait that ends without the refused status poll getting through cannot say
// how the transfer ended, and the message says so.
func TestTransfer_StatusPollRefusedForGoodSaysTheTransferMayHaveCompleted(t *testing.T) {
	t.Setenv("ALPACON_NO_BROWSER", "1")
	t.Setenv("HOME", t.TempDir())
	stub := &stepStub{refuseMethod: http.MethodGet, refusePath: "/api/webftp/uploads/t-1/status/", refusals: -1}
	ac := stub.client()

	var err error
	synctest.Test(t, func(t *testing.T) {
		err = UploadLocalFileAs(ac, writeTempFile(t, "a.txt"), "my-server", "/home/alice/a.txt", "", "", "")
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "may already have completed")
	assert.Equal(t, int32(1), stub.creates.Load())
}

// An agent refused for MFA after the create gets the link at once and learns which
// transfer the server already created, so a re-run does not create it blind.
func TestTransfer_AgentMFARefusalAfterTheCreateNamesTheCreatedTransfer(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	useAgentStdio(t)

	tests := []struct {
		name string
		stub *stepStub
		run  func(t *testing.T, ac *client.AlpaconClient) error
		want []utils.CreatedStep
	}{
		{
			name: "upload trigger",
			stub: &stepStub{refuseMethod: http.MethodGet, refusePath: "/api/webftp/uploads/t-1/upload/", refusals: -1},
			run: func(t *testing.T, ac *client.AlpaconClient) error {
				t.Helper()
				return UploadLocalFileAs(ac, writeTempFile(t, "a.txt"), "my-server", "/home/alice/a.txt", "", "", "")
			},
			want: []utils.CreatedStep{{Step: "upload", ID: "t-1"}},
		},
		{
			name: "bulk upload trigger",
			stub: &stepStub{refuseMethod: http.MethodPost, refusePath: uploadBulkTriggerURL, refusals: -1},
			run: func(t *testing.T, ac *client.AlpaconClient) error {
				t.Helper()
				_, err := UploadFile(ac, []string{writeTempFile(t, "a.txt"), writeTempFile(t, "b.txt")}, "my-server:/home/alice/", "", "", false, "")
				return err
			},
			want: []utils.CreatedStep{{Step: "upload", ID: "t-1"}, {Step: "upload", ID: "t-2"}},
		},
		{
			name: "download fetch",
			stub: &stepStub{refuseMethod: http.MethodGet, refusePath: "/blob", refusals: -1, blob: "content"},
			run: func(t *testing.T, ac *client.AlpaconClient) error {
				t.Helper()
				_, err := DownloadFileToPath(ac, "my-server", "/home/alice/a.txt", filepath.Join(t.TempDir(), "a.txt"), "", "", "")
				return err
			},
			want: []utils.CreatedStep{{Step: "download", ID: "t-1"}},
		},
		{
			name: "bulk download fetch",
			stub: &stepStub{refuseMethod: http.MethodGet, refusePath: "/blob", refusals: -1, blob: "content"},
			run: func(t *testing.T, ac *client.AlpaconClient) error {
				t.Helper()
				_, err := DownloadFile(ac, []string{"my-server:/home/alice/a.txt", "my-server:/home/alice/b.txt"}, t.TempDir(), "", "", false, "")
				return err
			},
			want: []utils.CreatedStep{{Step: "download", ID: "t-1"}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ac := tc.stub.client()

			err := tc.run(t, ac)

			require.Error(t, err)
			assert.Equal(t, utils.AuthMFARequired, utils.StructuredErrorCode(err))
			assert.Equal(t, tc.want, utils.CreatedSteps(err))
			assert.Contains(t, utils.RefusalNextActions(err), utils.NextAction{URL: "https://example.com/mfa", Description: "Ask a person to complete MFA at this link"})
			assert.Equal(t, int32(1), tc.stub.creates.Load(), "the transfer must be created once")
			assert.Equal(t, int32(1), tc.stub.refusedHits.Load(), "an agent must not wait and retry")
		})
	}
}

func TestTransfer_AgentWithFreshMFAResendsOnlyTheRefusedRequest(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	useAgentStdio(t)
	stub := &stepStub{refuseMethod: http.MethodGet, refusePath: "/api/webftp/uploads/t-1/upload/", refusals: 1, mfaFresh: true}
	ac := stub.client()

	err := UploadLocalFileAs(ac, writeTempFile(t, "a.txt"), "my-server", "/home/alice/a.txt", "", "", "")

	require.NoError(t, err)
	assert.Equal(t, int32(1), stub.creates.Load(), "the transfer must be created once")
	assert.Equal(t, int32(2), stub.refusedHits.Load(), "once refused, once resent")
}

// An agent's requests refused together share one MFA wait, but not the resend's answer: a covered
// request is sent again, so one file's 404 is never reported for another.
func TestTransferStep_CoveredRefusalResendsItsOwnRequest(t *testing.T) {
	useAgentStdio(t)
	var aHits, bHits atomic.Int32
	answer := func(hits *atomic.Int32, then int, body string) (int, string) {
		if hits.Add(1) == 1 {
			return http.StatusForbidden, mfaRefusal
		}
		return then, body
	}
	ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, WorkspaceName: "my-workspace", HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
		switch r.URL.Path {
		case "/api/auth0/mfa/":
			return http.StatusOK, `{}`
		case "/api/auth0/mfa/completion/":
			return http.StatusOK, `{"completed": true}`
		case "/api/webftp/uploads/t-1/status/":
			return answer(&aHits, http.StatusNotFound, `{"detail": "not found"}`)
		case "/api/webftp/uploads/t-2/status/":
			return answer(&bHits, http.StatusOK, `{}`)
		}
		return http.StatusNotFound, `{}`
	})}
	refusedAt := time.Now()
	step := func(url string) func() error {
		return func() error { _, err := ac.SendGetRequest(url); return err }
	}

	errA := transferStepProbed(ac, "srv-id", refusedAt, step("/api/webftp/uploads/t-1/status/"), nil)
	errB := transferStepProbed(ac, "srv-id", refusedAt, step("/api/webftp/uploads/t-2/status/"), nil)

	assert.Equal(t, http.StatusNotFound, utils.HTTPStatusCode(errA))
	require.NoError(t, errB)
	assert.Equal(t, int32(2), bHits.Load(), "the covered request must be sent again")
}

// An agent's resend after a shared MFA wait is sent outside the gate, so one that stalls holds up no
// other refused request of the transfer.
func TestTransferStep_AgentResendHoldsUpNoOtherRequest(t *testing.T) {
	useAgentStdio(t)
	synctest.Test(t, func(t *testing.T) {
		otherDone := make(chan struct{})
		var aHits, bHits atomic.Int32
		ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, WorkspaceName: "my-workspace", HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
			switch r.URL.Path {
			case "/api/auth0/mfa/":
				return http.StatusOK, `{}`
			case "/api/auth0/mfa/completion/":
				return http.StatusOK, `{"completed": true}`
			case "/api/webftp/uploads/t-1/status/":
				if aHits.Add(1) == 1 {
					return http.StatusForbidden, mfaRefusal
				}
				<-otherDone // the resend stalls until the other request is through
				return http.StatusOK, `{}`
			case "/api/webftp/uploads/t-2/status/":
				if bHits.Add(1) == 1 {
					return http.StatusForbidden, mfaRefusal
				}
				return http.StatusOK, `{}`
			}
			return http.StatusNotFound, `{}`
		})}
		refusedAt := time.Now()
		step := func(url string) func() error {
			return func() error { _, err := ac.SendGetRequest(url); return err }
		}
		stalled := make(chan error, 1)
		go func() {
			stalled <- transferStepProbed(ac, "srv-id", refusedAt, step("/api/webftp/uploads/t-1/status/"), nil)
		}()
		synctest.Wait()

		errB := transferStepProbed(ac, "srv-id", refusedAt, step("/api/webftp/uploads/t-2/status/"), nil)
		close(otherDone)

		require.NoError(t, errB)
		require.NoError(t, <-stalled)
		assert.Equal(t, int32(2), bHits.Load())
	})
}

// agentStepClient answers the MFA link request with each of links in turn, an empty one meaning MFA
// is fresh, and any other request with answer.
func agentStepClient(links []string, lookups *atomic.Int32, answer func(*http.Request) (int, string)) *client.AlpaconClient {
	return &client.AlpaconClient{BaseURL: testutil.StubBaseURL, WorkspaceName: "my-workspace", HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
		switch r.URL.Path {
		case "/api/auth0/mfa/":
			link := links[min(int(lookups.Add(1)), len(links))-1]
			if link == "" {
				return http.StatusOK, `{}`
			}
			return http.StatusOK, `{"mfa_url": "` + link + `"}`
		case "/api/auth0/mfa/completion/":
			return http.StatusOK, `{"completed": true}`
		}
		return answer(r)
	})}
}

func TestTransferStep_AgentCoveredRefusalIsResentOnlyOnce(t *testing.T) {
	useAgentStdio(t)
	var lookups, aHits, bHits atomic.Int32
	ac := agentStepClient([]string{""}, &lookups, func(r *http.Request) (int, string) {
		if r.URL.Path == "/api/webftp/uploads/t-1/status/" && aHits.Add(1) > 1 {
			return http.StatusOK, `{}`
		}
		if r.URL.Path == "/api/webftp/uploads/t-2/status/" {
			bHits.Add(1)
		}
		return http.StatusForbidden, mfaRefusal
	})
	refusedAt := time.Now()
	step := func(url string) func() error {
		return func() error { _, err := ac.SendGetRequest(url); return err }
	}
	require.NoError(t, transferStepProbed(ac, "srv-id", refusedAt, step("/api/webftp/uploads/t-1/status/"), nil))

	err := transferStepProbed(ac, "srv-id", refusedAt, step("/api/webftp/uploads/t-2/status/"), nil)

	assert.Equal(t, utils.AuthMFARequired, utils.StructuredErrorCode(err))
	assert.Equal(t, int32(2), bHits.Load(), "once refused, once resent")
}

func TestPollTransfer_AgentMFALapseAfterTheResendGetsANewLink(t *testing.T) {
	useAgentStdio(t)
	synctest.Test(t, func(t *testing.T) {
		var lookups, reads atomic.Int32
		ac := agentStepClient([]string{"", "https://example.com/mfa"}, &lookups, func(*http.Request) (int, string) {
			if reads.Add(1) == 2 {
				return http.StatusOK, `{"success": null}`
			}
			return http.StatusForbidden, mfaRefusal
		})
		id, err := api.RequireResponseID("t-1", "upload")
		require.NoError(t, err)

		_, err = pollTransfer(ac, "srv-id", uploadTransfer, id, time.Minute, time.Time{}, nil)

		assert.Equal(t, utils.AuthMFARequired, utils.StructuredErrorCode(err))
		assert.Contains(t, utils.RefusalNextActions(err), utils.NextAction{URL: "https://example.com/mfa", Description: utils.MFALinkDescription})
		assert.Equal(t, int32(3), reads.Load(), "a lapse after the resend must not be sent again")
	})
}

// replayedTrigger answers the upload trigger from a script, one entry per attempt the client sees. An
// unanswered entry first reports a connection that got no answer, as when the transport replays a
// request whose first send may have reached the server.
type replayedTrigger struct {
	next    http.RoundTripper
	answers []triggerAnswer
	hits    atomic.Int32
}

type triggerAnswer struct {
	unanswered bool
	status     int
	body       string
}

func (r *replayedTrigger) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Path != "/api/webftp/uploads/t-1/upload/" {
		return r.next.RoundTrip(req)
	}
	n := int(r.hits.Add(1))
	answer := triggerAnswer{status: http.StatusOK, body: `{}`}
	if n <= len(r.answers) {
		answer = r.answers[n-1]
	}
	if trace := httptrace.ContextClientTrace(req.Context()); trace != nil {
		if answer.unanswered {
			trace.GetConn(req.URL.Host)
			trace.GotConn(httptrace.GotConnInfo{Reused: true})
		}
		trace.GetConn(req.URL.Host)
		trace.GotConn(httptrace.GotConnInfo{})
		trace.GotFirstResponseByte()
	}
	return &http.Response{
		StatusCode: answer.status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(answer.body)),
		Request:    req,
	}, nil
}

// A trigger whose first send may have reached the server is never sent again, whatever the replay
// or the MFA retry answers, so the upload stays unconfirmed instead of failed.
func TestUploadTriggerThatMayHaveArrivedIsNotSentAgainForMFA(t *testing.T) {
	t.Setenv("ALPACON_NO_BROWSER", "1")
	t.Setenv("HOME", t.TempDir())
	tests := []struct {
		name      string
		answers   []triggerAnswer
		mfaLink   int
		wantHits  int32
		wantLinks int32
	}{
		{
			name:     "replay refused for MFA and the link fails",
			answers:  []triggerAnswer{{unanswered: true, status: http.StatusForbidden, body: mfaRefusal}},
			mfaLink:  http.StatusInternalServerError,
			wantHits: 1,
		},
		{
			name:     "replay refused for MFA and the link works",
			answers:  []triggerAnswer{{unanswered: true, status: http.StatusForbidden, body: mfaRefusal}},
			mfaLink:  http.StatusOK,
			wantHits: 1,
		},
		{
			name: "MFA retry replayed into a throttle",
			answers: []triggerAnswer{
				{status: http.StatusForbidden, body: mfaRefusal},
				{unanswered: true, status: http.StatusTooManyRequests, body: `{}`},
			},
			mfaLink:   http.StatusOK,
			wantHits:  2,
			wantLinks: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var links atomic.Int32
			stub := (&stepStub{}).client()
			next := stub.HTTPClient.Transport
			stub.HTTPClient = &http.Client{Transport: &replayedTrigger{answers: tt.answers, next: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/api/auth0/mfa/" {
					links.Add(1)
					if tt.mfaLink != http.StatusOK {
						return &http.Response{StatusCode: tt.mfaLink, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`)), Request: req}, nil
					}
				}
				return next.RoundTrip(req)
			})}}
			trigger := stub.HTTPClient.Transport.(*replayedTrigger)

			var err error
			synctest.Test(t, func(t *testing.T) {
				err = UploadLocalFileAs(stub, writeTempFile(t, "a.txt"), "my-server", "/home/alice/a.txt", "", "", "")
			})

			require.Error(t, err)
			_, unconfirmed := errors.AsType[*unconfirmedError](err)
			assert.True(t, unconfirmed, err.Error())
			assert.Equal(t, tt.wantHits, trigger.hits.Load())
			assert.Equal(t, tt.wantLinks, links.Load())
		})
	}
}

// An agent whose upload trigger may have arrived gets the MFA link for the refused replay, with
// the trigger never sent again; with no link to hand, no advice to run cp again joins the status check.
func TestAgentUploadTriggerThatMayHaveArrivedGetsTheMFALinkWithoutAResend(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	useAgentStdio(t)
	tests := []struct {
		name      string
		mfaFresh  bool
		linkFails bool
		blocked   bool
		wantLink  bool
	}{
		{name: "MFA lapsed", wantLink: true},
		{name: "MFA already fresh", mfaFresh: true},
		{name: "link lookup fails", linkFails: true},
		{name: "agent blocked at the link lookup", blocked: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var links atomic.Int32
			stub := (&stepStub{mfaFresh: tt.mfaFresh}).client()
			next := stub.HTTPClient.Transport
			trigger := &replayedTrigger{answers: []triggerAnswer{{unanswered: true, status: http.StatusForbidden, body: mfaRefusal}}, next: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/api/auth0/mfa/" {
					links.Add(1)
					if tt.linkFails {
						return &http.Response{StatusCode: http.StatusInternalServerError, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`)), Request: req}, nil
					}
					if tt.blocked {
						return &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(testutil.AgentBlockedBody)), Request: req}, nil
					}
				}
				return next.RoundTrip(req)
			})}
			stub.HTTPClient = &http.Client{Transport: trigger}

			var err error
			synctest.Test(t, func(t *testing.T) {
				err = UploadLocalFileAs(stub, writeTempFile(t, "a.txt"), "my-server", "/home/alice/a.txt", "", "", "")
			})

			require.Error(t, err)
			_, unconfirmed := errors.AsType[*unconfirmedError](err)
			assert.True(t, unconfirmed, err.Error())
			assert.Equal(t, int32(1), trigger.hits.Load())
			assert.Equal(t, int32(1), links.Load())
			assert.Equal(t, tt.blocked, utils.IsAgentBlocked(err), "%v", err)
			linkAction := utils.NextAction{URL: "https://example.com/mfa", Description: utils.MFALinkDescription}
			if tt.wantLink {
				assert.Contains(t, utils.RefusalNextActions(err), linkAction)
				return
			}
			assert.NotContains(t, utils.RefusalNextActions(err), linkAction)
			assert.NotContains(t, utils.RefusalNextActions(err), utils.NextAction{Description: utils.MFAFreshDescription})
			assert.NotContains(t, utils.RefusalHint(err), "complete MFA")
		})
	}
}

func TestAgentUploadTriggerRedirectedToAnMFARefusalGetsTheLinkAndOutcomeUnknownWithoutAResend(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	useAgentStdio(t)
	var triggers, refusals atomic.Int32
	stub := (&stepStub{}).client()
	next := stub.HTTPClient.Transport
	stub.HTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		status, header, body := http.StatusForbidden, http.Header{"Content-Type": []string{"application/json"}}, mfaRefusal
		switch req.URL.Path {
		case "/api/webftp/uploads/t-1/upload/":
			triggers.Add(1)
			status, body = http.StatusTemporaryRedirect, ""
			header.Set("Location", "/moved/")
		case "/moved/":
			refusals.Add(1)
		default:
			return next.RoundTrip(req)
		}
		trace := httptrace.ContextClientTrace(req.Context())
		trace.GetConn(req.URL.Host)
		trace.GotConn(httptrace.GotConnInfo{})
		trace.WroteRequest(httptrace.WroteRequestInfo{})
		trace.GotFirstResponseByte()
		return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})}

	var err error
	synctest.Test(t, func(t *testing.T) {
		err = UploadLocalFileAs(stub, writeTempFile(t, "a.txt"), "my-server", "/home/alice/a.txt", "", "", "")
	})

	require.Error(t, err)
	assert.True(t, utils.IsOutcomeUnknown(err), err.Error())
	assert.Contains(t, utils.RefusalNextActions(err), utils.NextAction{URL: "https://example.com/mfa", Description: utils.MFALinkDescription})
	assert.Equal(t, int32(1), triggers.Load())
	assert.Equal(t, int32(1), refusals.Load())
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
