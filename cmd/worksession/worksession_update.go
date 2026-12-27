package worksession

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/alpacax/alpacon-cli/api/server"
	wsapi "github.com/alpacax/alpacon-cli/api/worksession"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

const noSessionToUpdate = "No SESSION_ID given and no active work session. Pass an ID, set ALPACON_WORK_SESSION, or run 'alpacon work-session use <id>' first."

func newWorkSessionUpdateCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	var (
		updateTitle       string
		updateDescription string
		updateScopes      []string
		updateServers     []string
		updateStartsAt    string
		updateExpiresAt   string
		updateSudo        []string
		updateSudoReason  string
	)

	cmd := &cobra.Command{
		Use:   "update [SESSION_ID]",
		Short: "Update an existing work session",
		Long: `Update fields of an existing work session.

Only the flags you pass are changed; the rest are left untouched. Which fields
the server accepts depends on the session status (e.g. --starts-at/--expires-at
on a pending session; --sudo on an approved/active one). The CLI sends what you
provide and surfaces the server's validation error if a field isn't editable for
the current status. --sudo, --starts-at and --expires-at are also checked locally
before the request. To change the expiry of an approved or active session, use
'alpacon work-session extend'.

--scope and --server replace the whole list (not append). On a session that
targets a cluster, --scope takes kube, kube_write and kube_exec, and kube_write
or kube_exec alone also sends kube, which every cluster session includes. --sudo
adds session-authorized sudo command patterns to a session that holds the
'sudo' scope, or gets it from --scope in the same update; this is the recovery
path when an 'exec' sudo was denied. The additions may require approval before they take effect. Write each
pattern without the leading sudo: "systemctl restart nginx" matches
'sudo systemctl restart nginx', and a pattern that begins with sudo is refused.

If SESSION_ID is omitted, the effective work session is resolved from the
ALPACON_WORK_SESSION environment variable, then the workspace's active session
(set via 'alpacon work-session use').`,
		Args: cobra.MaximumNArgs(1),
		Example: `  alpacon work-session update 550e8400-e29b-41d4-a716-446655440000 --title "deploy v2" --description "rollout"
  alpacon work-session update 550e8400-e29b-41d4-a716-446655440000 --server web-01,db-01
  alpacon work-session update 550e8400-e29b-41d4-a716-446655440000 --scope command,websh
  alpacon work-session update 550e8400-e29b-41d4-a716-446655440000 --starts-at 2027-01-15T10:00:00Z --expires-at 2027-01-15T12:00:00Z
  alpacon work-session update 550e8400-e29b-41d4-a716-446655440000 --sudo "systemctl restart nginx"
  alpacon work-session update --sudo "tail -f /var/log/nginx/*.log"`,
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 && !sessionResolvableBeforeClient("") {
				return utils.NewUsageEnvelopeExitError(opUpdate, noSessionToUpdate)
			}

			var req wsapi.WorkSessionUpdateRequest
			var newSudo []wsapi.SudoPolicyInline
			changed := 0
			if cmd.Flags().Changed("title") {
				title := strings.TrimSpace(updateTitle)
				if title == "" {
					return utils.NewUsageEnvelopeExitError(opUpdate, "--title cannot be empty.")
				}
				req.Title = title
				changed++
			}
			if cmd.Flags().Changed("description") {
				description := strings.TrimSpace(updateDescription)
				if description == "" {
					return utils.NewUsageEnvelopeExitError(opUpdate, "--description cannot be empty.")
				}
				req.Description = description
				changed++
			}
			if cmd.Flags().Changed("scope") {
				scopes := utils.CompactStrings(updateScopes)
				if len(scopes) == 0 {
					return utils.NewUsageEnvelopeExitError(opUpdate, "--scope must contain at least one scope.")
				}
				if err := validateScopeEnum(scopes); err != nil {
					return utils.NewUsageEnvelopeExitError(opUpdate, "Invalid --scope: %s", err)
				}
				// With --server the list is refused below instead.
				if slices.ContainsFunc(scopes, IsKubeScope) && !cmd.Flags().Changed("server") {
					normalized, err := NormalizeClusterScopes(scopes)
					if err != nil {
						return utils.NewUsageEnvelopeExitError(opUpdate, "Invalid --scope: %s; a session that targets servers takes no kube scope.", err)
					}
					scopes = normalized
				}
				req.Scopes = scopes
				changed++
			}
			if cmd.Flags().Changed("starts-at") {
				val, err := parseRFC3339Flag("--starts-at", updateStartsAt)
				if err != nil {
					return utils.NewUsageEnvelopeExitError(opUpdate, "%s.", err)
				}
				req.StartsAt = val
				changed++
			}
			if cmd.Flags().Changed("expires-at") {
				val, err := parseRFC3339Flag("--expires-at", updateExpiresAt)
				if err != nil {
					return utils.NewUsageEnvelopeExitError(opUpdate, "%s.", err)
				}
				req.ExpiresAt = val
				changed++
			}
			var serverNames []string
			if cmd.Flags().Changed("server") {
				serverNames = utils.CompactStrings(updateServers)
				if len(serverNames) == 0 {
					return utils.NewUsageEnvelopeExitError(opUpdate, "--server must contain at least one valid server name.")
				}
				changed++ // names resolved to IDs below once the client exists
			}
			if cmd.Flags().Changed("sudo") {
				newSudo = buildSudoPolicies(updateSudo, updateSudoReason)
				if len(newSudo) == 0 {
					return utils.NewUsageEnvelopeExitError(opUpdate, "--sudo must contain at least one command pattern.")
				}
				changed++
			} else if cmd.Flags().Changed("sudo-reason") {
				return utils.NewUsageEnvelopeExitError(opUpdate, "--sudo-reason has no effect without --sudo.")
			}

			if changed == 0 {
				return utils.NewUsageEnvelopeExitError(opUpdate, "Nothing to update. Pass at least one of --title, --description, --scope, --server, --starts-at, --expires-at, or --sudo.")
			}

			ac, err := newClient()
			if err != nil {
				return utils.NewEnvelopeExitError(opUpdate, err, "Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			sessionID := updateTargetSession(ac, args)
			if sessionID == "" {
				return utils.NewUsageEnvelopeExitError(opUpdate, noSessionToUpdate)
			}

			if len(serverNames) > 0 {
				if err := validateServerScopes(req.Scopes); err != nil {
					return utils.NewUsageEnvelopeExitError(opUpdate, "Invalid --scope: %s.", err)
				}
				ids, err := server.ResolveServerNames(ac, serverNames)
				if err != nil {
					return utils.NewEnvelopeExitError(opUpdate, err, "%s.", err)
				}
				req.Servers = ids
			}

			updated, status, err := applyWorkSessionUpdate(ac, sessionID, req, newSudo, ios)
			if err != nil {
				hint := TargetErrorHint(err)
				if refusedKubeWrite(err, req.Scopes) {
					hint = updateKubeWriteHint(ac, sessionID, req.Scopes, err, hint)
					if blocked := ac.AgentBlock(); blocked != nil {
						err, hint = blocked, ""
					}
				}
				if hint != "" {
					return utils.NewEnvelopeExitError(opUpdate, err, "Failed to update work session: %s.", hint)
				}
				return utils.NewEnvelopeExitError(opUpdate, err, "%s.", err)
			}

			output := newWorkSessionUpdateOutput(updated, status, req, len(newSudo) > 0)
			if ios.IsJSON() {
				return printWorkSessionMutationJSON(ios, output)
			}
			ios.Success("%s", output.Message)
			return nil
		}),
	}
	cmd.Flags().StringVar(&updateTitle, "title", "", "New session title")
	cmd.Flags().StringVar(&updateDescription, "description", "", "New session description (markdown supported)")
	cmd.Flags().StringSliceVar(&updateScopes, "scope", nil, "Replace the session scopes. Valid: command, editor, sudo, tunnel, webftp, websh, and kube, kube_write, kube_exec on a cluster session, where kube_write and kube_exec add kube (repeatable; comma-separated values also accepted; replaces the whole list)")
	cmd.Flags().StringSliceVar(&updateServers, "server", nil, "Replace the target servers by name (repeatable; comma-separated values also accepted; replaces the whole list)")
	cmd.Flags().StringVar(&updateStartsAt, "starts-at", "", "New scheduled start time (RFC3339; pending sessions only)")
	cmd.Flags().StringVar(&updateExpiresAt, "expires-at", "", "New absolute expiry time (RFC3339; pending sessions only — use 'extend' for approved/active sessions)")
	cmd.Flags().StringArrayVar(&updateSudo, "sudo", nil, "Sudo command patterns to add as session-authorized sudo policies, each the command without its leading sudo (repeatable; each value is a comma-separated pattern list forming one policy, wildcards allowed)")
	cmd.Flags().StringVar(&updateSudoReason, "sudo-reason", "", "Justification applied to the sudo policies added via --sudo")
	return cmd
}

