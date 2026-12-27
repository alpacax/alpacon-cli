package iam

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alpacax/alpacon-cli/api"
	"github.com/alpacax/alpacon-cli/api/iam"
	"github.com/alpacax/alpacon-cli/api/rbac"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func workspaceBinding(id, roleName string) rbac.UserRoleResponse {
	return rbac.UserRoleResponse{ID: id, Role: rbac.RoleNested{ID: id + "-role", Name: roleName}}
}

func TestPlannedRevocations(t *testing.T) {
	t.Parallel()
	contentType := 42
	scopedAdmin := rbac.UserRoleResponse{ID: "scoped", Role: rbac.RoleNested{Name: rbac.RoleAdmin}, ContentType: &contentType}

	tests := []struct {
		name     string
		bindings []rbac.UserRoleResponse
		roleName string
		cascade  bool
		wantIDs  []string
	}{
		{
			name:     "a plain revoke deletes one binding",
			bindings: []rbac.UserRoleResponse{workspaceBinding("su", rbac.RoleSuperuser), workspaceBinding("adm", rbac.RoleAdmin)},
			roleName: rbac.RoleSuperuser,
			wantIDs:  []string{"su"},
		},
		{
			name:     "a cascade deletes superuser first, then the companion",
			bindings: []rbac.UserRoleResponse{workspaceBinding("su", rbac.RoleSuperuser), workspaceBinding("adm", rbac.RoleAdmin)},
			roleName: rbac.RoleSuperuser,
			cascade:  true,
			wantIDs:  []string{"su", "adm"},
		},
		{
			name:     "a cascade plans nothing when the named binding is absent",
			bindings: []rbac.UserRoleResponse{workspaceBinding("adm", rbac.RoleAdmin)},
			roleName: rbac.RoleSuperuser,
			cascade:  true,
			wantIDs:  nil,
		},
		{
			name:     "a cascade over a user holding neither plans nothing",
			bindings: nil,
			roleName: rbac.RoleSuperuser,
			cascade:  true,
			wantIDs:  nil,
		},
		{
			name:     "a role the user does not hold plans nothing",
			bindings: []rbac.UserRoleResponse{workspaceBinding("adm", rbac.RoleAdmin)},
			roleName: "operator",
			wantIDs:  nil,
		},
		{
			name:     "an object-scoped binding of the same role is never a target",
			bindings: []rbac.UserRoleResponse{scopedAdmin},
			roleName: rbac.RoleAdmin,
			wantIDs:  nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			targets := plannedRevocations(tt.bindings, tt.roleName, tt.cascade)

			ids := make([]string, 0, len(targets))
			for _, target := range targets {
				ids = append(ids, target.ID)
			}
			if tt.wantIDs == nil {
				assert.Empty(t, ids)
				return
			}
			assert.Equal(t, tt.wantIDs, ids)
		})
	}
}

func TestDescribeTargets(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "superuser", describeTargets([]rbac.UserRoleResponse{workspaceBinding("su", rbac.RoleSuperuser)}))
	assert.Equal(t, "superuser and admin", describeTargets([]rbac.UserRoleResponse{
		workspaceBinding("su", rbac.RoleSuperuser),
		workspaceBinding("adm", rbac.RoleAdmin),
	}))
}

func TestRoleCommandFor(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		privilege iam.PrivilegeEdit
		want      string
	}{
		{"setting is_staff grants admin", iam.PrivilegeEdit{Field: "is_staff", Enable: true}, "alpacon user role grant john admin"},
		{"clearing is_staff revokes admin", iam.PrivilegeEdit{Field: "is_staff", Enable: false}, "alpacon user role revoke john admin"},
		{"setting is_superuser grants superuser", iam.PrivilegeEdit{Field: "is_superuser", Enable: true}, "alpacon user role grant john superuser"},
		{"clearing is_superuser revokes superuser", iam.PrivilegeEdit{Field: "is_superuser", Enable: false}, "alpacon user role revoke john superuser"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, roleCommandFor("john", tt.privilege).Command)
		})
	}
}

