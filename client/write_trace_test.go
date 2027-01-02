package client

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alpacax/alpacon-cli/pkg/httpclient"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRequestFailureCarriesOutcomeUnknownOnlyWhenAWriteMayHaveLandedWithItsResponseLost(t *testing.T) {
	t.Parallel()
	post := func(ac *AlpaconClient) error {
		_, err := ac.SendPostRequest("/api/notes/", map[string]string{"content": "hello"})
		return err
	}
	patch := func(ac *AlpaconClient) error {
		_, err := ac.SendPatchRequest("/api/notes/550e8400-e29b-41d4-a716-446655440000/", map[string]string{"content": "hello"})
		return err
	}
	rawPost := func(ac *AlpaconClient) error {
		_, err := ac.SendRawRequest(http.MethodPost, "/api/notes/", strings.NewReader(`{"content":"hello"}`), nil)
		return err
	}
	triggerGet := func(ac *AlpaconClient) error {
		_, err := ac.SendGetRequest("/api/webftp/uploads/550e8400-e29b-41d4-a716-446655440000/upload/")
		return err
	}
	repeatablePost := func(ac *AlpaconClient) error {
		_, err := ac.SendPostRequestWithContext(WithRepeatable(context.Background()), "/api/webftp/uploads/550e8400-e29b-41d4-a716-446655440000/multipart/", map[string]int64{"size": 1})
		return err
	}
	tests := []struct {
		name        string
		handler     http.HandlerFunc
		send        func(*AlpaconClient) error
		wantUnknown bool
	}{
		{name: "repeatable_post_whose_connection_drops_before_the_response", handler: testutil.DropAfterReading, send: repeatablePost},
		{name: "patch_whose_connection_drops_before_the_response", handler: testutil.DropAfterReading, send: patch, wantUnknown: true},
		{name: "raw_post_whose_connection_drops_before_the_response", handler: testutil.DropAfterReading, send: rawPost, wantUnknown: true},
		{name: "post_whose_2xx_body_is_cut_off", handler: cutBodyAfterReading(http.StatusCreated), send: post, wantUnknown: true},
		{name: "raw_post_whose_2xx_body_is_cut_off", handler: cutBodyAfterReading(http.StatusCreated), send: rawPost, wantUnknown: true},
		{name: "upload_trigger_get_whose_connection_drops", handler: testutil.DropAfterReading, send: triggerGet, wantUnknown: true},
		{name: "post_whose_4xx_body_is_cut_off", handler: cutBodyAfterReading(http.StatusBadRequest), send: post},
		{name: "post_answered_with_a_gateway_timeout", handler: gatewayTimeoutAfterReading, send: post},
		{name: "post_answered_in_full_with_an_unexpected_content_type", handler: htmlAfterReading, send: post},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(tt.handler)
			defer ts.Close()
			ac := &AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

			err := tt.send(ac)

			require.Error(t, err)
			assert.Equal(t, tt.wantUnknown, utils.IsOutcomeUnknown(err), "error: %v", err)
		})
	}
}

func TestRawWriteWhoseResponseIsLostKeepsOutcomeUnknownAndHidesTheQueryValue(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(testutil.DropAfterReading))
	defer ts.Close()
	ac := &AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	_, err := ac.SendRawRequest(http.MethodPost, "/api/notes/?token=s3cret-value", strings.NewReader(`{"content":"hello"}`), nil)

	require.Error(t, err)
	assert.True(t, utils.IsOutcomeUnknown(err), "error: %v", err)
	assert.NotContains(t, err.Error(), "s3cret-value")
}

