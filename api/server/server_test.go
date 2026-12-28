package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alpacax/alpacon-cli/api"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetServerList_PaginationBug(t *testing.T) {
	t.Parallel()
	var requestCount atomic.Int32

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count := requestCount.Add(1)

		if count > 3 {
			t.Errorf("infinite loop detected: request #%d (page param: %s)", count, r.URL.Query().Get("page"))
			return
		}

		page := r.URL.Query().Get("page")
		t.Logf("request #%d: page=%s", count, page)

		var results []ServerDetails
		switch page {
		case "1", "":
			for i := range 100 {
				results = append(results, ServerDetails{
					ID:       fmt.Sprintf("id-%d", i),
					Name:     fmt.Sprintf("server-%d", i),
					RemoteIP: "10.0.0.1",
				})
			}
		case "2":
			for i := range 50 {
				results = append(results, ServerDetails{
					ID:       fmt.Sprintf("id-p2-%d", i),
					Name:     fmt.Sprintf("server-p2-%d", i),
					RemoteIP: "10.0.0.2",
				})
			}
		}

		var next int
		if page == "1" || page == "" {
			next = 2
		}
		resp := api.ListResponse[ServerDetails]{
			Count:   150,
			Current: 1,
			Next:    next,
			Results: results,
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{
		HTTPClient: ts.Client(),
		BaseURL:    ts.URL,
	}

	servers, err := GetServerList(ac)
	if err != nil {
		t.Fatalf("GetServerList error: %v", err)
	}

	totalRequests := int(requestCount.Load())
	t.Logf("total requests: %d", totalRequests)
	t.Logf("returned servers: %d", len(servers))

	if totalRequests != 2 {
		t.Errorf("expected 2 requests, got %d (pagination not working correctly)", totalRequests)
	}
	if len(servers) != 150 {
		t.Errorf("expected 150 servers, got %d", len(servers))
	}
}

func TestGetServerListKeepsTagFilterAcrossPages(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, []string{"team:ops"}, r.URL.Query()["tag"])
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("page") {
		case "1":
			_, _ = io.WriteString(w, `{"next":2,"results":[{"name":"web-1"}]}`)
		case "2":
			_, _ = io.WriteString(w, `{"results":[{"name":"web-2","tags":{"team":"ops"}}]}`)
		default:
			t.Errorf("unexpected page in %s", r.URL)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer ts.Close()
	rows, err := GetServerList(&client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}, "team:ops")
	require.NoError(t, err)
	require.Len(t, rows, 2)
	assert.Equal(t, "team=ops", rows[1].Tags.String())
}

// TestGetServerIDByName puts the decoy first, so a dropped or wrong-key filter answers with it.
func TestGetServerIDByName(t *testing.T) {
	t.Parallel()
	servers := []ServerDetails{
		{ID: "id-first", Name: "first-server"},
		{ID: "id-target", Name: "web-editor"},
	}

	tests := []struct {
		name       string
		serverName string
		wantID     string
		wantErr    bool
		wantCall   bool
	}{
		{"found", "web-editor", "id-target", false, true},
		{"padded name", "  web-editor  ", "id-target", false, true},
		{"not found", "ghost-server", "", true, true},
		{"whitespace only name", "   ", "", true, false},
		{"empty name", "", "", true, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var called atomic.Bool

			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called.Store(true)
				filter := strings.TrimSpace(r.URL.Query().Get("name"))

				results := servers
				if filter != "" {
					results = nil
					for _, s := range servers {
						if s.Name == filter {
							results = append(results, s)
						}
					}
				}

				w.Header().Set("Content-Type", "application/json")
				resp := api.ListResponse[ServerDetails]{Count: len(results), Results: results}
				_ = json.NewEncoder(w).Encode(resp)
			}))
			defer ts.Close()

			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
			id, err := GetServerIDByName(ac, tt.serverName)

			if tt.wantErr {
				require.Error(t, err)
				assert.Empty(t, id)
				if strings.TrimSpace(tt.serverName) == "" {
					require.ErrorIs(t, err, api.ErrBlankName)
				}
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.wantID, id)
			}
			assert.Equal(t, tt.wantCall, called.Load(), "whether the name reached the API")
		})
	}
}

