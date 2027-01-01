package worksession

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/alpacax/alpacon-cli/api/kubernetes"
	"github.com/alpacax/alpacon-cli/api/server"
	wsapi "github.com/alpacax/alpacon-cli/api/worksession"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/aiagent"
	"github.com/alpacax/alpacon-cli/pkg/localsignal"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

const (
	// ApprovalPollInterval is the base gap between polls of a session waiting
	// on approval; utils.NextPollTick widens it as the wait ages.
	ApprovalPollInterval = 10 * time.Second
)

const (
	useDecisionNoop useDecision = iota
	useDecisionUseNow
	useDecisionSkipScheduled
	useDecisionNeedsApproval
	useDecisionSettled
	useDecisionUnknownStatus
)

var kubeLoginFallback = utils.NextAction{Description: "once the session is active, run alpacon kube login for the cluster with this session's ID in --work-session"}

var validScopePresets = []string{"command", "editor", "sudo", "tunnel", "webftp", "websh", ScopeKubeRead, ScopeKubeWrite, ScopeKubeExec}

func newWorkSessionCreateCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	var (
		purpose          string
		changeFlags      ChangeInfoFlags
		createScopes     []string
		createServers    []string
		createCluster    string
		expiresIn        string
		expiresAt        string
		requesterType    string
		wait             bool
		waitApproval     string
		useAfterCreate   bool
		createSudo       []string
		createSudoReason string
		createAccount    string
	)

	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a new work session",
		Long: `Create a new work session.

Without a terminal, --purpose, --scope, --server (or --cluster) and --expires-in
or --expires-at are required. Alpacon reviews each command against the
purpose; an agent should also pass --purpose on each exec, which prevents the
server from asking for the command's purpose.

Without --wait or --wait-approval, create returns once the session exists and
prints its ID, so a caller can report the ID before blocking. Wait on that
session later with:

  alpacon event wait --type work_session --target SESSION_ID --until activated,resumed --fail-fast

or, when the token cannot subscribe to events, check it with:

  alpacon work-session describe SESSION_ID

Running create again with --wait would create a second session.

` + utils.AgentSessionScopeHelp + `
Include all arguments. Use wildcards only if the task requires them.

If you need sudo later, update the same session:
  alpacon work-session update SESSION_ID --scope command,sudo
Include every other scope you want to keep. Add known commands with --sudo.
Wait for any required approval before retrying.

--sudo requests pre-approval from a person for an agent's command patterns.
Approved patterns allow non-interactive sudo without an MFA prompt.
Write each without the leading sudo: "systemctl restart
nginx" matches 'sudo systemctl restart nginx', and a pattern that begins with
sudo is refused. --sudo adds 'sudo' to the scopes --scope names and does not
replace --scope. If a sudo command is later denied, follow the denial's guidance.

When an AI agent drives the CLI, the session is an agent session. The CLI detects
Claude Code, Codex, Gemini CLI, GitHub Copilot, Cursor, Cline, and Goose; for any
other agent, set AI_AGENT=<name>. An agent session refuses --use and the websh
scope and runs only as the --account it names. Pass --work-session SESSION_ID
before the server on each command:
'alpacon exec --work-session SESSION_ID web-01 -- uptime'.

--cluster targets a Kubernetes cluster instead of servers. A cluster session takes
only the kube scopes: kube_read is always included and allows reads (get, list,
watch, logs); kube_write adds create, update, patch and delete; kube_exec adds
exec, attach and port-forward, and is refused for an agent session. kube_write
and kube_exec each add kube_read when it is not named. An agent session may hold
kube_write; in a workspace that enforces approvals each of its writes still
waits for a person's approval. Your role mappings on the cluster also limit the
session, though RBAC bindings made outside Alpacon can grant it more where the
workspace policy lets the session open with a warning. A cluster session refuses
--account, --sudo and --use. Open it with
'alpacon kube login CLUSTER --work-session SESSION_ID',
or let 'alpacon kube login CLUSTER' create the session itself.`,
		Example: `  alpacon work-session create --scope command,websh --server web-01 --expires-in 2h --purpose "restart nginx on web-01 to clear 502s"
  alpacon work-session create --scope command --server web-01,db-01 --expires-at 2027-01-15T10:00:00Z --purpose "deploy" --wait
  alpacon work-session create --scope command --server web-01 --expires-in 1h --purpose "hotfix" --use
  alpacon work-session create --scope command --server web-01 --expires-in 2h --purpose "deploy" --wait --use
  alpacon work-session create --scope command --server web-01 --expires-in 2h --purpose "deploy" --wait-approval 30m --use

  # AI agent: no --use and no websh scope; take the ID first, wait on it, then name it on each command
  alpacon work-session create --scope command,sudo --server web-01 --expires-in 2h --purpose "restart rsyslog after rotating logs" --requester-type agent \
    --sudo "systemctl restart rsyslog"
  alpacon event wait --type work_session --target 550e8400-e29b-41d4-a716-446655440000 --until activated,resumed --fail-fast --timeout 10m
  alpacon exec --work-session 550e8400-e29b-41d4-a716-446655440000 web-01 -- sudo systemctl restart rsyslog
  # Or, for a read-only check
  alpacon work-session create --scope command --server web-01 --expires-in 1h --purpose "Check application health" --requester-type agent

  # Run directly as a different account
  alpacon work-session create --scope command --server web-01 --expires-in 1h --purpose "restart nginx" --account root

  # Kubernetes: target a cluster, then open it with 'kube login'
  alpacon work-session create --scope kube_read,kube_exec --cluster prod-east --expires-in 2h --purpose "debug crashlooping api pods" --wait
  alpacon work-session create --scope kube_read,kube_write --cluster prod-east --expires-in 1h --purpose "roll out api v2 manifest" --wait
  alpacon kube login prod-east --work-session 550e8400-e29b-41d4-a716-446655440000`,
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) (result error) {
			changeInfo, err := changeFlags.Request(cmd.Flags().Changed)
			if err != nil {
				return utils.NewUsageEnvelopeExitError(opCreate, "%s.", err)
			}
			purpose = strings.TrimSpace(purpose)
			if purpose == "" {
				if ios.AgentMode() || !utils.IsInteractiveShell() {
					return utils.NewUsageEnvelopeExitError(opCreate, "Non-interactive mode requires --purpose.")
				}
				var err error
				if purpose, err = utils.ReadRequiredInput("Purpose: "); err != nil {
					return err
				}
			}
			clusterName := strings.TrimSpace(createCluster)
			if cmd.Flags().Changed("cluster") && clusterName == "" {
				return utils.NewUsageEnvelopeExitError(opCreate, "--cluster must name a cluster.")
			}
			if len(createScopes) == 0 {
				if ios.AgentMode() || !utils.IsInteractiveShell() {
					return utils.NewUsageEnvelopeExitError(opCreate, "Non-interactive mode requires --scope.")
				}
				scopePrompt := "Scopes (comma-separated, e.g. command,websh): "
				if clusterName != "" {
					scopePrompt = "Scopes (kube_read to read; add kube_write to change resources, kube_exec to exec into pods): "
				}
				input, err := utils.ReadRequiredInput(scopePrompt)
				if err != nil {
					return err
				}
				createScopes = utils.SplitAndTrim(input, ",")
			}
			if clusterName == "" && len(createServers) == 0 {
				if ios.AgentMode() || !utils.IsInteractiveShell() {
					return utils.NewUsageEnvelopeExitError(opCreate, "Non-interactive mode requires --server.")
				}
				input, err := utils.ReadRequiredInput("Servers (comma-separated server names): ")
				if err != nil {
					return err
				}
				createServers = utils.SplitAndTrim(input, ",")
			}

			expiresAtVal, err := parseExpiryFlag(expiresIn, expiresAt)
			if err != nil {
				if expiresIn == "" && expiresAt == "" {
					if ios.AgentMode() || !utils.IsInteractiveShell() {
						return utils.NewUsageEnvelopeExitError(opCreate, "Non-interactive mode requires --expires-in or --expires-at.")
					}
					if expiresIn, err = utils.ReadRequiredInput("Expires in (e.g. 1h, 2h, 4h): "); err != nil {
						return err
					}
					expiresAtVal, err = parseExpiryFlag(expiresIn, "")
					if err != nil {
						return utils.NewUsageEnvelopeExitError(opCreate, "Invalid expiry: %s.", err)
					}
				} else {
					return utils.NewUsageEnvelopeExitError(opCreate, "Invalid expiry: %s.", err)
				}
			}

			if requesterType != "user" && requesterType != "agent" {
				return utils.NewUsageEnvelopeExitError(opCreate, "Invalid --requester-type %q: must be \"user\" or \"agent\".", requesterType)
			}
			detected := aiagent.FromEnvironment()
			sessionRequesterType, err := resolveRequesterType(requesterType, cmd.Flags().Changed("requester-type"), detected)
			if err != nil {
				return utils.NewUsageEnvelopeExitError(opCreate, "%s", err)
			}
			account, err := normalizeAccount(createAccount, cmd.Flags().Changed("account"))
			if err != nil {
				return utils.NewUsageEnvelopeExitError(opCreate, "%s", err)
			}

			waitTimeout, werr := resolveWaitTimeout(wait, waitApproval, cmd.Flags().Changed("wait-approval"))
			if werr != nil {
				return utils.NewUsageEnvelopeExitError(opCreate, "Invalid wait timeout: %s.", werr)
			}
			shouldWait := waitTimeout > 0

			if useAfterCreate && sessionRequesterType == "agent" {
				return utils.NewUsageEnvelopeExitError(opCreate, "--use cannot be combined with an agent session (you can't set an agent session as the workspace's active session; pass the session ID to each command with --work-session).%s", detectedAgentSuffix(detected))
			}

			var scopeList []string
			for _, s := range createScopes {
				if s = strings.TrimSpace(s); s != "" {
					scopeList = append(scopeList, s)
				}
			}
			// The server requires the 'sudo' scope for pre-approved patterns.
			sudoPolicies := buildSudoPolicies(createSudo, createSudoReason)
			if len(sudoPolicies) > 0 && !slices.Contains(scopeList, "sudo") {
				scopeList = append(scopeList, "sudo")
			}

			if len(scopeList) == 0 {
				return utils.NewUsageEnvelopeExitError(opCreate, "--scope must contain at least one valid scope.")
			}
			if err := validateScopeEnum(scopeList); err != nil {
				return utils.NewUsageEnvelopeExitError(opCreate, "Invalid --scope: %s", err)
			}
			if err := ValidateAgentScopes(sessionRequesterType, scopeList); err != nil {
				return utils.NewUsageEnvelopeExitError(opCreate, "Invalid --scope: %s.%s", err, detectedAgentSuffix(detected))
			}
			if clusterName != "" && useAfterCreate {
				// The active slot holds the session exec, websh, cp and tunnel run
				// under, and a cluster session serves none of them.
				return utils.NewUsageEnvelopeExitError(opCreate, "--use cannot be combined with --cluster; a cluster session serves only 'alpacon kube', so %s instead.", kubeLoginHint(clusterName))
			}
			if clusterName != "" {
				flags := clusterSessionFlags{accountSet: cmd.Flags().Changed("account"), sudoSet: len(createSudo) > 0}
				scopeList, err = validateClusterSession(scopeList, flags)
				if err != nil {
					return utils.NewUsageEnvelopeExitError(opCreate, "%s.", err)
				}
			} else if err := validateServerScopes(scopeList); err != nil {
				return utils.NewUsageEnvelopeExitError(opCreate, "Invalid --scope: %s.", err)
			}

			ac, err := newClient()
			if err != nil {
				return utils.NewEnvelopeExitError(opCreate, err, "Connection to Alpacon API failed: %s. Try logging in again.", err)
			}
			// Check --use before the create, so it never leaves a session it cannot attach.
			if useAfterCreate && ac.WorkspaceName == "" {
				return utils.NewEnvelopeExitErrorWithCode(utils.ExitCodeGeneralError, opCreate, utils.ErrNotLoggedIn, "--use requires an active workspace. Run 'alpacon login' first.")
			}

			req := wsapi.WorkSessionCreateRequest{
				ChangeInfo:            changeInfo,
				Description:           purpose,
				RequesterType:         sessionRequesterType,
				Scopes:                scopeList,
				ExpiresAt:             expiresAtVal,
				SudoPolicies:          sudoPolicies,
				TargetAccountUsername: account,
			}
			if clusterName != "" {
				clusterID, err := kubernetes.GetClusterIDByName(ac, clusterName)
				if err != nil {
					if kubernetes.IsSurfaceOff(err) {
						return utils.NewEnvelopeExitError(opCreate, err, "%s", kubernetes.SurfaceNotEnabledMessage)
					}
					return utils.NewEnvelopeExitError(opCreate, err, "Failed to find the cluster: %s.", err)
				}
				req.Clusters = []string{clusterID}
			} else {
				serverNames := utils.CompactStrings(createServers)
				if len(serverNames) == 0 {
					return utils.NewUsageEnvelopeExitError(opCreate, "--server must contain at least one valid server name.")
				}
				serverIDs, err := server.ResolveServerNames(ac, serverNames)
				if err != nil {
					return utils.NewEnvelopeExitError(opCreate, err, "%s.", err)
				}
				req.Servers = serverIDs
			}

			session, err := wsapi.CreateWorkSession(ac, req)
			if err != nil {
				if refusal := ChangeInfoExitError(opCreate, err); refusal != nil {
					return refusal
				}
				// A server session never carries kube_read, so this is
				// TargetErrorHint for it.
				hint := ClusterTargetErrorHint(err, req.Scopes)
				if ac.UsesAPIToken() && refusedAgentKubeExec(err, req.Scopes) {
					hint = tokenKubeExecHint
				}
				if hint != "" {
					return utils.NewEnvelopeExitError(opCreate, err, "Failed to create work session: %s.", hint)
				}
				return utils.NewEnvelopeExitError(opCreate, err, "Failed to create work session: %s.", err)
			}
			WarnDroppedChangeInfo(ios, changeInfo, session)
			if session.ChangeInfo != nil && detected.Detected() && changeInfo.Kind == "" {
				defer func() { AdviseChangeKind(ios, result) }()
			}
			if len(sudoPolicies) > 0 {
				warnBroadSudoPolicies(ios, session.SudoPolicies)
				warnBroadSudoPolicies(ios, session.ProposedSudoPolicies)
			}
			signaled := signalPending(ac, session, "")
			afterApproval := afterApprovalAction(sessionRequesterType, session.ID, pendingAccountRunGuidance("exec", account))
			if clusterName != "" {
				afterApproval = clusterKubeLoginAction(clusterName, session.ID)
			}

			if !ios.IsJSON() {
				if err := ios.WriteSuccess("%s", createSuccessMessage(session)); err != nil {
					// Finish --use and --wait even if the confirmation could not be printed.
					notice := workSessionOutputError(err, newWorkSessionMutationOutput(opCreate, "", session, nil))
					defer func() {
						if result == nil {
							result = notice
						} else {
							result = utils.WithOutputError(result, notice)
						}
					}()
				}
			}

			// Cases that do not return fall through to the --wait handling below.
			switch decideUseAction(session.Status, useAfterCreate) {
			case useDecisionUseNow:
				// Re-fetch so the serialized JSON matches the --wait --use path.
				activeSession, err := RunUseSession(ac, session.ID)
				if err != nil {
					if utils.IsAgentBlocked(err) {
						return utils.NewSessionEnvelopeExitError(opCreate, session.ID, nil, err, "Work session created (%s) but failed to set as active: %s.", session.ID, err)
					}
					// Partial success (created, use failed)—nil omits the server error_code.
					return utils.NewSessionEnvelopeExitError(opCreate, session.ID, []utils.NextAction{statusReadAction(session.ID)}, nil, "Work session created (%s) but the CLI couldn't make it the active session: %s. %s to retry.", session.ID, err, useHint(session.ID))
				}
				message := activeWorkSessionSetMessage("", activeSession.ID, activeSession.Description)
				if ios.IsJSON() {
					active := activeSession.ID
					return printWorkSessionMutationJSON(ios, newWorkSessionMutationOutput(opCreate, createSuccessMessage(session)+". "+message, activeSession, &active))
				}
				ios.Success("%s", message)
				PrintSessionAdvisories(ios, activeSession)
				printCreateNext(ios, clusterName, activeSession)
				return nil
			case useDecisionSkipScheduled:
				if !shouldWait {
					if ios.IsJSON() {
						return printWorkSessionMutationJSON(ios, newWorkSessionMutationOutput(opCreate, createSuccessMessage(session), session, nil))
					}
					ios.Info("Session is scheduled to activate. %s once active.", useHint(session.ID))
					PrintSessionAdvisories(ios, session)
					printCreateNext(ios, clusterName, session)
					return nil
				}
			case useDecisionNeedsApproval:
				if !shouldWait {
					return pendingExitError(ios, session, eventWaitAction(session.ID), afterApproval, fmt.Sprintf("--use requires the session to be active, and work session %s %s", session.ID, pendingReason(session)), pendingFollowUps(clusterName, session)...)
				}
			case useDecisionSettled:
				if !shouldWait {
					terminal := settledSession(session)
					return terminalWaitExitError(ios, opCreate, terminal, terminal)
				}
			case useDecisionUnknownStatus:
				if !shouldWait {
					return utils.NewSessionEnvelopeExitError(opCreate, session.ID, []utils.NextAction{statusReadAction(session.ID)}, nil, "--use requires the session to be active, but work session %s is %s.", session.ID, session.Status)
				}
			}

			if !shouldWait {
				// Pending is not success, so a machine consumer can branch on the exit code.
				if session.Status == wsapi.StatusPending {
					return pendingExitError(ios, session, eventWaitAction(session.ID), afterApproval, pendingCreateMessage(session), pendingFollowUps(clusterName, session)...)
				}
				if ios.IsJSON() {
					return printWorkSessionMutationJSON(ios, newWorkSessionMutationOutput(opCreate, createSuccessMessage(session), session, nil))
				}
				PrintSessionAdvisories(ios, session)
				printCreateNext(ios, clusterName, session)
				return nil
			}

			// Phase 2: poll. With --use we wait for active; otherwise approved is enough.
			finalSession, err := waitForApproval(context.Background(), ios, ac, session.ID, useAfterCreate, ApprovalPollInterval, waitTimeout, signaled)
			if err != nil {
				return WaitExitError(ios, opCreate, session, eventWaitAction(session.ID), afterApproval, err, pendingFollowUps(clusterName, session)...)
			}

			if !useAfterCreate {
				message := admittedMessage(finalSession, session.ID)
				if ios.IsJSON() {
					return printWorkSessionMutationJSON(ios, newWorkSessionMutationOutput(opCreate, message, finalSession, nil))
				}
				ios.Success("%s", message)
				PrintSessionAdvisories(ios, finalSession)
				printCreateNext(ios, clusterName, finalSession)
				return nil
			}

			// WaitForApproval with untilActive has already seen the session active.
			desc, err := RunUse(ac, session.ID)
			if err != nil {
				if utils.IsAgentBlocked(err) {
					return utils.NewSessionEnvelopeExitError(opCreate, session.ID, nil, err, "Work session %s %s but failed to set as active: %s.", session.ID, admittedOutcome(finalSession), err)
				}
				// Partial success (approved, use failed)—nil omits the server error_code.
				return utils.NewSessionEnvelopeExitError(opCreate, session.ID, []utils.NextAction{statusReadAction(session.ID)}, nil, "Work session %s %s but the CLI couldn't make it the active session: %s. %s to retry.", session.ID, admittedOutcome(finalSession), err, useHint(session.ID))
			}
			message := activeWorkSessionSetMessage(admittedMessage(finalSession, session.ID)+" ", session.ID, desc)
			if ios.IsJSON() {
				active := session.ID
				return printWorkSessionMutationJSON(ios, newWorkSessionMutationOutput(opCreate, message, finalSession, &active))
			}
			ios.Success("%s", message)
			PrintSessionAdvisories(ios, finalSession)
			printCreateNext(ios, clusterName, finalSession)
			return nil
		}),
	}
	changeFlags.Bind(cmd)
	cmd.Flags().StringVar(&purpose, "purpose", "", "What you're doing and why; be specific. Markdown supported. (required in non-interactive mode)")
	cmd.Flags().StringSliceVar(&createScopes, "scope", nil, "Scopes to request. Valid: command, editor, sudo, tunnel, webftp, websh, and kube_read, kube_write, kube_exec with --cluster (repeatable; comma-separated values also accepted; websh and kube_exec are refused with --requester-type agent)")
	cmd.Flags().StringSliceVar(&createServers, "server", nil, "Target server names (repeatable; comma-separated values also accepted)")
	cmd.Flags().StringVar(&createCluster, "cluster", "", "Target Kubernetes cluster name, instead of --server (one cluster; scopes kube_read, kube_write and kube_exec)")
	cmd.Flags().StringVar(&expiresIn, "expires-in", "", "Session duration (e.g. 1h, 2h, 4h)")
	cmd.Flags().StringVar(&expiresAt, "expires-at", "", "Absolute expiry time (RFC3339)")
	cmd.Flags().StringVar(&requesterType, "requester-type", "user", "Requester type: 'user' (default) or 'agent'. A detected AI agent always gets 'agent'; set AI_AGENT=<name> for an agent the CLI does not detect")
	cmd.Flags().BoolVar(&wait, "wait", false, "Poll until the session is approved, then exit (default timeout 5m; doesn't set the session as the workspace's active session; combine with --use to attach automatically)")
	cmd.Flags().StringVar(&waitApproval, "wait-approval", "", "Like --wait with a custom wait timeout (e.g. 30m; default 5m). Implies --wait")
	cmd.Flags().BoolVar(&useAfterCreate, "use", false, "Set the created session as the workspace's active session (requires status to reach 'active'; combine with --wait when approval is needed; refused with --requester-type agent)")
	cmd.Flags().StringArrayVar(&createSudo, "sudo", nil, "Pre-declare sudo patterns for non-interactive sudo via 'exec'. Write each command without its leading sudo. Matching commands can run without another interactive MFA prompt. Separate patterns with commas and repeat the flag to add another policy. Literal commas in patterns are unsupported. Wildcards are allowed. Each part of a compound command must match a pattern. Implies the 'sudo' scope. Patterns are submitted for approval with the session.")
	cmd.Flags().StringVar(&createSudoReason, "sudo-reason", "", "Justification applied to the sudo policies created via --sudo")
	cmd.Flags().StringVar(&createAccount, "account", "", "Account the work runs as on the servers (e.g. root); the approver sees it with the request and can change it. Name the approved account in later commands with -u <account> (e.g. exec -u root)")
	cmd.MarkFlagsMutuallyExclusive("expires-in", "expires-at")
	cmd.MarkFlagsMutuallyExclusive("server", "cluster")
	return cmd
}