// updateKubeWriteHint words a refused update that asked for kube_write,
// telling a target mismatch or an agent's kube_exec from an older server.
func updateKubeWriteHint(ac *client.AlpaconClient, sessionID string, scopes []string, refusal error, targetHint string) string {
	session, err := wsapi.GetWorkSession(ac, sessionID)
	switch {
	case err != nil:
		return "the kube scopes apply only to a session that targets a cluster, and an agent session cannot hold kube_exec; if neither applies, " + olderServerScopeHint
	case !wsapi.IsClusterSession(session):
		if targetHint == "" {
			return scopeTargetHint
		}
		return targetHint
	}
	if err := ValidateAgentScopes(session.RequesterType, scopes); err != nil {
		agentHint := err.Error() + "; an agent session may hold kube and kube_write"
		if refusedUnknownKubeWrite(refusal, scopes) {
			return olderServerScopeHint + "; also, " + agentHint
		}
		return agentHint + "; if it is still refused without kube_exec, " + olderServerScopeHint
	}
	return olderServerScopeHint
}

func updateTargetSession(ac *client.AlpaconClient, args []string) string {
	if len(args) == 1 {
		return args[0]
	}
	resolved, _, err := resolveFor(ac.WorkspaceName, "")
	if err != nil {
		return ""
	}
	return resolved
}

