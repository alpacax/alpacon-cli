package metric

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFetchAllPagesRejectsBlankServerID(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"current":1,"count":1,"results":[{"server":{"id":"   ","name":"my-server"},"points":[]}],"window":{"start":"2026-12-19T00:00:00Z","end":"2026-12-20T00:00:00Z"}}`)
	}))
	defer ts.Close()
	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	history, err := FetchAllPages(t.Context(), ac, Query{Family: "cpu", Resolution: "hourly", Tags: []string{"env:prod"}, Start: "2026-12-19T00:00:00Z"}, nil)
	assert.Empty(t, history.Results)
	assert.ErrorContains(t, err, "invalid server")
}

func TestFetchAllPagesRejectsRepeatedServers(t *testing.T) {
	t.Parallel()
	const server = `{"server":{"id":"550e8400-e29b-41d4-a716-446655440000","name":"my-server"},"points":[]}`
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		page := r.URL.Query().Get("page")
		next := "null"
		if page == "1" {
			next = "2"
		}
		_, _ = fmt.Fprintf(w, `{"current":%s,"count":2,"next":%s,"results":[%s],"window":{"start":"2026-12-19T00:00:00Z","end":"2026-12-20T00:00:00Z"}}`, page, next, server)
	}))
	defer ts.Close()
	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	history, err := FetchAllPages(t.Context(), ac, Query{Family: "cpu", Resolution: "daily", Tags: []string{"env:prod"}, Start: "2026-12-19T00:00:00Z"}, nil)
	require.ErrorContains(t, err, "repeated server")
	require.Len(t, history.Results, 1)
	assert.JSONEq(t, server, string(history.Results[0]))
}