// WaitExitError is a failed wait on session, as 'alpacon event wait' exits: 6 settled, 4 still open
// (printed here, offering wait and next), 1 for a polling failure, which names the session and its
// describe command for the caller to print.
func WaitExitError(ios *utils.IOStreams, operation string, session *wsapi.WorkSession, wait, next utils.NextAction, err error, pendingNext ...utils.NextAction) error {
	var terminal *terminalWaitError
	if errors.As(err, &terminal) {
		return terminalWaitExitError(ios, operation, terminal, err)
	}
	var pending *pendingWaitError
	if errors.As(err, &pending) {
		if pending.last != nil {
			session = pending.last // outdates the create's answer, which may have come before the rating
		}
		// The refusal a timed-out wait ended on, if any, adds its hint.
		return pendingExitError(ios, session, wait, next, openWaitMessage(session, err), append(utils.RefusalNextActions(err), pendingNext...)...)
	}
	// Named, since the session exists whatever the read said: a caller that lost the ID would create another.
	return utils.NewSessionEnvelopeExitError(operation, session.ID, []utils.NextAction{statusReadAction(session.ID)},
		err, "Could not read the status of work session %s: %s", session.ID, err)
}

// pendingExitError prints the pending approval and returns exit 4.
func pendingExitError(ios *utils.IOStreams, session *wsapi.WorkSession, wait, next utils.NextAction, message string, extra ...utils.NextAction) error {
	ios.PrintPendingSession(message, utils.PendingSession{
		ID:                session.ID,
		ApprovalRequestID: session.ApprovalRequestID,
		ChangeInfo:        session.ChangeInfo,
		AdmissionState:    session.AdmissionState,
		RiskRating:        session.RiskRating(),
		NoApprover:        session.AdmissionState == wsapi.AdmissionRiskBandPending || inactiveReason(session) != "",
	}, wait, next, extra...)
	return utils.NewSilentExitError(utils.ExitCodePendingApproval)
}

