package cmd

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/alpacax/alpacon-cli/api/auth"
	"github.com/alpacax/alpacon-cli/api/iam"
	wsapi "github.com/alpacax/alpacon-cli/api/worksession"
	wscmd "github.com/alpacax/alpacon-cli/cmd/worksession"
	"github.com/alpacax/alpacon-cli/config"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newWhoamiCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	return &cobra.Command{
		Use:   "whoami",
		Short: "Display current authenticated identity",
		Long: `Display the current authenticated identity, workspace, system user info,
and permissions. Useful for verifying context before running infrastructure
commands, especially for AI agents and operators managing multiple workspaces.`,
		Example: `  alpacon whoami
  alpacon whoami --output json`,
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			cfg, err := config.LoadConfig()
			if err != nil {
				return utils.NewExitError("Not logged in. Run 'alpacon login' to authenticate.")
			}

			worksessionRequired := isWorksessionRequired(cfg)
			output := whoamiOutput{
				WorkspaceName:                cfg.WorkspaceName,
				WorkspaceURL:                 cfg.WorkspaceURL,
				AuthMethod:                   config.GetAuthMethod(cfg),
				AuthClassification:           getAuthClassification(cfg),
				ExpiresAt:                    getExpiresAt(cfg),
				WorksessionRequired:          worksessionRequired,
				WorksessionRequiredForAccess: worksessionRequired,
			}

			ac, err := newClient()
			if err != nil {
				ios.Warning("Could not create authenticated API client: %s", err)
				ios.Warning("Showing local config only. Server fields are unavailable.")
				warnIfExpiringSoon(ios, cfg)
				return printWhoami(ios, output)
			}

			// Only a service token can be an application principal. It has no user profile,
			// so identity comes from whoami and the user-only IAM endpoint is skipped.
			if config.IsServiceToken(cfg.Token) {
				who, whoErr := auth.GetWhoami(ac)
				switch {
				case utils.IsAgentBlocked(whoErr):
					return utils.NewExitError("Could not fetch application identity: %s.", whoErr)
				case whoErr != nil:
					ios.Warning("Could not fetch application identity: %s", whoErr)
				case who.PrincipalType == auth.PrincipalTypeApplication:
					output = applyApplicationPrincipal(output, who)
				default:
					ios.Warning("Unexpected principal type %q for service token.", who.PrincipalType)
				}
				warnIfExpiringSoon(ios, cfg)
				return printWhoami(ios, output)
			}

			user, err := iam.GetCurrentUser(ac)
			if utils.IsAgentBlocked(err) {
				return utils.NewExitError("Could not fetch user info: %s.", err)
			}
			if err != nil {
				ios.Warning("Could not fetch user info: %s", err)
				warnIfExpiringSoon(ios, cfg)
				return printWhoami(ios, output)
			}

			output.Username = user.Username
			output.Email = user.Email
			output.Phone = user.Phone
			output.UID = user.UID
			output.Shell = user.Shell
			output.HomeDirectory = user.HomeDirectory
			output.Role = getRole(user.IsStaff, user.IsSuperuser)

			groups, err := iam.GetUserMemberships(ac, user.ID)
			if utils.IsAgentBlocked(err) {
				return utils.NewExitError("Could not fetch group memberships: %s.", err)
			}
			if err != nil {
				ios.Warning("Could not fetch group memberships: %s", err)
			} else {
				output.Groups = groups
			}

			if output.WorksessionRequired {
				_, ws, wsErr := wscmd.RunCurrent(ac)
				if utils.IsAgentBlocked(wsErr) {
					return utils.NewExitError("Could not fetch active work-session: %s.", wsErr)
				}
				if wsErr != nil {
					ios.Warning("Could not fetch active work-session: %s", wsErr)
				} else if ws != nil {
					// normalized() mirrors this into ActiveWorksessionCanonical.
					output.ActiveWorksession = summarizeWorkSession(ws)
				}
			}

			warnIfExpiringSoon(ios, cfg)
			return printWhoami(ios, output)
		}),
	}
}

// summarizeWorkSession is what whoami reports of the work session in use.
func summarizeWorkSession(ws *wsapi.WorkSession) *activeWorkSessionSummary {
	expiresAt := ""
	if !ws.ExpiresAt.IsZero() {
		expiresAt = ws.ExpiresAt.UTC().Format(time.RFC3339)
	}
	return &activeWorkSessionSummary{
		ID:             ws.ID,
		Status:         ws.Status,
		Scopes:         ws.Scopes,
		Servers:        wsapi.ServerNames(ws),
		Clusters:       wsapi.ClusterNames(ws),
		ExpiresAt:      expiresAt,
		ServersHidden:  ws.ServersHidden,
		ClustersHidden: ws.ClustersHidden,
	}
}

