package utils

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsWorkSessionCode(t *testing.T) {
	t.Parallel()
	trueCodes := []string{
		WorkSessionRequired,
		WorkSessionNotUsable,
		WorkSessionNotActive,
		WorkSessionExpired,
		WorkSessionScopeNotAllowed,
		WorkSessionServerNotAllowed,
		WorkSessionAssigneeMismatch,
	}
	for _, code := range trueCodes {
		assert.True(t, isWorkSessionCode(code), "expected true for %s", code)
	}

	falseCodes := []string{AuthMFARequired, UsernameRequired, "", "some_other_error"}
	for _, code := range falseCodes {
		assert.False(t, isWorkSessionCode(code), "expected false for %s", code)
	}
}

func TestBuildWorkSessionDiagnostic(t *testing.T) {
	t.Parallel()
	tests := []struct {
		code          string
		wantReason    string
		wantNext      string
		hasCreate     bool // suggests 'create --use', which must carry an expiry flag
		reuseVsCreate bool // distinguishes reuse (use) vs create-and-attach paths
	}{
		{WorkSessionRequired, "no WorkSession selected", "work-session ls", true, true},
		{WorkSessionNotActive, "not active", "work-session current", true, true},
		{WorkSessionExpired, "has expired", "work-session create", true, false},
		{WorkSessionScopeNotAllowed, "session does not include this scope", "wait for its approval", true, false},
		{WorkSessionServerNotAllowed, "target server is not in this session", "work-session create", true, false},
		{WorkSessionAssigneeMismatch, "assigned to another principal", "work-session use", true, true},
		{WorkSessionNotUsable, "no longer usable", "work-session create", true, true},
	}

	for _, tt := range tests {
		t.Run(tt.code, func(t *testing.T) {
			got := buildWorkSessionDiagnostic(tt.code, "websh", "prod-1", "Browser login", "", "")
			assert.Contains(t, got, "the websh operation requires an active WorkSession")
			assert.Contains(t, got, tt.wantReason)
			assert.Contains(t, got, tt.wantNext)
			assert.Contains(t, got, "required scope")
			assert.Contains(t, got, "prod-1")
			assert.Contains(t, got, "Browser login (interactive)")
			assert.Contains(t, got, "Note:")
			if tt.hasCreate {
				assert.Contains(t, got, "--expires-in")
				assert.Contains(t, got, "--use")
			}
			if tt.reuseVsCreate {
				assert.Contains(t, got, "alpacon work-session use <ID>")
				assert.Contains(t, got, "existing active session") // reuse path comes first
				assert.Contains(t, got, "create a new one")        // create is the fallback
			}
		})
	}
}

func TestBuildWorkSessionDiagnostic_APIToken(t *testing.T) {
	t.Parallel()
	got := buildWorkSessionDiagnostic(WorkSessionRequired, "command", "srv-1", "API token", "", "")
	assert.Contains(t, got, "API token")
	assert.NotContains(t, got, "(interactive)")
}

func TestScopeNotAllowedGuidance(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{OperationCommand, OperationKube} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			envelope := buildWorkSessionErrorEnvelope(WorkSessionScopeNotAllowed, operation, "target", "Browser login", "", "", false)
			assert.Equal(t, "session does not include this scope", envelope.Reason)
			var descriptions []string
			for _, action := range envelope.NextActions {
				descriptions = append(descriptions, action.Description)
			}
			assert.Contains(t, strings.Join(descriptions, " "), "wait for its approval")
		})
	}
}

func TestBuildWorkSessionDiagnostic_TokenNoteMatchesOperation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		operation string
		want      string
		notWant   string
	}{
		{"interactive Websh needs a login without a token", OperationWebsh, "cannot open an interactive terminal; it needs 'alpacon login' without -t (on a machine without a browser, open the printed URL on another device)", "bypass this check"},
		{"tunnel needs a login without a token", OperationTunnel, "cannot open a tunnel; it needs 'alpacon login' without -t", "bypass this check"},
		{"command requires a session for personal tokens", OperationCommand, "personal API tokens require an active, approved WorkSession", "cannot open an interactive terminal"},
		{"webftp requires a session for personal tokens", OperationWebFTP, "personal API tokens require an active, approved WorkSession", "cannot open an interactive terminal"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := buildWorkSessionDiagnostic(WorkSessionRequired, tt.operation, "prod-1", "Browser login", "", "")
			assert.Contains(t, got, tt.want)
			assert.NotContains(t, got, tt.notWant)
		})
	}
}

