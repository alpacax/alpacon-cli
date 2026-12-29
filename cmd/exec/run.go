package exec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/alpacax/alpacon-cli/api/event"
	"github.com/alpacax/alpacon-cli/api/mfa"
	apiworksession "github.com/alpacax/alpacon-cli/api/worksession"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/cmd/worksession"
	"github.com/alpacax/alpacon-cli/pkg/localsignal"
	"github.com/alpacax/alpacon-cli/utils"
)

// sudoDenialLinePrefix is the sudo plugin's terminal denial line ("Alpacon denied this sudo
// command (CODE).") up to the code slot. Only this form reaches the terminal; the "Permission
// denied (CODE)" form goes to the audit log. Anchoring on the whole prefix keeps a command that
// prints "(SUDO_RISK_DENIED)" from forging a hint.
const sudoDenialLinePrefix = "Alpacon denied this sudo command ("

// sudoDenialCodelessLine is the denial line the agent emits when the plugin has no code to report.
// It is its own literal because the sanitizer drops a bad code with its parentheses, so no
// empty-slot form ever reaches the terminal.
const sudoDenialCodelessLine = "Alpacon denied this sudo command."

// sudoPresenceRequiredCode is the one denial code the CLI resolves in-flow, with an MFA step-up.
// The hint table and hasSudoPresenceDenial share it so a rename cannot silently stop the step-up.
const sudoPresenceRequiredCode = "SUDO_PRESENCE_REQUIRED"

const sudoPresenceGuidance = "sudo needs a recent MFA: complete a step-up, then re-run the command.\n"

// commandInlineCredentialMessage is the exec-facing error line for the
// server's inline-credential gate (utils.CommandInlineCredential).
const commandInlineCredentialMessage = "server rejected this command—the command line contains a credential"

const execUserRequiredHint = "Specify an execution user with -u USERNAME (and optionally -g GROUP), or use USERNAME@SERVER.\n%s"

// ExecInvocation and WebshInvocation are the two Invocation values (see the
// Invocation type below).
const (
	ExecInvocation  Invocation = "alpacon exec"
	WebshInvocation Invocation = "alpacon websh"
)

const approvalWaitMessage = "Waiting for approval in the Alpacon web console..."

const lateSudoApprovalMessage = "Approval was granted. Alpacon did not re-run the command."

const sudoGrantUsedMessage = "Another submission used this command's sudo approval, so this run stays denied. Ask the user before submitting it again."

const (
	// outcomePending covers every status that is not a decision, the absent
	// field included: a value nobody can read as an answer must not end a wait.
	outcomePending approvalOutcome = iota
	outcomeApproved
	// outcomeRejected and outcomeExpired both settle without a grant and both exit
	// ExitCodeNotApproved. They stay apart because the sentence the user reads
	// differs: one sends them back to the reviewer, the other to a fresh request.
	outcomeRejected
	outcomeExpired
	outcomeUsed // another submission took the grant; a re-run files a new request
)

var (
	errLateSudoApproval = errors.New("sudo approval observed at the wait deadline")
	errSudoGrantUsed    = errors.New("sudo approval used by another submission")
)

// approvalWaitPollInterval is the base gap of the --wait poll loop, whose ticks each read the
// command detail once; a var so tests can shorten it.
var approvalWaitPollInterval = 5 * time.Second

// Test seams so a unit test can drive the deadline/resume logic without real network I/O.
var (
	runPresenceStepUp     = RunExecWithPresenceStepUp
	streamApprovedCommand = event.StreamApprovedCommand
	mfaLinkByServerName   = mfa.GetMFALinkByServerNameWithContext
	getCommandByID        = event.GetCommandByIDWithContext
)

type sudoDenialEntry struct {
	code, guidance  string
	personClears    bool
	pendingApproval bool
	selfService     bool
}

const sudoPolicyCommaGuidance = `Commas separate patterns. For commands containing commas, skip this update.
If needed, request --scope command,sudo without --sudo and keep your other scopes.
Once active, run the command and let a person approve it if prompted.
If you already have both scopes, ask a person to add the exact command in the web console.
`

// sudoDenialHints maps a non-interactive sudo denial code to guidance. The codes mirror the
// server's by hand, which is why sudoDenialHint falls back to naming a code this table lacks.
// The table is the fallback for a server that sends no hint: the sudo plugin prints a server hint
// under the denial line, and such a line (serverHintFollows) gets no sentence from here.
//
// Codes are UPPERCASE because the plugin's sanitizer passes only [A-Z0-9_] into the denial line.
// Each hint stays at the category level; the server never sends the risk score or reasoning to a
// client.
//
// personClears marks the codes a person clears with an MFA step-up or a session edit; a
// pendingApproval code is one a person clears too, by approving it, and needs no personClears.
//
// pendingApproval marks the codes the server emits after creating an approval grant: the sudo call
// fails now, but a reviewer can still approve it. Flagging them here rather than in a second list
// keeps the hints and that code set from drifting apart. selfService narrows those to entries whose
// guidance names a way out other than waiting for a reviewer. pendingApprovalFailure prints only
// those, since its own message already says to re-run after approval, and pendingSudoDenial
// prefers them whatever the table order.
//
// The gates the server checks before judging the command lead the table, in the order it checks
// them, so output with denial lines from several sudo calls answers with the earliest gate. The
// order of the codes after them carries no meaning.
var sudoDenialHints = []sudoDenialEntry{
	{
		// Checked before the websh/command split, so it answers every surface. The server accepts
		// turning sudo with MFA on from the web console only, and a self-hosted server without MFA
		// sign-in refuses it there too, so the guidance names both routes.
		code: "WORKSPACE_SUDO_WITH_MFA_DISABLED",
		guidance: "sudo was denied: this workspace does not allow sudo with MFA at all, so no work session or policy can authorize it.\n" +
			"A workspace administrator can turn sudo with MFA on from the web console (Settings \u2192 Access control); the CLI cannot make this change.\n" +
			"On a self-hosted server without MFA sign-in this setting cannot be changed from the web console either; a server administrator has to change it.\n",
	},
	{
		// The server cannot run sudo MFA at all (typically self-hosted without
		// MFA sign-in), so a step-up would never complete.
		code: "SUDO_STEP_UP_UNAVAILABLE",
		guidance: "sudo was denied: sudo with MFA is not available on this server.\n" +
			"Use a work session whose policy allows the command without MFA, or ask an administrator.\n",
	},
	{
		// Nothing about the command line is wrong, so a re-run on a fresh
		// command is the only move.
		code:     "SUDO_SESSION_MISSING",
		guidance: "sudo was denied: the server could not match this sudo call to its command. Re-run the command; if it repeats, the agent and the server disagree about the command's state.\n",
	},
	{
		// Wording follows validateSessionForSudoUpdate in
		// cmd/worksession/worksession_update.go, which answers the same gap.
		code:         "WORK_SESSION_SCOPE_NOT_ALLOWED",
		personClears: true,
		guidance: "sudo was denied: your Work Session lacks the 'sudo' scope, which the server checks before evaluating any policy.\n" +
			"Update this session instead of opening another. --scope replaces the whole list, so name every scope you keep. Agents should pass SESSION_ID.\n" +
			"  alpacon work-session update [SESSION_ID] --scope command,sudo\n" +
			"Add --sudo with the full command and arguments, without the leading sudo.\n" +
			"Commas separate patterns. Omit --sudo for commands containing commas.\n" +
			"Adding a scope may require approval before it takes effect. If this scope change is already pending, wait for its approval before rerunning the command.\n" +
			"Next time, open with --scope command,sudo for system changes or protected reads. Name known commands with --sudo.\n",
	},
	{
		// A command with no requesting user, i.e. a service-token submission, which this deployment
		// does not elevate. Re-running it with the same token repeats the denial.
		code: "SUDO_COMMAND_NOT_AUTHORIZED",
		guidance: "sudo was denied: this command is not tied to an accountable user, so it cannot be elevated—a service token is not one on this deployment.\n" +
			"Sign in with " + utils.LoginWithoutTokenHint + ", then re-run the command under that login.\n",
	},
	{
		code:         "SUDO_NO_WORKSESSION_POLICY",
		personClears: true,
		guidance: "sudo was denied: this command is not covered by a session-authorized sudo policy in your work session.\n" +
			"Add it and re-run (omit SESSION_ID to use the active session):\n" +
			"  alpacon work-session update [SESSION_ID] --sudo \"<command without sudo>\"\n" +
			"The addition may require approval before it takes effect.\n" +
			sudoPolicyCommaGuidance,
	},
	{
		// An MFA step-up does not resolve this one—only a session-authorized
		// sudo policy does—so it stays out of the step-up path.
		code:         "SUDO_POLICY_MFA_REQUIRED",
		personClears: true,
		guidance: "sudo was denied: a policy covers this command but requires MFA, which a non-interactive command cannot complete.\n" +
			"Cover it with a session-authorized sudo policy and re-run (omit SESSION_ID to use the active session):\n" +
			"  alpacon work-session update [SESSION_ID] --sudo \"<command without sudo>\"\n" +
			"The addition may require approval before it takes effect.\n" +
			sudoPolicyCommaGuidance,
	},
	{
		code:         sudoPresenceRequiredCode,
		personClears: true,
		guidance:     sudoPresenceGuidance,
	},
	{
		code:            "SUDO_APPROVAL_REQUIRED",
		guidance:        "sudo needs approval: an approval request was created. Re-run after a reviewer approves it.\n",
		pendingApproval: true,
	},
	{
		// Restating the session's purpose does not clear this: the server queues that edit for an
		// approval of its own, so the reviewer is the only way out and the entry is not selfService.
		code: "SUDO_INTENT_DEVIATION",
		guidance: "sudo needs approval: Alpacon found that the command falls outside your Work Session's stated purpose, so an approval request was created. Re-run after a reviewer approves it.\n" +
			"If the session's stated purpose understated the work, it can be restated, but that edit is itself queued for approval and is not a way around the reviewer.\n",
		pendingApproval: true,
	},
	{
		code:     "SUDO_RISK_DENIED",
		guidance: "sudo was denied by runtime risk assessment; this command is not permitted as submitted.\n",
	},
}