func TestRawGetToTheUploadTriggerIsTreatedAsAWrite(t *testing.T) {
	t.Parallel()
	const trigger = "/api/webftp/uploads/550e8400-e29b-41d4-a716-446655440000/upload/"
	const status = "/api/webftp/uploads/550e8400-e29b-41d4-a716-446655440000/status/"
	redirectToMFARefusal := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/result/" {
			http.Redirect(w, r, "/result/", http.StatusSeeOther)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code":"auth_mfa_required"}`))
	}
	tests := []struct {
		name        string
		path        string
		handler     http.HandlerFunc
		wantUnknown bool
	}{
		{name: "trigger_whose_connection_drops", path: trigger, handler: testutil.DropAfterReading, wantUnknown: true},
		{name: "trigger_redirected_to_an_mfa_refusal", path: trigger, handler: redirectToMFARefusal, wantUnknown: true},
		{name: "trigger_without_its_trailing_slash_whose_connection_drops", path: strings.TrimSuffix(trigger, "/"), handler: testutil.DropAfterReading, wantUnknown: true},
		{name: "status_read_whose_connection_drops", path: status, handler: testutil.DropAfterReading},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var sent atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == tt.path {
					sent.Add(1)
				}
				tt.handler(w, r)
			}))
			defer ts.Close()
			ac := &AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

			response, err := ac.SendRawRequest(http.MethodGet, tt.path, nil, nil)

			unknown := utils.IsOutcomeUnknown(err) || response != nil && response.OutcomeUnknown
			assert.Equal(t, tt.wantUnknown, unknown, "error: %v", err)
			if tt.wantUnknown {
				assert.Equal(t, int32(1), sent.Load())
			}
		})
	}
}

func TestReadRedirectedToTheUploadTriggerStopsBeforeSendingIt(t *testing.T) {
	t.Parallel()
	const trigger = "/api/webftp/uploads/550e8400-e29b-41d4-a716-446655440000/upload/"
	var triggers atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == trigger {
			triggers.Add(1)
			testutil.DropAfterReading(w, r)
			return
		}
		http.Redirect(w, r, trigger, http.StatusFound)
	}))
	defer ts.Close()
	ac := &AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	response, err := ac.SendRawRequest(http.MethodGet, "/api/webftp/uploads/550e8400-e29b-41d4-a716-446655440000/", nil, nil)

	require.NoError(t, err)
	assert.Equal(t, http.StatusFound, response.StatusCode)
	assert.Equal(t, trigger, response.Header.Get("Location"))
	assert.Zero(t, triggers.Load())
}

func TestStructuredReadRedirectedToTheUploadTriggerSaysWhyItStopped(t *testing.T) {
	t.Parallel()
	const trigger = "/api/webftp/uploads/550e8400-e29b-41d4-a716-446655440000/upload/"
	var triggers atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == trigger {
			triggers.Add(1)
			testutil.DropAfterReading(w, r)
			return
		}
		w.Header().Set("Location", trigger)
		w.WriteHeader(http.StatusFound)
	}))
	defer ts.Close()
	ac := &AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	_, err := ac.SendGetRequest("/api/webftp/uploads/550e8400-e29b-41d4-a716-446655440000/")

	require.Error(t, err)
	assert.Equal(t, "redirect to "+trigger+" not followed: it would start an upload", err.Error())
	assert.Equal(t, http.StatusFound, utils.HTTPStatusCode(err))
	assert.False(t, utils.IsOutcomeUnknown(err), "error: %v", err)
	assert.Zero(t, triggers.Load())
}

func TestRequestTimingOutAfterSendingCarriesOutcomeUnknownOnlyForAWrite(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		send        func(context.Context, *AlpaconClient) error
		wantUnknown bool
	}{
		{
			name: "post",
			send: func(ctx context.Context, ac *AlpaconClient) error {
				_, err := ac.SendPostRequestWithContext(ctx, "/api/notes/", map[string]string{"content": "hello"})
				return err
			},
			wantUnknown: true,
		},
		{
			name: "get",
			send: func(ctx context.Context, ac *AlpaconClient) error {
				_, err := ac.SendGetRequestWithContext(ctx, "/api/notes/")
				return err
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var received atomic.Bool
				ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					stallAfterReading(w, r, &received)
				}))
				ac := &AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()

				err := tt.send(ctx, ac)

				require.ErrorIs(t, err, context.DeadlineExceeded)
				assert.True(t, received.Load(), "the server must read the request before the deadline")
				assert.Equal(t, tt.wantUnknown, utils.IsOutcomeUnknown(err), "error: %v", err)
			})
		})
	}
}

func TestPostRedirectedToAnUnreachableAddressCarriesOutcomeUnknown(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		http.Redirect(w, r, "http://"+unreachableAddr+"/api/notes/", http.StatusSeeOther)
	}))
	defer ts.Close()
	ac := &AlpaconClient{HTTPClient: &http.Client{Transport: refusingDialsTo(ts.Client().Transport.(*http.Transport))}, BaseURL: ts.URL}

	_, err := ac.SendPostRequest("/api/notes/", map[string]string{"content": "hello"})

	require.Error(t, err)
	var dialErr *net.OpError
	require.ErrorAs(t, err, &dialErr)
	assert.Equal(t, "dial", dialErr.Op)
	assert.True(t, utils.IsOutcomeUnknown(err), "error: %v", err)
}