// terminalWaitExitError prints the settled refusal and returns exit 6.
func terminalWaitExitError(ios *utils.IOStreams, operation string, terminal *terminalWaitError, err error) error {
	printTerminalWait(ios, operation, terminal, err)
	return utils.NewSilentExitError(utils.ExitCodeNotApproved)
}

func printTerminalWait(ios *utils.IOStreams, operation string, terminal *terminalWaitError, err error) {
	if ios.IsJSON() {
		printTerminalWaitErrorJSON(ios, operation, terminal, err)
	} else {
		printTerminalWaitError(ios, terminal, err)
	}
}

// settledNegatively is the refusal a status stands for once the session can no longer
// become approved or active; nil for any other status.
func settledNegatively(status, id string) *terminalWaitError {
	switch status {
	case wsapi.StatusRejected:
		return &terminalWaitError{message: "work session was rejected", sessionID: id}
	case wsapi.StatusExpired:
		return &terminalWaitError{message: "work session expired before it was approved", sessionID: id}
	case wsapi.StatusRevoked:
		return &terminalWaitError{message: "work session was revoked", sessionID: id}
	case wsapi.StatusCancelled:
		return &terminalWaitError{message: "work session was cancelled", sessionID: id}
	case wsapi.StatusCompleted:
		return &terminalWaitError{message: "work session was completed unexpectedly", sessionID: id}
	}
	return nil
}