// Invocation names the command the user ran, so a hint can show an example
// they can copy without translating it first. A defined type rather than a
// bare string, so an arbitrary string variable cannot reach it without a
// conversion that names the intent. Websh command mode reaches this package
// through RemoteExecArgs.InvokedAs; the zero value renders as exec.
type Invocation string

// approvalOutcome is what the wait loop reads off a command's sudo grant
// status: keep waiting, take the grant, or stop because none is coming.
type approvalOutcome int

// approvalPoll is one read of the grant a denial left behind. held is the
// detail's own answer, nil included: a null held does not end the wait.
type approvalPoll struct {
	outcome   approvalOutcome
	requestID string
	held      *utils.HeldRequest
	grant     event.SudoGrantWire
	rejected  *event.CommandRejectedError
}

// commandRun submits one command and streams it to completion. The retry,
// presence step-up and approval-wait layers take one so they serve the generic
// lane and the verified file lane alike: the lane is decided once, by whoever
// builds the closure, and a re-run after MFA or approval is the same
// closure called again.
type commandRun func() error

type commandStream interface {
	RunCommand(serverName, command, username, groupname string, env map[string]string, workSessionID, purpose string, out io.Writer) error
	RunFileCommand(serverName string, file event.FileExecution, username, groupname, workSessionID, purpose string, out io.Writer) error
	Close()
}

var newCommandStream = func(ac *client.AlpaconClient) commandStream { return event.NewCommandStream(ac) }

// approvalOutcomeOf reads a command detail's sudo grant status into a decision
// the wait loop can switch on. authorized is the only grant; rejected, expired
// and used are settled without one. Everything else—an in-progress status,
// an empty string, or the field's absence on an older server—keeps waiting.
func approvalOutcomeOf(status *string) approvalOutcome {
	if status == nil {
		return outcomePending
	}
	switch *status {
	case "authorized":
		return outcomeApproved
	case "rejected":
		return outcomeRejected
	case "expired":
		return outcomeExpired
	case "used":
		return outcomeUsed
	default:
		return outcomePending
	}
}

// denialCodePresent reports whether output holds the plugin's full denial line for code, trailing
// period included, never a bare "(CODE)" token, so a command printing the token cannot forge a
// match. Every code-specific detector routes through here, and denialCodes scans for the same
// sudoDenialLinePrefix, so the two agree on the line.
func denialCodePresent(output, code string) bool {
	return strings.Contains(output, sudoDenialLinePrefix+code+").")
}

// serverHintFollows reports whether the line after an occurrence of
// denialLine in output is the server's hint, which the sudo plugin prints
// right under the denial line when the server sent one. A line counts when it
// has the shape the plugin's sanitizer leaves it in: non-empty, at most
// utils.MaxServerHintBytes, and free of control characters. Its wording and
// punctuation are the server's and are not checked. Another denial line does
// not count (one command line can run several sudo calls), and neither does
// sudo's own error, which follows the denial line on a host where the PAM
// module, not the plugin, decided.
//
// From a server that sends no hint, the command's own output landing on that
// line passes for one and withholds the local sentence. That is accepted: it
// costs only guidance, never a step-up or a wait, since nothing else is keyed
// on this.
func serverHintFollows(output, denialLine string) bool {
	rest := output
	for {
		_, after, found := strings.Cut(rest, denialLine)
		if !found {
			return false
		}
		rest = after
		_, next, ok := strings.Cut(after, "\n")
		if !ok {
			continue
		}
		line, _, _ := strings.Cut(next, "\n")
		if isServerHintLine(strings.TrimSuffix(line, "\r")) {
			return true
		}
	}
}

// isServerHintLine reports whether line has the shape serverHintFollows
// accepts as the server's hint.
func isServerHintLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || len(trimmed) > utils.MaxServerHintBytes {
		return false
	}
	if utils.SanitizeTerminalText(trimmed) != trimmed {
		return false
	}
	// Every line the plugin opens with this words a denial, coded or not.
	if strings.HasPrefix(trimmed, strings.TrimSuffix(sudoDenialCodelessLine, ".")) {
		return false
	}
	return !strings.HasPrefix(trimmed, "sudo:") && !strings.HasPrefix(trimmed, "sudo-rs:")
}

// denialHintLine labels guidance—a table entry's or the unknown-code
// fallback's—as the user-facing hint.
func denialHintLine(ios *utils.IOStreams, guidance string) string {
	return fmt.Sprintf("%s %s", ios.Yellow("Hint:"), guidance)
}

// sudoGrantReport drops the grant keys when no denial filed an approval and neither holds a value;
// beside a filed approval a null stays, since it tells the caller to ask.
func sudoGrantReport(wire event.SudoGrantWire, output string) *utils.SudoGrant {
	category, approval := sudoDenialCategory(output)
	if !approval && isNullOrAbsent(wire.Status) && isNullOrAbsent(wire.Held) {
		wire = event.SudoGrantWire{}
	}
	if wire.Status == nil && wire.Held == nil && category == "" {
		return nil
	}
	return &utils.SudoGrant{Status: wire.Status, Reason: wire.Reason, Held: wire.Held, Category: category}
}

// sudoDenialCategory prefers a denial that filed an approval: held and sudo_grant_status describe that one.
func sudoDenialCategory(output string) (category string, approval bool) {
	var newestApproval, newestOther string
	for _, code := range denialCodes(output) {
		i := slices.IndexFunc(sudoDenialHints, func(h sudoDenialEntry) bool { return h.code == code })
		switch {
		case i < 0:
		case sudoDenialHints[i].pendingApproval:
			newestApproval = code
		case sudoDenialHints[i].personClears:
			newestOther = code
		}
	}
	if newestApproval != "" {
		return newestApproval, true
	}
	return newestOther, false
}

// denialCodes returns output's denial codes oldest first, only in the plugin's sanitized shape so a
// code prints verbatim.
func denialCodes(output string) []string {
	const maxCodeLen = 63 // the plugin's code buffer holds 64 bytes, NUL included
	var codes []string
	rest := output
	for {
		_, after, found := strings.Cut(rest, sudoDenialLinePrefix)
		if !found {
			return codes
		}
		rest = after
		// Keep scanning past a malformed slot rather than giving up on the
		// output: a command that prints a look-alike line of its own would
		// otherwise suppress the hint for the real denial that follows it.
		code, _, closed := strings.Cut(rest, ").")
		if closed && len(code) <= maxCodeLen && isSanitizedDenialCode(code) {
			codes = append(codes, code)
		}
	}
}

// isSanitizedDenialCode reports whether code has the [A-Z0-9_] shape
// that the plugin's sanitizer emits. Anything else in that slot came from the
// command's own output, so it must never be echoed back into a hint.
func isSanitizedDenialCode(code string) bool {
	if code == "" {
		return false
	}
	for _, r := range code {
		if (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' {
			return false
		}
	}
	return true
}

// sudoDenialHint returns guidance for a non-interactive sudo denial in output, or "" when there is
// none. A code with no table entry still gets a hint naming it: nothing keeps the table in sync
// with the server, and "" would hide the drift. A denial with no code gets a thinner hint pointing
// at the console. Whichever line answers, a server hint under it (serverHintFollows) makes the
// answer "".
func sudoDenialHint(ios *utils.IOStreams, output string) string {
	if guidance := sudoDenialGuidance(output); guidance != "" {
		return denialHintLine(ios, guidance)
	}
	return ""
}

// sudoDenialAction is guidance as one next_actions entry.
func sudoDenialAction(guidance string) utils.NextAction {
	return utils.NextAction{Description: strings.Join(strings.Fields(guidance), " ")}
}

// isPendingApprovalAdvice reports whether action tells the caller to wait for a reviewer.
func isPendingApprovalAdvice(action utils.NextAction) bool {
	return slices.ContainsFunc(sudoDenialHints, func(h sudoDenialEntry) bool {
		return h.pendingApproval && action.Description == sudoDenialAction(h.guidance).Description
	})
}

func sudoDenialGuidance(output string) string {
	for _, h := range sudoDenialHints {
		if denialCodePresent(output, h.code) {
			if serverHintFollows(output, sudoDenialLinePrefix+h.code+").") {
				return ""
			}
			return h.guidance
		}
	}
	if codes := denialCodes(output); len(codes) > 0 {
		code := codes[0]
		if serverHintFollows(output, sudoDenialLinePrefix+code+").") {
			return ""
		}
		return fmt.Sprintf(
			"sudo was denied (%s). This version of the CLI has no guidance for that code—the server may be newer than the CLI.\n"+
				"Read the denial in the Alpacon console (web), and update the CLI so a later run explains it.\n", code)
	}
	// No code slot to anchor on, so a command printing the same sentence in its own
	// output gets the hint too. Accepted: this branch only prints a fixed line—a
	// forged match reaches no step-up, no --wait loop, and echoes nothing the
	// command chose. Anchoring harder re-opens the silent denial this closes.
	if strings.Contains(output, sudoDenialCodelessLine) {
		if serverHintFollows(output, sudoDenialCodelessLine) {
			return ""
		}
		return "sudo was denied without an error code to explain why.\n" +
			"Read the denial in the Alpacon console (web).\n"
	}
	return ""
}