func TestBuildWorkSessionErrorEnvelope(t *testing.T) {
	t.Parallel()
	tests := []string{
		WorkSessionRequired,
		WorkSessionNotActive,
		WorkSessionExpired,
		WorkSessionScopeNotAllowed,
		WorkSessionServerNotAllowed,
		WorkSessionAssigneeMismatch,
		WorkSessionNotUsable,
	}

	for _, code := range tests {
		t.Run(code, func(t *testing.T) {
			envelope := buildWorkSessionErrorEnvelope(code, "command", "srv-1", "API token", "", "", false)

			assert.False(t, envelope.OK)
			assert.Equal(t, ExitCodeWorkSessionDenied, envelope.ExitCode)
			assert.Equal(t, code, envelope.ErrorCode)
			assert.Equal(t, "the command operation requires an active WorkSession with this authentication method.", envelope.Message)
			assert.Equal(t, workSessionReasonMap[code], envelope.Reason)
			assert.Equal(t, "command", envelope.Context.RequiredScope)
			assert.Equal(t, []string{"srv-1"}, envelope.Context.TargetServers)
			assert.Nil(t, envelope.Context.CurrentWorksession)
			assert.NotEmpty(t, envelope.NextActions)
		})
	}
}

func TestBuildWorkSessionErrorEnvelope_WithActiveWS(t *testing.T) {
	t.Parallel()
	envelope := buildWorkSessionErrorEnvelope(WorkSessionExpired, "webftp", "srv-2", "Browser login", "abc-123-uuid", "", false)

	assert.NotNil(t, envelope.Context.CurrentWorksession)
	assert.Equal(t, "abc-123-uuid", *envelope.Context.CurrentWorksession)
	for _, action := range envelope.NextActions {
		assert.NotContains(t, action.Command, "<ID>")
	}
}

func TestBuildWorkSessionErrorEnvelope_WebshAgentActionAvoidsWebshScope(t *testing.T) {
	t.Parallel()
	codes := []string{
		WorkSessionRequired,
		WorkSessionNotActive,
		WorkSessionExpired,
		WorkSessionScopeNotAllowed,
		WorkSessionServerNotAllowed,
		WorkSessionAssigneeMismatch,
		WorkSessionNotUsable,
	}

	for _, code := range codes {
		t.Run(code, func(t *testing.T) {
			t.Parallel()

			envelope := buildWorkSessionErrorEnvelope(code, OperationWebsh, "srv-1", "Browser login", "", "", false)

			agentCmd := `alpacon work-session create --scope command --server srv-1 --expires-in 1h --purpose "<intent>" --requester-type agent`
			assert.Contains(t, nextActionCommands(envelope.NextActions), agentCmd)
			assert.NotContains(t, nextActionCommands(envelope.NextActions),
				`alpacon work-session create --scope websh --server srv-1 --expires-in 1h --purpose "<intent>" --requester-type agent`)
			for _, action := range envelope.NextActions {
				if action.Command == agentCmd {
					assert.Contains(t, action.Description, "alpacon exec --work-session <ID>")
				}
			}
		})
	}
}

func nextActionCommands(actions []NextAction) []string {
	cmds := make([]string, len(actions))
	for i, a := range actions {
		cmds[i] = a.Command
	}
	return cmds
}