// useDecision is what --use does after the create. Without --wait, an approved session is
// reported as scheduled (exit 0), a pending one exits 4, an ended one 6 and any other 1.
type useDecision int

// terminalWaitError marks a session that ended in a status it can never leave.
// Distinguished from a polling failure so the two do not share an exit code: an agent
// that reads only the exit code would otherwise retry a rejected request forever.
type terminalWaitError struct {
	message string
	// sessionID names the session left behind. The session outlives a refusal, so a
	// caller told only "rejected" has no way back to it.
	sessionID string
	// session is the session as last read, so the JSON context can say how admission was decided.
	session *wsapi.WorkSession
}

func (e *terminalWaitError) Error() string {
	if e.sessionID == "" {
		return e.message
	}
	return fmt.Sprintf("%s (work session %s)", e.message, e.sessionID)
}

// pendingWaitError marks a wait that ended with the outcome still open: the window elapsed, or a
// bounded run of polls failed. It exits with the same code as a create without --wait, since the
// general-error code reads as retryable and gets answered with a second session.
type pendingWaitError struct {
	message string
	// hint is the server's hint of the refusal the last poll got when the wait
	// ended on it, so it still prints. Only the hint is kept: the refusal's code
	// must not reclassify a wait that is still pending.
	hint string
	// last is the session as last read, nil when no read succeeded.
	last *wsapi.WorkSession
}