func TestCreateRegistrationToken(t *testing.T) {
	t.Parallel()
	want := RegistrationTokenCreatedResponse{
		ID:   "token-uuid-abc",
		Name: "new-server",
		Key:  "alpacax_sometoken",
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(want)
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	got, err := CreateRegistrationToken(ac, RegistrationTokenRequest{Name: "new-server"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.ID != want.ID || got.Name != want.Name || got.Key != want.Key {
		t.Errorf("unexpected response: %+v", got)
	}
}

func TestListRegistrationTokens(t *testing.T) {
	t.Parallel()
	tokens := []RegistrationTokenDetails{
		{ID: "uuid-1", Name: "prod-token", Enabled: true},
		{ID: "uuid-2", Name: "dev-token", Enabled: true},
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("expected GET, got %s", r.Method)
		}
		resp := api.ListResponse[RegistrationTokenDetails]{Count: 2, Results: tokens}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	got, err := ListRegistrationTokens(ac)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 2 {
		t.Errorf("expected 2 tokens, got %d", len(got))
	}
	if got[0].Name != "prod-token" || got[1].Name != "dev-token" {
		t.Errorf("unexpected token names: %v", got)
	}
}

func TestCreateRegistrationToken_WithExpiresAt(t *testing.T) {
	t.Parallel()
	expiresAt := "2026-12-31T00:00:00Z"

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}
		var req RegistrationTokenRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("failed to decode request body: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if req.ExpiresAt == nil || *req.ExpiresAt != expiresAt {
			t.Errorf("expected expires_at %q, got %v", expiresAt, req.ExpiresAt)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(RegistrationTokenCreatedResponse{
			ID:        "tok-uuid",
			Name:      "x",
			Key:       "alpacax_key",
			ExpiresAt: &expiresAt,
		})
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	_, err := CreateRegistrationToken(ac, RegistrationTokenRequest{Name: "x", ExpiresAt: &expiresAt})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestCreateRegistrationToken_WithoutExpiresAt(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "expires_at") {
			t.Errorf("expected no expires_at in body, got: %s", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(RegistrationTokenCreatedResponse{ID: "tok-uuid", Name: "x", Key: "alpacax_key"})
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	_, err := CreateRegistrationToken(ac, RegistrationTokenRequest{Name: "x"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestDeleteRegistrationToken_ByName_Success(t *testing.T) {
	t.Parallel()
	const tokenID = "tok-uuid-abc"
	var deleteCalled bool

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "search=") {
			resp := api.ListResponse[RegistrationTokenDetails]{
				Count:   1,
				Results: []RegistrationTokenDetails{{ID: tokenID, Name: "target-token", Enabled: true}},
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(resp)
			return
		}
		if r.Method == http.MethodDelete {
			deleteCalled = true
			w.WriteHeader(http.StatusNoContent)
			return
		}
		t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	if err := DeleteRegistrationToken(ac, "target-token"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !deleteCalled {
		t.Error("DELETE request was not sent")
	}
}

func TestDeleteRegistrationToken_ByName_NotFound(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := api.ListResponse[RegistrationTokenDetails]{Count: 0, Results: []RegistrationTokenDetails{}}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	err := DeleteRegistrationToken(ac, "ghost")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !errors.Is(err, ErrRegistrationTokenNotFound) {
		t.Errorf("expected ErrRegistrationTokenNotFound, got %v", err)
	}
}

func TestGetRegistrationTokenAttributes_MapsGroupNames(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/api/iam/groups/") {
			type groupItem struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			}
			resp := api.ListResponse[groupItem]{
				Count: 2,
				Results: []groupItem{
					{ID: "uuid-g1", Name: "dev"},
					{ID: "uuid-g2", Name: "ops"},
				},
			}
			_ = json.NewEncoder(w).Encode(resp)
			return
		}
		resp := api.ListResponse[RegistrationTokenDetails]{
			Count: 1,
			Results: []RegistrationTokenDetails{
				{ID: "tok-1", Name: "my-token", AllowedGroups: []string{"uuid-g1", "uuid-g2"}, Enabled: true},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	attrs, err := GetRegistrationTokenAttributes(ac)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(attrs) != 1 {
		t.Fatalf("expected 1 attribute, got %d", len(attrs))
	}
	if attrs[0].AllowedGroups != "dev, ops" {
		t.Errorf("expected AllowedGroups %q, got %q", "dev, ops", attrs[0].AllowedGroups)
	}
}

func TestGetRegistrationTokenAttributes_FallsBackToUUID(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/api/iam/groups/") {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		resp := api.ListResponse[RegistrationTokenDetails]{
			Count: 1,
			Results: []RegistrationTokenDetails{
				{ID: "tok-1", Name: "my-token", AllowedGroups: []string{"uuid-g1"}, Enabled: true},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	attrs, err := GetRegistrationTokenAttributes(ac)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(attrs) != 1 {
		t.Fatalf("expected 1 attribute, got %d", len(attrs))
	}
	if attrs[0].AllowedGroups != "uuid-g1" {
		t.Errorf("expected AllowedGroups %q, got %q", "uuid-g1", attrs[0].AllowedGroups)
	}
}

func TestGetRegistrationTokenAttributes_ExpiresNever(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/api/iam/groups/") {
			resp := api.ListResponse[struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			}]{Count: 0}
			_ = json.NewEncoder(w).Encode(resp)
			return
		}
		resp := api.ListResponse[RegistrationTokenDetails]{
			Count: 1,
			Results: []RegistrationTokenDetails{
				{ID: "tok-1", Name: "no-expire-token", AllowedGroups: nil, ExpiresAt: nil, Enabled: true},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	attrs, err := GetRegistrationTokenAttributes(ac)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(attrs) != 1 {
		t.Fatalf("expected 1 attribute, got %d", len(attrs))
	}
	if attrs[0].ExpiresAt.String() != "never" {
		t.Errorf("expected ExpiresAt %q, got %q", "never", attrs[0].ExpiresAt)
	}
	body, err := json.Marshal(attrs[0].ExpiresAt)
	if err != nil || string(body) != "null" {
		t.Errorf("expected expires_at null in JSON, got %s (err %v)", body, err)
	}
}

func TestGetRegistrationTokenAttributes_EmptyList(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/api/iam/groups/") {
			resp := api.ListResponse[struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			}]{Count: 0}
			_ = json.NewEncoder(w).Encode(resp)
			return
		}
		resp := api.ListResponse[RegistrationTokenDetails]{Count: 0, Results: []RegistrationTokenDetails{}}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	attrs, err := GetRegistrationTokenAttributes(ac)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(attrs) != 0 {
		t.Errorf("expected empty slice, got %d items", len(attrs))
	}
}

func TestGetAnsibleRegistrationGuideJSON(t *testing.T) {
	t.Parallel()
	want := AnsibleGuideJSONResponse{
		RegistrationGuideMeta: RegistrationGuideMeta{
			MethodID:         "ansible",
			Platform:         "debian",
			PlatformLabel:    "Debian / Ubuntu",
			AlpaconURL:       "https://workspace.alpacon.io",
			ServerName:       "my-server",
			PackageProxy:     nil,
			AllowSudoWithMFA: false,
		},
		RegistrationToken: "alpacax_sometoken",
		CollectionInstall: "ansible-galaxy collection install alpacax.alpacon --upgrade",
		RunCommandQuick:   "ansible-playbook -i inventory.ini alpacax.alpacon.register \\\n  -e ...",
		InventorySnippet:  "[targets]\nYOUR_IP ansible_user=YOUR_USER",
		PlaybookSnippet:   "- hosts: targets\n  ...",
		RunCommandCustom:  "ansible-playbook -i inventory.ini playbook.yml \\\n  -e ...",
	}

	var gotPath string
	var gotMethod string
	var gotBody RegistrationMethodGuideRequest

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotMethod = r.Method
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("failed to decode request body: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(want)
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	got, err := GetAnsibleRegistrationGuideJSON(ac, "debian", "my-server", "tok-uuid")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if gotMethod != http.MethodPost {
		t.Errorf("expected POST, got %s", gotMethod)
	}
	if gotPath != "/api/servers/registration-methods/ansible/guide/" {
		t.Errorf("expected ansible guide path, got %s", gotPath)
	}
	if gotBody.Platform != "debian" || gotBody.ServerName != "my-server" || gotBody.RegistrationToken != "tok-uuid" {
		t.Errorf("unexpected request body: %+v", gotBody)
	}
	if got.MethodID != want.MethodID || got.CollectionInstall != want.CollectionInstall || got.RunCommandQuick != want.RunCommandQuick {
		t.Errorf("unexpected response: %+v", got)
	}
}

func TestDeleteServer(t *testing.T) {
	t.Parallel()
	const serverID = "delete-server-id"
	var deleteCalled bool

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "name=") {
			resp := api.ListResponse[ServerDetails]{
				Count:   1,
				Results: []ServerDetails{{ID: serverID, Name: "target-server"}},
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(resp)
			return
		}
		if r.Method == http.MethodDelete {
			deleteCalled = true
			w.WriteHeader(http.StatusNoContent)
			return
		}
		t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	if err := DeleteServer(ac, "target-server"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !deleteCalled {
		t.Error("DELETE request was not sent")
	}
}

func TestRequestServerAction(t *testing.T) {
	t.Parallel()
	const serverID = "action-server-id"

	// wire is the literal the server reads, so a drifting constant fails here.
	tests := []struct {
		name   string
		action string
		wire   string
		force  bool
	}{
		{"restart agent with force", ActionRestartAgent, "restart_agent", true},
		{"upgrade agent without force", ActionUpgradeAgent, "upgrade_agent", false},
		{"refresh without force", ActionUpdateInformation, "update_information", false},
		{"install pam without force", ActionInstallPAM, "install_pam", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var postCalled bool
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && strings.Contains(r.URL.RawQuery, "name=") {
					resp := api.ListResponse[ServerDetails]{
						Count:   1,
						Results: []ServerDetails{{ID: serverID, Name: "target-server"}},
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(resp)
					return
				}
				if r.Method == http.MethodPost {
					postCalled = true
					if r.URL.Path != serverURL+serverID+"/actions/" {
						t.Errorf("unexpected POST path: %s", r.URL.Path)
					}
					var req serverActionRequest
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Errorf("failed to decode request body: %v", err)
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					if req.Action != tt.wire {
						t.Errorf("expected action %q, got %q", tt.wire, req.Action)
					}
					if req.Force != tt.force {
						t.Errorf("expected force %v, got %v", tt.force, req.Force)
					}
					w.WriteHeader(http.StatusCreated)
					return
				}
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			}))
			defer ts.Close()

			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
			if err := RequestServerAction(ac, "target-server", tt.action, tt.force); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !postCalled {
				t.Error("POST request was not sent")
			}
		})
	}
}

func TestResolveServerNames(t *testing.T) {
	t.Parallel()
	servers := map[string]string{"web-01": "id-web", "db-01": "id-db"}

	tests := []struct {
		name          string
		names         []string
		wantIDs       []string
		wantErr       string
		wantBlank     bool
		wantRequested []string
	}{
		{name: "positions preserved", names: []string{"db-01", "web-01"}, wantIDs: []string{"id-db", "id-web"}, wantRequested: []string{"db-01", "web-01"}},
		{name: "duplicates resolved each time", names: []string{"web-01", "db-01", "web-01"}, wantIDs: []string{"id-web", "id-db", "id-web"}, wantRequested: []string{"web-01", "db-01", "web-01"}},
		{name: "padded name resolves", names: []string{"  web-01  "}, wantIDs: []string{"id-web"}, wantRequested: []string{"web-01"}},
		{name: "blank entry refused before any request", names: []string{"   "}, wantErr: `failed to resolve server "   ": server name is required`, wantBlank: true},
		{name: "missing name reported", names: []string{"web-01", "ghost"}, wantErr: `failed to resolve server "ghost": no server found with the given name`, wantRequested: []string{"web-01", "ghost"}},
		{name: "empty input", wantIDs: []string{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var requested []string
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				name := r.URL.Query().Get("name")
				mu.Lock()
				requested = append(requested, name)
				mu.Unlock()
				var results []ServerDetails
				if id, ok := servers[name]; ok {
					results = []ServerDetails{{ID: id, Name: name}}
				}
				writeServerResults(w, results)
			}))
			defer ts.Close()
			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

			ids, err := ResolveServerNames(ac, tt.names)

			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				assert.Equal(t, tt.wantBlank, errors.Is(err, api.ErrBlankName))
				assert.Nil(t, ids)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.wantIDs, ids)
			}
			assert.ElementsMatch(t, tt.wantRequested, requested)
		})
	}
}

func writeServerResults(w http.ResponseWriter, results []ServerDetails) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(api.ListResponse[ServerDetails]{Count: len(results), Results: results})
}

// Serial: the test holds one response back to invert completion order, and a shared core
// would blur that window.
func TestResolveServerNamesReportsEarliestFailureInInputOrder(t *testing.T) {
	laterAnswered := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("name") {
		case "missing-early":
			select {
			case <-laterAnswered:
				time.Sleep(100 * time.Millisecond)
			case <-time.After(2 * time.Second):
			}
			writeServerResults(w, nil)
		case "missing-late":
			writeServerResults(w, nil)
			close(laterAnswered)
		default:
			writeServerResults(w, []ServerDetails{{ID: "id-web", Name: "web-01"}})
		}
	}))
	defer ts.Close()
	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	_, err := ResolveServerNames(ac, []string{"web-01", "missing-early", "missing-late"})

	assert.EqualError(t, err, "failed to resolve server \"missing-early\": no server found with the given name")
}

