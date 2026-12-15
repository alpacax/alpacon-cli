package client

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alpacax/alpacon-cli/pkg/httpclient"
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
	postWithin := func(ac *AlpaconClient) error {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		_, err := ac.SendPostRequestWithContext(ctx, "/api/notes/", map[string]string{"content": "hello"})
		return err
	}
	getWithin := func(ac *AlpaconClient) error {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		_, err := ac.SendGetRequestWithContext(ctx, "/api/notes/")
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
	stateChangingGet := func(ac *AlpaconClient) error {
		_, err := ac.SendGetRequestWithContext(ChangesState(context.Background()), "/api/webftp/uploads/550e8400-e29b-41d4-a716-446655440000/upload/")
		return err
	}
	tests := []struct {
		name        string
		handler     http.HandlerFunc
		send        func(*AlpaconClient) error
		wantUnknown bool
	}{
		{name: "post_timing_out_after_sending", handler: stallAfterReading, send: postWithin, wantUnknown: true},
		{name: "patch_whose_connection_drops_before_the_response", handler: dropAfterReading, send: patch, wantUnknown: true},
		{name: "raw_post_whose_connection_drops_before_the_response", handler: dropAfterReading, send: rawPost, wantUnknown: true},
		{name: "post_whose_2xx_body_is_cut_off", handler: cutBodyAfterReading(http.StatusCreated), send: post, wantUnknown: true},
		{name: "get_marked_as_changing_state_whose_connection_drops", handler: dropAfterReading, send: stateChangingGet, wantUnknown: true},
		{name: "post_whose_4xx_body_is_cut_off", handler: cutBodyAfterReading(http.StatusBadRequest), send: post},
		{name: "post_answered_with_a_gateway_timeout", handler: gatewayTimeoutAfterReading, send: post},
		{name: "get_timing_out_after_sending", handler: stallAfterReading, send: getWithin},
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

func TestPostRedirectedToAnUnreachableAddressCarriesOutcomeUnknown(t *testing.T) {
	t.Parallel()
	target := "http://" + closedListenerAddr(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		http.Redirect(w, r, target, http.StatusSeeOther)
	}))
	defer ts.Close()
	ac := &AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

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

func TestStateChangingGetReplayedByTheTransportOntoAnUnreachableAddressCarriesOutcomeUnknown(t *testing.T) {
	t.Parallel()
	var ts *httptest.Server
	ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/status/" {
			return
		}
		_ = ts.Listener.Close() // the transport's replay of this GET can only fail to dial
		dropAfterReading(w, r)
	}))
	defer ts.Close()
	ac := &AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	_, err := ac.SendGetRequest("/api/status/")
	require.NoError(t, err)

	_, err = ac.SendGetRequestWithContext(ChangesState(context.Background()), "/api/webftp/uploads/550e8400-e29b-41d4-a716-446655440000/upload/")

	require.Error(t, err)
	var dialErr *net.OpError
	require.ErrorAs(t, err, &dialErr)
	assert.Equal(t, "dial", dialErr.Op)
	assert.True(t, utils.IsOutcomeUnknown(err), "error: %v", err)
}

func TestPostRefusedBeforeSendingDoesNotCarryOutcomeUnknown(t *testing.T) {
	t.Parallel()
	ac := &AlpaconClient{HTTPClient: &http.Client{}, BaseURL: "http://" + closedListenerAddr(t)}

	_, err := ac.SendPostRequest("/api/notes/", map[string]string{"content": "hello"})

	require.Error(t, err)
	assert.False(t, utils.IsOutcomeUnknown(err), "error: %v", err)
}

func stallAfterReading(w http.ResponseWriter, r *http.Request) {
	_, _ = io.ReadAll(r.Body)
	<-r.Context().Done()
}

func dropAfterReading(w http.ResponseWriter, r *http.Request) {
	_, _ = io.ReadAll(r.Body)
	conn, _, err := w.(http.Hijacker).Hijack()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_ = conn.Close()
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

func gatewayTimeoutAfterReading(w http.ResponseWriter, r *http.Request) {
	_, _ = io.ReadAll(r.Body)
	w.WriteHeader(http.StatusGatewayTimeout)
}

func closedListenerAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	return addr
}

func TestWriteRedirectedToAStaleTokenRefusalIsNotReplayedAfterRenewal(t *testing.T) {
	tests := []struct {
		name        string
		send        func(*AlpaconClient) error
		wantUnknown bool
	}{
		{
			name: "post",
			send: func(ac *AlpaconClient) error {
				_, err := ac.SendPostRequest("/api/notes/", map[string]string{"content": "hello"})
				return err
			},
			wantUnknown: true,
		},
		{
			name: "raw_post",
			send: func(ac *AlpaconClient) error {
				_, err := ac.SendRawRequest(http.MethodPost, "/api/notes/", strings.NewReader(`{"content":"hello"}`), nil)
				return err
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			renewals := stubTokenRenewal(t, "fresh")
			var posts int
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					posts++
					_, _ = io.ReadAll(r.Body)
					http.Redirect(w, r, "/api/notes/550e8400-e29b-41d4-a716-446655440000/", http.StatusSeeOther)
					return
				}
				staleTokenHandler(w)
			}))
			defer ts.Close()
			ac := newBearerTestClient(ts.URL, "stale")

			err := tt.send(ac)

			assert.Equal(t, 1, posts)
			assert.Equal(t, 0, *renewals)
			assert.Equal(t, tt.wantUnknown, utils.IsOutcomeUnknown(err), "error: %v", err)
		})
	}
}