func (e *pendingWaitError) Error() string     { return e.message }
func (e *pendingWaitError) ErrorHint() string { return e.hint }

// terminalWaitErrorCtx is the JSON error context for a session that settled without a grant;
// WorkSessionID is a field so a machine consumer need not parse the message.
type terminalWaitErrorCtx struct {
	Operation     string `json:"operation"`
	WorkSessionID string `json:"work_session_id,omitempty"`

	// How admission was decided, as far as the server says.
	AdmissionState string              `json:"admission_state,omitempty"`
	RejectionGate  string              `json:"rejection_gate,omitempty"`
	NextStep       *wsapi.NextStep     `json:"next_step,omitempty"`
	AISuggestion   *wsapi.AISuggestion `json:"ai_suggestion,omitempty"`
}

func printTerminalWaitErrorJSON(ios *utils.IOStreams, operation string, terminal *terminalWaitError, err error) {
	utils.SignalPaused(err)
	ctx := terminalWaitErrorCtx{Operation: operation, WorkSessionID: terminal.sessionID}
	if session := terminal.session; session != nil {
		ctx.AdmissionState, ctx.AISuggestion = session.AdmissionState, session.AISuggestion
		ctx.RejectionGate, ctx.NextStep = session.RejectionGate, session.NextStep
	}
	utils.PrintJSONError(ios.ErrOut, utils.JSONErrorEnvelope[terminalWaitErrorCtx]{
		OK:          false,
		ExitCode:    utils.ExitCodeNotApproved,
		ErrorCode:   utils.ErrorCodeNotApproved,
		Message:     err.Error(),
		Context:     ctx,
		NextActions: terminalWaitNextActions(terminal.sessionID),
	})
}

// terminalWaitNextActions is what a caller can still do with the session the
// refusal left behind: read why it settled, or give it up. Not `work-session
// use`—that is the pending path's follow-up, and RunUseSession refuses anything
// but an active session, which none of these statuses can become again.
func terminalWaitNextActions(sessionID string) []utils.NextAction {
	quoted, ok := ShellWord(sessionID)
	if !ok {
		return []utils.NextAction{
			{Description: "run alpacon work-session describe with this session's ID to see why it ended up in this state"},
			{Description: "run alpacon work-session complete with this session's ID"},
		}
	}
	return []utils.NextAction{
		{Command: "alpacon work-session describe " + quoted, Description: "why it settled"},
		{Command: "alpacon work-session complete " + quoted},
	}
}

