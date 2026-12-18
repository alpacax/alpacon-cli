package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alpacax/alpacon-cli/api"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type groupListItem struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func TestResolveGroupIDs_UUID_PassThrough(t *testing.T) {
	t.Parallel()
	// UUIDs should pass through without any HTTP call.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected HTTP request: %s %s", r.Method, r.URL.Path)
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	input := []string{
		"550e8400-e29b-41d4-a716-446655440000",
		"6ba7b810-9dad-11d1-80b4-00c04fd430c8",
	}
	got, err := resolveGroupIDs(ac, input)
	require.NoError(t, err)
	assert.Equal(t, input, got)
}

func TestResolveGroupIDs_NameResolved(t *testing.T) {
	t.Parallel()
	const wantID = "aaaa-bbbb-cccc-dddd-eeeeeeeeeeee"

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := api.ListResponse[groupListItem]{
			Count:   1,
			Results: []groupListItem{{ID: wantID, Name: "dev"}},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	got, err := resolveGroupIDs(ac, []string{"dev"})
	require.NoError(t, err)
	assert.Equal(t, []string{wantID}, got)
}

func TestResolveGroupIDs_NameNotFound(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := api.ListResponse[groupListItem]{Count: 0, Results: []groupListItem{}}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	_, err := resolveGroupIDs(ac, []string{"nonexistent-group"})
	assert.Error(t, err)
}

func TestResolveGroupIDs_Empty(t *testing.T) {
	t.Parallel()
	// Empty input should return empty slice without any HTTP call.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected HTTP request: %s %s", r.Method, r.URL.Path)
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	got, err := resolveGroupIDs(ac, []string{})
	require.NoError(t, err)
	assert.Empty(t, got)
}