func TestPostWhoseCrossOriginRedirectIsRefusedCarriesOutcomeUnknown(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		http.Redirect(w, r, "https://other.example/api/notes/", http.StatusSeeOther)
	}))
	defer ts.Close()
	ac := &AlpaconClient{HTTPClient: httpclient.New(false), BaseURL: ts.URL}

	_, err := ac.SendPostRequest("/api/notes/", map[string]string{"content": "hello"})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "refusing redirect")
	assert.True(t, utils.IsOutcomeUnknown(err), "error: %v", err)
}

func TestStateChangingRequestDroppedOnAReusedConnectionIsSentOnce(t *testing.T) {
	t.Parallel()
	const trigger = "/api/webftp/uploads/550e8400-e29b-41d4-a716-446655440000/upload/"
	rawPost := func(header string, body io.Reader) func(ac *AlpaconClient) error {
		return func(ac *AlpaconClient) error {
			_, err := ac.SendRawRequest(http.MethodPost, trigger, body, http.Header{header: []string{"key-1"}})
			return err
		}
	}
	tests := []struct {
		name string
		send func(ac *AlpaconClient) error
	}{
		{name: "GET to the upload trigger", send: func(ac *AlpaconClient) error {
			_, err := ac.SendGetRequest(trigger)
			return err
		}},
		{name: "raw POST with Idempotency-Key", send: rawPost("Idempotency-Key", strings.NewReader(`{"a":1}`))},
		{name: "raw POST with X-Idempotency-Key", send: rawPost("X-Idempotency-Key", strings.NewReader(`{"a":1}`))},
		{name: "raw POST without a body", send: rawPost("Idempotency-Key", nil)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var triggers atomic.Int32
			var transferEncoding atomic.Value
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/status/" {
					return
				}
				triggers.Add(1)
				transferEncoding.Store(len(r.TransferEncoding))
				testutil.DropAfterReading(w, r)
			}))
			defer ts.Close()
			ac := &AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
			_, err := ac.SendGetRequest("/api/status/")
			require.NoError(t, err)

			err = tc.send(ac)

			require.Error(t, err)
			assert.True(t, utils.IsOutcomeUnknown(err), "error: %v", err)
			assert.Equal(t, int32(1), triggers.Load())
			assert.Equal(t, 0, transferEncoding.Load(), "the request must keep its framing")
		})
	}
}

func TestStateChangingGetFollowsARedirectAndSendsEachHopOnce(t *testing.T) {
	t.Parallel()
	const trigger = "/api/webftp/uploads/550e8400-e29b-41d4-a716-446655440000/upload/"
	for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()
			var hops atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == trigger {
					http.Redirect(w, r, "/api/moved/", status)
					return
				}
				hops.Add(1)
				testutil.DropAfterReading(w, r)
			}))
			defer ts.Close()
			ac := &AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

			_, err := ac.SendGetRequest(trigger)

			require.Error(t, err)
			assert.True(t, utils.IsOutcomeUnknown(err), "error: %v", err)
			assert.Equal(t, int32(1), hops.Load())
		})
	}
}

func TestWriteAsksTheServerToKeepTheConnectionOpen(t *testing.T) {
	t.Parallel()
	var closeAsked atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		closeAsked.Store(r.Close)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer ts.Close()
	ac := &AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	_, err := ac.SendPostRequest("/api/notes/", map[string]string{"a": "b"})

	require.NoError(t, err)
	assert.False(t, closeAsked.Load(), "a server told to close stops reading a body it refuses, so the client's write fails instead of returning the refusal")
}

func TestWriteLeavesNoConnectionOpenOnceAnswered(t *testing.T) {
	t.Parallel()
	var closed atomic.Int32
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	ts.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			closed.Add(1)
		}
	}
	ts.Start()
	defer ts.Close()
	ac := &AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	_, err := ac.SendPostRequest("/api/notes/", map[string]string{"a": "b"})

	require.NoError(t, err)
	assert.Eventually(t, func() bool { return closed.Load() == 1 }, 2*time.Second, 10*time.Millisecond)
}