type activeWorkSessionSummary struct {
	ID        string   `json:"id"`
	Status    string   `json:"status"`
	Scopes    []string `json:"scopes"`
	Servers   []string `json:"servers"`
	Clusters  []string `json:"clusters,omitempty"`
	ExpiresAt string   `json:"expires_at,omitempty"`
	// ServersHidden and ClustersHidden count the targets Servers and Clusters leave out
	// because the caller does not reach them.
	ServersHidden  *int `json:"servers_hidden,omitempty"`
	ClustersHidden *int `json:"clusters_hidden,omitempty"`
}

type whoamiOutput struct {
	Username           string                `json:"username,omitempty"`
	Email              string                `json:"email,omitempty"`
	Phone              string                `json:"phone,omitempty"`
	WorkspaceName      string                `json:"workspace_name"`
	WorkspaceURL       string                `json:"workspace_url"`
	AuthMethod         string                `json:"auth_method"`
	AuthClassification string                `json:"auth_classification"`
	ExpiresAt          string                `json:"expires_at,omitempty"`
	UID                int                   `json:"uid,omitempty"`
	Shell              string                `json:"shell,omitempty"`
	HomeDirectory      string                `json:"home_directory,omitempty"`
	Role               string                `json:"role,omitempty"`
	Groups             []iam.GroupMembership `json:"groups,omitempty"`
	// Application-principal fields (service tokens). Empty for user principals.
	PrincipalType       string   `json:"principal_type,omitempty"`
	ApplicationName     string   `json:"application_name,omitempty"`
	ServiceType         string   `json:"service_type,omitempty"`
	ServiceAccount      string   `json:"service_account,omitempty"`
	Scopes              []string `json:"scopes,omitempty"`
	WorksessionRequired bool     `json:"work_session_required"`
	// WorksessionRequiredForAccess and ActiveWorksessionCanonical are the
	// machine-readable names. The legacy keys remain for compatibility.
	WorksessionRequiredForAccess bool                      `json:"worksession_required_for_access"`
	ActiveWorksession            *activeWorkSessionSummary `json:"active_work_session"`
	ActiveWorksessionCanonical   *activeWorkSessionSummary `json:"active_worksession"`
}

func (o whoamiOutput) MarshalJSON() ([]byte, error) {
	type wire whoamiOutput
	normalized := o.normalized()
	return json.Marshal(wire(normalized))
}

func (o whoamiOutput) normalized() whoamiOutput {
	if o.AuthClassification == "" {
		o.AuthClassification = authClassificationFromMethod(o.AuthMethod)
	}

	required := o.WorksessionRequired || o.WorksessionRequiredForAccess
	o.WorksessionRequired = required
	o.WorksessionRequiredForAccess = required

	active := o.ActiveWorksession
	if active == nil {
		active = o.ActiveWorksessionCanonical
	}
	o.ActiveWorksession = active
	o.ActiveWorksessionCanonical = active
	return o
}

func getExpiresAt(cfg config.Config) string {
	if cfg.Token != "" && cfg.ExpiresAt != "" {
		return cfg.ExpiresAt
	}
	return ""
}

func applyApplicationPrincipal(out whoamiOutput, who *auth.WhoamiResponse) whoamiOutput {
	out.PrincipalType = auth.PrincipalTypeApplication
	if who.Application != nil {
		out.ApplicationName = who.Application.Name
		out.ServiceType = who.Application.ServiceType
		out.ServiceAccount = who.Application.Username
	}
	out.Scopes = who.Auth.Scopes
	return out
}

func getRole(isStaff, isSuperuser bool) string {
	if isSuperuser {
		return "superuser"
	}
	if isStaff {
		return "staff"
	}
	return "user"
}

// getAuthClassification returns the machine-readable auth classification for cfg. The
// buckets live only in config.GetAuthMethod and are not re-derived here.
func getAuthClassification(cfg config.Config) string {
	return authClassificationFromMethod(config.GetAuthMethod(cfg))
}

func authClassificationFromMethod(method string) string {
	switch method {
	case "Browser login":
		return "browser_login"
	case "Service token":
		return "service_token"
	case "Token":
		return "token"
	default:
		return "unknown"
	}
}

func isTokenAuth(cfg config.Config) bool {
	return cfg.Token != "" && cfg.AccessToken == ""
}