// Serial: the slow lookups answer 200ms after the barrier, the time the failure has
// to be recorded before a freed slot could launch one more.
func TestResolveServerNamesStopsLaunchingLookupsAfterAFailure(t *testing.T) {
	var requested atomic.Int32
	allLaunched := make(chan struct{})
	// The failure must not answer before every slot has filled, or a slow runner
	// stops the launch loop early and the count says nothing about the code.
	awaitAllLaunched := func() {
		select {
		case <-allLaunched:
		case <-time.After(5 * time.Second): // a regression that launches fewer still finishes, and fails the count
		}
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Query().Get("name")
		launched := requested.Add(1)
		if name == "srv-first" { // looked up alone, before the rest launch
			writeServerResults(w, []ServerDetails{{ID: "id-" + name, Name: name}})
			return
		}
		if launched == 1+maxConcurrentServerLookups {
			close(allLaunched)
		}
		awaitAllLaunched()
		if name == "ghost" {
			writeServerResults(w, nil)
			return
		}
		time.Sleep(200 * time.Millisecond)
		writeServerResults(w, []ServerDetails{{ID: "id-" + name, Name: name}})
	}))
	defer ts.Close()
	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	names := []string{"srv-first", "ghost"}
	for i := range 19 {
		names = append(names, fmt.Sprintf("srv-%02d", i))
	}

	ids, err := ResolveServerNames(ac, names)

	require.EqualError(t, err, "failed to resolve server \"ghost\": no server found with the given name")
	assert.Nil(t, ids)
	assert.Equal(t, int32(1+maxConcurrentServerLookups), requested.Load())
}