// validateSessionForSudoUpdate checks that session can take sudo policies. scopes is the effective
// scope list: req.Scopes when --scope replaces the list, else the session's current scopes.
func validateSessionForSudoUpdate(session *wsapi.WorkSession, scopes []string) error {
	if session.Status == wsapi.StatusPending {
		return fmt.Errorf(
			"work session %s is pending approval; sudo policies cannot be modified yet. Set them at create time with --scope and --sudo, or wait until it is approved",
			session.ID,
		)
	}
	if !slices.Contains(scopes, "sudo") {
		return fmt.Errorf(
			"work session %s does not include the 'sudo' scope; sudo policies cannot be added. Include 'sudo' in the scope list via --scope in this same update (note --scope replaces the whole list, so list every scope you want to keep), or create a new session with --sudo (which adds the 'sudo' scope to --scope)",
			session.ID,
		)
	}
	return nil
}

func validateSessionForTimeUpdate(session *wsapi.WorkSession, req wsapi.WorkSessionUpdateRequest) error {
	if session.Status == wsapi.StatusPending {
		return nil
	}
	msg := fmt.Sprintf("work session %s is %s; --starts-at and --expires-at can only change while the session is pending", session.ID, session.Status)
	extendable := session.Status == wsapi.StatusApproved || session.Status == wsapi.StatusActive
	if req.ExpiresAt != "" && extendable {
		msg += fmt.Sprintf(". To change the expiry, run 'alpacon work-session extend %s --expires-at <time> --reason <reason>'", session.ID)
	}
	return errors.New(msg)
}

