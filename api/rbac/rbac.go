package rbac

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/alpacax/alpacon-cli/api"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/utils"
)

const (
	rolesURL         = "/api/rbac/roles/"
	userRolesURL     = "/api/rbac/user-roles/"
	roleAuditLogsURL = "/api/rbac/role-audit-logs/"
	troubleshootURL  = "/api/rbac/troubleshoot/"

	usersURL = "/api/iam/users/"

	timeLayout = "2006-01-02 15:04"

	// Platform tiers: the server mirrors them onto the legacy is_staff/is_superuser flags,
	// creates the admin companion when superuser is granted, and refuses to leave a workspace
	// without a holder of either.
	RoleAdmin     = "admin"
	RoleSuperuser = "superuser"

	CodeRoleAssignmentDuplicate = "rbac_role_assignment_duplicate"
)

// ErrBlankName is re-exported so a caller can tell ResolveRole's blank-name refusal from an
// ordinary not-found.
var ErrBlankName = api.ErrBlankName

// ErrNotFound is re-exported for the same reason: ResolveRole's miss, told from a failed request.
var ErrNotFound = api.ErrNotFound

// Reach and its values are re-exported so a caller of GetRoleHistory need not import api.
type Reach = api.Reach

const (
	ReachOrg   = api.ReachOrg
	ReachBound = api.ReachBound
	ReachSelf  = api.ReachSelf
	ReachNone  = api.ReachNone
)

// GetRoleCatalog sends auto_assigned when set, asking the server which roles it counts as assigned
// on its own; false is not a list of what the caller may grant. Which roles count differs by
// Alpacon release and the response carries no such field, so only the server can tell.
func GetRoleCatalog(ac *client.AlpaconClient, autoAssigned *bool) ([]RoleResponse, error) {
	var params map[string]string
	if autoAssigned != nil {
		params = map[string]string{"auto_assigned": strconv.FormatBool(*autoAssigned)}
	}

	return api.FetchAllPages[RoleResponse](ac, rolesURL, params)
}

func ResolveRole(ac *client.AlpaconClient, nameOrID string) (*RoleResponse, error) {
	nameOrID = strings.TrimSpace(nameOrID)

	if utils.IsUUID(nameOrID) {
		pathID, err := api.RequireID(nameOrID, "role")
		if err != nil {
			return nil, err
		}
		responseBody, err := ac.SendGetRequest(api.IDURL(rolesURL, pathID, "", nil))
		if err != nil {
			return nil, err
		}

		var role RoleResponse
		if err = json.Unmarshal(responseBody, &role); err != nil {
			return nil, err
		}
		return &role, nil
	}

	return api.ResolveByName[RoleResponse](ac, api.ResolveByNameOptions{
		Endpoint:    rolesURL,
		FilterKey:   "name",
		Name:        nameOrID,
		BlankMsg:    "role name is required",
		NotFoundMsg: fmt.Sprintf("no role named %q is visible to you; the name is matched exactly and is case-sensitive", nameOrID),
	})
}

func GetRoleScopes(ac *client.AlpaconClient, roleID string) (*RoleScopesResponse, error) {
	pathID, err := api.RequireResponseID(roleID, "role")
	if err != nil {
		return nil, err
	}
	responseBody, err := ac.SendGetRequest(api.IDURL(rolesURL, pathID, "scopes", nil))
	if err != nil {
		return nil, err
	}

	var scopes RoleScopesResponse
	if err = json.Unmarshal(responseBody, &scopes); err != nil {
		return nil, err
	}

	return &scopes, nil
}

// GetUserBindings lists the user's bindings at every scope; the endpoint offers no scope filter.
// The list is narrowed to what the caller may see and answered 200, never 403, so an empty
// result reads exactly like "holds nothing"—no caller may take it as proof of absence.
func GetUserBindings(ac *client.AlpaconClient, userID string) ([]UserRoleResponse, error) {
	return api.FetchAllPages[UserRoleResponse](ac, userRolesURL, map[string]string{"user": userID})
}

