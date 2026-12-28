package auth

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alpacax/alpacon-cli/api"
	"github.com/alpacax/alpacon-cli/client"
	configpkg "github.com/alpacax/alpacon-cli/config"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoginAndSaveCredentialsTokenPreservesTargetMetadata(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != statusURL {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		if r.Header.Get("Authorization") != `token="token-value"` {
			t.Errorf("unexpected authorization header %q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer ts.Close()

	err := LoginAndSaveCredentials(&LoginRequest{
		WorkspaceURL:  ts.URL,
		WorkspaceName: "tenant",
		BaseDomain:    "private.example.com",
	}, "token-value", false)
	if err != nil {
		t.Fatalf("LoginAndSaveCredentials returned error: %v", err)
	}

	assertSavedTarget(t, ts.URL, "tenant", "private.example.com", "token-value")
}

func TestLoginAndSaveCredentialsPasswordPreservesTargetMetadata(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	const expiresAt = "2026-06-09T00:00:00Z"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != loginURL {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}

		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("failed to decode login request: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		wantKeys := map[string]bool{"workspace_url": true, "username": true, "password": true}
		if len(body) != len(wantKeys) {
			t.Errorf("request keys = %v, want only workspace_url, username, password", reflect.ValueOf(body).MapKeys())
		}
		for key := range body {
			if !wantKeys[key] {
				t.Errorf("unexpected request key %q", key)
			}
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(LoginResponse{
			Token:     "session-token",
			ExpiresAt: expiresAt,
		})
	}))
	defer ts.Close()

	err := LoginAndSaveCredentials(&LoginRequest{
		WorkspaceURL:  ts.URL,
		Username:      "admin",
		Password:      "password",
		WorkspaceName: "tenant",
		BaseDomain:    "private.example.com",
	}, "", false)
	if err != nil {
		t.Fatalf("LoginAndSaveCredentials returned error: %v", err)
	}

	cfg := assertSavedTarget(t, ts.URL, "tenant", "private.example.com", "session-token")
	if cfg.ExpiresAt != expiresAt {
		t.Errorf("ExpiresAt = %q, want %q", cfg.ExpiresAt, expiresAt)
	}
}

func assertSavedTarget(t *testing.T, wantURL, wantName, wantBaseDomain, wantToken string) configpkg.Config {
	t.Helper()

	cfg, err := configpkg.LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig returned error: %v", err)
	}
	if cfg.WorkspaceURL != wantURL {
		t.Errorf("WorkspaceURL = %q, want %q", cfg.WorkspaceURL, wantURL)
	}
	if cfg.WorkspaceName != wantName {
		t.Errorf("WorkspaceName = %q, want %q", cfg.WorkspaceName, wantName)
	}
	if cfg.BaseDomain != wantBaseDomain {
		t.Errorf("BaseDomain = %q, want %q", cfg.BaseDomain, wantBaseDomain)
	}
	if cfg.Token != wantToken {
		t.Errorf("Token = %q, want %q", cfg.Token, wantToken)
	}
	return cfg
}

func TestLoginAndSaveCredentialsKeepsTheLoginWhenNoTokenComesBack(t *testing.T) {
	for name, body := range map[string]string{"null token": `{"token":null}`, "empty token": `{"token":""}`, "no token": `{}`} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(body))
			}))
			defer ts.Close()
			require.NoError(t, configpkg.CreateConfig(ts.URL, "tenant", "working-token", "", "", "", "private.example.com", 0, false))

			err := LoginAndSaveCredentials(&LoginRequest{WorkspaceURL: ts.URL, Username: "admin", Password: "password"}, "", false)

			require.ErrorContains(t, err, "returned no token")
			saved, err := configpkg.LoadConfig()
			require.NoError(t, err)
			assert.Equal(t, "working-token", saved.Token)
		})
	}
}