func TestSplitCanIArgs(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		args           []string
		wantSubject    []string
		wantPermission string
	}{
		{"one argument asks about yourself", []string{"server:update"}, nil, "server:update"},
		{"two arguments name the subject", []string{"john", "server:update"}, []string{"john"}, "server:update"},
		{"a wildcard is a permission", []string{"john", "server:*"}, []string{"john"}, "server:*"},
		{"a bare wildcard is a permission", []string{"*"}, nil, "*"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			subject, permission, err := splitCanIArgs(tt.args)
			require.NoError(t, err)
			assert.Equal(t, tt.wantSubject, subject)
			assert.Equal(t, tt.wantPermission, permission)
		})
	}
}

func TestSplitCanIArgs_RejectsWhatIsNotAPermission(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		args    []string
		wantMsg string
	}{
		{"a transposed pair names the order", []string{"server:update", "john"}, "The user comes first: 'alpacon user permission can-i john server:update'."},
		{"one word without a colon", []string{"update"}, `"update" is not a permission.`},
		{"a second word without a colon", []string{"john", "update"}, `"update" is not a permission.`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, _, err := splitCanIArgs(tt.args)

			exitErr, ok := errors.AsType[*utils.ExitError](err)
			require.True(t, ok, "want an ExitError, got %v", err)
			assert.Equal(t, utils.ExitCodeUsageError, exitErr.Code)
			assert.Contains(t, exitErr.Error(), tt.wantMsg)
		})
	}
}

func TestUserSubcommandsAreRegistered(t *testing.T) {
	t.Parallel()
	userCmd := NewUserCmd(cmdtest.NoClient, utils.Stdio)
	for _, path := range [][]string{
		{"role", "ls"},
		{"role", "catalog"},
		{"role", "describe"},
		{"role", "grant"},
		{"role", "revoke"},
		{"role", "history"},
		{"permission", "ls"},
		{"permission", "can-i"},
	} {
		cmd, _, err := userCmd.Find(path)
		require.NoError(t, err)
		assert.Equal(t, path[len(path)-1], cmd.Name())
	}
}

// The walk cannot start at the root (cmd imports cmd/iam, not the reverse), so the group command's
// --role is asserted here as the one intended holder.
func TestRoleFlagKeepsOneMeaning(t *testing.T) {
	t.Parallel()
	groupCmd := NewGroupCmd(cmdtest.NoClient, utils.Stdio)
	userCmd := NewUserCmd(cmdtest.NoClient, utils.Stdio)
	var walk func(cmd *cobra.Command)
	walk = func(cmd *cobra.Command) {
		assert.Nil(t, cmd.Flags().Lookup("role"),
			"%q must take the RBAC role as a positional, never as a --role flag", cmd.CommandPath())
		for _, child := range cmd.Commands() {
			walk(child)
		}
	}
	walk(userCmd)

	memberAdd, _, err := groupCmd.Find([]string{"member", "add"})
	require.NoError(t, err)
	assert.NotNil(t, memberAdd.Flags().Lookup("role"), "group membership is where --role belongs")
}

func TestLooksLikePermission(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		arg  string
		want bool
	}{
		{"explicit resource and action", "server:update", true},
		{"wildcard action", "server:*", true},
		{"wildcard resource", "*:read", true},
		{"standalone wildcard", "*", true},
		{"plain name", "john", false},
		{"hyphenated name", "server-update", false},
		{"underscored name", "john_doe", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, looksLikePermission(tt.arg))
		})
	}
}

func TestReasonFlagTrimsOnce(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		flag string
		want string
	}{
		{"unset", "", ""},
		{"whitespace only", "   \t ", ""},
		{"padded", "  SEC-1421  ", "SEC-1421"},
		{"already clean", "on-call rotation Q3", "on-call rotation Q3"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := &cobra.Command{Use: "x"}
			cmd.Flags().String("reason", "", "")
			require.NoError(t, cmd.Flags().Set("reason", tt.flag))

			assert.Equal(t, tt.want, reasonFlag(cmd))
		})
	}
}

type statusOnlyError struct{ status int }

func (e statusOnlyError) Error() string       { return "forbidden" }
func (e statusOnlyError) HTTPStatusCode() int { return e.status }