func TestWorkSessionExpiredSuggestsNewSessionNotExtend(t *testing.T) {
	t.Parallel()
	const (
		humanCreate = `alpacon work-session create --scope command --server srv-1 --expires-in 1h --purpose "<intent>" --use`
		agentCreate = `alpacon work-session create --scope command --server srv-1 --expires-in 1h --purpose "<intent>" --requester-type agent`
		kubeLogin   = "alpacon kube login prod-east"
		kubeCreate  = `alpacon work-session create --scope kube_read --cluster prod-east --expires-in 1h --purpose "<intent>" --requester-type agent`
	)
	tests := []struct {
		name      string
		operation string
		target    string
		activeWS  string
		want      []string
	}{
		{"exec_without_session", OperationCommand, "srv-1", "", []string{humanCreate, agentCreate}},
		{"exec_with_session", OperationCommand, "srv-1", "abc-123-uuid", []string{humanCreate, agentCreate}},
		{"kube_without_session", OperationKube, "prod-east", "", []string{kubeLogin, kubeCreate}},
		{"kube_with_session", OperationKube, "prod-east", "abc-123-uuid", []string{kubeLogin, kubeCreate}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			text := buildWorkSessionDiagnostic(WorkSessionExpired, tt.operation, tt.target, "Browser login", tt.activeWS, "")
			envelope := buildWorkSessionErrorEnvelope(WorkSessionExpired, tt.operation, tt.target, "Browser login", tt.activeWS, "", false)

			assert.Equal(t, tt.want, diagnosticNextCommands(t, text))
			assert.NotContains(t, text, "work-session extend")
			assert.Equal(t, tt.want, nextActionCommands(envelope.NextActions))
			body, err := json.Marshal(envelope)
			require.NoError(t, err)
			assert.NotContains(t, string(body), "work-session extend")
		})
	}
}

func TestBuildWorkSessionErrorEnvelope_RequiredKeepsPlaceholder(t *testing.T) {
	t.Parallel()
	// For work_session_required, activeWS is unrelated to the suggested `use <ID>`,
	// so the placeholder must NOT be substituted even when activeWS is known.
	envelope := buildWorkSessionErrorEnvelope(WorkSessionRequired, "command", "srv-1", "Browser login", "abc-123-uuid", "", false)

	assert.Contains(t, nextActionCommands(envelope.NextActions), "alpacon work-session use <ID>")
}

func kubeWorkSessionCases() []struct {
	code     string
	activeWS string
	want     []string
} {
	const (
		ls          = "alpacon work-session ls --status active"
		login       = "alpacon kube login prod-east"
		agentCreate = `alpacon work-session create --scope kube_read --cluster prod-east --expires-in 1h --purpose "<intent>" --requester-type agent`
	)
	reuseOrCreate := []string{ls, login, agentCreate}
	return []struct {
		code     string
		activeWS string
		want     []string
	}{
		{WorkSessionRequired, "", reuseOrCreate},
		{WorkSessionNotUsable, "", reuseOrCreate},
		{WorkSessionAssigneeMismatch, "", reuseOrCreate},
		{WorkSessionNotActive, "", []string{"alpacon kube login prod-east --work-session <ID>", ls, login, agentCreate}},
		{WorkSessionNotActive, "abc-123-uuid", []string{"alpacon kube login prod-east --work-session abc-123-uuid", ls, login, agentCreate}},
		{WorkSessionExpired, "", []string{login, agentCreate}},
		{WorkSessionExpired, "abc-123-uuid", []string{login, agentCreate}},
		{WorkSessionScopeNotAllowed, "", reuseOrCreate},
		{WorkSessionServerNotAllowed, "", reuseOrCreate},
		{WorkSessionClusterNotAllowed, "", reuseOrCreate},
		{WorkSessionAccountNotApproved, "", reuseOrCreate},
		{WorkSessionAgentSessionRequired, "", []string{"alpacon work-session ls --status active --requester-type agent", agentCreate}},
	}
}

func kubeCaseName(code, activeWS string) string {
	if activeWS != "" {
		return code + "_with_active_session"
	}
	return code
}