// Serial: concurrency is measured by overlapping handler windows.
func TestResolveServerNamesBoundsConcurrentRequests(t *testing.T) {
	var inFlight, maxInFlight atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := inFlight.Add(1)
		for {
			m := maxInFlight.Load()
			if n <= m || maxInFlight.CompareAndSwap(m, n) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		inFlight.Add(-1)
		name := r.URL.Query().Get("name")
		writeServerResults(w, []ServerDetails{{ID: "id-" + name, Name: name}})
	}))
	defer ts.Close()
	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	names := make([]string, 20)
	wantIDs := make([]string, 20)
	for i := range names {
		names[i] = fmt.Sprintf("srv-%02d", i)
		wantIDs[i] = "id-" + names[i]
	}

	ids, err := ResolveServerNames(ac, names)

	require.NoError(t, err)
	assert.Equal(t, wantIDs, ids)
	assert.LessOrEqual(t, maxInFlight.Load(), int32(maxConcurrentServerLookups))
	assert.Greater(t, maxInFlight.Load(), int32(1))
}

func TestResolveServerNamesSendsOneRequestForABlockedAgent(t *testing.T) {
	t.Parallel()
	var requested atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requested.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(testutil.AgentBlockedBody))
	}))
	defer ts.Close()
	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	_, err := ResolveServerNames(ac, []string{"web-01", "web-02", "web-03"})

	assert.True(t, utils.IsAgentBlocked(err), "got %v", err)
	assert.Equal(t, int32(1), requested.Load())
}