// hasSudoPresenceDenial reports whether output carries the non-interactive sudo
// presence denial (SUDO_PRESENCE_REQUIRED), the only denial the CLI can resolve
// in-flow via an MFA step-up.
func hasSudoPresenceDenial(output string) bool {
	return denialCodePresent(output, sudoPresenceRequiredCode)
}

// hasSudoApprovalDenial reports whether output carries a denial that left an approval request in
// flight (a pendingApproval code in sudoDenialHints). It matches the plugin's exact denial line, so
// a command printing the token cannot forge a pending signal or start a --wait.
func hasSudoApprovalDenial(ios *utils.IOStreams, output string) bool {
	_, pending := pendingSudoDenial(ios, output)
	return pending
}

// pendingSudoDenial reports whether output carries a pendingApproval code, and returns guidance
// only for a selfService entry, since the caller's pending message already says to re-run after
// approval.
//
// It scans the pendingApproval codes itself rather than using sudoDenialHint, which answers with
// the earliest code in the table: with several sudo calls on one line, that may be a terminal code
// that played no part in the pending classification. A selfService entry wins over any other
// pending code whatever the table order, since its guidance is the only one the user can act on.
//
// A server hint under that entry's denial line withholds the guidance; pending is unaffected.
func pendingSudoDenial(ios *utils.IOStreams, output string) (hint string, pending bool) {
	for _, h := range sudoDenialHints {
		if h.pendingApproval && h.selfService && denialCodePresent(output, h.code) {
			if serverHintFollows(output, sudoDenialLinePrefix+h.code+").") {
				return "", true
			}
			return denialHintLine(ios, h.guidance), true
		}
	}
	for _, h := range sudoDenialHints {
		if h.pendingApproval && denialCodePresent(output, h.code) {
			return "", true
		}
	}
	return "", false
}

// isCommandInlineCredentialError reports whether err carries the server's inline-credential gate
// code (utils.CommandInlineCredential): the submitted content—the command line, or the verified
// file's content on the --file lane—held a credential such as a -p/--password flag, a KEY=VALUE
// secret or a user:pass@host string, so the server refused it before it ran.
func isCommandInlineCredentialError(err error) bool {
	code, _ := utils.ParseErrorResponse(err)
	return code == utils.CommandInlineCredential
}

// credentialInlineExample renders the --env line for invokedAs. The two commands
// take the remote command differently: only exec has the -- separator
// (cmd/exec/parse.go), while websh takes it as one quoted argument.
func credentialInlineExample(invokedAs Invocation) string {
	if invokedAs == WebshInvocation {
		return string(WebshInvocation) + ` --env="SECRET_NAME" db-server '<command>'`
	}
	return string(ExecInvocation) + ` --env="SECRET_NAME" db-server -- <command>`
}

// credentialInlineHint returns the actionable guidance printed alongside
// commandInlineCredentialMessage. It never echoes the rejected command
// line—only fixed guidance naming --env—so it cannot leak the credential it is
// warning about. invokedAs picks the example; empty falls back to exec.
func credentialInlineHint(ios *utils.IOStreams, invokedAs Invocation) string {
	return fmt.Sprintf(
		"%s move the secret to --env instead (its value is read from your shell, so it never appears on the command line the server stores):\n"+
			"  %s\n",
		ios.Yellow("Hint:"), credentialInlineExample(invokedAs))
}

func credentialInlineAction(invokedAs Invocation) utils.NextAction {
	return utils.NextAction{
		Command: credentialInlineExample(invokedAs),
		Description: "Replace SECRET_NAME with the environment variable that holds the secret, db-server with the target server, " +
			"and <command> with the remote command without the secret. --env reads the value from your shell. " +
			"Keep the other flags of the original run, such as -u, -g, --work-session and user@.",
	}
}

// inlineCredentialActions puts local ahead of the server's own next actions. It returns nil, leaving
// only those, when err keeps its own wording or carries a step to run.
func inlineCredentialActions(err error, local utils.NextAction) []utils.NextAction {
	if utils.KeepsOwnWording(err) || utils.HasExecutableRefusalStep(err) {
		return nil
	}
	return append([]utils.NextAction{local}, utils.RefusalNextActions(err)...)
}

// RunExecWithPresenceStepUp runs a command via RunCommandWithRetry and, when it is denied for a
// missing recent MFA (SUDO_PRESENCE_REQUIRED) on an interactive terminal, offers an MFA step-up
// and retries once. A non-interactive human gets the verification link for out-of-band MFA.
// Agent mode carries the link, or that MFA is already fresh, in the denial for commandResultFailure
// to render as a next action.
// Interactive websh keeps its own sudo MFA flow.
func RunExecWithPresenceStepUp(ios *utils.IOStreams, ac *client.AlpaconClient, serverName, command, username, groupname string, env map[string]string, selection *worksession.Selection, purpose string, out io.Writer) error {
	return runWithPresenceStepUp(ios, ac, serverName, func() error {
		return RunCommandWithRetry(ac, serverName, command, username, groupname, env, selection, purpose, out)
	})
}

// runWithPresenceStepUp is RunExecWithPresenceStepUp over a commandRun.
func runWithPresenceStepUp(ios *utils.IOStreams, ac *client.AlpaconClient, serverName string, run commandRun) error {
	err := run()
	// A real presence denial exits non-zero, so require a RemoteCommandError as well as the line: a
	// command that prints the line and succeeds must not trigger a step-up and a re-run.
	var remoteErr *event.RemoteCommandError
	if !errors.As(err, &remoteErr) || !hasSudoPresenceDenial(remoteErr.Output) {
		return err
	}

	if ios.AgentMode() {
		fetch := func(ctx context.Context) (string, error) { return mfaLinkByServerName(ctx, ac, serverName) }
		link, linkErr := mfa.LinkForAgent(ac, fetch)
		if linkErr != nil {
			return err
		}
		return &sudoPresenceLink{error: err, url: link} // no link: the probe found MFA already fresh
	}
	if !utils.IsInteractiveShell() {
		printPresenceStepUpLink(ios, ac, serverName)
		return err
	}

	if stepErr := mfa.StepUpForSudo(ac, serverName); stepErr != nil {
		ios.Warning("MFA step-up did not complete: %s", stepErr)
		return err
	}

	// Presence is fresh—retry once. Any remaining denial falls through to the
	// static hint in commandResultFailure.
	return run()
}

// sudoPresenceLink carries the browser handoff, or with no url an MFA already fresh, while
// preserving the remote command's failure.
type sudoPresenceLink struct {
	error
	url string
}

func (e *sudoPresenceLink) Unwrap() error { return e.error }

// nextAction reads err, the failure that carries e, for how to run the command again.
func (e *sudoPresenceLink) nextAction(err error) utils.NextAction {
	if e.url == "" {
		return utils.MFAFreshAction(err, 0)
	}
	return utils.NextAction{URL: e.url, Description: utils.MFALinkDescription}
}

// printPresenceStepUpLink prints the verification link for a non-interactive presence denial, so a
// human reading the logs can complete MFA out of band and re-run. A link that cannot be fetched is
// dropped silently; the static denial hint carries the actionable part.
func printPresenceStepUpLink(ios *utils.IOStreams, ac *client.AlpaconClient, serverName string) {
	url, err := mfaLinkByServerName(context.Background(), ac, serverName)
	if err != nil {
		return
	}
	ios.Info("MFA verification link (open in a browser):\n  %s", url)
}

// approvalDenialOutput returns the output of a denial that left an approval request in flight: a
// RemoteCommandError whose output holds the plugin's denial line for a pendingApproval code.
// Requiring the error keeps a command that prints the line and succeeds from passing for one. It
// returns the output so a caller needing the code does not restate the rule.
func approvalDenialOutput(ios *utils.IOStreams, err error) (string, bool) {
	var remoteErr *event.RemoteCommandError
	if !errors.As(err, &remoteErr) || !hasSudoApprovalDenial(ios, remoteErr.Output) {
		return "", false
	}
	return remoteErr.Output, true
}

// isApprovalDenial reports whether err is a denial with an approval request in flight.
func isApprovalDenial(ios *utils.IOStreams, err error) bool {
	_, ok := approvalDenialOutput(ios, err)
	return ok
}

// settledApprovalDenial turns a sudo denial whose own detail already reads rejected, expired or
// used into the not-approved failure, and returns any other err unchanged.
func settledApprovalDenial(ios *utils.IOStreams, err error) error {
	remoteErr, ok := errors.AsType[*event.RemoteCommandError](err)
	if !ok || !isApprovalDenial(ios, err) {
		return err
	}
	var status *string
	if json.Unmarshal(remoteErr.SudoGrant.Status, &status) != nil {
		return err // absent, or a shape this CLI cannot read as an answer
	}
	report := sudoGrantReport(remoteErr.SudoGrant, remoteErr.Output)
	switch outcome := approvalOutcomeOf(status); outcome {
	case outcomeRejected, outcomeExpired:
		return utils.WithSudoGrant(&event.CommandRejectedError{
			Username:        remoteErr.Username,
			ConsoleURL:      remoteErr.ConsoleURL,
			WorkSessionID:   remoteErr.WorkSessionID,
			CommandID:       remoteErr.CommandID,
			SudoGrant:       true,
			Expired:         outcome == outcomeExpired,
			SudoGrantReason: remoteErr.SudoGrant.EndReason(),
		}, report)
	case outcomeUsed:
		return sudoGrantUsedFailure(report)
	default:
		return err
	}
}