// isWorksessionRequired describes command and REST transfer creation, not reads
// or the approval state of the selected session. The server decides admission.
func isWorksessionRequired(cfg config.Config) bool {
	method := config.GetAuthMethod(cfg)
	return method == "Browser login" || method == "Token"
}

func warnIfExpiringSoon(ios *utils.IOStreams, cfg config.Config) {
	if !isTokenAuth(cfg) {
		return
	}

	expiresAt := getExpiresAt(cfg)
	if expiresAt == "" {
		return
	}

	expireTime, err := time.Parse(time.RFC3339, expiresAt)
	if err != nil {
		return
	}

	remaining := time.Until(expireTime)
	if remaining < 0 {
		ios.Warning("Token has expired. Run 'alpacon login' to re-authenticate.")
	} else if remaining < time.Hour {
		ios.Warning("Token expires in %s. Consider re-authenticating soon.", formatDuration(remaining))
	}
}

func formatDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	return fmt.Sprintf("%dm", int(d.Minutes()))
}

func formatExpiresHuman(expiresAt string) string {
	if expiresAt == "" {
		return ""
	}

	expireTime, err := time.Parse(time.RFC3339, expiresAt)
	if err != nil {
		return expiresAt
	}

	remaining := time.Until(expireTime)
	local := expireTime.Local().Format("2006-01-02 15:04 MST")

	if remaining < 0 {
		return fmt.Sprintf("%s (expired)", local)
	}

	days := int(remaining.Hours() / 24)
	hours := int(remaining.Hours()) % 24

	if days > 0 {
		return fmt.Sprintf("%s (%dd %dh remaining)", local, days, hours)
	}
	if hours > 0 {
		return fmt.Sprintf("%s (%dh %dm remaining)", local, hours, int(remaining.Minutes())%60)
	}
	return fmt.Sprintf("%s (%dm remaining)", local, int(remaining.Minutes()))
}

func formatGroups(groups []iam.GroupMembership) string {
	if len(groups) == 0 {
		return ""
	}

	parts := make([]string, len(groups))
	for i, g := range groups {
		parts[i] = fmt.Sprintf("%s (%s)", g.Name, g.Role)
	}
	return strings.Join(parts, ", ")
}

func formatWSRequired(required bool, active *activeWorkSessionSummary) string {
	if !required {
		return "no"
	}
	if active == nil {
		return "yes—run 'alpacon work-session list' to see available sessions"
	}
	return fmt.Sprintf("yes—active session %s (%s)", active.ID, active.Status)
}

func printWhoami(ios *utils.IOStreams, output whoamiOutput) error {
	if ios.IsJSON() {
		// MarshalJSON normalizes, so no need to pre-normalize here.
		body, err := json.Marshal(output)
		if err != nil {
			return utils.NewExitError("Failed to marshal whoami: %s", err)
		}
		return ios.PrintJSON(body)
	}

	output = output.normalized()
	lines := []struct {
		label string
		value string
	}{
		{"User", output.Username},
		{"Application", output.ApplicationName},
		{"Service type", output.ServiceType},
		{"Service account", output.ServiceAccount},
		{"Scopes", strings.Join(output.Scopes, ", ")},
		{"Email", output.Email},
		{"Phone", output.Phone},
		{"Workspace", fmt.Sprintf("%s (%s)", output.WorkspaceName, output.WorkspaceURL)},
		{"Auth", output.AuthMethod},
		{"Auth class", output.AuthClassification},
		{"Expires", formatExpiresHuman(output.ExpiresAt)},
		{"UID", fmt.Sprintf("%d", output.UID)},
		{"Shell", output.Shell},
		{"Home", output.HomeDirectory},
		{"Role", output.Role},
		{"Groups", formatGroups(output.Groups)},
		{"WS required", formatWSRequired(output.WorksessionRequiredForAccess, output.ActiveWorksessionCanonical)},
	}

	// Pad to the widest printed label so columns align regardless of which rows appear.
	pad := 0
	for _, l := range lines {
		if l.value == "" || l.value == "0" {
			continue
		}
		if n := len(l.label) + 1; n > pad {
			pad = n
		}
	}
	pad++ // guarantee at least one space after the widest label

	for _, l := range lines {
		if l.value == "" || l.value == "0" {
			continue
		}
		// Application, workspace and group names are set by other people, so a
		// control sequence here rewrites the identity lines being read.
		fmt.Fprintf(ios.Out, "%-*s%s\n", pad, l.label+":", utils.SanitizeTerminalText(l.value))
	}
	return nil
}
