package ftp

import (
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alpacax/alpacon-cli/api/event"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const commandPollPath = "/api/events/commands/cmd-1/"

func TestDownloadKeepsAgentTimeoutStatus(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		approvalHold bool
		wantReads    int
	}{
		{"direct", false, 1},
		{"after approval", true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ac := (&lapseStub{}).client()
				defer mfaGates.Delete(mfaGateKey{ac: ac, serverID: "srv"})
				var reads int
				ac.HTTPClient = testutil.StubClient(func(r *http.Request) (int, string) {
					assert.Equal(t, commandPollPath, r.URL.Path)
					reads++
					if tc.approvalHold && reads == 1 {
						return 200, `{"status":"awaiting_approval"}`
					}
					if reads == tc.wantReads {
						return 200, `{"status":"stuck","error_phase":"agent_timeout"}`
					}
					return 200, `{"status":"completed"}`
				})
				err := waitDownloadCommand(ac, "srv", testPathID(t, "cmd-1"), time.Minute)
				var status *event.CommandStatusError
				require.ErrorAs(t, err, &status)
				assert.Equal(t, "stuck", status.Status)
				assert.Equal(t, "agent_timeout", status.ErrorPhase)
				assert.Equal(t, tc.wantReads, reads)
			})
		})
	}
}

// A download's command poll refused for MFA reaches the transfer's MFA wait
// instead of backing off silently until the poll's own timeout: one link, the
// poll runs again after the wait, and the download is never created twice.
func TestDownload_CommandPollRefusedForMFAWaitsAndResumes(t *testing.T) {
	t.Setenv("ALPACON_NO_BROWSER", "1")
	t.Setenv("HOME", t.TempDir())

	tests := []struct {
		name      string
		script    []int
		wantLinks int32
		wantHits  int32
	}{
		{name: "refused once", script: []int{stMFA, stOK}, wantLinks: 1, wantHits: 2},
		// Still refused while the wait retries the poll: the same wait goes on.
		{name: "refused again during the wait", script: []int{stMFA, stMFA, stOK}, wantLinks: 1, wantHits: 3},
		{name: "unavailable during the wait", script: []int{stMFA, http.StatusServiceUnavailable, stMFA, stOK}, wantLinks: 1, wantHits: 4},
		{name: "throttled during the wait", script: []int{stMFA, http.StatusTooManyRequests, stMFA, stOK}, wantLinks: 1, wantHits: 4},
		// Not MFA: the poll backs off and goes on, with no link.
		{name: "other error backs off", script: []int{http.StatusInternalServerError, stOK}, wantLinks: 0, wantHits: 2},
		{name: "transient error after MFA", script: []int{stMFA, http.StatusInternalServerError, stOK}, wantLinks: 1, wantHits: 3},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stub := &lapseStub{
				method: http.MethodGet, path: commandPollPath, script: tc.script,
				okBody: `{"id": "cmd-1", "status": "completed", "success": true}`, blob: "content",
			}
			ac := stub.client()

			var err error
			synctest.Test(t, func(t *testing.T) {
				_, err = DownloadFileToPath(ac, "my-server", "/home/alice/a.txt", filepath.Join(t.TempDir(), "a.txt"), "", "", "")
			})

			require.Error(t, err)
			assert.Equal(t, utils.APITokenScopeMissing, utils.StructuredErrorCode(err))
			assert.True(t, isUnconfirmed(err), "%v", err)
			assert.Equal(t, int32(1), stub.creates.Load(), "the download must be created once")
			assert.Equal(t, tc.wantLinks, stub.links.Load())
			assert.Equal(t, tc.wantHits, stub.hits.Load())
		})
	}
}

func TestDownloadCommandDialFailureDuringMFA(t *testing.T) {
	t.Setenv("ALPACON_NO_BROWSER", "1")
	t.Setenv("HOME", t.TempDir())
	id := testPathID(t, "cmd-1")
	synctest.Test(t, func(t *testing.T) {
		stub := &lapseStub{method: http.MethodGet, path: commandPollPath, script: []int{stMFA, stMFA, stOK}, okBody: `{"status":"completed"}`}
		ac := stub.client()
		defer mfaGates.Delete(mfaGateKey{ac: ac, serverID: "srv"})
		base := ac.HTTPClient.Transport
		var attempts int
		ac.HTTPClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == commandPollPath {
				attempts++
				if attempts == 2 {
					return nil, &net.OpError{Op: "dial", Err: errors.New("unreachable")}
				}
			}
			return base.RoundTrip(r)
		})
		_, err := downloadCommandPoll(ac, "srv", id).PollExecution()
		require.NoError(t, err)
		assert.Equal(t, 4, attempts)
		assert.Equal(t, int32(1), stub.links.Load())
	})
}