func sudoGrantUsedFailure(report *utils.SudoGrant) error {
	return utils.NewEnvelopeExitErrorWithCode(utils.ExitCodeNotApproved, "command",
		utils.WithSudoGrant(errSudoGrantUsed, report), "%s", sudoGrantUsedMessage)
}

// pollApprovalOnce reads the grant the denial left behind. The command it names
// already ran and was blocked, so this is a status read, not a re-attempt.
func pollApprovalOnce(ctx context.Context, ac *client.AlpaconClient, cmdID string) (approvalPoll, error) {
	details, err := getCommandByID(ctx, ac, cmdID)
	if err != nil {
		return approvalPoll{outcome: outcomePending}, err
	}
	requestID := ""
	if details.SudoApprovalRequestID != nil {
		requestID = *details.SudoApprovalRequestID
	}
	grant := approvalOutcomeOf(details.SudoGrantStatus)
	rejected := details.Rejection()
	rejected.CommandID = cmdID
	rejected.SudoGrant = grant == outcomeRejected || grant == outcomeExpired
	rejected.Expired = grant == outcomeExpired
	rejected.SudoGrantReason = details.SudoGrant.EndReason()
	outcome := grant
	if details.IsRejected() && (rejected.Cause != "" || grant != outcomeExpired) {
		outcome = outcomeRejected
	}
	return approvalPoll{outcome: outcome, requestID: requestID, held: details.Held, grant: details.SudoGrant, rejected: rejected}, nil
}

// RunExecWithApprovalWait runs a command via RunExecWithPresenceStepUp and, when it is denied with
// an approval request in flight and waitTimeout is positive, polls the command's detail until the
// request is granted, refused, expired or used by another submission, or the timeout elapses. A
// job the server parked at awaiting_approval is instead streamed once approved. With no positive
// waitTimeout, or on a terminal denial, it returns the first err unchanged, except that a denial whose
// approval is already settled without a grant returns the not-approved failure in either case.
//
// A poll that never reached the server is not an answer: the loop backs off. A timeout, a run of
// failed polls, or a fatal 4xx on the read returns the denial that opened the wait with the last
// approval details read, so the caller still exits on the pending contract.
//
// The poll reads sudo_grant_status rather than re-submitting the command, since a re-run shares the
// open request but never reports its status.
func RunExecWithApprovalWait(ios *utils.IOStreams, ac *client.AlpaconClient, serverName, command, username, groupname string, env map[string]string, selection *worksession.Selection, purpose string, waitTimeout time.Duration, out io.Writer) error {
	return runWithApprovalWait(ios, ac, func() error {
		return utils.WithSignalFields(runPresenceStepUp(ios, ac, serverName, command, username, groupname, env, selection, purpose, out), localsignal.Fields{Argv0: localsignal.Argv0(command), Server: serverName, Account: username, Session: selection.ID()})
	}, waitTimeout, out)
}

// RunFileExecWithApprovalWait is RunExecWithApprovalWait for the verified file
// lane. Only the submission differs—the file object in place of a command
// line—so the presence step-up, the approval wait and the re-run after a grant
// are the same layers the generic lane runs through.
func RunFileExecWithApprovalWait(ios *utils.IOStreams, ac *client.AlpaconClient, serverName string, file event.FileExecution, username, groupname string, selection *worksession.Selection, purpose string, waitTimeout time.Duration, out io.Writer) error {
	return runWithApprovalWait(ios, ac, func() error {
		err := runWithPresenceStepUp(ios, ac, serverName, func() error {
			// Attempts share one stream: an MFA wait resubmits every second, and a stream each would open an event session and WebSocket each time.
			stream := newCommandStream(ac)
			defer stream.Close()
			return runWithRetry(ac, serverName, selection, func() error {
				return stream.RunFileCommand(serverName, file, username, groupname, selection.ID(), purpose, out)
			})
		})
		return utils.WithSignalFields(err, localsignal.Fields{Argv0: localsignal.Argv0(file.Path), Server: serverName, Account: username, Session: selection.ID()})
	}, waitTimeout, out)
}

// runWithApprovalWait is RunExecWithApprovalWait over a commandRun: run is the
// first attempt and, once a reviewer grants the request, the re-run.
func runWithApprovalWait(ios *utils.IOStreams, ac *client.AlpaconClient, run commandRun, waitTimeout time.Duration, out io.Writer) (result error) {
	var fields localsignal.Fields
	runAttempt := func() error {
		err := run()
		err = utils.WithSignalFields(err, utils.SignalFields(err), ac)
		fields = utils.SignalFields(err)
		return settledApprovalDenial(ios, err)
	}
	err := runAttempt()
	var announcedID string
	defer func() {
		// Some steps only warn about a failed request, so the refusal of a blocked AI agent is
		// taken from the client. A finished command keeps its outcome: RemoteExec adds the refusal.
		if blocked := ac.AgentBlock(); blocked != nil && !commandFinished(result) && !reportsAgentBlock(result) {
			result = blocked
		}
		if _, handled := errors.AsType[*utils.ExitError](result); handled {
			return
		}
		result = utils.WithSignalFields(result, fields, ac)
		utils.SignalRefusal(result)
		if announcedID == "" {
			return
		}
		pending, _ := errors.AsType[*event.PendingApprovalError](result)
		denial, _ := errors.AsType[*event.RemoteCommandError](result)
		if (pending != nil && pending.CommandID == announcedID) || (denial != nil && denial.CommandID == announcedID) {
			result = utils.MarkApprovalSignaled(result)
		}
	}()

	if waitTimeout <= 0 {
		return err
	}
	started := time.Now()
	deadline := started.Add(waitTimeout)
	budget := utils.NewThrottleBudget(waitTimeout)
	waitIfHeld := func(current error) error {
		pending, ok := errors.AsType[*event.PendingApprovalError](current)
		if !ok || time.Until(deadline) <= 0 || apiworksession.IsEndedStatus(pending.WorkSessionStatus) {
			return current
		}
		utils.SignalApprovalPending(current, fields)
		announcedID = pending.CommandID
		printWaitHint(ios, pending) // before the wait, since an approved command reports only its own result
		return settledApprovalDenial(ios, waitForHeldCommand(ios, ac, pending, out, deadline))
	}

	current := waitIfHeld(err)
	denial, ok := errors.AsType[*event.RemoteCommandError](current)
	if !ok || denial.CommandID == "" || !isApprovalDenial(ios, current) || time.Until(deadline) <= 0 {
		return current
	}
	utils.SignalApprovalPending(current, fields)
	announcedID = denial.CommandID
	current = waitForSudoGrant(ios, ac, runAttempt, current, denial, started, &deadline, budget)
	return waitIfHeld(current)
}

// commandFinished reports whether err is the outcome of a command that ran to its end. A command whose
// sudo a person could still clear is not finished: its guidance is to act and run it again.
func commandFinished(err error) bool {
	if err == nil {
		return true
	}
	if ended, ok := errors.AsType[*event.RemoteCommandError](err); ok {
		category, _ := sudoDenialCategory(ended.Output)
		return category == ""
	}
	_, ended := errors.AsType[*event.CommandStatusError](err)
	return ended
}

// warnOfLaterBlock warns when a request sent after a command finished with result was refused because
// the AI agent is blocked. It goes ahead of the command's own report, whose JSON object ends stderr.
func warnOfLaterBlock(ios *utils.IOStreams, stderr io.Writer, ac *client.AlpaconClient, result error) {
	if blocked := ac.AgentBlock(); blocked != nil && !reportsAgentBlock(result) {
		ios.FprintWarning(stderr, "The command finished, but a later request was refused, so its output may be incomplete: %s.", blocked)
	}
}

// reportsAgentBlock reports whether err already says the AI agent is blocked.
func reportsAgentBlock(err error) bool {
	if utils.IsAgentBlocked(err) {
		return true
	}
	if ended, ok := errors.AsType[*event.RemoteCommandError](err); ok {
		return event.BlockTermination(ended.ErrorPhase, ended.DenialCode) != ""
	}
	ended, ok := errors.AsType[*event.CommandStatusError](err)
	return ok && event.BlockTermination(ended.ErrorPhase, ended.DenialCode) != ""
}

func waitForHeldCommand(ios *utils.IOStreams, ac *client.AlpaconClient, pending *event.PendingApprovalError, out io.Writer, deadline time.Time) error {
	waiting := "Waiting for approval in the Alpacon web console (output streams once approved)..."
	if pending.AssigneeConfirms() {
		waiting = "Waiting for the assignee's confirmation in the Alpacon web console (output streams once confirmed)..."
	}
	if pending.WorkSessionStatus == apiworksession.StatusPaused {
		action := "approval"
		if pending.AssigneeConfirms() {
			action = "the assignee's confirmation"
		}
		waiting = fmt.Sprintf("Waiting for %s in the Alpacon web console; an authorized person must also select Resume for the paused Work Session...", action)
	}
	spinner := utils.NewSpinner(waiting)
	spinner.Start()
	defer spinner.Stop()
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return pending
	}
	finishHints := printHintsDuringWait(ios, pending)
	streamErr := streamApprovedCommand(ac, pending, spinner.StopWriter(out), remaining)
	finishHints()
	if latest, ok := errors.AsType[*event.PendingApprovalError](streamErr); ok && latest != pending {
		mergePendingApprovalMetadata(latest, pending)
	}
	return streamErr
}