// codedForbiddenError is a 403 carrying the code/gate/missing a real RBAC or token-scope refusal
// sends, so describeRBACError's routing is tested without an httptest server.
type codedForbiddenError struct {
	code    string
	gate    string
	missing []string
}

func (e codedForbiddenError) Error() string          { return "forbidden" }
func (e codedForbiddenError) HTTPStatusCode() int    { return http.StatusForbidden }
func (e codedForbiddenError) ErrorCode() string      { return e.code }
func (e codedForbiddenError) ErrorSource() string    { return "" }
func (e codedForbiddenError) ErrorGate() string      { return e.gate }
func (e codedForbiddenError) ErrorMissing() []string { return e.missing }

func TestDescribeRBACError_CodelessForbidden(t *testing.T) {
	t.Parallel()
	bearer := &client.AlpaconClient{}
	bearer.SetAccessToken("bearer-token")
	apiToken := &client.AlpaconClient{Token: "alpat-token"}

	tests := []struct {
		name        string
		ac          *client.AlpaconClient
		gate        rbacGate
		wantSaid    []string
		wantNotSaid []string
	}{
		{
			name: "a write with a bearer names only the superuser role",
			ac:   bearer, gate: gateRoleWrite,
			wantSaid:    []string{"superuser role"},
			wantNotSaid: []string{"alpacon login", "API token"},
		},
		{
			name: "a write with an api token names both, superuser first",
			ac:   apiToken, gate: gateRoleWrite,
			wantSaid: []string{"superuser role", "API token", "alpacon login"},
		},
		{
			name: "a role read with an api token leads with visibility, not the credential",
			ac:   apiToken, gate: gateRoleRead,
			wantSaid:    []string{"may not see", "API token", "alpacon login"},
			wantNotSaid: []string{"superuser role", "role_audit_log:read"},
		},
		{
			// A narrower reach comes back as a shorter list under a reach line and never 403s,
			// so the scope is the only cause this arm can name.
			name: "the audit log names the missing scope, not the auditor limit",
			ac:   apiToken, gate: gateAuditRead,
			wantSaid:    []string{"role_audit_log:read"},
			wantNotSaid: []string{"superuser role", "auditor"},
		},
		{
			name: "a role read with a bearer says visibility, not privilege",
			ac:   bearer, gate: gateRoleRead,
			wantSaid:    []string{"may not see"},
			wantNotSaid: []string{"superuser role", "alpacon login"},
		},
		{
			name: "the effective-permissions read names user:read, whatever the credential",
			ac:   apiToken, gate: gateUserRead,
			wantSaid:    []string{"user:read"},
			wantNotSaid: []string{"superuser role", "alpacon login"},
		},
		{
			name: "the permission introspection read does not name user:read",
			ac:   apiToken, gate: gatePermissionIntrospect,
			wantSaid:    []string{"wildcard", "superuser role", "without a USER argument"},
			wantNotSaid: []string{"user:read", "alpacon login"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := describeRBACError(tt.ac, tt.gate, statusOnlyError{status: http.StatusForbidden})
			require.Error(t, got)

			for _, want := range tt.wantSaid {
				assert.Contains(t, got.Error(), want)
			}
			for _, unwanted := range tt.wantNotSaid {
				assert.NotContains(t, got.Error(), unwanted)
			}
		})
	}
}

func TestDescribeRBACError_CodedRefusalIgnoresTheGate(t *testing.T) {
	t.Parallel()
	ac := &client.AlpaconClient{Token: "alpat-token"}
	coded := codedForbiddenError{code: codeSuperuserLastRemoval}

	for _, gate := range []rbacGate{gateRoleRead, gateRoleWrite, gateAuditRead, gateUserRead, gatePermissionIntrospect} {
		got := describeRBACError(ac, gate, coded)
		require.Error(t, got)
		assert.Contains(t, got.Error(), "last superuser")
	}
}