// A poll that MFA never clears ends with the refusal after the wait gives up,
// not after the poll's own 30-minute timeout, and issues one link.
func TestDownload_CommandPollRefusedAfterEveryWaitEnds(t *testing.T) {
	t.Setenv("ALPACON_NO_BROWSER", "1")
	t.Setenv("HOME", t.TempDir())
	stub := &lapseStub{method: http.MethodGet, path: commandPollPath, script: []int{stMFA}}
	ac := stub.client()

	var err error
	synctest.Test(t, func(t *testing.T) {
		_, err = DownloadFileToPath(ac, "my-server", "/home/alice/a.txt", filepath.Join(t.TempDir(), "a.txt"), "", "", "")
	})

	require.Error(t, err)
	assert.Equal(t, int32(1), stub.creates.Load())
	assert.Equal(t, int32(1), stub.links.Load(), "one link for the one wait")
}

func TestDownloadApprovalSequence(t *testing.T) {
	t.Setenv("ALPACON_NO_BROWSER", "1")
	t.Setenv("HOME", t.TempDir())
	stub := &lapseStub{blob: "content"}
	ac := stub.client()
	base := ac.HTTPClient.Transport.(testutil.StubTransport)
	var commands, polls int
	ac.HTTPClient = testutil.StubClient(func(r *http.Request) (int, string) {
		switch r.URL.Path {
		case downloadAPIURL + "t-1/status/":
			polls++
			if polls == 1 {
				return 200, `{"success":null}`
			}
		case commandPollPath:
			commands++
			switch commands {
			case 1:
				return 200, `{"status":"awaiting_approval"}`
			case 2:
				return stMFA, mfaRefusal
			}
		}
		return base.Respond(r)
	})
	dest := filepath.Join(t.TempDir(), "file")
	synctest.Test(t, func(t *testing.T) {
		_, err := DownloadFileToPath(ac, "my-server", "/tmp/file", dest, "", "", "")
		require.NoError(t, err)
	})
	assert.FileExists(t, dest)
	assert.Equal(t, 3, commands)
	assert.Equal(t, 2, polls)
	assert.Equal(t, int32(1), stub.creates.Load())
	assert.Equal(t, int32(1), stub.links.Load())
}

func TestDownloadApprovalSharesOnlyTheMFAWait(t *testing.T) {
	t.Setenv("ALPACON_NO_BROWSER", "1")
	t.Setenv("HOME", t.TempDir())
	id := testPathID(t, "cmd-1")
	for _, tc := range []struct {
		name     string
		status   string
		approval bool
	}{
		{"waiting for approval", "awaiting_approval", true},
		{"waiting for execution", "running", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stub := &lapseStub{}
				ac := stub.client()
				base := ac.HTTPClient.Transport.(testutil.StubTransport)
				gate := gateFor(ac, "srv")
				defer mfaGates.Delete(mfaGateKey{ac: ac, serverID: "srv"})
				polling := make(chan struct{})
				finish := make(chan struct{})
				var reads int
				ac.HTTPClient = testutil.StubClient(func(r *http.Request) (int, string) {
					if r.URL.Path == commandPollPath {
						reads++
						switch reads {
						case 1:
							return stMFA, mfaRefusal
						case 2:
							return 200, `{"status":"` + tc.status + `"}`
						case 3:
							close(polling)
							<-finish
						}
					}
					return base.Respond(r)
				})
				started := time.Now()
				done := make(chan error, 1)
				go func() {
					if !tc.approval {
						done <- waitDownloadCommand(ac, "srv", id, time.Minute)
						return
					}
					_, _, err := waitDownloadApproval(ac, "srv", id, event.EventDetails{Status: "awaiting_approval"}, time.Minute)
					done <- err
				}()
				select {
				case <-polling:
				case <-time.After(time.Minute):
					close(finish)
					t.Fatal("approval poll did not resume")
				}
				sibling := make(chan bool, 1)
				go func() {
					waited, _ := gate.await(started, func() error { return nil })
					sibling <- waited
				}()
				select {
				case waited := <-sibling:
					assert.False(t, waited, "sibling started a second MFA wait")
				case <-time.After(time.Second):
					t.Error("sibling still waiting for the MFA gate during the next approval read")
				}
				close(finish)
				require.NoError(t, <-done)
				assert.Equal(t, int32(1), stub.links.Load())
			})
		})
	}
}