func waitForSudoGrant(ios *utils.IOStreams, ac *client.AlpaconClient, run commandRun, pendingDenial error, denialErr *event.RemoteCommandError, waitStarted time.Time, deadline *time.Time, budget *utils.ThrottleBudget) error {
	spinner := utils.NewSpinner(approvalWaitMessage)
	spinner.Start()
	// Every return below stops the spinner before it writes, for output ordering; this backstops
	// paths added later. Stop on a stopped spinner is a no-op.
	defer spinner.Stop()

	started := time.Now()
	timer := time.NewTimer(time.Until(*deadline))
	defer timer.Stop()
	poll := time.NewTimer(approvalWaitPollInterval)
	defer poll.Stop()
	failures := 0
	throttles := 0
	lastRequestID := ""
	// lastHeld follows the latest read, including null; lastDeadline retains the
	// latest non-null hold for the post-approval re-run.
	lastHeld := denialErr.Held
	lastGrant := denialErr.SudoGrant
	lastDeadline := denialErr.Held
	// lastRefusal is the refusal (a 429 in practice) the latest status read got,
	// if it got one, so a wait that times out on it still prints its hint.
	var lastRefusal error
	timedOut := func() error {
		spinner.Stop()
		ios.Warning("%s", utils.HintOnly(fmt.Sprintf("Approval wait timed out after %s; the command is still pending.", time.Since(waitStarted).Round(time.Second)), lastRefusal))
		return pendingWithApprovalDetails(pendingDenial, lastRequestID, lastHeld, lastGrant)
	}
	for {
		select {
		case <-timer.C:
			return timedOut()
		case <-poll.C:
			if time.Until(*deadline) <= 0 {
				return timedOut()
			}
			ctx, cancel := context.WithDeadline(context.Background(), *deadline)
			read, err := pollApprovalOnce(ctx, ac, denialErr.CommandID)
			cancel()
			if utils.IsAgentBlocked(err) {
				spinner.Stop()
				return err
			}
			if err == nil { // a read that lands past the deadline still names where the request stands
				if read.requestID != "" {
					lastRequestID = read.requestID
				}
				lastHeld, lastGrant = read.held, read.grant
			}
			if (err != nil || read.outcome == outcomePending) && time.Until(*deadline) <= 0 {
				return timedOut()
			}
			lastRefusal = nil
			if err != nil && utils.IsRefusalStatus(utils.HTTPStatusCode(err)) {
				lastRefusal = err
			}
			switch {
			case err != nil && isPollFailure(err):
				// A 429 means the server is answering, so it does not count toward the failure cap;
				// the throttle budget and the deadline bound it.
				if utils.HTTPStatusCode(err) == http.StatusTooManyRequests {
					delay := utils.NextPollBackoff(approvalWaitPollInterval, throttles, utils.RetryAfter(err))
					throttles++
					budget.WarnThrottled(delay)
					if newDeadline, extended := budget.Extend(*deadline, delay); extended {
						*deadline = newDeadline
						// No drain before Reset: under this module's Go 1.23+ timer
						// semantics the channel is unbuffered and a receive after Stop
						// is guaranteed to block, so the drain could only hang.
						timer.Stop()
						timer.Reset(time.Until(*deadline))
					}
					poll.Reset(delay)
					continue
				}
				failures++
				if failures >= utils.MaxConsecutivePollFailures {
					spinner.Stop()
					// The approval request is still open, so exit on the pending contract: exit 1
					// reads as retryable, and a re-run never sees the open request's status.
					ios.Warning("Approval wait gave up after %d failed polls (%s); the command is still pending.", failures, err)
					return pendingWithApprovalDetails(pendingDenial, lastRequestID, lastHeld, lastGrant)
				}
				poll.Reset(utils.NextPollBackoff(approvalWaitPollInterval, failures-1, utils.RetryAfter(err)))
				continue
			case err != nil:
				spinner.Stop()
				// A fatal 4xx on the status read says nothing about the still-open request, so exit
				// on the pending contract as above.
				ios.Warning("Approval status read failed (%s); the command is still pending.", err)
				return pendingWithApprovalDetails(pendingDenial, lastRequestID, lastHeld, lastGrant)
			}
			failures = 0
			throttles = 0
			// No budget reset: reading a still-pending grant is not progress, so the allowance
			// lasts the whole wait; resetting per poll would re-earn it on any non-429 response.
			if read.held != nil {
				lastDeadline = read.held
			}
			// held never ends the wait; it is only carried.
			switch read.outcome {
			case outcomeApproved:
				spinner.Stop()
				if time.Until(*deadline) <= 0 {
					return utils.NewEnvelopeExitErrorWithCode(utils.ExitCodeGeneralError, "command", errLateSudoApproval,
						"%s Re-run the command manually.", lateSudoApprovalMessage)
				}
				return runAfterApproval(ios, run, lastDeadline)
			case outcomeRejected, outcomeExpired:
				spinner.Stop()
				// Settled without a grant; CommandRejectedError carries it to ExitCodeNotApproved.
				return utils.WithSudoGrant(read.rejected, sudoGrantReport(read.grant, denialErr.Output))
			case outcomeUsed:
				spinner.Stop()
				return sudoGrantUsedFailure(sudoGrantReport(read.grant, denialErr.Output))
			}
			// A fixed gap over a 30m wait outspends the server's service-token
			// throttle, so the gap widens as the wait ages.
			poll.Reset(utils.NextPollTick(approvalWaitPollInterval, time.Since(started)))
		}
	}
}

// A second denial does not start another wait; the grant may have expired
// or been spent by another attempt.
func runAfterApproval(ios *utils.IOStreams, run commandRun, held *utils.HeldRequest) error {
	err := run()
	_, pending := errors.AsType[*event.PendingApprovalError](err)
	switch {
	case isApprovalDenial(ios, err) && held.Expired():
		ios.Warning("The approval deadline (%s) has passed and the command was denied again. Re-run the command to request a new approval.", held.ExpiresAt.Format(time.RFC3339))
	case isApprovalDenial(ios, err):
		ios.Warning("The approval was granted but the command was denied again; the grant appears already used or expired. Re-run the command to request approval again.")
	case pending:
		ios.Warning("The approval was granted, but it did not cover this run; the server is holding the command for a new approval.")
	}
	return err
}

// Copy the caller's denial so attaching the latest approval details does not mutate it.
func pendingWithApprovalDetails(denial error, requestID string, held *utils.HeldRequest, grant event.SudoGrantWire) error {
	var remoteErr *event.RemoteCommandError
	if !errors.As(denial, &remoteErr) || (requestID == "" && held == remoteErr.Held && grant.Equal(remoteErr.SudoGrant)) {
		return denial
	}
	withDetails := *remoteErr
	if requestID != "" {
		withDetails.ApprovalRequestID = requestID
	}
	withDetails.Held = held
	withDetails.SudoGrant = grant
	return &withDetails
}

