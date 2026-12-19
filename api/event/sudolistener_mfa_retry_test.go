package event

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const sudoMFARefusal = `{"code": "auth_mfa_required", "source": "sudo"}`

// sudoVerifyStub answers a websh sudo MFA flow: the grant verification refuses
// with auth_mfa_required until it has been called refusals+1 times, and the MFA
// link and server lookup answer as the server does. Completion probes are counted
// and answered "not completed", so a listener waiting on them never finishes.
type sudoVerifyStub struct {
	refusals     int32
	issuedBody   string
	issuedStatus int
	issuedAt     int32
	verifies     atomic.Int32
	links        atomic.Int32
	probes       atomic.Int32
	unexpected   atomic.Int32
}

func (s *sudoVerifyStub) listener(t *testing.T) *SudoListener {
	t.Helper()
	// The fast path refreshes the token; an empty HOME gives it no stored
	// config to refresh from, so it fails without reaching the network.
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ALPACON_NO_BROWSER", "1")

	ac := &client.AlpaconClient{
		BaseURL:       testutil.StubBaseURL,
		WorkspaceName: "my-workspace",
		HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
			switch r.URL.Path {
			case "/api/sudo/grants/grant-1/verify/":
				n := s.verifies.Add(1)
				if n == s.issuedAt {
					return s.issuedStatus, s.issuedBody
				}
				if n <= s.refusals {
					return http.StatusForbidden, sudoMFARefusal
				}
				return http.StatusOK, `{}`
			case "/api/auth0/mfa/":
				s.links.Add(1)
				return http.StatusOK, `{"mfa_url": "https://example.com/mfa"}`
			case "/api/auth0/mfa/completion/":
				s.probes.Add(1)
				return http.StatusOK, `{"completed": false}`
			case "/api/servers/servers/":
				return http.StatusOK, `{"count": 1, "results": [{"id": "server-id"}]}`
			default:
				s.unexpected.Add(1)
				return http.StatusNotFound, `{}`
			}
		}),
	}
	sl := NewSudoListener(ac, "my-server", "session-1")
	sl.pollInterval = 5 * time.Millisecond
	sl.pollTimeout = 2 * time.Second
	return sl
}

func TestSudoListenerIssuedStepStopsVerify(t *testing.T) {
	const job = "5f0c6c1e-8f4a-4d7e-9a51-2b7c1d3e4f60"
	const wait = `{"code":"auth_mfa_required","reason_class":"execution_order","next_step":{"kind":"wait_for_command","command":"` + job + `","status_path":"/api/events/commands/` + job + `/"}}`
	const plan = `{"code":"server_limit_exceeded","gate":"plan","axis":"server","reason_class":"plan","next_step":{"kind":"stop"}}`
	for _, tc := range []struct {
		name, body, guidance string
		status               int
		attempts, links      int32
	}{
		{"initial verify", wait, "Next: alpacon exec logs " + job + "\r\n", http.StatusForbidden, 1, 0},
		{"during MFA wait", wait, "Next: alpacon exec logs " + job + "\r\n", http.StatusForbidden, 2, 1},
		{"initial plan refusal", plan, "Reason: plan\r\nNext step: stop\r\n", http.StatusPaymentRequired, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &sudoVerifyStub{refusals: 1, issuedAt: tc.attempts, issuedStatus: tc.status, issuedBody: tc.body}
			sl := stub.listener(t)
			_, stderr := testutil.CaptureOutput(t, func() { sl.handleSudoMFA(grantEvent()) })

			assert.Contains(t, stderr, tc.guidance)
			assert.Equal(t, tc.attempts, stub.verifies.Load())
			assert.Equal(t, tc.links, stub.links.Load())
		})
	}
}