func TestDownloadApprovalKeepsFirstDeliveryAfterMFA(t *testing.T) {
	t.Setenv("ALPACON_NO_BROWSER", "1")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ALPACON_EXEC_TIMEOUT", "30s")
	id := testPathID(t, "cmd-1")
	synctest.Test(t, func(t *testing.T) {
		stub := &lapseStub{}
		ac := stub.client()
		base := ac.HTTPClient.Transport.(testutil.StubTransport)
		var reads int
		var first time.Time
		ac.HTTPClient = testutil.StubClient(func(r *http.Request) (int, string) {
			if r.URL.Path != commandPollPath {
				return base.Respond(r)
			}
			reads++
			switch reads {
			case 1:
				first = time.Now()
			case 2:
				return 200, `{"status":"queued"}`
			case 3:
				return stMFA, mfaRefusal
			}
			return 200, `{"status":"delivered"}`
		})
		_, delivered, err := waitDownloadApproval(ac, "srv", id, event.EventDetails{Status: "awaiting_approval"}, time.Minute)
		var timeout *event.ClientTimeoutError
		require.ErrorAs(t, err, &timeout)
		assert.True(t, timeout.DuringRun(), "%v", timeout)
		assert.Equal(t, first, delivered)
		assert.Equal(t, 30*time.Second, time.Since(first))
		assert.Equal(t, int32(1), stub.links.Load())
	})
}

func TestDownloadApprovalMFAAtDeadline(t *testing.T) {
	t.Setenv("ALPACON_NO_BROWSER", "1")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ALPACON_EXEC_TIMEOUT", "30s")
	id := testPathID(t, "cmd-1")
	for _, tc := range []struct {
		name    string
		status  string
		lapse   time.Duration
		outcome string
	}{
		{"run expires during MFA", "delivered", 25 * time.Second, "delivered"},
		{"final run read", "delivered", event.CommandPollTick + 30*time.Second, "completed"},
		{"final approval refresh", "awaiting_approval", 30 * time.Second, "denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stub := &lapseStub{}
				ac := stub.client()
				defer mfaGates.Delete(mfaGateKey{ac: ac, serverID: "srv"})
				base := ac.HTTPClient.Transport.(testutil.StubTransport)
				started := time.Now()
				deadline := started.Add(30 * time.Second)
				if tc.status == "delivered" {
					deadline = deadline.Add(event.CommandPollTick)
				}
				transport := testutil.StubTransport{Respond: func(r *http.Request) (int, string) {
					if r.URL.Path != commandPollPath {
						return base.Respond(r)
					}
					switch elapsed := time.Since(started); {
					case elapsed < tc.lapse:
						return stOK, `{"status":"` + tc.status + `"}`
					case elapsed < 40*time.Second:
						return stMFA, mfaRefusal
					default:
						return stOK, `{"status":"` + tc.outcome + `"}`
					}
				}}
				ac.HTTPClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if err := r.Context().Err(); err != nil {
						return nil, err
					}
					if r.URL.Path == commandPollPath && time.Since(started) >= tc.lapse {
						bound, ok := r.Context().Deadline()
						assert.True(t, ok, "missing deadline on %s", r.URL.Path)
						assert.Equal(t, max(time.Second, time.Until(deadline)), time.Until(bound))
					}
					return transport.RoundTrip(r)
				})
				detail, _, err := waitDownloadApproval(ac, "srv", id, event.EventDetails{Status: "awaiting_approval"}, 30*time.Second)
				if tc.outcome == "delivered" {
					var timeout *event.ClientTimeoutError
					require.ErrorAs(t, err, &timeout)
					assert.True(t, timeout.DuringRun(), "%v", timeout)
				} else {
					require.NoError(t, err)
				}
				assert.Equal(t, tc.outcome, detail.Status)
				assert.Equal(t, int32(1), stub.links.Load())
				assert.NoError(t, gateFor(ac, "srv").endErr)
			})
		})
	}
}

func TestDownloadCommandRetryErrorStaysWithItsPoll(t *testing.T) {
	t.Setenv("ALPACON_NO_BROWSER", "1")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ALPACON_EXEC_TIMEOUT", "30s")
	id := testPathID(t, "cmd-1")
	for _, tc := range []struct {
		name        string
		script      []int
		wantTimeout bool
	}{
		{"deadline", []int{stMFA}, true},
		{"transient errors", []int{stMFA, http.StatusServiceUnavailable}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stub := &lapseStub{method: http.MethodGet, path: commandPollPath, script: tc.script}
				ac := stub.client()
				defer mfaGates.Delete(mfaGateKey{ac: ac, serverID: "srv"})
				started := time.Now()
				_, err := downloadCommandPoll(ac, "srv", id).PollExecution()
				if tc.wantTimeout {
					var timeout *event.ClientTimeoutError
					require.ErrorAs(t, err, &timeout)
					assert.Equal(t, 30*time.Second, time.Since(started))
				} else {
					require.Error(t, err)
					assert.Equal(t, http.StatusServiceUnavailable, utils.HTTPStatusCode(err))
					assert.Equal(t, int32(1+utils.MaxConsecutivePollFailures), stub.hits.Load())
				}
				assert.NoError(t, gateFor(ac, "srv").endErr)
			})
		})
	}
}