func TestRawRequestStoppedAtACrossOriginRedirectCarriesOutcomeUnknownOnlyForAWrite(t *testing.T) {
	t.Parallel()
	tests := []struct {
		method string
		want   bool
	}{
		{method: http.MethodPost, want: true},
		{method: http.MethodGet, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.method, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				http.Redirect(w, r, "https://other.example/api/notes/", http.StatusFound)
			}))
			defer ts.Close()
			ac := &AlpaconClient{HTTPClient: httpclient.New(false), BaseURL: ts.URL}

			response, err := ac.SendRawRequest(tc.method, "/api/notes/", nil, nil)

			require.NoError(t, err)
			assert.Equal(t, http.StatusFound, response.StatusCode)
			assert.Equal(t, tc.want, response.OutcomeUnknown)
		})
	}
}

func TestPostRefusedBeforeSendingDoesNotCarryOutcomeUnknown(t *testing.T) {
	t.Parallel()
	ac := &AlpaconClient{HTTPClient: &http.Client{Transport: refusingDialsTo(&http.Transport{})}, BaseURL: "http://" + unreachableAddr}

	_, err := ac.SendPostRequest("/api/notes/", map[string]string{"content": "hello"})

	require.Error(t, err)
	assert.False(t, utils.IsOutcomeUnknown(err), "error: %v", err)
}

