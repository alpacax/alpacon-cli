package iam

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alpacax/alpacon-cli/api"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	stubGroupName = "admins"
	stubGroupID   = "group-uuid-111"
	stubUserName  = "alice"
	stubUserID    = "user-uuid-222"
)

func TestGetUserList_Pagination(t *testing.T) {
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

		var results []UserResponse
		switch page {
		case "1", "":
			for i := range 100 {
				results = append(results, UserResponse{
					ID:       fmt.Sprintf("uid-%d", i),
					Username: fmt.Sprintf("user-%d", i),
				})
			}
		case "2":
			for i := range 50 {
				results = append(results, UserResponse{
					ID:       fmt.Sprintf("uid-p2-%d", i),
					Username: fmt.Sprintf("user-p2-%d", i),
				})
			}
		}

		var next int
		if page == "1" || page == "" {
			next = 2
		}
		resp := api.ListResponse[UserResponse]{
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

	users, err := GetUserList(ac)
	if err != nil {
		t.Fatalf("GetUserList error: %v", err)
	}

	totalRequests := int(requestCount.Load())
	if totalRequests != 2 {
		t.Errorf("expected 2 requests, got %d", totalRequests)
	}
	if len(users) != 150 {
		t.Errorf("expected 150 users, got %d", len(users))
	}
}

func TestGetGroupList_Pagination(t *testing.T) {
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

		var results []GroupResponse
		switch page {
		case "1", "":
			for i := range 100 {
				results = append(results, GroupResponse{
					ID:   fmt.Sprintf("gid-%d", i),
					Name: fmt.Sprintf("group-%d", i),
				})
			}
		case "2":
			for i := range 50 {
				results = append(results, GroupResponse{
					ID:   fmt.Sprintf("gid-p2-%d", i),
					Name: fmt.Sprintf("group-p2-%d", i),
				})
			}
		}

		var next int
		if page == "1" || page == "" {
			next = 2
		}
		resp := api.ListResponse[GroupResponse]{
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

	groups, err := GetGroupList(ac)
	if err != nil {
		t.Fatalf("GetGroupList error: %v", err)
	}

	totalRequests := int(requestCount.Load())
	if totalRequests != 2 {
		t.Errorf("expected 2 requests, got %d", totalRequests)
	}
	if len(groups) != 150 {
		t.Errorf("expected 150 groups, got %d", len(groups))
	}
}

// TestGetUserIDByName puts the decoy first, so a dropped filter or the wrong key answers with it.
func TestGetUserIDByName(t *testing.T) {
	t.Parallel()
	users := []UserResponse{
		{ID: "id-first", Username: "first-user"},
		{ID: "user-uuid-abc", Username: stubUserName},
	}

	tests := []struct {
		name     string
		username string
		wantID   string
		wantErr  bool
		wantCall bool
	}{
		{"found", stubUserName, "user-uuid-abc", false, true},
		{"padded name", "  " + stubUserName + "  ", "user-uuid-abc", false, true},
		{"unknown name", "nobody", "", true, true},
		{"whitespace only name", "   ", "", true, false},
		{"empty name", "", "", true, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var called atomic.Bool

			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called.Store(true)
				filter := strings.TrimSpace(r.URL.Query().Get("username"))

				results := users
				if filter != "" {
					results = nil
					for _, u := range users {
						if u.Username == filter {
							results = append(results, u)
						}
					}
				}

				resp := api.ListResponse[UserResponse]{Count: len(results), Results: results}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(resp)
			}))
			defer ts.Close()

			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
			id, err := GetUserIDByName(ac, tt.username)

			if tt.wantErr {
				require.Error(t, err)
				assert.Empty(t, id)
				if strings.TrimSpace(tt.username) == "" {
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

// TestGetGroupIDByName puts the decoy first, so a dropped filter or the wrong key answers with it.
func TestGetGroupIDByName(t *testing.T) {
	t.Parallel()
	groups := []GroupResponse{
		{ID: "id-first", Name: "first-group"},
		{ID: "group-uuid-xyz", Name: stubGroupName},
	}

	tests := []struct {
		name      string
		groupName string
		wantID    string
		wantErr   bool
		wantCall  bool
	}{
		{"found", stubGroupName, "group-uuid-xyz", false, true},
		{"padded name", "  " + stubGroupName + "  ", "group-uuid-xyz", false, true},
		{"unknown name", "ghost-group", "", true, true},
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

				results := groups
				if filter != "" {
					results = nil
					for _, g := range groups {
						if g.Name == filter {
							results = append(results, g)
						}
					}
				}

				resp := api.ListResponse[GroupResponse]{Count: len(results), Results: results}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(resp)
			}))
			defer ts.Close()

			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
			id, err := GetGroupIDByName(ac, tt.groupName)

			if tt.wantErr {
				require.Error(t, err)
				assert.Empty(t, id)
				if strings.TrimSpace(tt.groupName) == "" {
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

func TestCreateUser_SetsIsActive(t *testing.T) {
	t.Parallel()
	var gotIsActive bool

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}
		var req UserCreateRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("failed to decode request body: %v", err)
		}
		gotIsActive = req.IsActive
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(createdUserResponse))
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	// Pass IsActive=false intentionally; CreateUser must override it to true.
	_, err := CreateUser(ac, UserCreateRequest{Username: "newuser", IsActive: false})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !gotIsActive {
		t.Error("expected IsActive=true to be sent in request body, got false")
	}
}

// The server ignores a password on create, generates one, and returns it once.
const createdUserResponse = `{"id":"user-uuid-333","username":"newuser","is_active":true,"is_ldap_user":false,"password":"Gen3rated-Pw!x"}`

func TestCreateUser_OmitsPassword(t *testing.T) {
	t.Parallel()
	var sent map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
			t.Errorf("failed to decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(createdUserResponse))
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	_, err := CreateUser(ac, UserCreateRequest{Username: "newuser"})
	require.NoError(t, err)
	assert.Equal(t, "newuser", sent["username"])
	assert.NotContains(t, sent, "password")
}

func TestCreateUser_RejectsPrivilegeRequestsBeforePosting(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		request UserCreateRequest
	}{
		{"staff", UserCreateRequest{Username: "alice", IsStaff: true}},
		{"superuser", UserCreateRequest{Username: "alice", IsSuperuser: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusInternalServerError)
			}))
			t.Cleanup(ts.Close)
			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
			_, err := CreateUser(ac, tt.request)
			require.EqualError(t, err, "create administrator and superuser accounts in the Alpacon web console")
		})
	}
}