// applyWorkSessionUpdate sends req. sudo_policies replaces the whole set, so existing policies are
// sent back with newSudo, or adding would delete them.
func applyWorkSessionUpdate(ac *client.AlpaconClient, sessionID string, req wsapi.WorkSessionUpdateRequest, newSudo []wsapi.SudoPolicyInline, ios *utils.IOStreams) (*wsapi.WorkSession, int, error) {
	checkTime := req.StartsAt != "" || req.ExpiresAt != ""
	if len(newSudo) == 0 && !checkTime {
		return wsapi.UpdateWorkSessionWithStatus(ac, sessionID, req)
	}
	session, err := wsapi.GetWorkSession(ac, sessionID)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to load work session %s: %w", sessionID, err)
	}
	if checkTime {
		if err := validateSessionForTimeUpdate(session, req); err != nil {
			return nil, 0, err
		}
	}
	if len(newSudo) > 0 {
		effectiveScopes := session.Scopes
		if len(req.Scopes) > 0 {
			effectiveScopes = req.Scopes
		}
		if err := validateSessionForSudoUpdate(session, effectiveScopes); err != nil {
			return nil, 0, err
		}
		desired := make([]wsapi.SudoPolicyInline, 0, len(session.SudoPolicies)+len(newSudo))
		desired = append(desired, session.SudoPolicies...)
		desired = append(desired, newSudo...)
		req.SudoPolicies = desired
	}
	updated, status, err := wsapi.UpdateWorkSessionWithStatus(ac, sessionID, req)
	if err != nil {
		return nil, 0, err
	}
	if len(newSudo) > 0 {
		warnUpdatedSudoPolicies(ios, session.SudoPolicies, updated, status == http.StatusAccepted)
	}
	if checkTime {
		if stored := unappliedTimes(updated, req); len(stored) > 0 {
			if updated.Status == wsapi.StatusPending {
				return nil, 0, fmt.Errorf("work session %s is still pending, but the server stored different times than sent: %s; the other fields in this update were still sent", updated.ID, strings.Join(stored, ", "))
			}
			flags := sentTimeFlags(req)
			verb := "was"
			if len(flags) > 1 {
				verb = "were"
			}
			return nil, 0, fmt.Errorf("work session %s became %s before the update reached it, so %s %s not applied; the other fields in this update were still sent", updated.ID, updated.Status, strings.Join(flags, " and "), verb)
		}
	}
	return updated, status, nil
}

func sentTimeFlags(req wsapi.WorkSessionUpdateRequest) []string {
	var flags []string
	if req.StartsAt != "" {
		flags = append(flags, "--starts-at")
	}
	if req.ExpiresAt != "" {
		flags = append(flags, "--expires-at")
	}
	return flags
}

func unappliedTimes(session *wsapi.WorkSession, req wsapi.WorkSessionUpdateRequest) []string {
	var stored []string
	if req.StartsAt != "" {
		switch {
		case session.StartsAt == nil:
			stored = append(stored, "--starts-at stored as none")
		case !sameInstant(*session.StartsAt, req.StartsAt):
			stored = append(stored, "--starts-at stored as "+session.StartsAt.UTC().Format(time.RFC3339))
		}
	}
	if req.ExpiresAt != "" && !sameInstant(session.ExpiresAt, req.ExpiresAt) {
		stored = append(stored, "--expires-at stored as "+session.ExpiresAt.UTC().Format(time.RFC3339))
	}
	return stored
}

func sameInstant(got time.Time, flagValue string) bool {
	want, err := time.Parse(time.RFC3339, flagValue)
	return err == nil && got.Equal(want.Truncate(time.Microsecond)) // the server keeps microseconds
}

func parseRFC3339Flag(flag, val string) (string, error) {
	val = strings.TrimSpace(val)
	if _, err := time.Parse(time.RFC3339, val); err != nil {
		return "", fmt.Errorf("invalid %s value %q: must be RFC3339 format", flag, val)
	}
	return val, nil
}
