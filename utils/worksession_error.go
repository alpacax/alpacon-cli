package utils

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/alpacax/alpacon-cli/pkg/aiagent"
)

// WorkSessionExitError names one of these operations in its diagnostic. Each is also the WorkSession
// scope that the operation requires.
const (
	OperationCommand = "command"
	OperationWebFTP  = "webftp"
	OperationWebsh   = "websh"
	OperationTunnel  = "tunnel"
	// OperationKube targets a cluster rather than a server: it needs a session
	// that holds the kube_read scope and targets that cluster.
	OperationKube = "kube_read"
)

// agentForbiddenScopes are the scopes an agent session cannot hold: an
// interactive terminal, and exec into a pod. kube_write is allowed.
var agentForbiddenScopes = []string{OperationWebsh, "kube_exec"}

// IsAgentForbiddenScope reports whether an agent session cannot hold scope.
func IsAgentForbiddenScope(scope string) bool {
	return slices.Contains(agentForbiddenScopes, scope)
}

// AgentSessionScope is the scope an agent session requests for operation. An
// agent cannot hold websh, so its work on the server runs through exec under
// the command scope instead.
func AgentSessionScope(operation string) string {
	if IsAgentForbiddenScope(operation) {
		return OperationCommand
	}
	return operation
}

type workSessionErrorJSON = JSONErrorEnvelope[workSessionErrorCtx]

// accountSessionCreateDescription is the account-not-approved refusal's
// pointer to a new session; the server's hint for that refusal already says
// to request a work session for the account, so workSessionGuidance drops it
// when a hint is there.
const accountSessionCreateDescription = "or create a session for this account"

type workSessionErrorCtx struct {
	AuthMethod         string   `json:"auth_method"`
	RequiredScope      string   `json:"required_scope"`
	TargetServers      []string `json:"target_servers"`
	CurrentWorksession *string  `json:"current_worksession"`
	// TargetClusters is set only for kube, whose target is a cluster; kube
	// keeps TargetServers an empty array so the field's type stays stable.
	TargetClusters []string      `json:"target_clusters,omitempty"`
	Created        []CreatedStep `json:"created,omitempty"` // what the refused operation already created
}

var workSessionReasonMap = map[string]string{
	WorkSessionRequired:             "no WorkSession selected for this shell",
	WorkSessionNotUsable:            "session is no longer usable",
	WorkSessionNotActive:            "selected session is not active",
	WorkSessionExpired:              "selected session has expired",
	WorkSessionScopeNotAllowed:      "session does not include this scope",
	WorkSessionServerNotAllowed:     "target server is not in this session",
	WorkSessionClusterNotAllowed:    "target cluster is not in this session",
	WorkSessionAssigneeMismatch:     "this session is assigned to another principal",
	WorkSessionAgentSessionRequired: "this CLI runs under an AI agent, and an AI agent cannot use a user session",
	WorkSessionAccountNotApproved:   "the command runs as an account the session was not approved for; a session runs only as the account named when it was created",
}

// WorkSessionReason is the diagnostic's reason line for a gate code, or "" for any other code.
func WorkSessionReason(code string) string {
	return workSessionReasonMap[code]
}

func isWorkSessionCode(code string) bool {
	_, ok := workSessionReasonMap[code]
	return ok
}

// deniedCommand is a command the server refused after it was submitted; its code is
// the command's own outcome, so a name shared with a gate code is not a gate refusal.
type deniedCommand interface {
	SubmittedCommandDenied() bool
}

// IsWorkSessionRefusal reports whether err is a WorkSession gate refusal, the error WorkSessionExitError turns into exit 3.
func IsWorkSessionRefusal(err error) bool {
	if err == nil || IsOutcomeUnknown(err) { // a refused redirect hop says nothing of the write before it
		return false
	}
	var denied deniedCommand
	if errors.As(err, &denied) && denied.SubmittedCommandDenied() {
		return false
	}
	code, _ := ParseErrorResponse(err)
	return isWorkSessionCode(code)
}

// WorkSessionExitError returns the exit-3 gate diagnostic, or nil when err is not a WorkSession gate
// refusal. target is what the operation names: a cluster for OperationKube, a server otherwise.
func WorkSessionExitError(err error, operation, target, authMethod, activeWS string) error {
	return WorkSessionExitErrorThen(err, operation, target, authMethod, activeWS, NextAction{})
}