func TestRedirectedWriteKeepsOutcomeUnknownWhenTheRenewedHopIsRefusedAgain(t *testing.T) {
	tests := []struct {
		name        string
		send        func(*AlpaconClient) (bool, error)
		wantMessage string
	}{
		{
			name: "post",
			send: func(ac *AlpaconClient) (bool, error) {
				_, err := ac.SendPostRequest("/api/notes/", map[string]string{"content": "hello"})
				return utils.IsOutcomeUnknown(err), err
			},
			wantMessage: "the redirect target returned HTTP 403; the request was not resent: the server may already have acted on it",
		},
		{
			name: "raw_post",
			send: func(ac *AlpaconClient) (bool, error) {
				resp, err := ac.SendRawRequest(http.MethodPost, "/api/notes/", strings.NewReader(`{"content":"hello"}`), nil)
				return resp != nil && resp.OutcomeUnknown, err
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			renewals := stubTokenRenewal(t, "fresh")
			var posts, gets atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					posts.Add(1)
					_, _ = io.ReadAll(r.Body)
					http.Redirect(w, r, "/api/notes/550e8400-e29b-41d4-a716-446655440000/", http.StatusSeeOther)
					return
				}
				if gets.Add(1) == 1 {
					staleTokenHandler(w)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"code":"auth_mfa_required","detail":"Try again in a moment."}`))
			}))
			defer ts.Close()
			ac := newBearerTestClient(ts.URL, "stale")

			unknown, err := tt.send(ac)

			assert.Equal(t, int32(1), posts.Load())
			assert.Equal(t, int32(2), gets.Load())
			assert.Equal(t, 1, *renewals)
			assert.True(t, unknown, "error: %v", err)
			if tt.wantMessage != "" {
				require.EqualError(t, err, tt.wantMessage)
				assert.Equal(t, "auth_mfa_required", utils.StructuredErrorCode(err))
				assert.Equal(t, http.StatusForbidden, utils.HTTPStatusCode(err))
			}
		})
	}
}

func TestWriteAnsweredWithARedirectNamingNoTargetCarriesOutcomeUnknown(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusFound)
	}))
	defer ts.Close()
	ac := &AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	_, err := ac.SendPostRequest("/api/notes/", map[string]string{"a": "b"})

	require.Error(t, err)
	assert.True(t, utils.IsOutcomeUnknown(err), "error: %v", err)
}

func TestWriteCancelledWhileDialingLeavesNoConnectionOpen(t *testing.T) {
	t.Parallel()
	var opened, closed atomic.Int32
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("the cancelled write reached the server: %s %s", r.Method, r.URL.Path)
	}))
	ts.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			opened.Add(1)
		case http.StateClosed:
			closed.Add(1)
		}
	}
	ts.Start()
	defer ts.Close()
	dialing, release := make(chan struct{}), make(chan struct{})
	transport := &http.Transport{DialContext: func(_ context.Context, network, addr string) (net.Conn, error) {
		close(dialing)
		<-release
		return (&net.Dialer{}).Dial(network, addr)
	}}
	ac := &AlpaconClient{HTTPClient: &http.Client{Transport: transport}, BaseURL: ts.URL}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-dialing
		cancel()
	}()

	_, err := ac.SendPostRequestWithContext(ctx, "/api/notes/", map[string]string{"a": "b"})
	close(release)

	require.ErrorIs(t, err, context.Canceled)
	assert.Eventually(t, func() bool { return opened.Load() == 1 && closed.Load() == 1 }, 2*time.Second, 10*time.Millisecond)
}

func stallAfterReading(_ http.ResponseWriter, r *http.Request, received *atomic.Bool) {
	_, _ = io.ReadAll(r.Body)
	received.Store(true)
	<-r.Context().Done()
}

func cutBodyAfterReading(status int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`[{"id":`))
	}
}

func htmlAfterReading(w http.ResponseWriter, r *http.Request) {
	_, _ = io.ReadAll(r.Body)
	w.Header().Set("Content-Type", "text/html")
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write([]byte("<html></html>"))
}

func gatewayTimeoutAfterReading(w http.ResponseWriter, r *http.Request) {
	_, _ = io.ReadAll(r.Body)
	w.WriteHeader(http.StatusGatewayTimeout)
}

// unreachableAddr is the address refusingDialsTo refuses; the .invalid name never resolves elsewhere.
const unreachableAddr = "unreachable.invalid:80"

func refusingDialsTo(base *http.Transport) *http.Transport {
	transport := base.Clone()
	dial := transport.DialContext
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr == unreachableAddr {
			return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.ECONNREFUSED}
		}
		return dial(ctx, network, addr)
	}
	return transport
}

func TestReadRedirectNotFollowedIsReportedAsItselfUnlessItLeadsToTheUploadTrigger(t *testing.T) {
	t.Parallel()
	const trigger = "/api/webftp/uploads/550e8400-e29b-41d4-a716-446655440000/upload/"
	tests := []struct {
		name     string
		status   int
		location string
	}{
		{name: "multiple_choices_to_the_trigger", status: http.StatusMultipleChoices, location: trigger},
		{name: "found_to_another_origin", status: http.StatusFound, location: "http://unreachable.invalid" + trigger},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", tt.location)
				w.WriteHeader(tt.status)
			}))
			defer ts.Close()
			ac := &AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

			_, err := ac.SendGetRequest("/api/webftp/uploads/550e8400-e29b-41d4-a716-446655440000/")

			require.Error(t, err)
			assert.NotContains(t, err.Error(), "it would start an upload")
		})
	}
}

// Serial: stubTokenRenewal replaces the package's refresh function.
func TestUploadTriggerRenewedAfterARedirectIsSentOnceOverAWarmConnection(t *testing.T) {
	const trigger = "/api/webftp/uploads/550e8400-e29b-41d4-a716-446655440000/upload/"
	tests := []struct {
		name string
		send func(*AlpaconClient) error
	}{
		{name: "structured", send: func(ac *AlpaconClient) error {
			_, err := ac.SendPostRequest("/api/webftp/uploads/", map[string]string{"name": "app.conf"})
			return err
		}},
		{name: "raw", send: func(ac *AlpaconClient) error {
			_, err := ac.SendRawRequest(http.MethodPost, "/api/webftp/uploads/", strings.NewReader(`{"name":"app.conf"}`), nil)
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stubTokenRenewal(t, "fresh")
			var fresh atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost:
					_, _ = io.Copy(io.Discard, r.Body)
					http.Redirect(w, r, trigger, http.StatusSeeOther)
				case r.URL.Path != trigger:
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{}`))
				case r.Header.Get("Authorization") != "Bearer fresh":
					staleTokenHandler(w)
				default:
					fresh.Add(1)
					testutil.DropAfterReading(w, r)
				}
			}))
			defer ts.Close()
			ac := newBearerTestClient(ts.URL, "stale")
			_, err := ac.SendGetRequest("/api/servers/servers/") // leaves a connection net/http could resend on
			require.NoError(t, err)

			err = tt.send(ac)

			assert.Equal(t, int32(1), fresh.Load())
			assert.True(t, utils.IsOutcomeUnknown(err), "error: %v", err)
		})
	}
}

