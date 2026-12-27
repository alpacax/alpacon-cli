package iam

import (
	"cmp"
	"encoding/json"
	"fmt"
	"time"

	"github.com/alpacax/alpacon-cli/api/rbac"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newUserRoleHistoryCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	var byMe bool
	cmd := &cobra.Command{
		Use:   "history [USER]",
		Short: "Show who changed a user's roles, and why",
		Long: `Show role changes, newest first. Each entry records who made the change
and the reason they gave with --reason.

By default, history shows changes to your roles. Pass USER to see changes to
that user's roles. Use --by-me to see changes you made across all subjects,
including grants to other people. With USER and --by-me, you see only changes
you made to USER's roles.

With --by-me, Subject shows who gained or lost a role, or which permission
you added to or removed from a role. In JSON, record_class tells you the kind
of change. A role_definition entry has an empty subject and names the
permission in permission_name.

To save your changes, set --tail high enough to include them all. The export
example below saves up to 10,000 entries.

Your account determines how much history you can read. Look for the reach line
above the table or the "reach" key under --output json:

  org    The whole workspace, within the plan's audit window. It takes a paid
         plan, the role_audit_log:read scope, and the admin role bound to you
         directly (superuser included). Nothing else widens it, and an auditor
         binding on the whole workspace does not.
  bound  On a paid plan, within the plan's audit window: USER's changes recorded
         while USER was a member of a group you hold auditor on through a binding
         made on that group itself. You need not belong to the group, and
         belonging to it is not enough. Auditor held through a group, bound on
         the whole workspace, or bound on every group at once does not count.
         Membership is read as it was when each change was recorded, and changes
         recorded before the server began noting it belong to no group.
         Holding application:maintainer directly on an Application also gives
         bound, but it adds nothing to a single user's history.
  self   Only the changes that name you, as the actor or the subject. Every other
         account gets this, and so does every reader for changes outside the two
         views above.

Without --by-me, an auditor can see changes to USER's roles in a group they
audit, plus changes they made to USER's roles themselves. If USER belongs to
no such group, only changes that name both people appear. A change that names
an object you do not have access to shows its kind and a hidden count under
Target, and its reason as (withheld).

This is the one 'alpacon user role' command an API token can reach. The audit log
sits outside the gate that refuses tokens on the other RBAC routes, and asks
instead for a token carrying the role_audit_log:read scope. A personal token then
shows only the history its account can read. A service token is let in but reads
nothing, so the command exits 1 saying so (error_code role_audit_reach_none), or
fails earlier without USER or with --by-me, since it has no account of its own.`,
		Example: `  alpacon user role history
  alpacon user role history john
  alpacon user role history john --tail 100
  alpacon user role history john --output json
  alpacon user role history --by-me
  alpacon user role history john --by-me
  alpacon user role history --by-me --tail 10000 --output json > role-changes.json`,
		Args: cobra.MaximumNArgs(1),
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			tail, _ := cmd.Flags().GetInt("tail")
			if err := utils.CheckPositiveInt("tail", tail); err != nil {
				return err
			}

			alpaconClient, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			var subj subject
			if !byMe || len(args) > 0 {
				subj, err = resolveSubject(alpaconClient, args)
				if err != nil {
					return err
				}
			}
			var actorID string
			if byMe {
				me, err := resolveSubject(alpaconClient, nil)
				if err != nil {
					return err
				}
				if !utils.IsUUID(me.ID) {
					return utils.NewExitError("Failed to identify the current user: the server returned an unusable user ID.")
				}
				actorID = me.ID
				if len(args) == 0 {
					subj.Label = me.Label
				}
			}

			entries, reach, err := rbac.GetFilteredRoleHistory(alpaconClient, subj.ID, actorID, tail)
			if err != nil {
				return utils.NewExitError("Failed to retrieve the role history: %s.", describeRBACError(alpaconClient, gateAuditRead, err))
			}

			// The server admits the credential to an empty answer by construction, so the list
			// says nothing about the user; reading it as "no changes" would be wrong.
			if reach.Stated() && reach.Value == rbac.ReachNone {
				return utils.NewExitErrorWithErrorCode(utils.ExitCodeGeneralError, errorCodeReachNone, "This credential may not read the role-change log (reach: none), so it says nothing about %s's roles. A service token gets this; run 'alpacon login' to read it as your account.", subj.Label)
			}
			if reach.Changed {
				ios.Warning(reachChangedWarning)
			}

			rows := rbac.AuditAttributesFrom(entries, time.Local)
			if byMe {
				for i, entry := range entries {
					var label string
					if p := entry.Principal; p != nil {
						label = cmp.Or(p.Label, p.ID)
					}
					rows[i].RoleAuditSubject = &rbac.RoleAuditSubject{
						Subject:        label,
						RecordClass:    entry.RecordClass,
						PermissionName: entry.PermissionName,
					}
				}
			}
			if ios.IsJSON() {
				return printRoleHistoryJSON(ios, reach, rows)
			}

			line := reachLine(reach)
			_, _ = fmt.Fprintln(ios.ErrOut, line)
			if err := printRoleHistoryTable(ios, rows, byMe); err != nil {
				return err
			}
			repeatLine, repeatWarning := noticesToRepeat(reach, utils.LastOutputPaged())
			if repeatLine {
				_, _ = fmt.Fprintln(ios.ErrOut, line)
			}
			if repeatWarning {
				ios.Warning(reachChangedWarning)
			}
			return nil
		}),
	}

	cmd.Flags().BoolVar(&byMe, "by-me", false, "Show changes you made, optionally limited to USER")
	cmd.Flags().IntP("tail", "t", 25, "Number of entries to show, newest first")

	return cmd
}