func TestGetServerIDByName_ReturnsOnlyAOneSegmentID(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, id, want string }{
		{name: "padded_id", id: " id-1 ", want: "id-1"},
		{name: "parent_traversal", id: "../x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(api.ListResponse[ServerDetails]{Count: 1, Results: []ServerDetails{{ID: tc.id, Name: "my-server"}}})
			}))
			defer ts.Close()
			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

			id, err := GetServerIDByName(ac, "my-server")

			if tc.want == "" {
				require.ErrorIs(t, err, api.ErrUnusableID)
				assert.Empty(t, id)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, id)
		})
	}
}

func TestGetServerByName_ReturnsTheIDAndWhetherPathsFollowWindowsRules(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		id          string
		platform    string
		wantWindows bool
		wantErr     bool
	}{
		{name: "windows server", id: "id-1", platform: "windows", wantWindows: true},
		{name: "linux server", id: "id-1", platform: "debian"},
		{name: "no platform reported", id: "id-1"},
		{name: "padded id", id: " id-1 ", platform: "windows", wantWindows: true},
		{name: "parent traversal id", id: "../x", platform: "windows", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(api.ListResponse[ServerDetails]{Count: 1, Results: []ServerDetails{{ID: tt.id, Name: "my-server", Platform: tt.platform}}})
			}))
			defer ts.Close()
			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

			srv, err := GetServerByName(ac, "my-server")

			if tt.wantErr {
				require.ErrorIs(t, err, api.ErrUnusableID)
				assert.Empty(t, srv.ID)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "id-1", srv.ID)
			assert.Equal(t, tt.wantWindows, srv.Windows())
		})
	}
}