// WorkSessionExitErrorThen is WorkSessionExitError with then as the last next action, the step
// that resumes the refused work once a session is in place.
func WorkSessionExitErrorThen(err error, operation, target, authMethod, activeWS string, then NextAction) error {
	return workSessionExitError(err, operation, target, authMethod, activeWS, false, then, func(code, hint string) []NextAction {
		return workSessionGuidance(code, operation, target, activeWS, hint)
	})
}

// WorkSessionReadExitError returns the exit-3 diagnostic for a refused read that sends no session.
// It lists then as the command the caller can run once read access is restored.
func WorkSessionReadExitError(err error, operation, authMethod string, then NextAction) error {
	return workSessionExitError(err, operation, "", authMethod, "", true, then, func(_, hint string) []NextAction {
		return readWorkSessionGuidance(hint)
	})
}

func workSessionExitError(err error, operation, target, authMethod, activeWS string, read bool, then NextAction, guidance func(code, hint string) []NextAction) error {
	if !IsWorkSessionRefusal(err) {
		return nil
	}
	code, _ := ParseErrorResponse(err)
	fields := SignalFields(err)
	if fields.Server == "" && operation != OperationKube {
		fields.Server = target
	}
	if fields.Session == "" {
		fields.Session = activeWS
	}
	SignalPaused(WithSignalFields(err, fields))
	hint := RefusalHint(err)
	e := &ExitError{
		Code:      ExitCodeWorkSessionDenied,
		msg:       "%s: %s",
		args:      []any{workSessionText(operation, code, read).message, err},
		followUps: true,
	}
	e.print = func(w io.Writer, s *IOStreams, printed *ExitError) {
		if s.IsJSON() {
			envelope := buildWorkSessionErrorEnvelope(code, operation, target, authMethod, activeWS, hint, read)
			envelope.NextActions = guidance(code, hint)
			if envelope.Context.Created = CreatedSteps(err); len(envelope.Context.Created) == 0 {
				envelope.Context.Created = printed.created
			}
			if HasRefusalOutcome(err) {
				envelope.Server = serverErrorFields(err)
				envelope.HTTPStatus = HTTPStatusCode(err)
				envelope.RetryAfter = retryAfterSeconds(RetryAfter(err))
				if outcome := refusalOutcome(err); outcome.executable() {
					envelope.NextActions = []NextAction{outcome.action(s.outputFlag)}
				}
			}
			if !then.isZero() {
				envelope.NextActions = append(envelope.NextActions, then)
			}
			envelope.NextActions = append(envelope.NextActions, printed.next...)
			envelope.Message = withOutputError(envelope.Message, printed.outputErr)
			PrintJSONError(w, envelope)
			return
		}
		_, _ = fmt.Fprintln(w, s.workSessionDiagnostic(code, operation, target, authMethod, activeWS, read, err, guidance(code, hint), then, printed.next))
	}
	return e
}

func buildWorkSessionDiagnostic(code, operation, target, authMethod, activeWS, hint string) string {
	return Stdio.workSessionDiagnostic(code, operation, target, authMethod, activeWS, false, nil, workSessionGuidance(code, operation, target, activeWS, hint), NextAction{}, nil)
}

func (s *IOStreams) workSessionDiagnostic(code, operation, target, authMethod, activeWS string, read bool, err error, next []NextAction, then NextAction, also []NextAction) string {
	text := workSessionText(operation, code, read)
	reason := text.reason
	authDisplay := authMethod
	if authMethod == "Browser login" {
		authDisplay = "Browser login (interactive)"
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "%s: %s\n", s.Red("Error"), text.message)
	fmt.Fprintln(&sb)
	fmt.Fprintf(&sb, "  %-14s: %s\n", "auth", authDisplay)
	fmt.Fprintf(&sb, "  %-14s: %s\n", "reason", reason)
	if operation != "" {
		fmt.Fprintf(&sb, "  %-14s: %s\n", "required scope", operation)
	}
	if target != "" {
		label := "target server"
		if operation == OperationKube {
			label = "target cluster"
		}
		fmt.Fprintf(&sb, "  %-14s: %s\n", label, target)
	}
	fmt.Fprintln(&sb)
	outcome := refusalOutcome(err)
	if outcome.executable() {
		s.PrintRefusalHints(&sb, err)
	} else {
		s.refusalOutcomeLines(&sb, outcome, "\n")
		fmt.Fprintln(&sb, "Next:")
		for _, action := range next {
			fmt.Fprintf(&sb, "  %s\n", action.PlainText())
		}
	}
	if !then.isZero() {
		fmt.Fprintf(&sb, "Then:\n  %s\n", then.PlainText())
	}
	if len(also) > 0 {
		fmt.Fprintln(&sb, "Also:")
		for _, action := range also {
			fmt.Fprintf(&sb, "  %s\n", action.PlainText())
		}
	}
	if read { // the session notes describe a request that carries one, which this read does not
		return strings.TrimSuffix(sb.String(), "\n")
	}
	fmt.Fprintln(&sb)
	if code == WorkSessionAgentSessionRequired {
		fmt.Fprintln(&sb, agentSessionNote(aiagent.FromEnvironment()))
	}
	fmt.Fprint(&sb, workSessionTokenNote(operation))
	return sb.String()
}