// diagnosticNextCommands returns the commands under "Next:", in order, without their descriptions.
func diagnosticNextCommands(t *testing.T, diagnostic string) []string {
	t.Helper()
	_, block, found := strings.Cut(diagnostic, "\nNext:\n")
	require.True(t, found, "diagnostic has no Next block: %q", diagnostic)
	block, _, _ = strings.Cut(block, "\n\n")
	var cmds []string
	for line := range strings.SplitSeq(block, "\n") {
		cmd, _, _ := strings.Cut(strings.TrimPrefix(line, "  "), "  # ")
		cmds = append(cmds, cmd)
	}
	return cmds
}

func TestBuildWorkSessionDiagnostic_KubeWithoutClusterKeepsPlaceholder(t *testing.T) {
	t.Parallel()
	got := buildWorkSessionDiagnostic(WorkSessionRequired, OperationKube, "", "Browser login", "", "")
	assert.NotContains(t, got, "target cluster")
	assert.Equal(t, []string{
		"alpacon work-session ls --status active",
		"alpacon kube login <CLUSTER>",
		`alpacon work-session create --scope kube_read --cluster <CLUSTER> --expires-in 1h --purpose "<intent>" --requester-type agent`,
	}, diagnosticNextCommands(t, got))
}

func TestKubeWorkSessionCasesCoverEveryCode(t *testing.T) {
	t.Parallel()
	covered := map[string]bool{}
	for _, tc := range kubeWorkSessionCases() {
		covered[tc.code] = true
	}
	for code := range workSessionReasonMap {
		assert.True(t, covered[code], "no kube case for %s", code)
	}
}

func TestBuildWorkSessionDiagnostic_Kube(t *testing.T) {
	t.Parallel()
	for _, tc := range kubeWorkSessionCases() {
		t.Run(kubeCaseName(tc.code, tc.activeWS), func(t *testing.T) {
			t.Parallel()
			got := buildWorkSessionDiagnostic(tc.code, OperationKube, "prod-east", "Browser login", tc.activeWS, "")

			lines := strings.Split(got, "\n")
			require.NotEmpty(t, lines)
			assert.Equal(t, Red("Error")+": opening a kube session requires a WorkSession in the active state that targets the cluster with the kube_read scope.", lines[0])
			assert.Contains(t, got, workSessionReasonMap[tc.code])
			assert.Contains(t, got, "Browser login (interactive)")
			assert.Contains(t, got, "  required scope: kube_read\n")
			assert.Contains(t, got, "  target cluster: prod-east\n")
			assert.NotContains(t, got, "  target server :")
			assert.NotContains(t, got, "--server")
			assert.NotContains(t, got, "work-session use")
			assert.NotContains(t, got, "the kube operation")
			want := tc.want
			if tc.code == WorkSessionScopeNotAllowed {
				want = append([]string{"If the scope change is pending, wait for its approval."}, want...)
			}
			assert.Equal(t, want, diagnosticNextCommands(t, got))
			assert.Equal(t, "Note: Tokens issued by Alpacon (service or personal API token) cannot open a kube session; it needs 'alpacon login' without -t (on a machine without a browser, open the printed URL on another device).", lines[len(lines)-1])
		})
	}
}

func TestBuildWorkSessionErrorEnvelope_Kube(t *testing.T) {
	t.Parallel()
	for _, tc := range kubeWorkSessionCases() {
		t.Run(kubeCaseName(tc.code, tc.activeWS), func(t *testing.T) {
			t.Parallel()
			envelope := buildWorkSessionErrorEnvelope(tc.code, OperationKube, "prod-east", "Browser login", tc.activeWS, "", false)

			assert.False(t, envelope.OK)
			assert.Equal(t, ExitCodeWorkSessionDenied, envelope.ExitCode)
			assert.Equal(t, tc.code, envelope.ErrorCode)
			assert.Equal(t, "opening a kube session requires a WorkSession in the active state that targets the cluster with the kube_read scope.", envelope.Message)
			assert.Equal(t, workSessionReasonMap[tc.code], envelope.Reason)
			assert.Equal(t, OperationKube, envelope.Context.RequiredScope)
			assert.Equal(t, []string{}, envelope.Context.TargetServers)
			assert.Equal(t, []string{"prod-east"}, envelope.Context.TargetClusters)
			if tc.activeWS == "" {
				assert.Nil(t, envelope.Context.CurrentWorksession)
			} else if assert.NotNil(t, envelope.Context.CurrentWorksession) {
				assert.Equal(t, tc.activeWS, *envelope.Context.CurrentWorksession)
			}
			want := tc.want
			if tc.code == WorkSessionScopeNotAllowed {
				want = append([]string{""}, want...)
			}
			assert.Equal(t, want, nextActionCommands(envelope.NextActions))
		})
	}
}