func TestWouldStrandThePlatformFlags(t *testing.T) {
	t.Parallel()
	adminRow := workspaceBinding("adm", rbac.RoleAdmin)
	superRow := workspaceBinding("su", rbac.RoleSuperuser)

	tests := []struct {
		name     string
		bindings []rbac.UserRoleResponse
		roleName string
		targets  []rbac.UserRoleResponse
		want     bool
	}{
		{
			name:     "admin while superuser stands is the half-state to refuse",
			bindings: []rbac.UserRoleResponse{adminRow, superRow},
			roleName: rbac.RoleAdmin,
			targets:  []rbac.UserRoleResponse{adminRow},
			want:     true,
		},
		{
			name:     "superuser held but no admin row leaves nothing to strand",
			bindings: []rbac.UserRoleResponse{superRow},
			roleName: rbac.RoleAdmin,
			targets:  nil,
			want:     false,
		},
		{
			name:     "admin alone is an ordinary revoke",
			bindings: []rbac.UserRoleResponse{adminRow},
			roleName: rbac.RoleAdmin,
			targets:  []rbac.UserRoleResponse{adminRow},
			want:     false,
		},
		{
			name:     "revoking superuser is never the stranding case",
			bindings: []rbac.UserRoleResponse{adminRow, superRow},
			roleName: rbac.RoleSuperuser,
			targets:  []rbac.UserRoleResponse{superRow},
			want:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, wouldStrandThePlatformFlags(tt.bindings, tt.roleName, tt.targets))
		})
	}
}

func TestResolveSubject(t *testing.T) {
	t.Parallel()
	const (
		callerID = "11111111-1111-1111-1111-111111111111"
		otherID  = "33333333-3333-3333-3333-333333333333"
	)

	tests := []struct {
		name      string
		args      []string
		wantPK    string
		wantID    string
		wantLabel string
	}{
		{"no argument addresses the caller by alias", nil, "-", callerID, "root"},
		{"a username resolves to its uuid", []string{"john"}, otherID, otherID, "john"},
		{"a canonical uuid passes through unchanged", []string{otherID}, otherID, otherID, otherID},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/api/iam/users/-/" {
					_ = json.NewEncoder(w).Encode(map[string]any{"id": callerID, "username": "root"})
					return
				}
				_ = json.NewEncoder(w).Encode(api.ListResponse[map[string]any]{
					Count:   1,
					Results: []map[string]any{{"id": otherID, "username": "john"}},
				})
			}))
			defer ts.Close()

			got, err := resolveSubject(&client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}, tt.args)
			require.NoError(t, err)
			assert.Equal(t, tt.wantPK, got.PK)
			assert.Equal(t, tt.wantID, got.ID)
			assert.Equal(t, tt.wantLabel, got.Label)
		})
	}
}

// hintedForbiddenError is codedForbiddenError carrying the server's hint.
type hintedForbiddenError struct {
	codedForbiddenError
	hint string
}

func (e hintedForbiddenError) ErrorHint() string { return e.hint }

// The server's hint is the guidance, so the refusal passes through unchanged
// for the error output to print the hint under it; without a hint the local
// sentence still answers.
func TestDescribeRBACError_DefersToTheServerHint(t *testing.T) {
	t.Parallel()
	ac := &client.AlpaconClient{}
	ac.SetAccessToken("bearer-token")
	coded := codedForbiddenError{code: codeRolePermissionRequired, gate: "role", missing: []string{"role"}}

	hinted := hintedForbiddenError{codedForbiddenError: coded, hint: "Your roles do not allow this action; it needs a role that covers it."}
	assert.Equal(t, error(hinted), describeRBACError(ac, gateRoleWrite, hinted))

	got := describeRBACError(ac, gateRoleWrite, coded)
	require.Error(t, got)
	assert.Contains(t, got.Error(), "requires the superuser role")
}

func TestDescribeRBACError_MapsPermissionDenied(t *testing.T) {
	t.Parallel()
	ac := &client.AlpaconClient{}
	ac.SetAccessToken("bearer-token")
	coded := codedForbiddenError{code: codePermissionDenied}

	got := describeRBACError(ac, gateRoleRead, coded)
	require.Error(t, got)
	assert.Contains(t, got.Error(), "not an account you may read")
}