// isPollFailure reports whether a status read carried no usable answer: a network error, an
// undecodable body, or a retryable HTTP status (any but a fatal 4xx). Being liberal costs only a
// tick, since the poll reads the command detail and never re-runs the command.
//
// *url.Error satisfies net.Error, so one errors.As covers dial and round-trip failures. The json
// errors cover a body that would not decode: a proxy error page under a JSON content type, or a
// drifted response shape.
func isPollFailure(err error) bool {
	if err == nil {
		return false
	}
	if status := utils.HTTPStatusCode(err); status != 0 {
		return !utils.IsFatalClientError(status)
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var syntaxErr *json.SyntaxError
	if errors.As(err, &syntaxErr) {
		return true
	}
	var typeErr *json.UnmarshalTypeError
	return errors.As(err, &typeErr)
}

// purposeDemandFailure reports a command the gate parked for its purpose and
// returns its exit, or nil when err is something else.
//
// It never waits, not even under --wait. --wait exists because an approval is
// somebody else's to give and the caller can only block; a purpose demand is
// this caller's own to answer, and the window is about a minute, so blocking
// would spend the command's single chance on sleep. It runs ahead of
// pendingApprovalFailure because a parked command has no approval request yet:
// reporting one would name a queue nobody has been added to.
func purposeDemandFailure(ios *utils.IOStreams, err error) error {
	var purposeErr *event.AwaitingPurposeError
	if !errors.As(err, &purposeErr) {
		return nil
	}
	ios.PrintPurposeDemand(
		utils.PurposeDemandLead, purposeErr.CommandID, purposeErr.ExpiresAt,
	)
	return utils.NewSilentExitError(utils.ExitCodePurposeRequired)
}

// pendingApprovalFailure reports a command still pending human approval—a job the server parked at
// awaiting_approval (PendingApprovalError) or a sudo denial with an approval request in
// flight—and returns ExitCodePendingApproval, or nil when err is neither.
// A sudo denial's approval request id comes from a --wait poll (pendingWithApprovalDetails), else
// from held. The sudo-denial path repeats the invoked command (reRunHint), and a held
// command line the server reads as a script also gets its --file --from-server form
// (fileSuggestionAction), or, when the server sent none and says the line carries a script
// body, the --upload --file template (scriptBodyAction).
func pendingApprovalFailure(ios *utils.IOStreams, stderr io.Writer, err error, parsed RemoteExecArgs) error {
	var pendingErr *event.PendingApprovalError
	if errors.As(err, &pendingErr) {
		if status := pendingErr.CommandStatus; pendingErr.Approved || (status != "" && !event.IsAwaitingApprovalStatus(status)) {
			return undeliveredFailure(ios, pendingErr)
		}
		utils.SignalApprovalPending(err, commandSignalFields(err, parsed))
		var extra []utils.NextAction
		namesEndedSession := parsed.WorkSessionID != "" && apiworksession.IsEndedStatus(pendingErr.WorkSessionStatus)
		if !namesEndedSession {
			if action, ok := fileSuggestionAction(parsed, pendingErr.FileSuggestion); ok {
				extra = append(extra, action)
			} else if pendingErr.FileSuggestion == nil {
				// A file suggestion this CLI cannot render is still the server's answer.
				if action, ok := scriptBodyAction(parsed, pendingErr.ScriptBodySuggestion); ok {
					extra = append(extra, action)
				}
			}
		}
		message := "Approval required—this command is held for human approval in the Alpacon web console. " +
			"It runs automatically once approved."
		if pendingErr.AssigneeConfirms() {
			message = "Confirmation required—this command is held for the work session assignee's own confirmation, not for an approver. " +
				"The assignee must confirm or reject it in the Alpacon web console. " +
				"It runs automatically once confirmed."
		}
		message = withSessionResumeGuidance(message, pendingErr)
		ios.PrintPendingApprovalAwaitingWithError(
			message,
			"", // the command detail carries no approval request id
			utils.WithSignalFields(pendingErr, utils.SignalFields(err)), // keeps the client's console origin
			heldJobAction(pendingErr.CommandID, pendingErr.WorkSessionStatus),
			utils.NextAction{}, // retry: a re-run would submit it again
			extra...,
		)
		if !ios.IsJSON() { // the envelope carries it under server
			printWaitHint(ios, pendingErr)
		}
		return utils.NewSilentExitError(utils.ExitCodePendingApproval)
	}
	output, ok := approvalDenialOutput(ios, err)
	if !ok {
		return nil
	}
	utils.SignalApprovalPending(err, commandSignalFields(err, parsed))
	// This returns before commandResultFailure, so a self-service way out would otherwise never
	// reach the user.
	if hint, _ := pendingSudoDenial(ios, output); hint != "" {
		_, _ = fmt.Fprint(stderr, hint)
	}
	requestID := ""
	var grant *utils.SudoGrant
	var remoteErr *event.RemoteCommandError
	if errors.As(err, &remoteErr) {
		requestID = remoteErr.ApprovalRequestID
		if requestID == "" && remoteErr.Held != nil {
			requestID = remoteErr.Held.ApprovalRequest
		}
		grant = sudoGrantReport(remoteErr.SudoGrant, remoteErr.Output)
	}
	ios.PrintSudoPendingApproval(
		"Approval required—a human must approve this sudo command in the Alpacon web console. "+
			"Re-run after approval. Next time, run sudo commands with 'alpacon exec --wait' (or --wait-approval DURATION for a longer wait) from the start to block until they are approved.",
		requestID,
		grant,
		reRunHint(parsed),
		utils.RefusalNextActions(err)...,
	)
	return utils.NewSilentExitError(utils.ExitCodePendingApproval)
}

// printWaitHint prints the server's hint for a held command, once per run.
func printWaitHint(ios *utils.IOStreams, pending *event.PendingApprovalError) {
	if pending.Hint == "" || pending.HintShown {
		return
	}
	pending.HintShown = true
	ios.Hint(pending.Hint)
}

// printHintsDuringWait prints each new hint the wait on pending reads. The returned function ends
// that and records the last hint on pending; a read that lands later prints nothing.
func printHintsDuringWait(ios *utils.IOStreams, pending *event.PendingApprovalError) (finish func()) {
	var mu sync.Mutex
	last, finished := pending.Hint, false
	shown := map[string]bool{last: pending.HintShown}
	pending.OnHint = func(hint string) {
		mu.Lock()
		show := !finished && !shown[hint]
		if !finished {
			shown[hint], last = true, hint
		}
		mu.Unlock()
		if show { // outside the lock: a blocked stderr must not hold up the end of the wait
			ios.Hint(hint)
		}
	}
	return func() {
		mu.Lock()
		defer mu.Unlock()
		finished = true
		pending.Hint, pending.HintShown = last, shown[last]
	}
}

// heldJobAction replaces the advice to re-run with --wait, which would submit a held command twice.
func heldJobAction(commandID, sessionStatus string) utils.NextAction {
	if apiworksession.IsEndedStatus(sessionStatus) {
		return utils.ExecLogsAction(commandID, "Check the held command's status. It can't run because its Work Session has ended")
	}
	return utils.ExecLogsWaitAction(commandID, "Wait for the held command to be decided; running the command again would submit it a second time")
}

func undeliveredFailure(ios *utils.IOStreams, pending *event.PendingApprovalError) error {
	// Without earlier reads, logs treats an error without a phase as a command failure unless the detail says approved.
	followable := (event.IsUndispatchedStatus(pending.CommandStatus) || pending.VerificationStatus == "approved") && !apiworksession.IsEndedStatus(pending.WorkSessionStatus)
	state := "has not started yet"
	switch {
	case pending.Approved:
		state = "was approved and has not started yet"
	case pending.CommandStatus == "verifying":
		state = "is still being verified"
	}
	return notStarted(ios, pending.CommandID, pending, followable, state)
}

// approvedNotStarted reports a command read between its approval and its run.
func approvedNotStarted(ios *utils.IOStreams, commandID string, pending *event.PendingApprovalError, confirmed bool) error {
	return notStarted(ios, commandID, pending, confirmed, "was approved and has not started yet")
}

func notStarted(ios *utils.IOStreams, commandID string, pending *event.PendingApprovalError, confirmed bool, state string) error {
	sessionStatus := pending.WorkSessionStatus
	read := utils.ExecLogsAction(commandID, "Check the command's status again shortly")
	if confirmed {
		read = utils.ExecLogsWaitAction(commandID, "Wait for the command to run")
	}
	actions := []utils.NextAction{read}
	switch resume := resumeActions(pending); {
	case resume != nil:
		actions = append(actions, resume...)
	case apiworksession.IsEndedStatus(sessionStatus):
		actions = append(actions, utils.NextAction{Description: "The command cannot run in its ended work session; if it is still needed, submit it again in an active work session."})
	case sessionStatus != "" && sessionStatus != apiworksession.StatusActive:
		actions = append(actions, utils.NextAction{Description: "Check the command and work session in the Alpacon web console; the command cannot run unless its work session is active."})
	}
	ios.PrintPendingOutcomeWithError(
		fmt.Sprintf("Command %s %s; its run is still unresolved.", utils.SanitizeTerminalText(commandID), state),
		pending, actions...,
	)
	return utils.NewSilentExitError(utils.ExitCodePendingApproval)
}

// resumeActions names the Resume step an approved command still needs, definite or conditional on the pause.
func resumeActions(pending *event.PendingApprovalError) []utils.NextAction {
	switch {
	case pending.WorkSessionStatus == apiworksession.StatusPaused:
		return []utils.NextAction{{Description: "An authorized person must select Resume for the paused Work Session in the Alpacon web console before the command can run."}}
	case pending.WorkSessionStatus == "" && pending.SessionMayBePaused():
		return []utils.NextAction{{Description: "If the Work Session is still paused, an authorized person must select Resume in the Alpacon web console before the command can run."}}
	}
	return nil
}

func mergePendingApprovalMetadata(latest, known *event.PendingApprovalError) {
	latest.WorkSessionPaused = latest.WorkSessionPaused || known.WorkSessionPaused
	if latest.WorkSessionID == "" {
		latest.WorkSessionID = known.WorkSessionID
	}
	if latest.WorkSessionStatus == "" && apiworksession.IsEndedStatus(known.WorkSessionStatus) {
		latest.WorkSessionStatus = known.WorkSessionStatus // an ended session never becomes active again
	} else if latest.WorkSessionStatus == "" { // any other status may have changed, so it only makes a pause possible
		latest.SessionPausedEarlier = latest.SessionPausedEarlier || known.WorkSessionStatus == apiworksession.StatusPaused ||
			(known.WorkSessionStatus == "" && known.SessionPausedEarlier)
		latest.PauseEnded = latest.PauseEnded || (known.WorkSessionPaused && known.WorkSessionStatus == apiworksession.StatusActive) || // the marked pause had ended
			(known.WorkSessionStatus == "" && known.PauseEnded)
	}
	if latest.ConsoleURL == "" {
		latest.ConsoleURL = known.ConsoleURL
	}
	if latest.ApprovalLane == "" {
		latest.ApprovalLane = known.ApprovalLane
	}
	if !latest.HasCommandDetails() && latest.FileSuggestion == nil && latest.ScriptBodySuggestion == nil {
		latest.FileSuggestion = known.FileSuggestion
		latest.ScriptBodySuggestion = known.ScriptBodySuggestion
	}
	if !latest.HasCommandDetails() && latest.Hint == "" {
		latest.Hint = known.Hint
	}
	latest.HintShown = known.HintShown && latest.Hint == known.Hint
}

func withSessionResumeGuidance(message string, pending *event.PendingApprovalError) string {
	status := pending.WorkSessionStatus
	if apiworksession.IsEndedStatus(status) {
		return fmt.Sprintf("Command held—the work session has ended (%s). This command cannot run in that session. Check the command and work session in the Alpacon web console.", status)
	}
	if status != "paused" && (status != "" || !pending.SessionMayBePaused()) {
		return message
	}
	lead := "Approval required—this command is held for human approval in the Alpacon web console. "
	if pending.AssigneeConfirms() {
		lead = "Confirmation required—this command is held for the work session assignee's own confirmation, not for an approver. "
	}
	if status == "paused" {
		return lead + "The work session is paused. Approval or confirmation alone will not run this command; " +
			"an authorized person must also select Resume in the Alpacon web console."
	}
	return lead + "Approval or confirmation alone will not run this command while the work session is paused. " +
		"If it is still paused, an authorized person must select Resume in the Alpacon web console."
}

// RunCommandWithRetry streams a command and handles submission retries on one event stream.
// It reads selection before every attempt so a settled WorkSession reaches the resend.
func RunCommandWithRetry(ac *client.AlpaconClient, serverName, command, username, groupname string, env map[string]string, selection *worksession.Selection, purpose string, out io.Writer) error {
	stream := newCommandStream(ac)
	defer stream.Close()
	return runWithRetry(ac, serverName, selection, func() error {
		return stream.RunCommand(serverName, command, username, groupname, env, selection.ID(), purpose, out)
	})
}

// runWithRetry is RunCommandWithRetry over a commandRun.
// Attempts share one stream so retries do not open another event session and WebSocket.
func runWithRetry(ac *client.AlpaconClient, serverName string, selection *worksession.Selection, run commandRun) error {
	err := run()
	if propagated, ok := propagateCommandError(err); ok {
		return propagated
	}
	if err != nil {
		err = utils.HandleCommonErrors(err, serverName, selection.Offer(mfa.ErrorCallbacks(ac, run)))
		// RetryOperation may surface a propagated error; re-check after HandleCommonErrors.
		if propagated, ok := propagateCommandError(err); ok {
			return propagated
		}
		if err != nil {
			return fmt.Errorf("failed to execute command on '%s' server: %w", serverName, err)
		}
	}
	return nil
}

// commandResultFailure reports a failed run and returns its exit, or nil when err is nil. Output is
// streamed to stdout during execution; on a remote failure the error carries that output, used
// here only to surface the sudo-denial hint (not re-printed). invokedAs names the command the user
// ran so a hint can quote it; empty falls back to exec.
func commandResultFailure(ios *utils.IOStreams, stderr io.Writer, err error, invokedAs Invocation) error {
	if exitErr, ok := errors.AsType[*utils.ExitError](err); ok {
		return exitErr
	}

	if err == nil {
		return nil
	}
	if remoteErr, ok := errors.AsType[*event.RemoteCommandError](err); ok {
		failure := func() utils.Failure {
			result := remoteFailure(remoteErr.ReportedExitCode, remoteErr.ErrorPhase, remoteErr.DenialCode, remoteErr.Output, "" /* status */)
			result.SudoGrant = sudoGrantReport(remoteErr.SudoGrant, remoteErr.Output)
			if link, ok := errors.AsType[*sudoPresenceLink](err); ok {
				if link.url == "" { // MFA is fresh, so the step-up guidance no longer applies
					stepUp := strings.Join(strings.Fields(sudoPresenceGuidance), " ")
					result.NextActions = slices.DeleteFunc(result.NextActions, func(a utils.NextAction) bool { return a.Description == stepUp })
				}
				result.NextActions = append(result.NextActions, link.nextAction(err))
			}
			return result
		}
		return utils.NewFailureExitErrorFunc(remoteErr.ExitCode(), failure, func(w io.Writer, s *utils.IOStreams) {
			_, _ = fmt.Fprint(w, remoteFailureReport(s, remoteErr))
		})
	}
	if clientTimeout, ok := errors.AsType[*event.ClientTimeoutError](err); ok {
		return clientTimeoutFailure(clientTimeout)
	}
	if statusErr, ok := errors.AsType[*event.CommandStatusError](err); ok {
		failure := func() utils.Failure {
			return remoteFailure(statusErr.ReportedExitCode, statusErr.ErrorPhase, statusErr.DenialCode, statusErr.Output, statusErr.Status)
		}
		return utils.NewFailureExitErrorFunc(utils.ExitCodeGeneralError, failure, func(w io.Writer, s *utils.IOStreams) {
			exitErr, _ := utils.NewExitError("%s", err).(*utils.ExitError)
			s.FprintExitError(w, exitErr)
		})
	}
	if pollFailure, ok := errors.AsType[*event.CommandPollError](err); ok {
		return commandPollFailure(ios, stderr, err, pollFailure)
	}
	if rejected, ok := errors.AsType[*event.CommandRejectedError](err); ok {
		// Final for this command line: a retry is refused again or files another approval request.
		return commandRejectionFailure(ios, stderr, err, rejected)
	}
	if isCommandInlineCredentialError(err) {
		return codedRefusalWithExit(ios, stderr, utils.ExitCodeGeneralError, "command", err, commandInlineCredentialMessage,
			credentialInlineHint(ios, invokedAs), inlineCredentialActions(err, credentialInlineAction(invokedAs)))
	}
	return utils.NewExitError("%s", err)
}

// commandPollFailure points at the job rather than a retry, which could run the
// command twice. A server hint prints beside the action, since it cannot replace it.
func commandPollFailure(ios *utils.IOStreams, stderr io.Writer, err error, failure *event.CommandPollError) error {
	message := strings.TrimRight(utils.SanitizeTerminalText(failure.Error()), ".")
	logs := utils.ExecLogsAction(failure.CommandID, "check the command before running it again")
	next := []utils.NextAction{logs}
	if utils.IsAgentBlocked(err) {
		next = nil // the refusal says to stop
	}
	utils.SignalPaused(err)
	if ios.IsJSON() {
		ios.FprintFailureJSON(stderr, utils.Failure{ExitCode: 1, Operation: "command", Err: err, Message: message + ".", NextActions: next})
		return utils.NewSilentExitError(utils.ExitCodeGeneralError)
	}
	_, _ = fmt.Fprintf(stderr, "%s: %s.\n", ios.Red("Error"), message)
	if len(next) > 0 && !utils.HasExecutableRefusalStep(err) {
		_, _ = fmt.Fprint(stderr, denialHintLine(ios, logs.PlainText()+"\n"))
	}
	ios.PrintRefusalHints(stderr, err)
	return utils.NewSilentExitError(utils.ExitCodeGeneralError)
}

func commandRejectionFailure(ios *utils.IOStreams, stderr io.Writer, err error, rejected *event.CommandRejectedError) error {
	actions := rejected.NextActions()
	if len(actions) == 0 {
		return envelopeFailure(ios, stderr, rejected.ExitCode(), "command", err, rejected.Error())
	}
	return codedRefusalWithExit(ios, stderr, rejected.ExitCode(), "command", err, rejected.Error(), denialHintLine(ios, actions[0].PlainText()+"\n"), actions)
}

func remoteFailure(remoteExitCode *int, errorPhase, denialCode, output, status string) utils.Failure {
	if message := event.BlockTermination(errorPhase, denialCode); message != "" {
		return utils.Failure{
			ErrorCode:      utils.ErrorCodeRemoteCommandFailed,
			Message:        message,
			Operation:      "command",
			RemoteExitCode: remoteExitCode,
		}
	}
	status = utils.SanitizeTerminalText(status)
	message := "the remote command failed"
	switch {
	case errorPhase != "":
		phase, desc := sanitizedPhaseParts(errorPhase)
		message = fmt.Sprintf("[%s] %s", phase, desc)
		if status != "" {
			message += fmt.Sprintf(" (status=%s)", status)
		}
	case status != "":
		message = "the command failed with status " + status
	case remoteExitCode != nil && *remoteExitCode != 0: // "exited with status 0" would read as success
		message = fmt.Sprintf("the remote command exited with status %d", *remoteExitCode)
	}
	var actions []utils.NextAction
	if hint := event.PhaseHint(errorPhase); hint != "" {
		actions = append(actions, utils.NextAction{Description: hint})
	}
	if guidance := sudoDenialGuidance(output); guidance != "" {
		actions = append(actions, sudoDenialAction(guidance))
	}
	return utils.Failure{
		ErrorCode:      utils.ErrorCodeRemoteCommandFailed,
		Message:        message,
		Operation:      "command",
		RemoteExitCode: remoteExitCode,
		NextActions:    actions,
	}
}

// remoteFailureReport is what commandResultFailure writes to stderr for a command that failed on
// the server: the outcome line, then the sudo denial guidance when the output needs one.
func remoteFailureReport(ios *utils.IOStreams, remoteErr *event.RemoteCommandError) string {
	if line := blockTerminationLine(ios, remoteErr.ErrorPhase, remoteErr.DenialCode); line != "" {
		return line
	}
	return remoteCommandOutcome(ios, remoteErr) + sudoDenialHint(ios, remoteErr.Output)
}

// blockTerminationLine is event.BlockTermination as a stderr line, or "".
func blockTerminationLine(ios *utils.IOStreams, phase, denialCode string) string {
	message := event.BlockTermination(phase, denialCode)
	if message == "" {
		return ""
	}
	return fmt.Sprintf("%s: %s\n", ios.Red("Error"), message)
}

// codedRefusal is the one way out for a server refusal the CLI has a
// sentence for: under --output json the envelope carries the server's code and
// the message; table mode prints the red Error line and the hint. Returns exit 1, or 2 for a usage
// error. The server's hint, when err carries one, takes the place of the local hint.
func codedRefusal(ios *utils.IOStreams, stderr io.Writer, operation string, err error, message, hint string) error {
	return codedRefusalWithExit(ios, stderr, utils.ExitCodeGeneralError, operation, err, message, hint, nil)
}

// codedRefusalWithExit is codedRefusal with a chosen exit code and the envelope's
// next_actions; table mode prints no actions, so hint should spell them out.
func codedRefusalWithExit(ios *utils.IOStreams, stderr io.Writer, code int, operation string, err error, message, hint string, actions []utils.NextAction) error {
	if usage := usageFailure(ios, stderr, code, operation, err, message+"."); usage != nil {
		return usage
	}
	utils.SignalPaused(err)
	if ios.IsJSON() {
		ios.FprintFailureJSON(stderr, utils.Failure{ExitCode: code, Operation: operation, Err: err, Message: message + ".", NextActions: actions})
		return utils.NewSilentExitError(code)
	}
	_, _ = fmt.Fprintf(stderr, "%s: %s.\n", ios.Red("Error"), message)
	if utils.HasRefusalOutcome(err) {
		if !utils.HasExecutableRefusalStep(err) && utils.RefusalHint(err) == "" && hint != "" {
			_, _ = fmt.Fprint(stderr, hint)
		}
		ios.PrintRefusalHints(stderr, err)
	} else if guidance := codedRefusalHint(ios, err, hint); guidance != "" {
		_, _ = fmt.Fprint(stderr, guidance)
	}
	return utils.NewSilentExitError(code)
}

// envelopeFailure reports err under message with exit code: the envelope carries err's code and
// hints, and table mode prints the Error line and err's hints.
func envelopeFailure(ios *utils.IOStreams, stderr io.Writer, code int, operation string, err error, message string) error {
	if usage := usageFailure(ios, stderr, code, operation, err, message); usage != nil {
		return usage
	}
	utils.SignalPaused(err)
	if ios.IsJSON() {
		ios.FprintFailureJSON(stderr, utils.Failure{ExitCode: code, Operation: operation, Err: err, Message: message})
		return utils.NewSilentExitError(code)
	}
	_, _ = fmt.Fprintf(stderr, "%s: %s\n", ios.Red("Error"), utils.SanitizeTerminalBlockKeepingTabs(message))
	ios.PrintRefusalHints(stderr, err)
	return utils.NewSilentExitError(code)
}

// usageFailure turns a failure that would exit 1 into the usage error it is when err is one, as
// utils.ExitIfUsageError does, and returns nil otherwise.
func usageFailure(ios *utils.IOStreams, stderr io.Writer, code int, operation string, err error, message string) error {
	if code != utils.ExitCodeGeneralError || !utils.IsUsageError(err) {
		return nil
	}
	if ios.IsJSON() {
		ios.FprintFailureJSON(stderr, utils.Failure{ExitCode: utils.ExitCodeUsageError, ErrorCode: utils.ErrorCodeUsage, Operation: operation, Message: message})
		return utils.NewSilentExitError(utils.ExitCodeUsageError)
	}
	return utils.NewUsageExitError("%s", message)
}

// codedRefusalHint is the hint codedRefusal prints: the server's, when
// err carries one, otherwise the local one it was given.
func codedRefusalHint(ios *utils.IOStreams, err error, local string) string {
	if serverHint := utils.RefusalHint(err); serverHint != "" {
		return denialHintLine(ios, serverHint+"\n")
	}
	return local
}

// propagateCommandError preserves completed diagnostics and command states
// that the caller must handle without retrying the submission.
func propagateCommandError(err error) (error, bool) {
	if exitErr, ok := errors.AsType[*utils.ExitError](err); ok {
		return exitErr, true
	}
	if phased, ok := asPhasedError(err); ok {
		return phased, true
	}
	var pending *event.PendingApprovalError
	if errors.As(err, &pending) {
		return pending, true
	}
	// The purpose demand is the caller's to answer, so it must reach
	// purposeDemandFailure intact rather than be retried as a transport failure.
	var purposeDemand *event.AwaitingPurposeError
	if errors.As(err, &purposeDemand) {
		return purposeDemand, true
	}
	var pollFailure *event.CommandPollError
	if errors.As(err, &pollFailure) {
		return pollFailure, true
	}
	return nil, false
}

// asPhasedError unwraps err to a RemoteCommandError or ClientTimeoutError.
func asPhasedError(err error) (error, bool) {
	if err == nil {
		return nil, false
	}
	var remoteErr *event.RemoteCommandError
	if errors.As(err, &remoteErr) {
		return remoteErr, true
	}
	var clientTimeout *event.ClientTimeoutError
	if errors.As(err, &clientTimeout) {
		return clientTimeout, true
	}
	return nil, false
}

// clientTimeoutFailure reports a wait the CLI gave up on, with then after the refusal hints.
func clientTimeoutFailure(clientTimeout *event.ClientTimeoutError, then ...utils.NextAction) error {
	failure := utils.Failure{
		ExitCode:    utils.ExitCodeGeneralError,
		ErrorCode:   utils.ErrorCodeCLI,
		Message:     "[client_timeout] " + event.DescribePhase("client_timeout"),
		Operation:   "command",
		CommandID:   utils.SanitizeTerminalText(clientTimeout.CommandID),
		NextActions: append(utils.RefusalNextActions(clientTimeout), then...),
	}
	return utils.NewFailureExitError(failure, func(w io.Writer, s *utils.IOStreams) {
		_, _ = fmt.Fprint(w, clientTimeoutLine(s))
		s.PrintRefusalHints(w, clientTimeout) // a wait that ended on a refusal (a 429 in practice) keeps its hint
		for _, action := range then {
			_, _ = fmt.Fprintf(w, "Next: %s\n", action.PlainText())
		}
	})
}

// clientTimeoutLine renders the stderr line for ClientTimeoutError (with newline).
func clientTimeoutLine(ios *utils.IOStreams) string {
	const phase = "client_timeout"
	return fmt.Sprintf("%s: [%s] %s\n", ios.Red("Error"), phase, event.DescribePhase(phase))
}

// detachResultLines renders the --detach confirmation. Both lines are written raw, so the server's
// job id is sanitized for display, after the logs command is built from the raw one.
func detachResultLines(jobID string) (string, string) {
	check := "alpacon exec logs refuses the ID the server returned, so check the result in the Alpacon web console."
	if logs := utils.ExecLogsAction(jobID, ""); logs.Command != "" {
		check = "Run `" + logs.Command + "` to check the result."
	}
	return "Job submitted: " + utils.SanitizeTerminalText(jobID), check
}

// sanitizedPhaseParts returns the phase identifier and its description sanitized for a raw stderr
// write. The description is a constant for a known phase and the raw phase for an unknown one;
// describing before stripping keeps a payload that only sanitizes into a known phase from
// borrowing its description.
func sanitizedPhaseParts(phase string) (id, desc string) {
	return utils.SanitizeTerminalText(phase),
		utils.SanitizeTerminalText(event.DescribePhase(phase))
}

// phaseHintLine returns the indented hint line for a phase, including its
// trailing newline, or "" when the phase has no hint.
func phaseHintLine(phase string) string {
	hint := event.PhaseHint(phase)
	if hint == "" {
		return ""
	}
	return fmt.Sprintf("Hint: %s\n", utils.SanitizeTerminalText(hint))
}

// remoteCommandOutcome renders the stderr phase line for a remote command failure, with its trailing
// newline, or "" when it has no phase. The command's stdout was already streamed during execution.
func remoteCommandOutcome(ios *utils.IOStreams, remoteErr *event.RemoteCommandError) string {
	if remoteErr.ErrorPhase == "" {
		return ""
	}
	phase, desc := sanitizedPhaseParts(remoteErr.ErrorPhase)
	return fmt.Sprintf("%s: [%s] %s\n", ios.Red("Error"), phase, desc) + phaseHintLine(remoteErr.ErrorPhase)
}

// execUserFailure reports the missing execution user and returns exit 1, or nil when err is
// something else. Both formats name the same failure; the envelope states the remedy in next_actions.
func execUserFailure(ios *utils.IOStreams, stderr io.Writer, err error, parsed RemoteExecArgs) error {
	message, hint, ok := execUserRefusal(ios, err, parsed)
	if !ok {
		return nil
	}
	if ios.IsJSON() {
		remedy := utils.NextAction{Description: strings.TrimSuffix(execUserRequiredHint, "\n%s")}
		return codedRefusalWithExit(ios, stderr, utils.ExitCodeGeneralError, "command", err, message, "", []utils.NextAction{remedy})
	}
	return codedRefusal(ios, stderr, "command", err, message, hint)
}

// execUserRefusal renders the refusal for a command sent with no execution user.
// One that named a user or group keeps the server's own error, which this hint would contradict.
func execUserRefusal(ios *utils.IOStreams, err error, parsed RemoteExecArgs) (message, hint string, ok bool) {
	if parsed.Username != "" || parsed.Groupname != "" ||
		utils.StructuredErrorCode(err) != utils.ServerUsernameGroupnameInvalid {
		return "", "", false
	}
	return fmt.Sprintf("no execution user was resolved for '%s' server", utils.SanitizeTerminalText(parsed.Server)),
		denialHintLine(ios, fmt.Sprintf(execUserRequiredHint, execUserRequiredExamples(parsed.InvokedAs))), true
}

func execUserRequiredExamples(invokedAs Invocation) string {
	if invokedAs == WebshInvocation {
		return "  alpacon websh -u USERNAME SERVER 'COMMAND'\n  alpacon websh USERNAME@SERVER 'COMMAND'\n"
	}
	return "  alpacon exec -u USERNAME SERVER -- COMMAND\n  alpacon exec USERNAME@SERVER -- COMMAND\n"
}

func commandSignalFields(err error, parsed RemoteExecArgs) localsignal.Fields {
	fields := utils.SignalFields(err)
	if fields.Argv0 == "" {
		fields.Argv0 = localsignal.Argv0(parsed.Command)
		if parsed.File != nil {
			fields.Argv0 = localsignal.Argv0(parsed.File.Path)
		}
	}
	if fields.Server == "" {
		fields.Server = parsed.Server
	}
	if fields.Account == "" {
		fields.Account = parsed.Username
	}
	if fields.Session == "" {
		fields.Session = parsed.WorkSessionID
	}
	return fields
}

func isNullOrAbsent(raw []byte) bool {
	return raw == nil || string(raw) == "null"
}