func TestDeleteRegistrationToken_DeletesOnlyAOneSegmentTokenID(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, id, wantDelete string }{
		{name: "padded_id", id: " tok-1 ", wantDelete: "/api/servers/registration-tokens/tok-1/"},
		{name: "parent_traversal", id: "../x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var deleted string
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					deleted = r.URL.Path
					w.WriteHeader(http.StatusNoContent)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(api.ListResponse[RegistrationTokenDetails]{Count: 1, Results: []RegistrationTokenDetails{{ID: tc.id, Name: "my-token"}}})
			}))
			defer ts.Close()
			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

			err := DeleteRegistrationToken(ac, "my-token")

			if tc.wantDelete == "" {
				require.ErrorIs(t, err, api.ErrUnusableID)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.wantDelete, deleted)
		})
	}
}

func TestGetServerNames_WalksEveryPage(t *testing.T) {
	t.Parallel()
	requests := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") == "1" {
			_, _ = w.Write([]byte(`{"count": 2, "next": 2, "results": [{"id": "a", "name": "web-01"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"count": 2, "next": null, "results": [{"id": "b", "name": "web-02"}]}`))
	}))
	defer ts.Close()

	names, err := GetServerNames(&client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL})

	require.NoError(t, err)
	assert.Equal(t, map[string]string{"a": "web-01", "b": "web-02"}, names)
	assert.Equal(t, 2, requests)
}

func TestGetServerListOutputsRowsWithoutOwner(t *testing.T) {
	oldFormat := utils.OutputFormat
	t.Cleanup(func() { utils.OutputFormat = oldFormat })
	tests := []struct {
		name        string
		ownerSuffix string
	}{
		{name: "owner omitted"},
		{name: "legacy owner ignored", ownerSuffix: `,"owner":{"name":"legacy-user"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"count":1,"results":[{"name":"my-server","remote_ip":"192.0.2.1","os_name":"Linux","os_version":"1","is_connected":true` + tt.ownerSuffix + `}]}`))
			}))
			defer ts.Close()
			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
			rows, err := GetServerList(ac)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			for _, format := range []string{utils.OutputFormatTable, utils.OutputFormatJSON} {
				t.Run(format, func(t *testing.T) {
					utils.OutputFormat = format
					output := testutil.CaptureStdout(t, func() { assert.NoError(t, utils.PrintTable(rows)) })
					assert.NotContains(t, strings.ToLower(output), "owner")
					assert.NotContains(t, output, "legacy-user")
					assert.Contains(t, output, "my-server")
					if format == utils.OutputFormatJSON {
						assert.JSONEq(t, `[{"id":"","name":"my-server","ip":"192.0.2.1","os":"Linux 1","platform":"","connected":true}]`, output)
					}
				})
			}
		})
	}
}