func TestDescribeRBACError_MapsPermissionDeniedForWrite(t *testing.T) {
	t.Parallel()
	ac := &client.AlpaconClient{}
	ac.SetAccessToken("bearer-token")
	coded := codedForbiddenError{code: codePermissionDenied}

	got := describeRBACError(ac, gateRoleWrite, coded)
	require.Error(t, got)
	assert.NotContains(t, got.Error(), "not an account you may read")
	assert.Contains(t, got.Error(), "permission to make that change")
}

// A coded role-gate 403 and the code-less one must name the same fix, for every gate and both
// credential kinds.
func TestDescribeRBACError_CodedRoleGateMatchesCodelessWording(t *testing.T) {
	t.Parallel()
	bearer := &client.AlpaconClient{}
	bearer.SetAccessToken("bearer-token")
	apiToken := &client.AlpaconClient{Token: "alpat-token"}

	for _, code := range []string{codeRolePermissionRequired, codeRoleObjectPermissionRequired} {
		t.Run(code, func(t *testing.T) {
			coded := codedForbiddenError{code: code}
			codeless := statusOnlyError{status: http.StatusForbidden}

			for _, gate := range []rbacGate{gateRoleRead, gateRoleWrite, gateAuditRead, gateUserRead, gatePermissionIntrospect} {
				gotCoded := describeRBACError(apiToken, gate, coded)
				gotCodeless := describeRBACError(apiToken, gate, codeless)
				require.Error(t, gotCoded)
				require.Error(t, gotCodeless)
				assert.Equal(t, gotCodeless.Error(), gotCoded.Error())
			}

			// The role-write wording also branches on IsBearerAuth; cover a bearer too.
			gotCoded := describeRBACError(bearer, gateRoleWrite, coded)
			gotCodeless := describeRBACError(bearer, gateRoleWrite, codeless)
			assert.Equal(t, gotCodeless.Error(), gotCoded.Error())
		})
	}
}

func TestDescribeRBACError_TokenScopeMissingNamesTheScope(t *testing.T) {
	t.Parallel()
	ac := &client.AlpaconClient{Token: "alpat-token"}

	tests := []struct {
		name    string
		missing []string
		want    string
	}{
		{name: "single scope", missing: []string{"scope:server:create"}, want: "scope:server:create"},
		{
			name:    "list-form missing joins every scope",
			missing: []string{"scope:server:create", "scope:server:read"},
			want:    "scope:server:create, scope:server:read",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			coded := codedForbiddenError{code: utils.APITokenScopeMissing, gate: "token_scope", missing: tt.missing}
			got := describeRBACError(ac, gateRoleRead, coded)
			require.Error(t, got)
			assert.Contains(t, got.Error(), tt.want)
			assert.Contains(t, got.Error(), "widen the token's scopes")
		})
	}
}

func TestDescribeRBACError_TokenScopeMissingWithoutMissingFallsBackGenerically(t *testing.T) {
	t.Parallel()
	ac := &client.AlpaconClient{Token: "alpat-token"}
	coded := codedForbiddenError{code: utils.APITokenScopeMissing, gate: "token_scope"}

	got := describeRBACError(ac, gateRoleRead, coded)
	require.Error(t, got)
	assert.Contains(t, got.Error(), "missing a scope this command requires")
}

func TestDescribeRBACError_TokenScopeActionUnresolved(t *testing.T) {
	t.Parallel()
	ac := &client.AlpaconClient{Token: "alpat-token"}
	coded := codedForbiddenError{code: utils.APITokenScopeActionUnresolved, gate: "token_scope"}

	got := describeRBACError(ac, gateRoleRead, coded)
	require.Error(t, got)
	assert.Contains(t, got.Error(), "cannot be used for this command")
	assert.Contains(t, got.Error(), "explicit scope")
}

func TestDescribeRBACError_KeepsTheCauseInTheChain(t *testing.T) {
	t.Parallel()
	ac := &client.AlpaconClient{}
	ac.SetAccessToken("bearer-token")
	cause := statusOnlyError{status: http.StatusForbidden}

	got := describeRBACError(ac, gateRoleWrite, cause)
	require.Error(t, got)

	assert.NotContains(t, got.Error(), "forbidden", "the raw refusal must not pad the operator's line")
	assert.Equal(t, http.StatusForbidden, utils.HTTPStatusCode(got))

	coded := codedForbiddenError{code: codeSuperuserLastRemoval}
	code, _ := utils.ParseErrorResponse(describeRBACError(ac, gateRoleWrite, coded))
	assert.Equal(t, codeSuperuserLastRemoval, code)
}