func TestCreateUser_ReturnsGeneratedPassword(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		response string
		want     string
	}{
		{"server returns the generated password", createdUserResponse, "Gen3rated-Pw!x"},
		{"server returns no password", `{"id":"user-uuid-333","username":"newuser","is_active":true,"is_ldap_user":false}`, ""},
		{"server returns an empty body", "", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(tt.response))
			}))
			defer ts.Close()

			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
			created, err := CreateUser(ac, UserCreateRequest{Username: "newuser"})
			require.NoError(t, err)
			assert.Equal(t, tt.want, created.Password)
		})
	}
}

func TestGetUserList_StatusMapping(t *testing.T) {
	t.Parallel()
	users := []UserResponse{
		{ID: "1", Username: "superadmin", IsSuperuser: true},
		{ID: "2", Username: "staffuser", IsStaff: true},
		{ID: "3", Username: "activeuser", IsActive: true},
		{ID: "4", Username: "inactive"},
		{ID: "5", Username: "ldapuser", IsLDAPUser: true},
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := api.ListResponse[UserResponse]{Count: len(users), Results: users}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	list, err := GetUserList(ac)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(list) != 5 {
		t.Fatalf("expected 5 users, got %d", len(list))
	}

	expected := []struct{ status, ldap string }{
		{"superuser", "local"},
		{"staff", "local"},
		{"active", "local"},
		{"inactive", "local"},
		{"inactive", "ldap"}, // IsLDAPUser does not affect Status
	}
	for i, u := range list {
		if u.Status != expected[i].status {
			t.Errorf("user[%d] status: expected %q, got %q", i, expected[i].status, u.Status)
		}
		if u.LDAPStatus != expected[i].ldap {
			t.Errorf("user[%d] ldap_status: expected %q, got %q", i, expected[i].ldap, u.LDAPStatus)
		}
	}
}

func TestInviteUser(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		statusCode int
		response   string
		wantErr    bool
	}{
		{
			name:       "success",
			statusCode: http.StatusOK,
			response:   `{"detail": ["User invitation sent."]}`,
			wantErr:    false,
		},
		{
			name:       "user already exists",
			statusCode: http.StatusBadRequest,
			response:   `{"detail": "user already exists in workspace"}`,
			wantErr:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, inviteUserURL, r.URL.Path)
				var req UserInviteRequest
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
				assert.Equal(t, "test@example.com", req.Email)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.statusCode)
				_, _ = w.Write([]byte(tt.response))
			}))
			defer ts.Close()

			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
			err := InviteUser(ac, UserInviteRequest{Email: "test@example.com"})

			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// newIAMStubServer answers the group and user lookups every membership test makes,
// and hands every other request to membershipHandler.
func newIAMStubServer(t *testing.T, membershipHandler http.HandlerFunc) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == groupURL:
			assert.Equal(t, stubGroupName, r.URL.Query().Get("name"))
			resp := api.ListResponse[GroupResponse]{Count: 1, Results: []GroupResponse{{ID: stubGroupID, Name: stubGroupName}}}
			_ = json.NewEncoder(w).Encode(resp)
		case r.Method == http.MethodGet && r.URL.Path == userURL:
			assert.Equal(t, stubUserName, r.URL.Query().Get("username"))
			resp := api.ListResponse[UserResponse]{Count: 1, Results: []UserResponse{{ID: stubUserID, Username: stubUserName}}}
			_ = json.NewEncoder(w).Encode(resp)
		default:
			membershipHandler(w, r)
		}
	}))
}