// agentCreateAction returns the recommended agent-session create, which every
// work-session code offers.
func agentCreateAction(t *testing.T, actions []NextAction) NextAction {
	t.Helper()
	for _, a := range actions {
		if strings.HasPrefix(a.Command, "alpacon work-session create ") && strings.Contains(a.Command, "--requester-type agent") {
			return a
		}
	}
	t.Fatalf("no agent create among %v", actions)
	return NextAction{}
}

// An agent session cannot hold websh, so the recovery for websh never asks for
// that combination; it offers a command-scoped session run through exec.
func TestWorkSessionNextActions_AgentRecoveryAvoidsForbiddenScope(t *testing.T) {
	t.Parallel()
	for code := range workSessionReasonMap {
		if code == WorkSessionAccountNotApproved { // offers -u and --account, covered by its own test
			continue
		}
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			actions := workSessionNextActions(code, OperationWebsh, "prod-1", "")
			agent := agentCreateAction(t, actions)
			assert.Contains(t, agent.Command, "--scope "+OperationCommand+" ")
			assert.NotContains(t, agent.Command, "--scope "+OperationWebsh)
			assert.Contains(t, agent.Description, "alpacon exec --work-session <ID>")
			for _, a := range actions {
				if strings.Contains(a.Command, "--requester-type agent") {
					assert.NotContains(t, a.Command, OperationWebsh)
				}
			}
		})
	}

	got := buildWorkSessionDiagnostic(WorkSessionAgentSessionRequired, OperationWebsh, "prod-1", "Browser login", "", "")
	assert.Contains(t, got, "--scope command --server prod-1")
	assert.NotContains(t, got, "--scope websh")
	assert.Contains(t, got, "an agent session cannot hold websh")
}

func TestWorkSessionNextActions_AgentRecoveryKeepsAllowedScope(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{OperationCommand, OperationWebFTP, OperationTunnel} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			wantCreate := "none active? create an agent session (prefix the gated command with --work-session <ID>)"
			if operation == OperationCommand {
				wantCreate += ". If the task changes system files, packages or system services, or reads protected files or logs, open the session with --scope command,sudo. You can request the scope before you know the exact commands. If you know them, name them with --sudo. Adding sudo later usually asks a person a second time. If your account can do the whole task itself, such as editing its own files or restarting its own user service, --scope command is enough. Omit the leading sudo. Commas separate patterns, so skip --sudo for commands containing commas."
			}
			actions := workSessionNextActions(WorkSessionAgentSessionRequired, operation, "prod-1", "")
			assert.Equal(t, []NextAction{
				{Command: "alpacon work-session ls --status active --requester-type agent", Description: "find an active agent session; reuse it by prefixing the gated command with --work-session <ID>"},
				{Command: `alpacon work-session create --scope ` + operation + ` --server prod-1 --expires-in 1h --purpose "<intent>" --requester-type agent`, Description: wantCreate},
			}, actions)
			for code := range workSessionReasonMap {
				if code == WorkSessionAccountNotApproved { // offers -u and --account, covered by its own test
					continue
				}
				agent := agentCreateAction(t, workSessionNextActions(code, operation, "prod-1", ""))
				assert.Contains(t, agent.Command, "--scope "+operation+" ")
				assert.NotContains(t, agent.Description, "alpacon exec")
			}
		})
	}
}