// The workspace is reached over TLS; a redirect to plain http on the same
// hostname must carry neither the API token nor the password.
func TestLoginAndSaveCredentialsRefusesRedirectToHTTP(t *testing.T) {
	tests := []struct {
		name  string
		token string
		path  string
	}{
		{name: "token login", token: "token-value", path: statusURL},
		{name: "password login", path: loginURL},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())

			var (
				mu       sync.Mutex
				received []string
			)
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				mu.Lock()
				received = append(received, r.Header.Get("Authorization")+" "+string(body))
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{}`))
			}))
			defer target.Close()
			workspace := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target.URL+r.URL.Path, http.StatusTemporaryRedirect)
			}))
			defer workspace.Close()

			err := LoginAndSaveCredentials(&LoginRequest{
				WorkspaceURL: workspace.URL,
				Username:     "alice",
				Password:     "password-value",
			}, tt.token, true)

			mu.Lock()
			assert.Empty(t, received, "the http listener must not be contacted")
			mu.Unlock()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "refusing redirect from "+workspace.URL+" to "+target.URL)
			assert.Equal(t, http.StatusTemporaryRedirect, utils.HTTPStatusCode(err))
		})
	}
}

func TestGetAPITokenList_Pagination(t *testing.T) {
	t.Parallel()
	var requestCount atomic.Int32

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count := requestCount.Add(1)
		if count > 3 {
			t.Errorf("infinite loop detected: request #%d (page=%s)", count, r.URL.Query().Get("page"))
			return
		}

		page := r.URL.Query().Get("page")
		t.Logf("request #%d: page=%s", count, page)

		var results []APITokenResponse
		switch page {
		case "1", "":
			for i := range 100 {
				results = append(results, APITokenResponse{
					ID:     fmt.Sprintf("tid-%d", i),
					Name:   fmt.Sprintf("token-%d", i),
					Scopes: []string{"server:read", "command:create"},
				})
			}
		case "2":
			for i := range 50 {
				results = append(results, APITokenResponse{
					ID:   fmt.Sprintf("tid-p2-%d", i),
					Name: fmt.Sprintf("token-p2-%d", i),
				})
			}
		}

		var next int
		if page == "1" || page == "" {
			next = 2
		}
		resp := api.ListResponse[APITokenResponse]{
			Count:   150,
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

	tokens, err := GetAPITokenList(ac)
	if err != nil {
		t.Fatalf("GetAPITokenList error: %v", err)
	}

	totalRequests := int(requestCount.Load())
	if totalRequests != 2 {
		t.Errorf("expected 2 requests, got %d", totalRequests)
	}
	if len(tokens) != 150 {
		t.Errorf("expected 150 tokens, got %d", len(tokens))
	}
	if tokens[0].Scopes != "server:read, command:create" {
		t.Errorf("expected scopes %q, got %q", "server:read, command:create", tokens[0].Scopes)
	}
}

// TestGetAPITokenIDByName puts the decoy first, so a dropped or wrong-key filter answers with it.
func TestGetAPITokenIDByName(t *testing.T) {
	t.Parallel()
	tokens := []APITokenResponse{
		{ID: "id-first", Name: "first-token"},
		{ID: "token-uuid-abc", Name: "ci-token"},
	}

	tests := []struct {
		name      string
		tokenName string
		wantID    string
		wantErr   bool
		wantCall  bool
	}{
		{"found", "ci-token", "token-uuid-abc", false, true},
		{"padded name", "  ci-token  ", "token-uuid-abc", false, true},
		{"not found", "ghost-token", "", true, true},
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

				results := tokens
				if filter != "" {
					results = nil
					for _, tok := range tokens {
						if tok.Name == filter {
							results = append(results, tok)
						}
					}
				}

				resp := api.ListResponse[APITokenResponse]{Count: len(results), Results: results}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(resp)
			}))
			defer ts.Close()

			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
			id, err := GetAPITokenIDByName(ac, tt.tokenName)

			if tt.wantErr {
				require.Error(t, err)
				assert.Empty(t, id)
				if strings.TrimSpace(tt.tokenName) == "" {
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

func TestResolveTokenID(t *testing.T) {
	t.Parallel()
	const (
		validUUID = "550e8400-e29b-41d4-a716-446655440000"
		tokenName = "ci-token"
		tokenID   = "token-uuid-abc"
	)

	tests := []struct {
		name     string
		input    string
		count    int
		wantID   string
		wantHTTP bool
		wantErr  bool
	}{
		{"uuid fast-path — no HTTP request", validUUID, 0, validUUID, false, false},
		{"padded uuid fast-path — no HTTP request", "  " + validUUID + "  ", 0, validUUID, false, false},
		{"name found", tokenName, 1, tokenID, true, false},
		{"name not found", "ghost-token", 0, "", true, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var httpCalled bool
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				httpCalled = true
				var results []APITokenResponse
				if tt.count > 0 {
					results = append(results, APITokenResponse{ID: tt.wantID, Name: tt.input})
				}
				resp := api.ListResponse[APITokenResponse]{Count: tt.count, Results: results}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(resp)
			}))
			defer ts.Close()

			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
			id, err := ResolveTokenID(ac, tt.input)

			if tt.wantHTTP != httpCalled {
				t.Errorf("HTTP called = %v, want %v", httpCalled, tt.wantHTTP)
			}
			if tt.wantErr {
				if err == nil {
					t.Errorf("expected error, got nil")
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if id != tt.wantID {
					t.Errorf("expected id %q, got %q", tt.wantID, id)
				}
			}
		})
	}
}

func TestCreateAPIToken(t *testing.T) {
	t.Parallel()
	const wantKey = "secret-api-key-xyz"

	tests := []struct {
		name       string
		request    APITokenRequest
		wantScopes []string
	}{
		{
			name:       "no scopes — field omitted",
			request:    APITokenRequest{Name: "ci-token"},
			wantScopes: nil,
		},
		{
			name:       "with scopes",
			request:    APITokenRequest{Name: "ci-token", Scopes: []string{"server:read", "command:create"}},
			wantScopes: []string{"server:read", "command:create"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					t.Errorf("expected POST, got %s", r.Method)
				}
				var body map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("failed to decode body: %v", err)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				if tt.wantScopes == nil {
					if _, ok := body["scopes"]; ok {
						t.Errorf("expected scopes field to be omitted, but it was present")
					}
				} else {
					raw, ok := body["scopes"]
					if !ok {
						t.Errorf("expected scopes field in body, but missing")
					} else {
						var got []string
						if err := json.Unmarshal(raw, &got); err != nil {
							t.Errorf("failed to unmarshal scopes: %v", err)
							w.WriteHeader(http.StatusInternalServerError)
							return
						}
						if !reflect.DeepEqual(got, tt.wantScopes) {
							t.Errorf("expected scopes %v, got %v", tt.wantScopes, got)
						}
					}
				}
				resp := APITokenResponse{ID: "new-token-id", Name: "ci-token", Key: wantKey, UpdatedAt: time.Now()}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(resp)
			}))
			defer ts.Close()

			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
			key, err := CreateAPIToken(ac, tt.request)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if key != wantKey {
				t.Errorf("expected key %q, got %q", wantKey, key)
			}
		})
	}
}

func TestDeleteAPIToken(t *testing.T) {
	t.Parallel()
	var deleteCalled bool

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			t.Errorf("expected DELETE, got %s", r.Method)
		}
		deleteCalled = true
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	if err := DeleteAPIToken(ac, "token-id-to-delete"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !deleteCalled {
		t.Error("DELETE request was not sent")
	}
}

func TestDuplicateAPIToken(t *testing.T) {
	t.Parallel()
	const wantKey = "duplicated-token-key-xyz"

	tests := []struct {
		name     string
		copyName string
		wantBody bool
	}{
		{"with name", "my-token-copy", true},
		{"without name", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					t.Errorf("expected POST, got %s", r.Method)
				}
				if !strings.Contains(r.URL.Path, "/duplicate") {
					t.Errorf("expected path to contain /duplicate, got %s", r.URL.Path)
				}

				var body map[string]string
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("failed to decode request body: %v", err)
					http.Error(w, "invalid request body", http.StatusBadRequest)
					return
				}
				if tt.wantBody {
					if body["name"] != tt.copyName {
						t.Errorf("expected body name %q, got %q", tt.copyName, body["name"])
					}
				} else {
					if _, ok := body["name"]; ok {
						t.Errorf("expected no name field in body, but found %q", body["name"])
					}
				}

				resp := APITokenResponse{ID: "new-token-id", Name: "copy", Key: wantKey}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(resp)
			}))
			defer ts.Close()

			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
			key, err := DuplicateAPIToken(ac, "source-token-id", tt.copyName)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if key != wantKey {
				t.Errorf("expected key %q, got %q", wantKey, key)
			}
		})
	}
}

func TestGetTokenScopes(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("expected GET, got %s", r.Method)
		}
		if !strings.HasSuffix(r.URL.Path, "/scopes/") {
			t.Errorf("expected path ending /scopes/, got %s", r.URL.Path)
		}
		resp := TokenScopesResponse{
			Resources: []TokenScopeResource{
				{Name: "server", Actions: []string{"read", "create"}, ACL: []string{"server"}},
				{Name: "command", Actions: []string{"create", "delete"}, ACL: []string{}},
			},
			Wildcards: []string{"*"},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	scopes, err := GetTokenScopes(ac)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(scopes) != 3 {
		t.Fatalf("expected 3 scopes, got %d", len(scopes))
	}
	if scopes[0].Name != "*" {
		t.Errorf("expected wildcard name %q, got %q", "*", scopes[0].Name)
	}
	if scopes[0].Actions != "" {
		t.Errorf("expected empty wildcard actions, got %q", scopes[0].Actions)
	}
	if scopes[1].Name != "server" {
		t.Errorf("expected name %q, got %q", "server", scopes[1].Name)
	}
	if scopes[1].Actions != "read, create" {
		t.Errorf("expected actions %q, got %q", "read, create", scopes[1].Actions)
	}
	if scopes[1].ACL != "server" {
		t.Errorf("expected ACL %q, got %q", "server", scopes[1].ACL)
	}
	if scopes[2].ACL != "" {
		t.Errorf("expected empty ACL, got %q", scopes[2].ACL)
	}
}

func TestGetWhoamiApplicationPrincipal(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != whoamiURL {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"principal_type": "application",
			"auth": {"method": "service_token", "scopes": ["server:read", "command:create"]},
			"application": {"id": "app-1", "name": "ci-runner", "service_type": "ci_cd", "username": "svc-ci"}
		}`))
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL, Token: "alpst-x"}
	resp, err := GetWhoami(ac)
	if err != nil {
		t.Fatalf("GetWhoami returned error: %v", err)
	}
	if resp.PrincipalType != "application" {
		t.Errorf("principal_type = %q, want application", resp.PrincipalType)
	}
	if len(resp.Auth.Scopes) != 2 || resp.Auth.Scopes[0] != "server:read" {
		t.Errorf("auth.scopes = %v", resp.Auth.Scopes)
	}
	if resp.Application == nil {
		t.Fatal("application block is nil")
	}
	if resp.Application.Name != "ci-runner" || resp.Application.ServiceType != "ci_cd" || resp.Application.Username != "svc-ci" {
		t.Errorf("application = %+v", resp.Application)
	}
}