func GetRoleHolders(ac *client.AlpaconClient, roleID string) ([]UserRoleResponse, error) {
	return api.FetchAllPages[UserRoleResponse](ac, userRolesURL, map[string]string{"role": roleID})
}

// GetRoleHistory returns changes to the user's roles and the reader's reach.
func GetRoleHistory(ac *client.AlpaconClient, userID string, limit int) ([]RoleAuditLogResponse, Reach, error) {
	return GetFilteredRoleHistory(ac, userID, "", limit)
}

// GetFilteredRoleHistory returns role changes and the reader's reach. Empty filters are omitted.
func GetFilteredRoleHistory(ac *client.AlpaconClient, userID, actorID string, limit int) ([]RoleAuditLogResponse, Reach, error) {
	params := make(map[string]string)
	if userID != "" {
		params["user"] = userID
	}
	if actorID != "" {
		params["changed_by"] = actorID
	}

	// The newest rows come first, tie-broken by id so a paged walk cannot repeat or skip one,
	// and any ordering parameter would be dropped.
	return api.FetchPagesUpToWithReach[RoleAuditLogResponse](ac, roleAuditLogsURL, params, limit)
}

// FindWorkspaceBinding returns the user's workspace-wide binding of roleID. The server refuses a
// second binding of the same role with both scope fields unset, so the first match is the only one.
func FindWorkspaceBinding(bindings []UserRoleResponse, roleID string) *UserRoleResponse {
	for i := range bindings {
		if bindings[i].Role.ID == roleID && bindings[i].IsWorkspaceWide() {
			return &bindings[i]
		}
	}

	return nil
}

// FindWorkspaceBindingByName matches by name, so a revoke can find the admin companion without
// resolving a second role.
func FindWorkspaceBindingByName(bindings []UserRoleResponse, roleName string) *UserRoleResponse {
	for i := range bindings {
		if bindings[i].Role.Name == roleName && bindings[i].IsWorkspaceWide() {
			return &bindings[i]
		}
	}

	return nil
}

func HoldsWorkspaceRole(bindings []UserRoleResponse, roleName string) bool {
	return FindWorkspaceBindingByName(bindings, roleName) != nil
}

func IsPlatformTier(roleName string) bool {
	return roleName == RoleAdmin || roleName == RoleSuperuser
}

func WorkspaceRoleNames(bindings []UserRoleResponse) []string {
	var names []string
	for _, binding := range bindings {
		if binding.IsWorkspaceWide() {
			names = append(names, binding.Role.Name)
		}
	}
	sort.Strings(names)

	return names
}

func RoleAttributesFrom(roles []RoleResponse) []RoleAttributes {
	var result []RoleAttributes
	for _, role := range roles {
		result = append(result, RoleAttributes{
			Name:        role.Name,
			Description: role.Description,
		})
	}

	return result
}

func BindingAttributesFrom(bindings []UserRoleResponse, zone *time.Location) []UserRoleAttributes {
	var result []UserRoleAttributes
	for _, binding := range bindings {
		result = append(result, UserRoleAttributes{
			Role:      binding.Role.Name,
			Scope:     binding.ScopeLabel(),
			GrantedAt: timestampIn(binding.AddedAt, zone),
		})
	}

	return result
}

// HolderAttributesFrom labels holders by username. A nil usernames map means names were never
// resolved, so the id—the value other commands accept—stands in; the display name is a fallback
// only when resolution ran and missed.
func HolderAttributesFrom(bindings []UserRoleResponse, usernames map[string]string, zone *time.Location) []RoleHolderAttributes {
	var result []RoleHolderAttributes
	for _, binding := range bindings {
		user := binding.User.ID
		if usernames != nil {
			if resolved := usernames[binding.User.ID]; resolved != "" {
				user = resolved
			} else if binding.User.Name != "" {
				user = binding.User.Name
			}
		}

		result = append(result, RoleHolderAttributes{
			User:      user,
			Scope:     binding.ScopeLabel(),
			GrantedAt: timestampIn(binding.AddedAt, zone),
		})
	}

	return result
}