// workSessionText is the headline and reason of a refusal; a read of earlier work sends no session to fix.
func workSessionText(operation, code string, read bool) struct{ message, reason string } {
	if read {
		return struct{ message, reason string }{
			"the server's Work Session check blocked the request to read this command.",
			"this read request includes no Work Session, so the server evaluated it using this credential",
		}
	}
	return struct{ message, reason string }{workSessionMessage(operation), workSessionReasonMap[code]}
}

func workSessionMessage(operation string) string {
	if operation == OperationKube {
		return "opening a kube session requires a WorkSession in the active state that targets the cluster with the kube_read scope."
	}
	return fmt.Sprintf("the %s operation requires an active WorkSession with this authentication method.", operation)
}

// agentSessionNote tells a person taken for an agent which variables made the
// CLI think so, and how to get out of it.
func agentSessionNote(d aiagent.Detection) string {
	if !d.Detected() {
		return "Note: Not an AI agent? Run the command from your own terminal."
	}
	return fmt.Sprintf("Note: Detected AI agent %s. Not an AI agent? Unset those variables, or run the command from your own terminal.", d.Describe())
}

func workSessionTokenNote(operation string) string {
	switch operation {
	case OperationWebsh:
		return "Note: Tokens issued by Alpacon (service or personal API token) cannot open an interactive terminal; it needs " + LoginWithoutTokenHint + "."
	case OperationTunnel:
		return "Note: Tokens issued by Alpacon (service or personal API token) cannot open a tunnel; it needs " + LoginWithoutTokenHint + "."
	case OperationKube:
		return "Note: Tokens issued by Alpacon (service or personal API token) cannot open a kube session; it needs " + LoginWithoutTokenHint + "."
	}
	return "Note: Browser login and personal API tokens require an active, approved WorkSession. Service tokens use endpoint-specific authorization."
}

func buildWorkSessionErrorEnvelope(code, operation, target, authMethod, activeWS, hint string, read bool) workSessionErrorJSON {
	var ws *string
	if activeWS != "" {
		ws = &activeWS
	}
	return workSessionErrorJSON{
		OK:        false,
		ExitCode:  ExitCodeWorkSessionDenied,
		ErrorCode: code,
		Message:   workSessionText(operation, code, read).message,
		Reason:    workSessionText(operation, code, read).reason,
		Context: workSessionErrorCtx{
			AuthMethod: authMethod,
			// Kept even when empty so the JSON shape stays stable.
			RequiredScope:      operation,
			TargetServers:      targetServerList(operation, target),
			CurrentWorksession: ws,
			TargetClusters:     targetClusterList(operation, target),
		},
		NextActions: workSessionGuidance(code, operation, target, activeWS, hint),
	}
}

// workSessionGuidance is the Next list for a WorkSession refusal: the server's
// hint first, when the refusal carried one, then the actions built from the
// code. A code-built description that says what the hint says is dropped, and
// its command stays.
func workSessionGuidance(code, operation, target, activeWS, hint string) []NextAction {
	actions := workSessionNextActions(code, operation, target, activeWS)
	if hint == "" {
		if code == WorkSessionScopeNotAllowed {
			return append([]NextAction{{Description: "If the scope change is pending, wait for its approval."}}, actions...)
		}
		return actions
	}
	for i := range actions {
		if actions[i].Description == accountSessionCreateDescription {
			actions[i].Description = ""
		}
	}
	return append([]NextAction{{Description: hint}}, actions...)
}

// readWorkSessionGuidance answers a refused read of earlier work. The read sends no session, so creating or
// selecting one cannot change its answer; only another credential or the web console can.
func readWorkSessionGuidance(hint string) []NextAction {
	actions := []NextAction{{Description: "This request doesn't include a Work Session, so creating or selecting one won't change the result. Use a credential with permission to read the command, or check it in the Alpacon web console."}}
	if hint != "" {
		return append([]NextAction{{Description: hint}}, actions...)
	}
	return actions
}