func TestBuildWorkSessionErrorEnvelope_TargetClustersOnlyForKube(t *testing.T) {
	t.Parallel()
	body, err := json.Marshal(buildWorkSessionErrorEnvelope(WorkSessionRequired, OperationCommand, "web-01", "Browser login", "", "", false))
	require.NoError(t, err)
	assert.NotContains(t, string(body), "target_clusters")

	body, err = json.Marshal(buildWorkSessionErrorEnvelope(WorkSessionRequired, OperationKube, "", "Browser login", "", "", false))
	require.NoError(t, err)
	assert.Contains(t, string(body), `"target_servers":[]`)
	assert.NotContains(t, string(body), "target_clusters")
}

// An agent session reaches a kube session too, so the recovery offers one; a
// person is pointed at 'alpacon kube login', which picks or creates a session
// without touching the active one.
func TestKubeWorkSessionNextActions_Descriptions(t *testing.T) {
	t.Parallel()
	actions := workSessionNextActions(WorkSessionRequired, OperationKube, "prod-east", "")
	require.Len(t, actions, 3)
	assert.Equal(t, "find an active session for this cluster; pass it with `alpacon kube login prod-east --work-session <ID>`", actions[0].Description)
	assert.Equal(t, "find or create a work session for this cluster", actions[1].Description)
	assert.Equal(t, "AI agent: create an agent session (use --scope kube_read,kube_write when the work changes resources), then run `alpacon kube login prod-east --work-session <ID>`", actions[2].Description)
}

func TestKubeWorkSessionAgentSessionRequired(t *testing.T) {
	t.Setenv("AI_AGENT", "test-agent")
	got := buildWorkSessionDiagnostic(WorkSessionAgentSessionRequired, OperationKube, "prod-east", "Browser login", "", "")
	assert.Contains(t, got, "Detected AI agent")
	assert.Contains(t, got, "--requester-type agent")
	assert.NotContains(t, diagnosticNextCommands(t, got), "alpacon kube login prod-east")
}

func TestWorkSessionAccountNotApproved(t *testing.T) {
	t.Setenv("AI_AGENT", "")
	reason := workSessionReasonMap[WorkSessionAccountNotApproved]
	assert.Equal(t, "the command runs as an account the session was not approved for; a session runs only as the account named when it was created", reason)

	actions := workSessionNextActions(WorkSessionAccountNotApproved, OperationCommand, "web-01", "")
	require.Len(t, actions, 2)
	assert.Equal(t, "alpacon exec -u <approved account> web-01 -- <command>", actions[0].Command)
	assert.Contains(t, actions[0].Description, "pass -u with the session's account")
	assert.Contains(t, actions[1].Command, "alpacon work-session create --scope command --server web-01")
	assert.Contains(t, actions[1].Command, "--account <account>")
	assert.NotContains(t, actions[1].Command, "--use")
	assert.Equal(t, "or create a session for this account", actions[1].Description)

	got := buildWorkSessionDiagnostic(WorkSessionAccountNotApproved, OperationCommand, "web-01", "Browser login", "", "")
	assert.Contains(t, got, reason)
	assert.Contains(t, got, "alpacon exec -u <approved account> web-01")

	envelope := buildWorkSessionErrorEnvelope(WorkSessionAccountNotApproved, OperationCommand, "web-01", "Browser login", "", "", false)
	assert.Equal(t, WorkSessionAccountNotApproved, envelope.ErrorCode)
	assert.Equal(t, reason, envelope.Reason)
}

func TestWorkSessionAccountNotApproved_AgentCreateIsAgentSession(t *testing.T) {
	t.Setenv("AI_AGENT", "test-agent")
	actions := workSessionNextActions(WorkSessionAccountNotApproved, OperationCommand, "web-01", "")
	require.Len(t, actions, 2)
	assert.Contains(t, actions[1].Command, "--requester-type agent")
	assert.Contains(t, actions[1].Command, "--account <account>")
}