// ScopeAttributesFrom lists wildcards first: they subsume the concrete rows below them.
func ScopeAttributesFrom(scopes *RoleScopesResponse) []RoleScopeAttributes {
	var result []RoleScopeAttributes
	for _, wildcard := range scopes.Wildcards {
		result = append(result, RoleScopeAttributes{Name: wildcard})
	}
	for _, resource := range scopes.Resources {
		result = append(result, RoleScopeAttributes{
			Name:    resource.Name,
			Actions: strings.Join(resource.Actions, ", "),
			ACL:     strings.Join(resource.ACL, ", "),
		})
	}

	return result
}

func AuditAttributesFrom(entries []RoleAuditLogResponse, zone *time.Location) []RoleAuditAttributes {
	var result []RoleAuditAttributes
	for _, entry := range entries {
		changedBy := ""
		if entry.ChangedBy != nil {
			changedBy = entry.ChangedBy.Label
		}

		erased := entry.Context.Erased
		result = append(result, RoleAuditAttributes{
			Action:        entry.Action,
			Role:          entry.RoleName,
			Scope:         tierLabel(entry.Scope),
			Target:        targetCell(entry.Context.ScopeContentType, entry.Context.ScopeObjectID, entry.TargetsHidden),
			TargetType:    entry.Context.ScopeContentType,
			TargetID:      entry.Context.ScopeObjectID,
			TargetsHidden: entry.TargetsHidden,
			ChangedBy:     changedBy,
			Reason:        entry.Reason,
			Erased:        erased,
			ReasonCell:    reasonCell(entry.Reason, entry.TargetsHidden, erased),
			At:            timestampIn(entry.AddedAt, zone),
		})
	}

	return result
}

// targetCell names a binding target as kind/id, the kind alone, or the kind and a hidden count;
// unlike ScopeLabel's "type:42/id", the audit row carries the kind's label, not its numeric id.
func targetCell(contentType, objectID *string, hidden int) string {
	kind := ""
	if contentType != nil {
		kind = *contentType
	}

	if hidden > 0 {
		count := fmt.Sprintf("(%d hidden)", hidden)
		if kind == "" {
			return count
		}
		return kind + " " + count
	}
	if objectID != nil && *objectID != "" {
		if kind == "" {
			return *objectID
		}
		return kind + "/" + *objectID
	}
	return kind
}

// reasonCell tells an empty reason the server blanked from one never given: a withheld target
// takes its reason with it, and an erased row's reason is gone.
func reasonCell(reason string, hidden int, erased bool) string {
	switch {
	case reason != "":
		return reason
	case hidden > 0:
		return "(withheld)"
	case erased:
		return "(erased)"
	default:
		return ""
	}
}

func GrantRole(ac *client.AlpaconClient, request BindingCreateRequest) error {
	_, err := ac.SendPostRequest(userRolesURL, request)

	return utils.MarkSubmission(err)
}

func RevokeRole(ac *client.AlpaconClient, bindingID, reason string) error {
	pathID, err := api.RequireResponseID(bindingID, "role binding")
	if err != nil {
		return err
	}
	url := api.IDURL(userRolesURL, pathID, "", nil)

	if reason == "" {
		_, err := ac.SendDeleteRequest(url)
		return utils.MarkSubmission(err)
	}

	_, err = ac.SendDeleteRequestWithBody(url, BindingRevokeRequest{Reason: reason})
	return utils.MarkSubmission(err)
}

func IsDuplicateBinding(err error) bool {
	if utils.IsOutcomeUnknown(err) { // the code answers a redirect hop, not the grant
		return false
	}
	code, _ := utils.ParseErrorResponse(err)
	return code == CodeRoleAssignmentDuplicate
}