func printRoleHistoryTable(ios *utils.IOStreams, rows []rbac.RoleAuditAttributes, byMe bool) error {
	if !byMe {
		return ios.PrintTable(rows)
	}
	type byMeAttributes struct {
		Subject, Action, Role, Scope, Target, ChangedBy, Reason string
		At                                                      utils.Timestamp
	}
	table := make([]byMeAttributes, len(rows))
	for i, row := range rows {
		subject := row.Subject
		if row.RecordClass == "role_definition" {
			subject = row.PermissionName
		}
		table[i] = byMeAttributes{subject, row.Action, row.Role, row.Scope, row.Target, row.ChangedBy, row.ReasonCell, row.At}
	}
	return ios.PrintTable(table)
}

// errorCodeReachNone is the --output json error_code of a credential the log admits to an empty
// answer, so a script can tell it from any other failure.
const errorCodeReachNone = "role_audit_reach_none"

const reachChangedWarning = "The pages of the role history did not state the same reach, because your access or the server changed during the read, so the list may mix both."

// noticesToRepeat says what to print again below a table the pager showed, since the pager scrolls
// the lines above it away: the reach line unless it is org, and the warning that pages disagreed.
func noticesToRepeat(reach rbac.Reach, paged bool) (line, warning bool) {
	if !paged {
		return false, false
	}
	return !reach.Stated() || reach.Value != rbac.ReachOrg, reach.Changed
}

// roleHistoryOutput is the --output json document. Reach is the value as the server sent it,
// null when it sent none, so a script reads how far Entries reach from the data itself.
type roleHistoryOutput struct {
	Reach        json.RawMessage            `json:"reach"`
	ReachChanged bool                       `json:"reach_changed,omitempty"`
	Entries      []rbac.RoleAuditAttributes `json:"entries"`
}

func printRoleHistoryJSON(ios *utils.IOStreams, reach rbac.Reach, rows []rbac.RoleAuditAttributes) error {
	output := roleHistoryOutput{Reach: reach.Raw, ReachChanged: reach.Changed, Entries: jsonSlice(rows)}
	if err := utils.PrintJSONValue(ios.Out, output); err != nil {
		return utils.NewExitError("Failed to marshal data to JSON: %s", err)
	}

	return nil
}

// reachLine says how far the reader may read, in the server's word; only a known value may omit
// "may not be complete", and bound never claims an auditor binding, which a maintainer lacks.
func reachLine(reach rbac.Reach) string {
	if !reach.Stated() {
		return "The server did not say how far this list reaches, so it may not be complete."
	}

	switch reach.Value {
	case rbac.ReachOrg:
		return "Reach: org—you may read every role change in this workspace within the plan's audit window, and every change that names you."
	case rbac.ReachBound:
		return "Reach: bound—beyond the changes that name you, only changes recorded while their subject was in a group you audit through a binding on that group itself, within the plan's audit window. Rows outside that reach are not shown."
	case rbac.ReachSelf:
		return "Reach: self—only changes that name you, as the actor or the subject. Rows outside that reach are not shown."
	case "":
		return "Reach: (empty)—this version of alpacon does not recognize it, so the list may not be complete."
	default:
		return fmt.Sprintf("Reach: %s—this version of alpacon does not recognize it, so the list may not be complete.", utils.SanitizeServerHint(reach.Value))
	}
}