func TestWorkSessionAccountNotApproved_RetryCarriesSession(t *testing.T) {
	t.Setenv("AI_AGENT", "")
	const bare = "alpacon exec -u <approved account> web-01 -- <command>"
	const withSession = "alpacon exec --work-session ses-1 -u <approved account> web-01 -- <command>"

	// Passed on the command line or active: the caller hands over the same ID.
	for _, tc := range []struct{ name, activeWS, want string }{
		{"session passed or active", "ses-1", withSession},
		{"neither", "", bare},
	} {
		t.Run(tc.name, func(t *testing.T) {
			actions := workSessionNextActions(WorkSessionAccountNotApproved, OperationCommand, "web-01", tc.activeWS)
			require.NotEmpty(t, actions)
			assert.Equal(t, tc.want, actions[0].Command)
			envelope := buildWorkSessionErrorEnvelope(WorkSessionAccountNotApproved, OperationCommand, "web-01", "Browser login", tc.activeWS, "", false)
			assert.Equal(t, tc.want, envelope.NextActions[0].Command)
			assert.Contains(t, buildWorkSessionDiagnostic(WorkSessionAccountNotApproved, OperationCommand, "web-01", "Browser login", tc.activeWS, ""), tc.want)
		})
	}
}

// The server's hint leads the Next list in both outputs, and the code-built
// actions follow it; without a hint the list is what the code builds.
func TestWorkSessionGuidance_ServerHintComesFirst(t *testing.T) {
	t.Parallel()
	const hint = "This agent session runs only as the account its approval covered; use that account, or request a work session for the account you need."

	plain := workSessionGuidance(WorkSessionAccountNotApproved, OperationCommand, "web-01", "", "")
	assert.Equal(t, workSessionNextActions(WorkSessionAccountNotApproved, OperationCommand, "web-01", ""), plain)

	hinted := workSessionGuidance(WorkSessionAccountNotApproved, OperationCommand, "web-01", "", hint)
	require.Len(t, hinted, len(plain)+1)
	assert.Equal(t, NextAction{Description: hint}, hinted[0])
	for i, action := range plain {
		assert.Equal(t, action.Command, hinted[i+1].Command)
	}
	// The hint already says to request a session for the account, so the
	// matching description goes and its command stays.
	assert.Equal(t, NextAction{Command: plain[1].Command}, hinted[2])
	assert.Equal(t, plain[0].Description, hinted[1].Description)

	envelope := buildWorkSessionErrorEnvelope(WorkSessionAccountNotApproved, OperationCommand, "web-01", "Browser login", "", hint, false)
	assert.Equal(t, hinted, envelope.NextActions)
	assert.Equal(t, ExitCodeWorkSessionDenied, envelope.ExitCode)

	diagnostic := buildWorkSessionDiagnostic(WorkSessionAccountNotApproved, OperationCommand, "web-01", "Browser login", "", hint)
	assert.Contains(t, diagnostic, "Next:\n  "+hint+"\n  "+plain[0].Command)
	assert.NotContains(t, diagnostic, accountSessionCreateDescription)

	// A code with no matching description keeps every description.
	required := workSessionGuidance(WorkSessionRequired, OperationCommand, "web-01", "", hint)
	assert.Equal(t, append([]NextAction{{Description: hint}}, workSessionNextActions(WorkSessionRequired, OperationCommand, "web-01", "")...), required)
}

func TestWorkSessionNextActions_AccountNotApprovedRetriesTheTunnel(t *testing.T) {
	t.Setenv("AI_AGENT", "")

	actions := workSessionNextActions(WorkSessionAccountNotApproved, OperationTunnel, "prod-1", "550e8400-e29b-41d4-a716-446655440000")

	require.NotEmpty(t, actions)
	assert.Equal(t, "alpacon tunnel --work-session 550e8400-e29b-41d4-a716-446655440000 -u <approved account> prod-1 -l <LOCAL_PORT> -r <REMOTE_PORT>", actions[0].Command)
}