// GetEffectivePermissions reads the IAM user endpoint, not /api/rbac/: an API token reaches it
// where the RBAC routes refuse one.
func GetEffectivePermissions(ac *client.AlpaconClient, userID string) (*EffectivePermissionsResponse, error) {
	pathID, err := api.RequireID(userID, "user")
	if err != nil {
		return nil, err
	}
	responseBody, err := ac.SendGetRequest(api.IDURL(usersURL, pathID, "effective-permissions", nil))
	if err != nil {
		return nil, err
	}

	var effective EffectivePermissionsResponse
	if err = json.Unmarshal(responseBody, &effective); err != nil {
		return nil, err
	}

	return &effective, nil
}

func GetPermissionPatterns(ac *client.AlpaconClient, userID string) (*PermissionPatternsResponse, error) {
	pathID, err := api.RequireID(userID, "user")
	if err != nil {
		return nil, err
	}
	responseBody, err := ac.SendGetRequest(api.IDURL(usersURL, pathID, "permissions", nil))
	if err != nil {
		return nil, err
	}

	var patterns PermissionPatternsResponse
	if err = json.Unmarshal(responseBody, &patterns); err != nil {
		return nil, err
	}

	return &patterns, nil
}

// CheckPermission asks a workspace-wide question only: a permission held through an object-scoped
// binding answers false here, because no object is named.
func CheckPermission(ac *client.AlpaconClient, userID, permission string) (bool, error) {
	pathID, err := api.RequireID(userID, "user")
	if err != nil {
		return false, err
	}
	params := map[string]string{"permission": permission}

	responseBody, err := ac.SendGetRequest(api.IDURL(usersURL, pathID, "permissions", params))
	if err != nil {
		return false, err
	}

	var check PermissionCheckResponse
	if err = json.Unmarshal(responseBody, &check); err != nil {
		return false, err
	}

	return check.Allowed, nil
}

func ExplainPermission(ac *client.AlpaconClient, userID, permission string) ([]byte, error) {
	return ac.SendPostRequest(troubleshootURL, TroubleshootRequest{UserID: userID, Permission: permission})
}

func EffectiveRoleAttributesFrom(roles []EffectiveRole) []EffectiveRoleAttributes {
	var result []EffectiveRoleAttributes
	for _, role := range roles {
		group := ""
		if role.Group != nil {
			group = role.Group.Name
		}

		result = append(result, EffectiveRoleAttributes{
			Role:   role.Role.Name,
			Source: role.Source,
			Group:  group,
			Scope:  tierLabel(role.Scope),
		})
	}

	return result
}

func PermissionPatternAttributesFrom(patterns *PermissionPatternsResponse) []PermissionPatternAttributes {
	var result []PermissionPatternAttributes
	for _, pattern := range patterns.Global {
		result = append(result, PermissionPatternAttributes{Permission: pattern, Scope: "workspace"})
	}
	for _, pattern := range patterns.ObjectScoped {
		result = append(result, PermissionPatternAttributes{Permission: pattern, Scope: "object-scoped"})
	}

	return result
}

// timestampIn blanks a missing timestamp: a zero time.Time formats as "0001-01-01 00:00",
// which reads like a real grant date.
func timestampIn(at time.Time, zone *time.Location) utils.Timestamp {
	if at.IsZero() {
		return utils.NewTimestamp(at, "")
	}
	return utils.NewTimestamp(at, at.In(zone).Format(timeLayout))
}

// tierLabel names a scope tier for the sources that carry no id pair and so cannot use
// ScopeLabel. Both words match what ScopeLabel prints for the same tier, so one tier never
// reads as two: "global" becomes "workspace", and "content_type" becomes the "type" that
// heads ScopeLabel's "type:42".
func tierLabel(scope string) string {
	switch scope {
	case "global":
		return "workspace"
	case "content_type":
		return "type"
	default:
		return scope
	}
}