func TestGetWhoamiUserPrincipal(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"principal_type": "user",
			"auth": {"method": "jwt", "scopes": []},
			"user": {"id": "u-1", "username": "alice", "email": "alice@example.com", "role": "superuser"}
		}`))
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL, Token: "t"}
	resp, err := GetWhoami(ac)
	if err != nil {
		t.Fatalf("GetWhoami returned error: %v", err)
	}
	if resp.PrincipalType != "user" {
		t.Errorf("principal_type = %q, want user", resp.PrincipalType)
	}
	if resp.Application != nil {
		t.Errorf("application block should be nil for a user principal, got %+v", resp.Application)
	}
}

func TestGetWhoamiEmptyPrincipalTypeFailsClosed(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL, Token: "t"}
	if _, err := GetWhoami(ac); err == nil {
		t.Fatal("GetWhoami returned nil error for a response missing principal_type; want fail-closed error")
	}
}

func TestLoginAndSaveCredentialsPasswordKeepsCodeOfRefusedLogin(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	tests := []struct {
		name     string
		status   int
		body     string
		wantCode string
	}{
		{"verification outage keeps its code", http.StatusServiceUnavailable, `{"code":"auth_verification_unavailable"}`, utils.AuthVerificationUnavailable},
		{"non-JSON body leaves no code", http.StatusBadGateway, `<html>bad gateway</html>`, ""},
		{"empty body leaves no code", http.StatusServiceUnavailable, ``, ""},
		{"missing login endpoint keeps its status", http.StatusNotFound, `{"detail":"Not found."}`, ""},
		{"blocked agent keeps its code and hint", http.StatusForbidden, testutil.AgentBlockedBody, utils.AgentBlocked},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer ts.Close()

			err := LoginAndSaveCredentials(&LoginRequest{
				WorkspaceURL: ts.URL,
				Username:     "admin",
				Password:     "password",
			}, "", false)

			require.Error(t, err)
			code, _ := utils.ParseErrorResponse(err)
			assert.Equal(t, tt.wantCode, code)
			assert.Equal(t, tt.wantCode == utils.AgentBlocked, utils.RefusalHint(err) == testutil.AgentBlockedHint)
			assert.Equal(t, tt.status, utils.HTTPStatusCode(err))
			assert.Equal(t, fmt.Sprintf("response status: %d %s", tt.status, http.StatusText(tt.status)), err.Error())
		})
	}
}

func TestAPITokenCallsRefuseAPathTraversingIDBeforeAnyRequest(t *testing.T) {
	t.Parallel()
	const badID = "../../etc/test"
	tests := []struct {
		name string
		call func(ac *client.AlpaconClient) error
	}{
		{"DeleteAPIToken", func(ac *client.AlpaconClient) error { return DeleteAPIToken(ac, badID) }},
		{"DuplicateAPIToken", func(ac *client.AlpaconClient) error {
			_, err := DuplicateAPIToken(ac, badID, "copy")
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := testutil.NewNoRequestServer(t)
			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

			err := tt.call(ac)

			require.ErrorIs(t, err, utils.ErrInvalidID)
		})
	}
}

func TestGetAPITokenIDByName_ReturnsOnlyAOneSegmentID(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, id, want string }{
		{name: "padded_id", id: " id-1 ", want: "id-1"},
		{name: "parent_traversal", id: "../x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(api.ListResponse[APITokenResponse]{Count: 1, Results: []APITokenResponse{{ID: tc.id, Name: "my-token"}}})
			}))
			defer ts.Close()
			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

			id, err := GetAPITokenIDByName(ac, "my-token")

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

// A refused self-hosted logout keeps the refusal in its chain, so the hint and
// code still reach the error output.
func TestLogout_RefusalKeepsTheHint(t *testing.T) {
	t.Parallel()
	const hint = "This account or credential does not have permission for this action."
	ac := &client.AlpaconClient{
		BaseURL: testutil.StubBaseURL,
		Token:   "test-token",
		HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
			return http.StatusForbidden, `{"code": "permission_denied", "hint": "` + hint + `"}`
		}),
	}

	err := Logout(ac)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to send post request")
	assert.Equal(t, hint, utils.RefusalHint(err))
	code, _ := utils.ParseErrorResponse(err)
	assert.Equal(t, "permission_denied", code)
}