func TestWorkSessionNextActions_QuoteTheSessionIDOrDescribeTheStep(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, id, wantRetry, wantKube, wantNote string
	}{
		{
			name:      "plain uuid",
			id:        "550e8400-e29b-41d4-a716-446655440000",
			wantRetry: "alpacon exec --work-session 550e8400-e29b-41d4-a716-446655440000 -u <approved account> web-01 -- <command>",
			wantKube:  "alpacon kube login prod-east --work-session 550e8400-e29b-41d4-a716-446655440000",
		},
		{
			name:      "needs quoting",
			id:        "a b$(x)",
			wantRetry: "alpacon exec --work-session 'a b$(x)' -u <approved account> web-01 -- <command>",
			wantKube:  "alpacon kube login prod-east --work-session 'a b$(x)'",
		},
		{
			name:     "refused",
			id:       `a'b`,
			wantNote: "filling in the work session's ID yourself",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			retry := workSessionNextActions(WorkSessionAccountNotApproved, OperationCommand, "web-01", tt.id)[0]
			kube := kubeWorkSessionNextActions(WorkSessionNotActive, "prod-east", tt.id)[0]

			assert.Equal(t, tt.wantRetry, retry.Command)
			assert.Equal(t, tt.wantKube, kube.Command)
			if tt.wantNote != "" {
				assert.Contains(t, retry.Description, "`alpacon exec --work-session <ID> -u <approved account> web-01 -- <command>`, "+tt.wantNote)
				assert.Contains(t, kube.Description, "`alpacon kube login prod-east --work-session <ID>`, "+tt.wantNote)
			}
		})
	}
}

func TestKubeWorkSessionNextActions_QuoteTheClusterOrDescribeTheStep(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		cluster string
		want    []string
	}{
		{
			name:    "bare word",
			cluster: "prod-east",
			want: []string{
				"alpacon kube login prod-east --work-session 550e8400-e29b-41d4-a716-446655440000", "alpacon work-session ls --status active", "alpacon kube login prod-east",
				`alpacon work-session create --scope kube_read --cluster prod-east --expires-in 1h --purpose "<intent>" --requester-type agent`,
			},
		},
		{
			name:    "needs quoting",
			cluster: "a b$(x)",
			want: []string{
				"alpacon kube login 'a b$(x)' --work-session 550e8400-e29b-41d4-a716-446655440000", "alpacon work-session ls --status active", "alpacon kube login 'a b$(x)'",
				`alpacon work-session create --scope kube_read --cluster 'a b$(x)' --expires-in 1h --purpose "<intent>" --requester-type agent`,
			},
		},
		{
			name:    "refused",
			cluster: `a'b`,
			want:    []string{"", "alpacon work-session ls --status active", "", ""},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			actions := kubeWorkSessionNextActions(WorkSessionNotActive, tt.cluster, "550e8400-e29b-41d4-a716-446655440000")

			require.Len(t, actions, 4)
			assert.Equal(t, tt.want, []string{actions[0].Command, actions[1].Command, actions[2].Command, actions[3].Command})
		})
	}
}

func TestKubeWorkSessionNextActions_DescribeEveryStepThatNeedsARefusedCluster(t *testing.T) {
	t.Parallel()
	codes := []string{WorkSessionNotActive, WorkSessionAgentSessionRequired, WorkSessionExpired, WorkSessionRequired}
	for _, code := range codes {
		t.Run(code, func(t *testing.T) {
			t.Parallel()

			actions := kubeWorkSessionNextActions(code, `a'b`, "550e8400-e29b-41d4-a716-446655440000")

			for _, action := range actions {
				assert.NotContains(t, action.Command, "<CLUSTER>")
				if action.Command == "" {
					assert.Contains(t, action.Description, "filling in the cluster's name yourself")
				}
			}
		})
	}
}

func TestRequiredSessionKeepsSudoExampleInDescription(t *testing.T) {
	t.Parallel()
	actions := workSessionNextActions(WorkSessionRequired, OperationCommand, "my-server", "")
	for _, action := range actions {
		assert.NotContains(t, action.Command, "--sudo")
	}
	agent := agentCreateAction(t, actions)
	assert.Contains(t, agent.Command, "--scope command --server")
	assert.Contains(t, agent.Description, "If the task changes system files, packages or system services")
	assert.Contains(t, agent.Description, `--scope command,sudo --sudo "systemctl restart rsyslog". Check application health with --scope command.`)
}