func targetServerList(operation, target string) []string {
	if target == "" || operation == OperationKube {
		// Return an empty array (not nil) so the JSON field type stays a stable array.
		return []string{}
	}
	return []string{target}
}

func targetClusterList(operation, clusterName string) []string {
	if operation != OperationKube || clusterName == "" {
		return nil
	}
	return []string{clusterName}
}

// AgentSessionScopeHelp explains which command scopes to request before opening a session.
const AgentSessionScopeHelp = `If the task changes system files, packages or system services, or reads
protected files or logs, open the session with --scope command,sudo.
You can request the scope before you know the exact commands. If you know
them, name them with --sudo. Adding sudo later usually asks a person a second time.
If your account can do the whole task itself, such as editing its own files
or restarting its own user service, --scope command is enough.
Omit the leading sudo. Commas separate patterns, so skip --sudo for commands containing commas.`

func workSessionNextActions(code, operation, target, activeWS string) []NextAction {
	if operation == OperationKube {
		return kubeWorkSessionNextActions(code, target, activeWS)
	}
	serverArg := target
	if serverArg == "" {
		// Some call sites have no target server (e.g. exec logs); keep the suggestion runnable.
		serverArg = "<SERVER>"
	}
	createCmd := fmt.Sprintf(
		`alpacon work-session create --scope %s --server %s --expires-in 1h --purpose "<intent>" --use`,
		operation, serverArg,
	)
	agentScope := AgentSessionScope(operation)
	agentCreateCmd := fmt.Sprintf(
		`alpacon work-session create --scope %s --server %s --expires-in 1h --purpose "<intent>" --requester-type agent`,
		agentScope, serverArg,
	)
	// An agent runs gated work with --work-session <ID>, and websh work through exec instead.
	agentReuse := "prefixing the gated command with --work-session <ID>"
	agentNext := "prefix the gated command with --work-session <ID>"
	agentCreate := NextAction{Command: agentCreateCmd}
	if agentScope != operation {
		agentReuse = fmt.Sprintf("running the work with 'alpacon exec --work-session <ID>' (an agent session cannot hold %s)", operation)
		agentNext = fmt.Sprintf("run the work with 'alpacon exec --work-session <ID>'; an agent session cannot hold %s", operation)
		agentCreate.Description = "AI agent: " + agentNext
	}
	var scopeAdvice string
	if agentScope == OperationCommand {
		scopeAdvice = ". " + strings.ReplaceAll(AgentSessionScopeHelp, "\n", " ")
	}
	// Reuse an active session first, then create one. Humans attach with `use`; agents cannot, so
	// they pass --work-session <ID> to the gated command.
	createOrReuse := []NextAction{
		{Command: "alpacon work-session ls --status active", Description: "find an existing active session; AI agent: reuse it by " + agentReuse},
		{Command: "alpacon work-session use <ID>", Description: "human: attach an existing session (rejects agent sessions)"},
		{Command: createCmd, Description: "none active? create a new one (human)"},
		{Command: agentCreateCmd, Description: "none active? create a new one (AI agent; " + agentNext + ")" + scopeAdvice},
	}
	switch code {
	case WorkSessionAccountNotApproved:
		accountCreate := strings.Replace(createCmd, " --use", " --account <account>", 1)
		if aiagent.FromEnvironment().Detected() {
			accountCreate = agentCreateCmd + " --account <account>"
		}
		session, carried := workSessionFlag(activeWS)
		retry := NextAction{Command: "alpacon exec" + session + " -u <approved account> " + serverArg + " -- <command>", Description: "pass -u with the session's account (shown by 'alpacon work-session current')"}
		if operation == OperationTunnel {
			retry.Command = "alpacon tunnel" + session + " -u <approved account> " + serverArg + " -l <LOCAL_PORT> -r <REMOTE_PORT>"
		}
		if !carried {
			retry = describeOnly(retry, "the work session's ID")
		}
		return []NextAction{retry, {Command: accountCreate, Description: accountSessionCreateDescription}}
	case WorkSessionAgentSessionRequired:
		// The selected session is a person's; only an agent session serves an agent.
		return []NextAction{
			{Command: "alpacon work-session ls --status active --requester-type agent", Description: "find an active agent session; reuse it by " + agentReuse},
			{Command: agentCreateCmd, Description: "none active? create an agent session (" + agentNext + ")" + scopeAdvice},
		}
	case WorkSessionRequired:
		if operation == OperationCommand {
			createOrReuse[len(createOrReuse)-1].Description += ` For example, restart rsyslog after rotating logs with --scope command,sudo --sudo "systemctl restart rsyslog". Check application health with --scope command.`
		}
		return createOrReuse
	case WorkSessionNotActive:
		// Activation is approval/server-driven, not user-run; guide toward an active session.
		return append([]NextAction{
			{Command: "alpacon work-session current", Description: "pending/approved: wait until active; completed/revoked/cancelled: create or reuse below"},
		}, createOrReuse...)
	case WorkSessionExpired:
		return []NextAction{{Command: createCmd}, agentCreate}
	case WorkSessionAssigneeMismatch:
		// The session belongs to another principal; agents cannot `use`, so take the agent-aware
		// path.
		return createOrReuse
	case WorkSessionNotUsable:
		return createOrReuse
	default: // scope_not_allowed, server_not_allowed
		return []NextAction{{Command: createCmd}, agentCreate}
	}
}