// printTerminalWaitError writes the refusal and its follow-ups to stderr itself rather than through
// CliError, which appends the report-a-bug pointer: a reviewer saying no is not a bug.
func printTerminalWaitError(ios *utils.IOStreams, terminal *terminalWaitError, err error) {
	utils.SignalPaused(err)
	var sb strings.Builder
	// The message carries a server-issued session id, so it takes the sanitizer
	// CliError would otherwise have applied on the way out.
	message := utils.SanitizeTerminalBlockKeepingTabs(err.Error())
	fmt.Fprintf(&sb, "%s: %s\n", ios.Red("Error"), message)
	fmt.Fprintln(&sb)
	fmt.Fprintln(&sb, "Next:")
	for _, action := range terminalWaitNextActions(terminal.sessionID) {
		fmt.Fprintf(&sb, "  %s\n", action.PlainText())
	}
	_, _ = fmt.Fprint(ios.ErrOut, sb.String())
}

// parseExpiryFlag validates the --expires-in / --expires-at mutual exclusion
// and returns an RFC3339 expires_at string.
func parseExpiryFlag(expiresIn, expiresAt string) (string, error) {
	expiresIn = strings.TrimSpace(expiresIn)
	expiresAt = strings.TrimSpace(expiresAt)
	if expiresIn != "" && expiresAt != "" {
		return "", errors.New("--expires-in and --expires-at are mutually exclusive")
	}
	if expiresIn == "" && expiresAt == "" {
		return "", errors.New("one of --expires-in or --expires-at is required")
	}
	if expiresIn != "" {
		d, err := utils.ParsePositiveDuration("--expires-in", expiresIn)
		if err != nil {
			return "", err
		}
		return time.Now().UTC().Add(d).Format(time.RFC3339), nil
	}
	if _, err := time.Parse(time.RFC3339, expiresAt); err != nil {
		return "", fmt.Errorf("invalid --expires-at value %q: must be RFC3339 format", expiresAt)
	}
	return expiresAt, nil
}

// resolveWaitTimeout uses waitApprovalSet to separate an unset --wait-approval
// from an explicitly empty value, which must be rejected rather than silently ignored.
func resolveWaitTimeout(waitFlag bool, waitApprovalRaw string, waitApprovalSet bool) (time.Duration, error) {
	waitApprovalRaw = strings.TrimSpace(waitApprovalRaw)
	if waitApprovalRaw == "" && !waitApprovalSet {
		if waitFlag {
			return utils.DefaultApprovalWaitTimeout, nil
		}
		return 0, nil
	}
	return utils.ParsePositiveDuration("--wait-approval", waitApprovalRaw)
}