func TestServerListJSONCarriesIDAndPlatformFromListResponse(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"550e8400-e29b-41d4-a716-446655440000","name":"web-1","remote_ip":"10.0.0.5","os_name":"Ubuntu","os_version":"24.04","platform":"debian","is_connected":true}]}`))
	}))
	defer ts.Close()
	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	rows, err := GetServerList(ac)
	require.NoError(t, err)
	ios, out, _ := utils.TestIOStreams()
	require.NoError(t, ios.SetOutputFormat(utils.OutputFormatJSON))

	require.NoError(t, ios.PrintTable(rows))

	assert.JSONEq(t, `[{"id":"550e8400-e29b-41d4-a716-446655440000","name":"web-1","ip":"10.0.0.5","os":"Ubuntu 24.04","platform":"debian","connected":true}]`, out.String())
}

func TestServerListTableKeepsItsColumns(t *testing.T) {
	t.Parallel()
	rows := []ServerAttributes{{ID: "550e8400-e29b-41d4-a716-446655440000", Name: "web-1", IP: "10.0.0.5", OS: "Ubuntu 24.04", Platform: "debian", Connected: true}}
	ios, out, _ := utils.TestIOStreams()
	require.NoError(t, ios.SetOutputFormat(utils.OutputFormatTable))

	require.NoError(t, ios.PrintTable(rows))

	assert.Equal(t, "NAME    IP         OS             CONNECTED   TAGS\nweb-1   10.0.0.5   Ubuntu 24.04   true        -\n", out.String())
}

func TestServerTagSummary(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		tags ServerTags
		want string
	}{
		{"empty", ServerTags{}, "-"},
		{"empty value", ServerTags{"role": ""}, "role="},
		{"one value resembling two tags", ServerTags{"env": "prod, team=ops"}, `env="prod, team=ops"`},
		{"value resembling a count", ServerTags{"team": "ops +2"}, `team="ops +2"`},
		{"no room for quotes", ServerTags{"deployment-site": " ", "team": "ops"}, "deployment-site=…, team=ops"},
		{"two sorted", ServerTags{"team": "ops", "env": "prod"}, "env=prod, team=ops"},
		{"user tags first", ServerTags{
			"cloud:region": "us1", "cloud:zone": "a", "team": "ops", "env": "prod", "role": "db",
			"tier": "1", "rack": "42", "region": "us1", "zone": "a", "site": "west",
		}, "env=prod, rack=42 +8"},
		{"long value", ServerTags{"env": strings.Repeat("界", 255)}, "env=" + strings.Repeat("界", 35) + "…"},
		{"long key", ServerTags{strings.Repeat("a", 63): "v", "team": "ops", "zone": "a"}, strings.Repeat("a", 14) + "…=v, team=ops +1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, tt.tags.String())
		})
	}
}

func TestServerUpdateOmitsOnlyUnchangedTags(t *testing.T) {
	t.Parallel()
	original := []byte(`{"name":"old","tags":{"team":"ops","env":"prod"}}`)
	for _, tt := range []struct {
		name, edited, want string
	}{
		{"renamed", `{"name":"new","tags":{"env":"prod","team":"ops"}}`, `{"name":"new"}`},
		{"changed", `{"name":"new","tags":{"env":"stage"}}`, `{"name":"new","tags":{"env":"stage"}}`},
		{"cleared", `{"tags":{}}`, `{"tags":{}}`},
		{"omitted", `{"name":"new"}`, `{"name":"new"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var edited any
			require.NoError(t, json.Unmarshal([]byte(tt.edited), &edited))
			require.NoError(t, omitUnchangedTags(original, edited))
			got, err := json.Marshal(edited)
			require.NoError(t, err)
			assert.JSONEq(t, tt.want, string(got))
		})
	}
}

func TestGetRegistrationTokenAttributes_JSONNormalizesExpiry(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/api/iam/groups/") {
			_, _ = w.Write([]byte(`{"count":0,"results":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"count":2,"results":[
			{"id":"tok-1","name":"offset","expires_at":"2026-11-07T18:30:45+09:00","enabled":true},
			{"id":"tok-2","name":"blank","expires_at":"","enabled":true}
		]}`))
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	attrs, err := GetRegistrationTokenAttributes(ac)
	require.NoError(t, err)
	body, err := json.Marshal(attrs)

	require.NoError(t, err)
	assert.JSONEq(t, `[
		{"name":"offset","allowed_groups":"","expires_at":"2026-11-07T09:30:45Z","enabled":true},
		{"name":"blank","allowed_groups":"","expires_at":null,"enabled":true}
	]`, string(body))
	assert.Equal(t, "2026-11-07T18:30:45+09:00", attrs[0].ExpiresAt.String())
	assert.Empty(t, attrs[1].ExpiresAt.String(), "an empty expires_at keeps the blank cell it had before")
}