func TestResolveSubjectCanonicalizesAUUID(t *testing.T) {
	t.Parallel()
	const canonical = "2222222a-2222-2222-2222-22222222222b"

	for _, typed := range []string{
		canonical,
		"2222222A-2222-2222-2222-22222222222B",
		"2222222a22222222222222222222222b",
	} {
		t.Run(typed, func(t *testing.T) {
			require.True(t, utils.IsUUID(typed), "the fast path only fires for what IsUUID accepts: %q", typed)

			got, err := resolveSubject(nil, []string{typed})
			require.NoError(t, err)
			assert.Equal(t, canonical, got.PK)
			assert.Equal(t, canonical, got.ID)
			assert.Equal(t, typed, got.Label, "the label echoes what the operator typed")
		})
	}
}

func TestResolveRoleForBinding_NamesTransposedArguments(t *testing.T) {
	t.Parallel()
	const roleID = "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47"
	tests := []struct {
		name     string
		userArg  string
		roleArg  string
		users    []map[string]any
		wantCode int
		wantMsg  string
	}{
		{"a role given first and no such user", "admin", "john", nil, utils.ExitCodeUsageError,
			"No role named \"john\", but \"admin\" is one. The user comes first: 'alpacon user role grant john admin'."},
		{"a user who shares the role's name", "admin", "john", []map[string]any{{"id": "550e8400-e29b-41d4-a716-446655440000", "username": "admin"}},
			utils.ExitCodeGeneralError, "Failed to resolve the role"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/rbac/roles/":
					var roles []map[string]any
					if r.URL.Query().Get("name") == "admin" {
						roles = []map[string]any{{"id": roleID, "name": "admin"}}
					}
					_ = json.NewEncoder(w).Encode(api.ListResponse[map[string]any]{Count: len(roles), Results: roles})
				case "/api/iam/users/":
					_ = json.NewEncoder(w).Encode(api.ListResponse[map[string]any]{Count: len(tt.users), Results: tt.users})
				default:
					t.Errorf("unexpected request %s", r.URL)
					w.WriteHeader(http.StatusInternalServerError)
				}
			}))
			defer ts.Close()

			_, err := resolveRoleForBinding(&client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}, "grant", tt.userArg, tt.roleArg)

			exitErr, ok := errors.AsType[*utils.ExitError](err)
			require.True(t, ok, "want an ExitError, got %v", err)
			assert.Equal(t, tt.wantCode, exitErr.Code)
			assert.Contains(t, exitErr.Error(), tt.wantMsg)
		})
	}
}

func TestResolveRoleForBinding_ReportsABlockTheSwapLookupMet(t *testing.T) {
	t.Parallel()
	for _, body := range []string{testutil.AgentBlockedBody, testutil.OtherForbiddenBodies["detail only"]} {
		ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
			if r.URL.Query().Get("name") == "admin" {
				return http.StatusForbidden, body
			}
			return http.StatusOK, `{"count":0,"results":[]}`
		})}

		_, err := resolveRoleForBinding(ac, "grant", "admin", "john")

		exitErr, ok := errors.AsType[*utils.ExitError](err)
		require.True(t, ok, "%v", err)
		var failure strings.Builder
		utils.FprintExitError(&failure, exitErr)
		assert.Equal(t, utils.ExitCodeGeneralError, exitErr.Code)
		assert.Equal(t, body == testutil.AgentBlockedBody, strings.Contains(failure.String(), testutil.AgentBlockedHint), failure.String())
	}
}

func TestDescribeRBACErrorReturnsAnUnknownOutcomeUnchanged(t *testing.T) {
	t.Parallel()
	marked := utils.MarkOutcomeUnknown(codedForbiddenError{code: codeRolePermissionRequired, gate: "role"})

	got := describeRBACError(&client.AlpaconClient{}, gateRoleWrite, marked)

	assert.Equal(t, marked, got)
}