// workSessionFlag names the refused command's session in a suggested retry, since an agent session cannot be
// attached with 'work-session use'; carried is false, with <ID> in the flag, when ShellWord refuses the ID.
func workSessionFlag(activeWS string) (flag string, carried bool) {
	if activeWS == "" {
		return "", true
	}
	if quoted, ok := ShellWord(activeWS); ok {
		return " --work-session " + quoted, true
	}
	return " --work-session <ID>", false
}

// describeOnly turns a step whose command needs a server value no shell word can carry into prose that names
// the command, so an agent running Command as written never runs a placeholder.
func describeOnly(action NextAction, value string) NextAction {
	return NextAction{Description: fmt.Sprintf("%s: run `%s`, filling in %s yourself, since the one the server returned cannot be passed as one shell word", action.Description, action.Command, value)}
}

// kubeWorkSessionNextActions suggests a session that targets the cluster with
// the kube_read scope. 'alpacon kube login' finds or creates one for a person; an
// agent session cannot be attached, so an agent creates its own and names it
// with --work-session.
func kubeWorkSessionNextActions(code, clusterName, activeWS string) []NextAction {
	cluster, clusterCarried := "<CLUSTER>", clusterName == ""
	if quoted, ok := ShellWord(clusterName); ok {
		cluster, clusterCarried = quoted, true
	}
	login := NextAction{
		Command:     "alpacon kube login " + cluster,
		Description: "find or create a work session for this cluster",
	}
	agentCreate := NextAction{
		Command:     fmt.Sprintf(`alpacon work-session create --scope kube_read --cluster %s --expires-in 1h --purpose "<intent>" --requester-type agent`, cluster),
		Description: fmt.Sprintf("AI agent: create an agent session (use --scope kube_read,kube_write when the work changes resources), then run `alpacon kube login %s --work-session <ID>`", cluster),
	}
	reuse := NextAction{
		Command:     "alpacon work-session ls --status active",
		Description: fmt.Sprintf("find an active session for this cluster; pass it with `alpacon kube login %s --work-session <ID>`", cluster),
	}
	if !clusterCarried {
		login, agentCreate = describeOnly(login, "the cluster's name"), describeOnly(agentCreate, "the cluster's name")
	}
	switch code {
	case WorkSessionAgentSessionRequired:
		// The selected session is a person's; only an agent session serves an agent.
		return []NextAction{
			{Command: "alpacon work-session ls --status active --requester-type agent", Description: reuse.Description},
			agentCreate,
		}
	case WorkSessionNotActive:
		// A cluster session is never the active one, so 'work-session current'
		// cannot show it; 'kube login' waits on one still pending approval.
		wait := NextAction{Command: fmt.Sprintf("alpacon kube login %s --work-session <ID>", cluster), Description: "pending/approved: waits until it is active; completed/revoked/cancelled: create or reuse below"}
		session, sessionCarried := workSessionFlag(activeWS)
		if activeWS != "" {
			wait.Command = "alpacon kube login " + cluster + session
		}
		switch {
		case !clusterCarried:
			wait = describeOnly(wait, "the cluster's name")
		case !sessionCarried:
			wait = describeOnly(wait, "the work session's ID")
		}
		return []NextAction{wait, reuse, login, agentCreate}
	case WorkSessionExpired:
		return []NextAction{login, agentCreate}
	default: // required, not_usable, assignee_mismatch, and the scope, cluster, server and account codes
		return []NextAction{reuse, login, agentCreate}
	}
}