func TestSudoVerifyHonorsRetryAfterRegardlessOfStep(t *testing.T) {
	const job = "5f0c6c1e-8f4a-4d7e-9a51-2b7c1d3e4f60"
	for _, tc := range []struct{ name, body string }{
		{"no outcome", `{"code":"api_rate_limited"}`},
		{"stop", `{"code":"api_rate_limited","reason_class":"rate","next_step":{"kind":"stop"}}`},
		{"validated command wait", `{"code":"api_rate_limited","reason_class":"execution_order","next_step":{"kind":"wait_for_command","command":"` + job + `","status_path":"/api/events/commands/` + job + `/"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var attempts []time.Time
				ac := &client.AlpaconClient{
					BaseURL: testutil.StubBaseURL,
					HTTPClient: testutil.HandlerClient(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						attempts = append(attempts, time.Now())
						w.Header().Set("Content-Type", "application/json")
						if len(attempts) == 1 {
							w.Header().Set("Retry-After", "7")
							w.WriteHeader(http.StatusTooManyRequests)
							_, _ = w.Write([]byte(tc.body))
							return
						}
						_, _ = w.Write([]byte(`{}`))
					})),
				}
				sl := NewSudoListener(ac, "my-server", "session-1")
				require.NoError(t, sl.retryVerifyUntilMFA("grant-1"))
				require.Len(t, attempts, 2)
				assert.Equal(t, 7*time.Second, attempts[1].Sub(attempts[0]))
			})
		})
	}
}

func TestSudoInitialThrottlePrintsSafeGuidance(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ALPACON_NO_BROWSER", "1")
	const detail = "The verification is rate limited."
	const hint = "Try again shortly."
	const plain = `{"code":"api_rate_limited"}`
	const stop = `{"code":"api_rate_limited","reason_class":"rate","next_step":{"kind":"stop"}}`
	for _, tc := range []struct {
		name, retryAfter, body string
		delay                  time.Duration
		throttledAgain         bool
	}{
		{"plain throttle", "7", plain, 7 * time.Second, false},
		{"stop step", "7", stop, 7 * time.Second, false},
		{"retry throttled", "7", stop, 7 * time.Second, true},
		{"capped retry", "120", stop, 30 * time.Second, false},
		{"missing header", "", plain, defaultMFAPollInterval, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, stderr := testutil.CaptureOutput(t, func() {
				synctest.Test(t, func(t *testing.T) {
					var attempts []time.Time
					ac := &client.AlpaconClient{
						BaseURL: testutil.StubBaseURL,
						HTTPClient: testutil.HandlerClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							assert.Equal(t, "/api/sudo/grants/grant-1/verify/", r.URL.Path)
							attempts = append(attempts, time.Now())
							w.Header().Set("Content-Type", "application/json")
							switch {
							case len(attempts) == 1:
								w.Header().Set("Retry-After", tc.retryAfter)
								w.WriteHeader(http.StatusTooManyRequests)
								_, _ = w.Write([]byte(tc.body))
							case tc.throttledAgain:
								w.Header().Set("Retry-After", "11")
								w.WriteHeader(http.StatusTooManyRequests)
								_, _ = w.Write([]byte(`{"detail":"\u001b[4m` + detail + `","hint":"` + hint + `"}`))
							default:
								_, _ = w.Write([]byte(`{}`))
							}
						})),
					}
					sl := NewSudoListener(ac, "my-server", "session-1")
					sl.handleSudoMFA(grantEvent())
					require.Len(t, attempts, 2)
					assert.Equal(t, tc.delay, attempts[1].Sub(attempts[0]))
				})
			})
			assert.NotContains(t, stderr, "Opening browser")
			if tc.throttledAgain {
				assert.Contains(t, stderr, detail)
				assert.Contains(t, stderr, "Hint: "+hint+"\r\n")
				assert.Contains(t, stderr, "Hint: Retry after 11s\r\n")
				assert.NotContains(t, stderr, "\x1b[4m")
			} else {
				assert.NotContains(t, stderr, "Sudo verification failed")
			}
		})
	}
}

func TestSudoInitialThrottleStopsWithListener(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		ac := &client.AlpaconClient{
			BaseURL: testutil.StubBaseURL,
			HTTPClient: testutil.HandlerClient(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls++
				w.Header().Set("Retry-After", "7")
				w.WriteHeader(http.StatusTooManyRequests)
			})),
		}
		sl := NewSudoListener(ac, "my-server", "session-1")
		done := make(chan struct{})
		go func() {
			sl.handleSudoMFA(grantEvent())
			close(done)
		}()
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("verification ended before the listener stopped")
		default:
		}
		start := time.Now()
		sl.Stop()
		<-done
		assert.Equal(t, 1, calls)
		assert.Equal(t, start, time.Now())
	})
}

func grantEvent() sudoMFAEvent {
	var event sudoMFAEvent
	event.Payload.Type = "auth"
	event.Payload.Query = "mfa_request"
	event.Payload.SudoGrantID = "grant-1"
	return event
}

// After the browser opens, the verification itself is retried until the server
// accepts it: no completion endpoint is consulted, and the first accepted
// verification ends the flow.
func TestSudoListener_HandleSudoMFA_RetriesVerifyUntilMFAPasses(t *testing.T) {
	stub := &sudoVerifyStub{refusals: 3}
	sl := stub.listener(t)

	_, stderr := testutil.CaptureOutput(t, func() { sl.handleSudoMFA(grantEvent()) })

	assert.Contains(t, stderr, "Sudo MFA required")
	assert.NotContains(t, stderr, "timed out")
	assert.NotContains(t, stderr, "failed")
	assert.Equal(t, int32(4), stub.verifies.Load(),
		"the fast-path verify plus one retry per refusal, then stop on the one that passes")
	assert.Zero(t, stub.probes.Load(), "the wait must not ask a completion endpoint")
	assert.Zero(t, stub.unexpected.Load())
}

func TestSudoListener_HandleSudoMFA_StopsRetryingVerifyAtTheTimeout(t *testing.T) {
	stub := &sudoVerifyStub{refusals: 1 << 30}
	sl := stub.listener(t)
	sl.pollTimeout = 100 * time.Millisecond

	_, stderr := testutil.CaptureOutput(t, func() { sl.handleSudoMFA(grantEvent()) })

	assert.Contains(t, stderr, "MFA verification timed out")
	assert.Greater(t, stub.verifies.Load(), int32(1), "the refused verification must be retried")
	// 100ms at a 5ms interval, plus the fast-path verify.
	assert.LessOrEqual(t, stub.verifies.Load(), int32(1+20), "the timeout must bound the retries")
	assert.Zero(t, stub.probes.Load(), "the wait must not ask a completion endpoint")
}

// A verification that may have landed is never sent again, whatever its status or code says.
func TestSudoVerifyWhoseOutcomeIsUnknownIsNotSentAgain(t *testing.T) {
	const verify = "/api/sudo/grants/grant-1/verify/"
	const result = "/api/sudo/grants/grant-1/verify/result/"
	drop := func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_ = conn.Close()
	}
	redirect := func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, result, http.StatusSeeOther) }
	throttle := func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"code":"api_rate_limited"}`)
	}
	refuse := func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, sudoMFARefusal)
	}
	tests := []struct {
		name         string
		verifies     []http.HandlerFunc
		resultStatus int
		resultBody   string
		wantVerifies int32
		wantLinks    int32
	}{
		{name: "first_response_dropped", verifies: []http.HandlerFunc{drop}, wantVerifies: 1},
		{name: "first_redirected_to_a_throttle", verifies: []http.HandlerFunc{redirect}, resultStatus: http.StatusTooManyRequests, wantVerifies: 1},
		{name: "redirected_to_an_mfa_refusal_after_a_throttle", verifies: []http.HandlerFunc{throttle, redirect}, resultStatus: http.StatusForbidden, wantVerifies: 2},
		{name: "redirected_to_an_mfa_refusal_during_the_wait", verifies: []http.HandlerFunc{refuse, redirect}, resultStatus: http.StatusForbidden, wantVerifies: 2, wantLinks: 1},
		{name: "redirected_to_a_credential_refusal_during_the_wait", verifies: []http.HandlerFunc{refuse, redirect}, resultStatus: http.StatusForbidden,
			resultBody: `{"code":"sudo_verify_credential_cannot_prove_mfa"}`, wantVerifies: 2, wantLinks: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("ALPACON_NO_BROWSER", "1")
			var verifies, links atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case verify:
					n := int(verifies.Add(1))
					if n > len(tt.verifies) {
						_, _ = io.WriteString(w, `{}`)
						return
					}
					tt.verifies[n-1](w, r)
				case result:
					body := tt.resultBody
					if body == "" {
						body = sudoMFARefusal
					}
					w.Header().Set("Retry-After", "7")
					w.WriteHeader(tt.resultStatus)
					_, _ = io.WriteString(w, body)
				case "/api/auth0/mfa/":
					links.Add(1)
					_, _ = io.WriteString(w, `{"mfa_url": "https://example.com/mfa"}`)
				case "/api/servers/servers/":
					_, _ = io.WriteString(w, `{"count": 1, "results": [{"id": "server-id"}]}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer ts.Close()
			sl := NewSudoListener(&client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL, WorkspaceName: "my-workspace"}, "my-server", "session-1")
			sl.pollInterval = 5 * time.Millisecond
			sl.pollTimeout = time.Second

			_, stderr := testutil.CaptureOutput(t, func() { sl.handleSudoMFA(grantEvent()) })

			assert.Contains(t, stderr, "the server may already have acted on it")
			assert.NotContains(t, stderr, "Retry after")
			assert.Equal(t, tt.wantVerifies, verifies.Load())
			assert.Equal(t, tt.wantLinks, links.Load())
		})
	}
}