func TestUploadTriggerRedirectedElsewhereIsReplayedOnceAfterARenewalOverAWarmConnection(t *testing.T) {
	const trigger = "/api/webftp/uploads/550e8400-e29b-41d4-a716-446655440000/upload/"
	tests := []struct {
		name string
		send func(*AlpaconClient) error
	}{
		{name: "structured", send: func(ac *AlpaconClient) error {
			_, err := ac.SendGetRequest(trigger)
			return err
		}},
		{name: "raw", send: func(ac *AlpaconClient) error {
			_, err := ac.SendRawRequest(http.MethodGet, trigger, nil, nil)
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stubTokenRenewal(t, "fresh")
			var fresh atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == trigger:
					http.Redirect(w, r, "/api/moved/", http.StatusTemporaryRedirect)
				case r.URL.Path != "/api/moved/":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{}`))
				case r.Header.Get("Authorization") != "Bearer fresh":
					staleTokenHandler(w)
				default:
					fresh.Add(1)
					testutil.DropAfterReading(w, r)
				}
			}))
			defer ts.Close()
			ac := newBearerTestClient(ts.URL, "stale")
			_, err := ac.SendGetRequest("/api/servers/servers/") // leaves a connection net/http could resend on
			require.NoError(t, err)

			err = tt.send(ac)

			assert.Equal(t, int32(1), fresh.Load())
			assert.True(t, utils.IsOutcomeUnknown(err), "error: %v", err)
		})
	}
}

func TestRawWriteWhoseRenewedRedirectHopIsDroppedCarriesOutcomeUnknown(t *testing.T) {
	stubTokenRenewal(t, "fresh")
	var posts, fresh atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			posts.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			http.Redirect(w, r, "/result/", http.StatusSeeOther)
		case r.Header.Get("Authorization") != "Bearer fresh":
			staleTokenHandler(w)
		default:
			fresh.Add(1)
			testutil.DropAfterReading(w, r)
		}
	}))
	defer ts.Close()

	_, err := newBearerTestClient(ts.URL, "stale").SendRawRequest(http.MethodPost, "/api/notes/", strings.NewReader(`{}`), nil)

	assert.True(t, utils.IsOutcomeUnknown(err), "error: %v", err)
	assert.Equal(t, int32(1), posts.Load())
	assert.Equal(t, int32(1), fresh.Load())
}

func TestWriteRefusalDescribesWhetherTheWriteWasAnswered(t *testing.T) {
	t.Parallel()
	const throttle = `{"code":"api_rate_limited"}`
	const forbidden = `{"code":"refused","detail":"Try again in a moment."}`
	tests := []struct {
		name        string
		redirect    bool
		status      int
		body        string
		code        string
		wantMessage string
	}{
		{name: "direct_throttle", status: http.StatusTooManyRequests, body: throttle, code: "api_rate_limited", wantMessage: "too many requests—please try again later"},
		{name: "redirected_throttle", redirect: true, status: http.StatusTooManyRequests, body: throttle, code: "api_rate_limited", wantMessage: "the redirect target returned HTTP 429; the request was not resent: the server may already have acted on it"},
		{name: "redirected_forbidden", redirect: true, status: http.StatusForbidden, body: forbidden, code: "refused", wantMessage: "the redirect target returned HTTP 403; the request was not resent: the server may already have acted on it"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tt.redirect && r.Method == http.MethodPost {
					http.Redirect(w, r, "/result/", http.StatusSeeOther)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "5")
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer ts.Close()
			ac := &AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

			_, err := ac.SendPostRequest("/api/notes/", map[string]string{"content": "hello"})

			require.EqualError(t, err, tt.wantMessage)
			assert.Equal(t, tt.redirect, utils.IsOutcomeUnknown(err))
			assert.Equal(t, tt.code, utils.StructuredErrorCode(err))
			assert.Equal(t, tt.status, utils.HTTPStatusCode(err))
			assert.Equal(t, 5*time.Second, utils.RetryAfter(err))
			var refusal *apiError
			require.ErrorAs(t, err, &refusal)
			assert.Equal(t, tt.body, string(refusal.body))
		})
	}
}