// validateScopeEnum rejects scopes not in validScopePresets, listing the allowed values; the error
// names no flag, so the caller adds it.
func validateScopeEnum(scopes []string) error {
	if err := refuseFormerKubeScope(scopes); err != nil {
		return err
	}
	allowed := make(map[string]struct{}, len(validScopePresets))
	for _, s := range validScopePresets {
		allowed[s] = struct{}{}
	}
	var unknown []string
	for _, s := range scopes {
		if _, ok := allowed[s]; !ok {
			unknown = append(unknown, s)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	sort.Strings(unknown)
	return fmt.Errorf("%s. valid: %s",
		strings.Join(unknown, ", "),
		strings.Join(validScopePresets, ", "))
}

func decideUseAction(status string, useEnabled bool) useDecision {
	if !useEnabled {
		return useDecisionNoop
	}
	switch status {
	case wsapi.StatusActive:
		return useDecisionUseNow
	case wsapi.StatusApproved:
		return useDecisionSkipScheduled
	case wsapi.StatusPending:
		return useDecisionNeedsApproval
	}
	if settledNegatively(status, "") != nil {
		return useDecisionSettled
	}
	return useDecisionUnknownStatus
}

// resolveRequesterType picks the session's requester_type. --requester-type
// sets the mode only; the agent's name always comes from the environment. A
// detected agent gets an agent session, and an explicit --requester-type user
// while one is detected is refused: the server holds a declared agent to an
// agent session anyway, and a person taken for an agent needs to learn why
// here rather than from a refused session later.
func resolveRequesterType(flagValue string, flagSet bool, detected aiagent.Detection) (string, error) {
	if !detected.Detected() {
		return flagValue, nil
	}
	if flagSet && flagValue == "user" {
		return "", fmt.Errorf("--requester-type user is refused: this shell runs under the AI agent %s. Unset those variables, or run the command from your own terminal", detected.Describe())
	}
	return "agent", nil
}

// onceActive opens the follow-up of a session not yet active: approval alone may leave it
// approved until its scheduled start, and neither 'use' nor --work-session takes it before then.
const onceActive = "once the session is active"

// afterApprovalAction is the follow-up for a session still waiting on approval.
// A user session is attached with 'work-session use'; an agent session cannot
// be, so its ID goes to each subsequent command with --work-session instead.
func afterApprovalAction(requesterType, id, accountGuidance string) utils.NextAction {
	if accountGuidance != "" {
		accountGuidance = "; " + accountGuidance
	}
	quoted, ok := ShellWord(id)
	if requesterType == "agent" {
		if !ok {
			return utils.NextAction{Description: onceActive + ", pass this session's ID with --work-session to each subsequent command (exec, cp, tunnel)" + accountGuidance}
		}
		return utils.NextAction{Description: fmt.Sprintf("%s, pass --work-session %s to each subsequent command (exec, cp, tunnel)%s", onceActive, quoted, accountGuidance)}
	}
	if !ok {
		return utils.NextAction{Description: onceActive + ", attach this session with alpacon work-session use" + accountGuidance}
	}
	return utils.NextAction{Command: "alpacon work-session use " + quoted, Description: onceActive + accountGuidance}
}

// accountRunGuidance tells the user to run command as the account a session was created for;
// an account ShellWord cannot render is named by role, so the reminder survives.
func accountRunGuidance(command, account string) string {
	if account == "" {
		return ""
	}
	quoted, ok := ShellWord(account)
	if !ok {
		return fmt.Sprintf("run %s with -u set to the account the session was created for", command)
	}
	return fmt.Sprintf("run %s with -u %s, the account the session was created for", command, quoted)
}

// pendingAccountRunGuidance is accountRunGuidance for a session not yet approved, whose account can change.
func pendingAccountRunGuidance(command, account string) string {
	guidance := accountRunGuidance(command, account)
	if guidance == "" {
		return ""
	}
	return guidance + "; the approver can change the account"
}

// ShellWord is utils.ShellWord.
func ShellWord(value string) (quoted string, ok bool) { return utils.ShellWord(value) }

// eventWaitAction is the wait create suggests for a pending session id, ending once it is active.
func eventWaitAction(id string) utils.NextAction {
	quoted, ok := ShellWord(id)
	if !ok {
		return utils.NextAction{Description: "run alpacon event wait --type work_session --until activated,resumed --fail-fast --timeout 10m with this session's ID in --target; running create again would create a second session"}
	}
	return utils.NextAction{
		Command:     fmt.Sprintf("alpacon event wait --type work_session --target %s --until activated,resumed --fail-fast --timeout 10m", quoted),
		Description: "block until the session is active: exit 0 active, 6 session ended, 4 not active before the timeout (follow its next action)",
	}
}

func useHint(id string) string {
	if quoted, ok := ShellWord(id); ok {
		return "Run 'alpacon work-session use " + quoted + "'"
	}
	return "Run alpacon work-session use with this session's ID"
}

func kubeLoginHint(clusterName string) string {
	if quoted, ok := ShellWord(clusterName); ok {
		return "pass its ID to 'alpacon kube login " + quoted + " --work-session SESSION_ID'"
	}
	return "pass its ID to alpacon kube login for the cluster with --work-session"
}

func clusterKubeLoginAction(clusterName, id string) utils.NextAction {
	quoted, ok := ShellWord(clusterName)
	if !ok {
		return kubeLoginFallback
	}
	return KubeLoginAction(quoted, id)
}

// KubeLoginAction is 'kube login' for a cluster session, which is never attached as the active one.
// clusterName arrives quoted for the caller's shell; id is quoted here, or the step becomes prose.
func KubeLoginAction(clusterName, id string) utils.NextAction {
	quoted, ok := ShellWord(id)
	if !ok {
		return kubeLoginFallback
	}
	return utils.NextAction{
		Command:     fmt.Sprintf("alpacon kube login %s --work-session %s", clusterName, quoted),
		Description: "once the session is active",
	}
}

func pendingFollowUps(clusterName string, session *wsapi.WorkSession) []utils.NextAction {
	return append([]utils.NextAction{describeAction(session.ID)}, createUpdateNextActions(clusterName, session)...)
}

func describeAction(id string) utils.NextAction {
	return describeActionFor(id, "check the session's status here when the wait exits 1, as it does for a token that cannot subscribe to events")
}

func statusReadAction(id string) utils.NextAction {
	return describeActionFor(id, "the session exists; check its status instead of creating another")
}

func describeActionFor(id, description string) utils.NextAction {
	quoted, ok := ShellWord(id)
	if !ok {
		return utils.NextAction{Description: "with alpacon work-session describe and this session's ID, " + description}
	}
	return utils.NextAction{Command: "alpacon work-session describe " + quoted, Description: description}
}

func createUpdateNextActions(clusterName string, session *wsapi.WorkSession) []utils.NextAction {
	if clusterName != "" || (session.Status != wsapi.StatusPending && session.Status != wsapi.StatusApproved && session.Status != wsapi.StatusActive) {
		return nil
	}
	const description = "add servers to this session; include every server to keep (--server replaces the whole list); an added server may need approval"
	quoted, ok := ShellWord(session.ID)
	if !ok {
		return []utils.NextAction{{Description: "with alpacon work-session update and --server, " + description}}
	}
	return []utils.NextAction{{
		Command:     fmt.Sprintf("alpacon work-session update %s --server <server,...>", quoted),
		Description: description,
	}}
}

func printCreateNext(ios *utils.IOStreams, clusterName string, session *wsapi.WorkSession) {
	if clusterName != "" {
		action := clusterKubeLoginAction(clusterName, session.ID)
		if action.Command == "" {
			ios.Info("Next: %s", action.Description)
			return
		}
		ios.Info("Next: %s", action.Command)
		return
	}
	for _, action := range createUpdateNextActions(clusterName, session) {
		ios.Info("Next:\n  %s", action.PlainText())
	}
}

// detectedAgentSuffix explains, after a refusal that applies to agent sessions,
// that the session is one because an agent was detected. It is empty when no
// agent was detected.
func detectedAgentSuffix(detected aiagent.Detection) string {
	if !detected.Detected() {
		return ""
	}
	return fmt.Sprintf(" This shell runs under the AI agent %s; not an AI agent? Unset those variables, or run the command from your own terminal.", detected.Describe())
}

// normalizeAccount trims --account and refuses a value that names nothing,
// which the server would otherwise read as no declaration at all.
func normalizeAccount(raw string, set bool) (string, error) {
	account := strings.TrimSpace(raw)
	if set && account == "" {
		return "", errors.New("--account must name an account, such as root")
	}
	return account, nil
}

// ValidateAgentScopes returns an error when requester_type is "agent" and
// scopes contains one an agent session cannot hold (websh, kube_exec), which
// the server disallows.
func ValidateAgentScopes(requesterType string, scopes []string) error {
	if requesterType != "agent" {
		return nil
	}
	for _, scope := range scopes {
		if utils.IsAgentForbiddenScope(scope) {
			return fmt.Errorf("%q is not allowed for agent sessions", scope)
		}
	}
	return nil
}

// buildSudoPolicies turns repeatable --sudo values into session-authorized sudo policy
// definitions. Each value is a comma-separated list of command patterns
// (wildcards permitted) forming one policy. Empty values are skipped.
func buildSudoPolicies(specs []string, reason string) []wsapi.SudoPolicyInline {
	var policies []wsapi.SudoPolicyInline
	for _, spec := range specs {
		commands := utils.SplitAndTrim(spec, ",")
		if len(commands) == 0 {
			continue
		}
		policies = append(policies, wsapi.SudoPolicyInline{
			Commands:          commands,
			Reason:            reason,
			SessionAuthorized: true,
		})
	}
	return policies
}

// WaitForApproval polls until the session reaches a terminal state or timeout elapses. It returns
// on approved or active, or only on active when untilActive is set. It is deadline-based, so a
// timeout under one interval still waits the full duration. A fatal 4xx ends the wait at once and
// other transient failures end it at MaxConsecutivePollFailures; 429s are bounded by the throttle
// budget and the deadline instead.
func WaitForApproval(ios *utils.IOStreams, ac *client.AlpaconClient, id string, untilActive bool, interval, timeout time.Duration) (*wsapi.WorkSession, error) {
	return waitForApproval(context.Background(), ios, ac, id, untilActive, interval, timeout, "")
}

// waitForApproval is WaitForApproval ended early by ctx, which leaves the outcome open. signaled is
// the wait the caller already raised the local signal for, if any.
func waitForApproval(ctx context.Context, ios *utils.IOStreams, ac *client.AlpaconClient, id string, untilActive bool, interval, timeout time.Duration, signaled localsignal.Kind) (*wsapi.WorkSession, error) {
	start := time.Now()
	deadline := start.Add(timeout)
	// lastRefusal is the refusal (a 429 in practice) the latest poll got, if it
	// got one: a wait that times out on it keeps it behind the timeout, so its
	// hint still reaches the output.
	var lastRefusal error
	var last *wsapi.WorkSession
	timedOut := func() error {
		goal := waitGoal(last)
		if ctx.Err() != nil {
			return &pendingWaitError{message: "stopped waiting for " + goal, last: last}
		}
		return &pendingWaitError{message: fmt.Sprintf("timed out waiting for %s after %s", goal, timeout), hint: utils.RefusalHint(lastRefusal), last: last}
	}
	failures := 0
	throttles := 0
	budget := utils.NewThrottleBudget(timeout)
	lastStatus := ""
	for {
		requestCtx, cancel := context.WithDeadline(ctx, deadline) // a stalled response cannot outlast the wait
		s, err := wsapi.GetWorkSessionWithContext(requestCtx, ac, id)
		cancel()
		if utils.IsAgentBlocked(err) {
			return nil, fmt.Errorf("polling failed: %w", err)
		}
		if ctx.Err() != nil || err != nil && !time.Now().Before(deadline) {
			return nil, timedOut()
		}
		if err == nil && s.ID != id {
			return nil, errors.New("polling failed: the server answered for a different work session")
		}
		lastRefusal = nil
		if err != nil && utils.IsRefusalStatus(utils.HTTPStatusCode(err)) {
			lastRefusal = err
		}
		if err != nil {
			if !utils.IsTransientRequestError(err) {
				return nil, fmt.Errorf("polling failed: %w", err)
			}
			// A 429 means the server is answering, so it does not count toward the cap below; the
			// throttle budget and the deadline bound it instead, and it warns once rather than per
			// poll.
			if utils.HTTPStatusCode(err) == http.StatusTooManyRequests {
				delay := utils.NextPollBackoff(interval, throttles, utils.RetryAfter(err))
				throttles++
				budget.WarnThrottled(delay)
				if newDeadline, extended := budget.Extend(deadline, delay); extended {
					deadline = newDeadline
				}
				if !pollSleep(ctx, deadline, delay) {
					return nil, timedOut()
				}
				continue
			}
			failures++
			// The deadline outranks the cap: once the window is over, "timed out"
			// is the honest answer even when this poll also filled the cap.
			if !time.Now().Before(deadline) {
				return nil, timedOut()
			}
			if failures >= utils.MaxConsecutivePollFailures {
				// The session exists and is still pending, so exit on the pending contract like the
				// timeout: exit 1 reads as retryable, and an agent would create a second session.
				state := "is still pending"
				if reason := inactiveReason(last); reason != "" {
					state = reason
				}
				ios.Warning("Stopped waiting after %d failed polls (%s); the work session %s.", failures, err, state)
				return nil, &pendingWaitError{message: fmt.Sprintf("gave up after %d failed polls", failures), last: last}
			}
			ios.Warning("Poll failed (%s); still waiting.", err)
			if !pollSleep(ctx, deadline, utils.NextPollBackoff(interval, failures-1, utils.RetryAfter(err))) {
				return nil, timedOut()
			}
			continue
		}
		signaled = signalPending(ac, s, signaled)
		failures = 0
		throttles = 0
		// Only a status change is progress. Resetting on every successful poll would
		// re-earn the whole extension allowance from any non-429 response, leaving
		// the wait no ceiling but the extension count. The first status read is not
		// a change: nothing was observed before it, and the throttles that preceded
		// it are exactly what the allowance is meant to bound.
		if lastStatus != "" && s.Status != lastStatus {
			budget.Reset()
		}
		lastStatus = s.Status
		switch s.Status {
		case wsapi.StatusActive:
			return s, nil
		case wsapi.StatusApproved:
			if !untilActive {
				return s, nil
			}
		}
		if terminal := settledSession(s); terminal != nil {
			return nil, terminal
		}

		last = s
		goal := waitGoal(s)
		if s.Status == wsapi.StatusApproved {
			goal = "activation" // on an older server too, whose timeout keeps the approval wording
		}
		// Elapsed is measured from the start, since a 429's extension moves the deadline; the
		// window moves with it, or an extended wait would read as one that outran it.
		elapsed := time.Since(start)
		window := elapsed + time.Until(deadline)
		ios.Progress("Waiting for %s... (%s elapsed of %s)", goal, elapsed.Round(time.Second), window.Round(time.Second))
		if !pollSleep(ctx, deadline, utils.NextPollTick(interval, elapsed)) {
			return nil, timedOut()
		}
	}
}

// pollSleep waits want, capped at the time left before deadline, and reports whether the wait may
// go on; false means the window closed or ctx ended. A non-positive want sleeps the whole remainder.
func pollSleep(ctx context.Context, deadline time.Time, want time.Duration) bool {
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return false
	}
	step := min(remaining, want)
	if step <= 0 {
		step = remaining
	}
	timer := time.NewTimer(step)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