func TestAddMember(t *testing.T) {
	t.Parallel()
	var membershipPostCalled atomic.Bool

	ts := newIAMStubServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == membershipURL:
			membershipPostCalled.Store(true)
			var req MemberAddRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			assert.Equal(t, stubGroupID, req.Group)
			assert.Equal(t, stubUserID, req.User)
			w.WriteHeader(http.StatusCreated)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	err := AddMember(ac, MemberAddRequest{Group: stubGroupName, User: stubUserName, Role: "member"})
	assert.True(t, membershipPostCalled.Load(), "membership POST was not called")
	require.NoError(t, err)
}

func TestDeleteMember(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		response   string
		wantErr    string
		wantDelete int32
	}{
		{"existing membership", `{"count":1,"current":1,"next":null,"previous":null,"last":1,"results":[{"id":"membership-1"}]}`, "", 1},
		{"no membership", `{"count":0,"next":null,"previous":null,"results":[]}`, "no membership found for the given user and group", 0},
		{"null list", `null`, "no membership found for the given user and group", 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var deleteCount atomic.Int32
			ts := newIAMStubServer(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == membershipURL:
					assert.Equal(t, stubGroupID, r.URL.Query().Get("group"))
					assert.Equal(t, stubUserID, r.URL.Query().Get("user"))
					_, _ = w.Write([]byte(tt.response))
				case r.Method == http.MethodDelete:
					deleteCount.Add(1)
					assert.Equal(t, membershipURL+"membership-1/", r.URL.Path)
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusInternalServerError)
				}
			})
			defer ts.Close()

			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
			err := DeleteMember(ac, MemberDeleteRequest{Group: stubGroupName, User: stubUserName})
			// The delete count is asserted first so a run that both returns the wrong
			// error and issues a spurious DELETE reports both, not just the error.
			assert.Equal(t, tt.wantDelete, deleteCount.Load())
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestIAMCallsRefuseAPathTraversingIDBeforeAnyRequest(t *testing.T) {
	t.Parallel()
	const badID = "../../etc/test"
	tests := []struct {
		name string
		call func(ac *client.AlpaconClient) error
	}{
		{"GetUserDetail", func(ac *client.AlpaconClient) error {
			_, err := GetUserDetail(ac, badID)
			return err
		}},
		{"GetGroupDetail", func(ac *client.AlpaconClient) error {
			_, err := GetGroupDetail(ac, badID)
			return err
		}},
		{"PatchUser", func(ac *client.AlpaconClient) error {
			_, err := PatchUser(ac, badID, map[string]any{"name": "alice"})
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

func TestGetUserIDByName_ReturnsOnlyAOneSegmentID(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, id, want string }{
		{name: "padded_id", id: " id-1 ", want: "id-1"},
		{name: "parent_traversal", id: "../x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(api.ListResponse[UserResponse]{Count: 1, Results: []UserResponse{{ID: tc.id, Username: "alice"}}})
			}))
			defer ts.Close()
			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

			id, err := GetUserIDByName(ac, "alice")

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

func TestGetGroupIDByName_ReturnsOnlyAOneSegmentID(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, id, want string }{
		{name: "padded_id", id: " id-1 ", want: "id-1"},
		{name: "parent_traversal", id: "../x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(api.ListResponse[GroupResponse]{Count: 1, Results: []GroupResponse{{ID: tc.id, Name: "my-group"}}})
			}))
			defer ts.Close()
			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

			id, err := GetGroupIDByName(ac, "my-group")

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

func TestDeleteMember_DeletesOnlyAOneSegmentMembershipID(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, id, wantDelete string }{
		{name: "padded_id", id: " membership-1 ", wantDelete: "/api/iam/memberships/membership-1/"},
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
				switch r.URL.Path {
				case groupURL:
					_ = json.NewEncoder(w).Encode(api.ListResponse[GroupResponse]{Count: 1, Results: []GroupResponse{{ID: "group-1", Name: "my-group"}}})
				case userURL:
					_ = json.NewEncoder(w).Encode(api.ListResponse[UserResponse]{Count: 1, Results: []UserResponse{{ID: "user-1", Username: "alice"}}})
				default:
					_ = json.NewEncoder(w).Encode(api.ListResponse[MemberDetailResponse]{Count: 1, Results: []MemberDetailResponse{{ID: tc.id}}})
				}
			}))
			defer ts.Close()
			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

			err := DeleteMember(ac, MemberDeleteRequest{User: "alice", Group: "my-group"})

			if tc.wantDelete == "" {
				require.ErrorIs(t, err, api.ErrUnusableID)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.wantDelete, deleted)
		})
	}
}
