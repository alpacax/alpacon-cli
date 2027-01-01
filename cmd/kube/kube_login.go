package kube

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/alpacax/alpacon-cli/api/iam"
	"github.com/alpacax/alpacon-cli/api/kubernetes"
	wsapi "github.com/alpacax/alpacon-cli/api/worksession"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/cmd/worksession"
	"github.com/alpacax/alpacon-cli/config"
	"github.com/alpacax/alpacon-cli/pkg/aiagent"
	"github.com/alpacax/alpacon-cli/pkg/kubeconfig"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

const opKubeLogin = "kube_login"

const closeTimeout = 5 * time.Second

// credentialPluginCommand is the program the kubeconfig has kubectl run for a
// token. It is looked up on PATH rather than pinned to this binary's path,
// which a package manager moves on every upgrade.
const credentialPluginCommand = "alpacon"

type kubeLoginFlagValues struct {
	changeFlags  worksession.ChangeInfoFlags
	workSession  string
	purpose      string
	scopes       []string
	duration     string
	waitApproval string
	kubeconfig   string
	proxyPort    int
}

func newKubeLoginCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	var flags kubeLoginFlagValues
	cmd := &cobra.Command{
		Use:   "login CLUSTER",
		Short: "Log in to a cluster for kubectl",
		Long: `Open a kube session on a cluster and write a context named alpacon-CLUSTER
into your kubeconfig, then make it the current context so kubectl, k9s, and
other clients use it right away.

The kube session runs under a WorkSession that targets the cluster. Its scopes
say what kubectl may do: kube_read is always included and allows
reads (get, list, watch, logs); kube_write adds create, update, patch and
delete; kube_exec adds exec, attach and port-forward into pods. kube_write and
kube_exec each add kube_read when it is not named. Your role mappings on the
cluster also limit the session, though RBAC bindings made outside Alpacon can
grant it more where the workspace policy lets the session open with a warning.

With --work-session that session is used as given. Otherwise the command
reuses one of yours that fits: the one ALPACON_WORK_SESSION names, the one an
earlier login to this cluster used, or another session for the cluster that is
active or still waiting on approval. A session fits only when it holds every
scope --scope names, so a read-only session is not reused for a login that asks
for kube_write; a login that asks only to read, as an AI agent without --scope
does, skips a session that holds kube_write. Only when none fits does it create
one, from --purpose, --scope and --duration, prompting for any that is missing
in an interactive shell. --kind, --reference and --recovery apply only when
creating a WorkSession. If approval is pending, --wait-approval sets how long
the command waits for approval (default 5m). Once active, a session it created
or found must still hold the scopes the login asked for, and must not have
gained kube_write when the login asks only to read. The one exception is
kube_write: when the session lacks that scope and otherwise holds exactly what
the login asked for, the command opens it without writes and prints a warning.
The active WorkSession is never changed, so exec, websh, cp and tunnel keep the
session they use.

An AI agent's session may hold kube_write but not kube_exec. Without --scope,
an agent asks for kube_read alone; pass --scope kube_read,kube_write when the work
changes resources. In a workspace that enforces approvals, each write an agent
makes still waits for a person's approval.

When the workspace requires MFA for Kubernetes exec and the WorkSession has
the kube_exec scope, the command prints an MFA link, waits up to 3 minutes for
you to finish it in the browser, and then opens the session. When your account
has no username yet, it asks for one, sets it, and then opens the session; a
non-interactive run exits 1 and names 'alpacon username set <name>'. The
kubeconfig is not locked while it waits.

The context runs 'alpacon kube credentials' for its token, so the token is
never written to the kubeconfig; alpacon must be on the PATH kubectl sees. If
your kubectl restricts credential plugins, allow alpacon. Logging in to the
same cluster again replaces the context and closes the kube session the
previous login opened.

The kubeconfig file is the one 'kubectl config' itself writes: --kubeconfig,
else the first existing file in KUBECONFIG (the last one listed when none
exists), else ~/.kube/config. Use --proxy-port to send kubectl through
'alpacon kube proxy' on that local port.`,
		Example: `  alpacon kube login prod-east
  alpacon kube login prod-east --purpose "debug crashlooping api pods" --scope kube_read,kube_exec --duration 2h
  alpacon kube login prod-east --purpose "roll out api v2 manifest" --scope kube_read,kube_write --duration 1h
  alpacon kube login prod-east --work-session 3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47
  alpacon kube login prod-east --kubeconfig ~/.kube/alpacon --proxy-port 18443`,
		// Counted in runKubeLogin, so a wrong count is a usage error (exit 2)
		// like the flags, not Cobra's own exit 1.
		Args: cobra.ArbitraryArgs,
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			return runKubeLogin(ios, cmd, args, flags, newClient)
		}),
	}
	flags.changeFlags.Bind(cmd)
	cmd.Flags().StringVar(&flags.workSession, "work-session", "", "WorkSession ID to open the kube session under (default: one of yours that targets the cluster, or a new one)")
	cmd.Flags().StringVar(&flags.purpose, "purpose", "", "What you're doing and why, for a new WorkSession, as in 'work-session create' (required in non-interactive mode when one is created)")
	// --intent was the flag's first name; it still reaches --purpose.
	cmd.Flags().SetNormalizeFunc(func(_ *pflag.FlagSet, name string) pflag.NormalizedName {
		if name == "intent" {
			name = "purpose"
		}
		return pflag.NormalizedName(name)
	})
	cmd.Flags().StringSliceVar(&flags.scopes, "scope", nil, "Scopes the WorkSession must hold: kube_read to read, kube_write to also create, update, patch and delete, kube_exec to also exec, attach and port-forward into pods (kube_write and kube_exec add kube_read; kube_exec is refused for an AI agent)")
	cmd.Flags().StringVar(&flags.duration, "duration", "", "Lifetime of a new WorkSession, counted from activation (e.g. 30m, 2h)")
	cmd.Flags().StringVar(&flags.waitApproval, "wait-approval", "", "How long to wait for a WorkSession pending approval (default 5m)")
	cmd.Flags().StringVar(&flags.kubeconfig, "kubeconfig", "", "kubeconfig file to write (default: the file kubectl writes)")
	cmd.Flags().IntVar(&flags.proxyPort, "proxy-port", 0, "route kubectl through 'alpacon kube proxy' on this local port")
	return cmd
}

type kubeLoginInput struct {
	changeInfo    wsapi.ChangeInfoInput
	cluster       string
	workSession   string // from --work-session, used as given
	envSession    string // from ALPACON_WORK_SESSION, used only when it fits
	purpose       string
	scopes        []string // nil until named
	duration      time.Duration
	waitTimeout   time.Duration
	proxyPort     int
	kubeconfig    string // the --kubeconfig file as an absolute path, when given
	requesterType string
}

// readKubeLoginInput validates the flags. changed reports whether a flag was
// set; env is the ALPACON_WORK_SESSION value.
func readKubeLoginInput(cluster string, flags kubeLoginFlagValues, changed func(string) bool, env string, detected aiagent.Detection) (kubeLoginInput, error) {
	in := kubeLoginInput{
		cluster:       strings.TrimSpace(cluster),
		workSession:   strings.TrimSpace(flags.workSession),
		purpose:       strings.TrimSpace(flags.purpose),
		waitTimeout:   utils.DefaultApprovalWaitTimeout,
		requesterType: "user",
	}
	if in.cluster == "" {
		return in, errors.New("CLUSTER must name a cluster")
	}
	if changed("work-session") && in.workSession == "" {
		return in, errors.New("--work-session must name a WorkSession ID")
	}
	if in.workSession == "" {
		in.envSession = strings.TrimSpace(env)
	}
	if detected.Detected() {
		in.requesterType = "agent"
	}
	changeInfo, err := flags.changeFlags.Request(changed)
	if err != nil {
		return in, err
	}
	in.changeInfo = changeInfo

	if changed("purpose") && in.purpose == "" {
		return in, errors.New("--purpose cannot be empty")
	}
	if changed("scope") {
		scopes, err := parseKubeScopes(flags.scopes)
		if err != nil {
			return in, err
		}
		if err := worksession.ValidateAgentScopes(in.requesterType, scopes); err != nil {
			return in, fmt.Errorf("%w; this shell runs under the AI agent %s", err, detected.Describe())
		}
		in.scopes = scopes
	}
	if changed("duration") {
		d, err := utils.ParsePositiveDuration("--duration", flags.duration)
		if err != nil {
			return in, err
		}
		in.duration = d
	}
	if changed("wait-approval") {
		d, err := utils.ParsePositiveDuration("--wait-approval", flags.waitApproval)
		if err != nil {
			return in, err
		}
		in.waitTimeout = d
	}
	if changed("proxy-port") {
		if err := validatePort(flags.proxyPort); err != nil {
			return in, fmt.Errorf("--proxy-port %w", err)
		}
		in.proxyPort = flags.proxyPort
	}

	if in.workSession != "" && (changed("purpose") || changed("scope") || changed("duration")) {
		return in, errors.New("--purpose, --scope and --duration describe a new WorkSession and cannot be combined with --work-session, which names an existing one")
	}
	return in, nil
}

func runKubeLogin(ios *utils.IOStreams, cmd *cobra.Command, args []string, flags kubeLoginFlagValues, newClient clientFactory) (loginErr error) {
	if len(args) != 1 {
		return utils.NewUsageEnvelopeExitError(opKubeLogin, "kube login takes one CLUSTER argument, not %d; see 'alpacon kube login --help'.", len(args))
	}
	in, err := readKubeLoginInput(args[0], flags, cmd.Flags().Changed, os.Getenv(worksession.WorkSessionEnvVar), aiagent.FromEnvironment())
	if err != nil {
		return utils.NewUsageEnvelopeExitError(opKubeLogin, "%s.", err)
	}

	ac, err := newClient()
	if err != nil {
		return utils.NewEnvelopeExitError(opKubeLogin, err, "Connection to Alpacon API failed: %s. Try logging in again.", err)
	}
	// A kube session is opened only by a login with a person behind it; a
	// token is refused, so it must not first create a WorkSession and an
	// approval request nothing can use.
	if ac.AccessToken() == "" {
		return utils.NewEnvelopeExitError(opKubeLogin, nil, "Tokens issued by Alpacon (service or personal API token) cannot open a kube session; it needs %s.", utils.LoginWithoutTokenHint)
	}
	// The login the session is saved for. A logout or another login during
	// the approval wait replaces it, and then nothing is saved: a token a
	// logout should have removed must not appear after it.
	login, err := config.LoadConfig()
	if err != nil {
		return utils.NewEnvelopeExitError(opKubeLogin, err, "Failed to read the login: %s.", err)
	}

	path, err := kubeconfig.ResolvePath(flags.kubeconfig)
	if err != nil {
		return utils.NewEnvelopeExitError(opKubeLogin, err, "Failed to find the kubeconfig: %s.", err)
	}
	if flags.kubeconfig != "" {
		if in.kubeconfig, err = filepath.Abs(path); err != nil {
			return utils.NewEnvelopeExitError(opKubeLogin, err, "Failed to find the kubeconfig: %s.", err)
		}
	}
	// Probed before any WorkSession exists, so a locked, malformed or
	// unwritable file is found out while nothing has been asked of an
	// approver. The lock itself is taken again only after the approval wait,
	// which can take minutes kubectl should not spend locked out.
	probe, err := kubeconfig.Open(path)
	if err != nil {
		return utils.NewEnvelopeExitError(opKubeLogin, err, "Failed to open the kubeconfig: %s.", err)
	}
	_ = probe.Close()

	clusterID, err := kubernetes.GetClusterIDByName(ac, in.cluster)
	if err != nil {
		if kubernetes.IsSurfaceOff(err) {
			return utils.NewEnvelopeExitError(opKubeLogin, err, "%s", kubernetes.SurfaceNotEnabledMessage)
		}
		return utils.NewEnvelopeExitError(opKubeLogin, err, "Failed to find the cluster: %s.", err)
	}

	store, err := defaultKubeSessionStore()
	if err != nil {
		return utils.NewEnvelopeExitError(opKubeLogin, err, "Failed to find the home directory: %s.", err)
	}
	// Held until the process ends, approval wait included, so a second login
	// to the cluster cannot create a second WorkSession beside this one. The
	// kernel drops it however the process exits.
	key := recordKey{workspaceURL: ac.BaseURL, cluster: in.cluster}
	storeLock, err := store.lock(key)
	if err != nil {
		return utils.NewEnvelopeExitError(opKubeLogin, err, "Cannot log in to %s: %s.", in.cluster, err)
	}
	defer func() { _ = storeLock.Release() }()
	previous, err := store.read(key)
	if err != nil {
		ios.Warning("Ignoring the saved kube session for %s: %s", in.cluster, err)
		previous = nil
	}

	choice, err := chooseWorkSession(ios, ac, in, clusterID, previous)
	if choice.adviseChangeKind {
		defer func() { worksession.AdviseChangeKind(ios, loginErr) }()
	}
	if err != nil {
		return err
	}

	held, err := holdKubeconfig(ios, path, func(msg string) { utils.CliErrorEnvelopeWithExit(opKubeLogin, nil, "%s", msg) })
	if err != nil {
		return utils.NewEnvelopeExitError(opKubeLogin, err, "Failed to open the kubeconfig: %s.", err)
	}
	defer held.done()

	opts := kubeConfigOptions{
		clusterName:   in.cluster,
		workSessionID: choice.id,
		kubeconfig:    path,
		proxyPort:     in.proxyPort,
		interrupted:   held.interrupt.fired.Load,
	}
	writer := kubeSessionWriter{
		exec: credentialPlugin(in.cluster),
		persist: func(session *kubernetes.KubeSessionResponse) (func() error, error) {
			record := kubeSessionRecord{
				Cluster:        in.cluster,
				ClusterID:      clusterID,
				WorkspaceName:  ac.WorkspaceName,
				WorkspaceURL:   ac.BaseURL,
				KubeSessionID:  session.ID,
				WorkSessionID:  choice.id,
				ChannelToken:   session.ChannelToken,
				TokenExpiredAt: session.TokenExpiredAt,
				ProxyURL:       session.ProxyURL,
				SavedAt:        time.Now().UTC(),
			}
			if err := config.WhileLoggedIn(login, func() error { return store.write(record) }); err != nil {
				if errors.Is(err, config.ErrLoginChanged) {
					return nil, errors.New("you logged out or logged in again while this login was running, so its kube session was not saved")
				}
				return nil, fmt.Errorf("failed to save the kube session: %w", err)
			}
			return func() error {
				return config.WhileLoggedIn(login, func() error { return store.restore(key, previous) })
			}, nil
		},
	}
	result, err := openKubeSession(ac, held.hold, opts, clusterID, writer)
	if err != nil {
		return kubeLoginError(err, in.cluster, choice.id)
	}
	// Closing the previous session below can take closeTimeout, which kubectl
	// should not spend locked out of the file.
	held.done()

	if err := printKubeLoginResult(ios, ios.Out, kubeLoginResult{
		kubeConfigResult:   *result,
		WorkSessionCreated: choice.created,
		Scopes:             choice.scopes,
		writesNotGranted:   choice.writesNotGranted,
	}, ac.Insecure, time.Now()); err != nil {
		return err
	}

	// Last, so the round trip is not part of what the user waits on: the
	// previous login's kube session is no longer reachable from kubectl.
	closePreviousSession(ios, ac, previous, result.KubeSessionID)
	return nil
}

// kubeLoginError is the failure to open or write the kube session. Every
// failure under --output json is an envelope, the gate refusal included.
func kubeLoginError(err error, clusterName, workSessionID string) error {
	return kubeSessionError(err, clusterName, workSessionID, opKubeLogin)
}

func credentialPlugin(cluster string) *kubeconfig.ExecUser {
	return &kubeconfig.ExecUser{
		Command: credentialPluginCommand,
		Args:    []string{"kube", "credentials", "--cluster", cluster},
	}
}

// closePreviousSession closes the kube session an earlier login to the
// cluster in this workspace opened, now that the context no longer reaches it.
func closePreviousSession(ios *utils.IOStreams, ac *client.AlpaconClient, previous *kubeSessionRecord, current string) {
	if previous == nil || previous.KubeSessionID == "" || strings.EqualFold(previous.KubeSessionID, current) {
		return
	}
	// The context already works, so a server that stops answering must not
	// hold the command, or the store lock that keeps out the next login of
	// this cluster, past closeTimeout.
	_, err := within(closeTimeout, nil, func() (struct{}, error) {
		return struct{}{}, kubernetes.CloseSession(ac, previous.KubeSessionID)
	})
	switch {
	case err == nil:
	case closeUnconfirmed(err):
		ios.Warning("Could not confirm that the previous kube session %s closed: %s. %s", previous.KubeSessionID, err, checkClosedAdvice)
	default:
		ios.Warning("Failed to close the previous kube session %s: %s. It stays open until its WorkSession ends.", previous.KubeSessionID, err)
	}
}

type workSessionChoice struct {
	id               string
	created          bool
	scopes           []string // as granted, when the command read the session
	adviseChangeKind bool

	writesNotGranted bool // the login asked for kube_write and the session became active without it
}

func chosen(ws *wsapi.WorkSession, created bool) workSessionChoice {
	return workSessionChoice{id: ws.ID, created: created, scopes: ws.Scopes}
}

// chooseWorkSession settles the WorkSession, waiting out an approval if one
// is pending. A refusal fails with the code it carries.
func chooseWorkSession(ios *utils.IOStreams, ac *client.AlpaconClient, in kubeLoginInput, clusterID string, previous *kubeSessionRecord) (workSessionChoice, error) {
	if strings.TrimSpace(clusterID) == "" {
		return workSessionChoice{}, errors.New("cluster ID is required")
	}
	want := scopesWant(clusterID, in.requesterType, loginScopes(in))
	now := time.Now()

	// A named session is used as given, and the server judges it; one still
	// waiting on approval is waited on first, which is how the command the
	// wait message prints resumes. A failed read leaves the judging to the
	// server too.
	if in.workSession != "" {
		ws, err := wsapi.GetWorkSession(ac, in.workSession)
		if errors.Is(err, utils.ErrInvalidID) {
			return workSessionChoice{}, utils.NewEnvelopeExitError(opKubeLogin, err, "Invalid --work-session: %s.", err)
		}
		if err != nil {
			ws = &wsapi.WorkSession{ID: in.workSession}
		}
		// No scopes: an older server's session holds kube, not kube_read.
		named := worksession.Want{ClusterID: clusterID, RequesterType: in.requesterType}
		return reuseWorkSession(ios, ac, in, ws, named.Waitable(ws, now), worksession.Want{})
	}

	// ALPACON_WORK_SESSION usually names the server session exec and websh
	// run under, so it is used only when it fits the cluster.
	if in.envSession != "" {
		ws, err := wsapi.GetWorkSession(ac, in.envSession)
		switch {
		case utils.IsAgentBlocked(err):
			return workSessionChoice{}, workSessionLookupError(err)
		case err == nil && want.Usable(ws, now):
			ios.Progress("Using WorkSession %s from %s.", utils.SanitizeTerminalText(ws.ID), worksession.WorkSessionEnvVar)
			return reuseWorkSession(ios, ac, in, ws, false, want)
		case err == nil && want.Waitable(ws, now):
			return reuseWorkSession(ios, ac, in, ws, true, want)
		default:
			ios.Progress("%s names a WorkSession that does not serve %s; looking for one that does.", worksession.WorkSessionEnvVar, utils.SanitizeTerminalText(in.cluster))
		}
	}

	// The session the previous login used is one read, and a failed read only
	// means it is not reused. The active WorkSession is not a candidate: it
	// can only hold a server session.
	if previous != nil && previous.WorkSessionID != "" {
		ws, err := wsapi.GetWorkSession(ac, previous.WorkSessionID)
		if utils.IsAgentBlocked(err) {
			return workSessionChoice{}, workSessionLookupError(err)
		}
		if err == nil && want.Usable(ws, now) {
			ios.Progress("Using WorkSession %s.", utils.SanitizeTerminalText(ws.ID))
			return reuseWorkSession(ios, ac, in, ws, false, want)
		}
	}

	ws, wait, err := findClusterSession(ios, ac, want, now)
	if err != nil {
		return workSessionChoice{}, workSessionLookupError(err)
	}
	if ws != nil {
		if !wait {
			ios.Progress("Using WorkSession %s.", utils.SanitizeTerminalText(ws.ID))
		}
		return reuseWorkSession(ios, ac, in, ws, wait, want)
	}

	return createClusterWorkSession(ios, ac, in, clusterID)
}

func reuseWorkSession(ios *utils.IOStreams, ac *client.AlpaconClient, in kubeLoginInput, ws *wsapi.WorkSession, wait bool, want worksession.Want) (workSessionChoice, error) {
	if in.changeInfo != (wsapi.ChangeInfoInput{}) {
		warning := "Reused an existing WorkSession. The change information was not sent."
		if ws.Status == wsapi.StatusPending {
			update := "run alpacon work-session update with this session's ID"
			if id, ok := worksession.ShellWord(ws.ID); ok {
				update = "run 'alpacon work-session update " + id + "'"
			}
			warning += " While approval is pending, " + update + " with the same change information flags."
		}
		ios.Warning("%s", warning)
	}
	if wait {
		return waitForWorkSession(ios, ac, in, ws, false, want)
	}
	return chosen(ws, false), nil
}

// loginScopes returns the scopes the login asks for: those --scope names, or
// kube_read alone for an AI agent that names none. It is nil when a person names
// none.
func loginScopes(in kubeLoginInput) []string {
	if in.scopes == nil && in.requesterType == "agent" {
		return []string{worksession.ScopeKubeRead}
	}
	return in.scopes
}

// scopesWant is the Want for the scopes a login asks for: at least kube_read,
// which every kube session needs. A login that asks only to read is not handed
// writes, by an earlier session or by an approval.
func scopesWant(clusterID, requesterType string, scopes []string) worksession.Want {
	want := worksession.Want{ClusterID: clusterID, RequesterType: requesterType, Scopes: scopes}
	if scopes == nil {
		want.Scopes = []string{worksession.ScopeKubeRead}
	} else if !slices.Contains(scopes, worksession.ScopeKubeWrite) {
		want.Without = []string{worksession.ScopeKubeWrite}
	}
	return want
}

// activated is the choice of a session that just became active. One that lacks
// kube_write is used as it is when every scope it holds was asked for and no
// other is missing. Any other session that lacks a scope the login asked for,
// or holds the kube_write a login that reads rules out, is refused.
func activated(in kubeLoginInput, ws *wsapi.WorkSession, created bool, want worksession.Want) (workSessionChoice, error) {
	choice := chosen(ws, created)
	unasked := slices.ContainsFunc(ws.Scopes, func(scope string) bool { return !slices.Contains(want.Scopes, scope) })
	if !unasked && slices.Equal(missingScopes(ws, want), []string{worksession.ScopeKubeWrite}) {
		choice.writesNotGranted = true
		return choice, nil
	}
	if err := scopeMismatchError(in, ws, want); err != nil {
		return workSessionChoice{}, err
	}
	return choice, nil
}

// missingScopes returns the scopes want asks for that ws does not hold.
func missingScopes(ws *wsapi.WorkSession, want worksession.Want) []string {
	var missing []string
	for _, scope := range want.Scopes {
		if !slices.Contains(ws.Scopes, scope) {
			missing = append(missing, scope)
		}
	}
	return missing
}

// scopeMismatchError refuses a session that became active without a scope the
// login asked for, or with one it rules out, before a kube session is opened
// on it.
func scopeMismatchError(in kubeLoginInput, ws *wsapi.WorkSession, want worksession.Want) error {
	missing := missingScopes(ws, want)
	var unasked []string
	for _, scope := range want.Without {
		if slices.Contains(ws.Scopes, scope) {
			unasked = append(unasked, scope)
		}
	}
	var problem string
	switch {
	case len(missing) > 0:
		problem = "without " + strings.Join(missing, ", ") + ", which this login asked for"
	case len(unasked) > 0:
		problem = "with " + strings.Join(unasked, ", ") + ", which this login did not ask for"
	default:
		return nil
	}
	use := resumeAction(in, ws.ID)
	how := "run '" + use.Command + "'"
	if use.Command == "" {
		use.Description = strings.TrimPrefix(use.Description, "once the session is active, ")
		how = use.Description
	} else {
		use.Description = "opens a kube session on the WorkSession as it is"
	}
	return utils.NewSessionEnvelopeExitError(opKubeLogin, ws.ID, []utils.NextAction{use}, nil,
		"WorkSession %s became active %s, so no kube session was opened. To use it as it is, %s.",
		utils.SanitizeTerminalText(ws.ID), problem, utils.SanitizeTerminalText(how))
}

// findClusterSession looks through the caller's own sessions for the cluster,
// so a login cut short while its WorkSession waited on approval resumes that
// session instead of filing a second request. A failed lookup is not fatal;
// the command goes on to create a session. Only a blocked AI agent's is.
func findClusterSession(ios *utils.IOStreams, ac *client.AlpaconClient, want worksession.Want, now time.Time) (*wsapi.WorkSession, bool, error) {
	failed := func(err error) (*wsapi.WorkSession, bool, error) {
		if utils.IsAgentBlocked(err) {
			return nil, false, err
		}
		ios.Warning("Could not look up your WorkSessions for the cluster: %s", err)
		return nil, false, nil
	}
	me, err := iam.GetCurrentUser(ac)
	if err != nil {
		return failed(err)
	}
	// Only a session still able to run is wanted, so the ended ones a cluster
	// gathers with every login are left on the server.
	sessions, err := wsapi.ListWorkSessions(ac, wsapi.SessionFilter{
		ClusterID:     want.ClusterID,
		Status:        strings.Join([]string{wsapi.StatusActive, wsapi.StatusApproved, wsapi.StatusPending}, ","),
		RequesterType: want.RequesterType,
		AssignedUser:  me.ID,
	})
	if err != nil {
		return failed(err)
	}
	ws, wait := worksession.Pick(sessions, want, now)
	return ws, wait, nil
}

func workSessionLookupError(err error) error {
	return utils.NewEnvelopeExitError(opKubeLogin, err, "Failed to look up your WorkSessions for the cluster: %s.", err)
}

// createClusterWorkSession files a WorkSession that targets the cluster alone
// and waits for it to activate.
func createClusterWorkSession(ios *utils.IOStreams, ac *client.AlpaconClient, in kubeLoginInput, clusterID string) (workSessionChoice, error) {
	interactive := !ios.AgentMode() && utils.IsInteractiveShell()
	var err error
	purpose := in.purpose
	if purpose == "" {
		if !interactive {
			return workSessionChoice{}, utils.NewUsageEnvelopeExitError(opKubeLogin, "No WorkSession for %s was found to reuse. Non-interactive mode requires --purpose, --scope and --duration to create one, or --work-session to name one.", in.cluster)
		}
		if purpose, err = utils.ReadRequiredInput("Purpose (what you're doing and why): "); err != nil {
			return workSessionChoice{}, err
		}
	}
	// An agent asks for reads unless it names writes: there is no one to ask,
	// and a write is a choice the agent makes with --scope.
	scopes := loginScopes(in)
	agentDefault := in.scopes == nil && scopes != nil
	if scopes == nil {
		if !interactive {
			return workSessionChoice{}, utils.NewUsageEnvelopeExitError(opKubeLogin, "Non-interactive mode requires --scope to create a WorkSession: kube_read to read, kube_read,kube_write to also change resources, and add kube_exec to exec into pods.")
		}
		if scopes, err = promptKubeScopes(ios); err != nil {
			return workSessionChoice{}, err
		}
	}
	duration := in.duration
	if duration == 0 {
		if !interactive {
			return workSessionChoice{}, utils.NewUsageEnvelopeExitError(opKubeLogin, "Non-interactive mode requires --duration (e.g. 2h) to create a WorkSession.")
		}
		if duration, err = promptDuration(ios); err != nil {
			return workSessionChoice{}, err
		}
	}

	if agentDefault {
		// Info, not Progress: the note is for the agent, which agent mode
		// would hide it from.
		ios.Info("Requesting the kube_read scope for reads. For writes, pass --scope kube_read,kube_write.")
	}
	session, err := wsapi.CreateWorkSession(ac, wsapi.WorkSessionCreateRequest{
		ChangeInfo:    in.changeInfo,
		Description:   purpose,
		RequesterType: in.requesterType,
		Scopes:        scopes,
		Clusters:      []string{clusterID},
		Duration:      wsapi.FormatDuration(duration),
	})
	if err != nil {
		if refusal := worksession.ChangeInfoExitError(opKubeLogin, err); refusal != nil {
			return workSessionChoice{}, refusal
		}
		if gateErr := utils.WorkSessionExitError(err, utils.OperationKube, in.cluster, config.ResolveAuthMethod(), ""); gateErr != nil {
			return workSessionChoice{}, gateErr
		}
		if hint := worksession.ClusterTargetErrorHint(err, scopes); hint != "" {
			return workSessionChoice{}, utils.NewEnvelopeExitError(opKubeLogin, err, "Failed to create a WorkSession: %s.", hint)
		}
		return workSessionChoice{}, utils.NewEnvelopeExitError(opKubeLogin, err, "Failed to create a WorkSession: %s.", err)
	}
	worksession.WarnDroppedChangeInfo(ios, in.changeInfo, session)
	ios.Progress("WorkSession %s created for %s (status: %s).", utils.SanitizeTerminalText(session.ID), utils.SanitizeTerminalText(in.cluster), utils.SanitizeTerminalText(session.Status))

	want := scopesWant(clusterID, in.requesterType, scopes)
	var choice workSessionChoice
	if session.Status == wsapi.StatusActive {
		choice, err = activated(in, session, true, want)
	} else {
		choice, err = waitForWorkSession(ios, ac, in, session, true, want)
	}
	choice.adviseChangeKind = session.ChangeInfo != nil && in.requesterType == "agent" && in.changeInfo.Kind == ""
	return choice, err
}

// waitForWorkSession waits for ws to activate, saying first how to come back
// to it, since Ctrl+C or the timeout leaves it waiting on approval. The
// approval may change the scopes, so activated checks the active session's
// against want's.
func waitForWorkSession(ios *utils.IOStreams, ac *client.AlpaconClient, in kubeLoginInput, ws *wsapi.WorkSession, created bool, want worksession.Want) (workSessionChoice, error) {
	resume := resumeAction(in, ws.ID)
	comeBack := "run '" + resume.Command + "'"
	if resume.Command == "" {
		comeBack = resume.Description
	}
	ios.Progress("WorkSession %s is %s; waiting up to %s for it to become active. To stop and come back later, press Ctrl+C and %s.",
		utils.SanitizeTerminalText(ws.ID), utils.SanitizeTerminalText(ws.Status), in.waitTimeout, utils.SanitizeTerminalText(comeBack))
	final, err := worksession.WaitForApproval(ios, ac, ws.ID, true, worksession.ApprovalPollInterval, in.waitTimeout)
	if err != nil {
		wait := resume // the re-run waits on ws itself, so it is the wait, not a step for after it
		if wait.Command != "" {
			wait.Description = "waits until the session is active, then writes the kubeconfig"
		} else {
			wait.Description = strings.TrimPrefix(wait.Description, "once the session is active, ") + "; it waits until the session is active, then writes the kubeconfig"
		}
		return workSessionChoice{}, worksession.WaitExitError(ios, opKubeLogin, ws, wait, utils.NextAction{}, err)
	}
	choice, err := activated(in, final, created, want)
	if err != nil {
		return workSessionChoice{}, err
	}
	if !ios.IsJSON() {
		worksession.PrintSessionAdvisories(ios, final)
	}
	return choice, nil
}

// resumeAction is the command that comes back to the WorkSession id, writing
// the same kubeconfig file through the same local proxy as this run.
func resumeAction(in kubeLoginInput, id string) utils.NextAction {
	return resumeActionFor(runtime.GOOS, in, id)
}

func resumeActionFor(goos string, in kubeLoginInput, id string) utils.NextAction {
	cluster, clusterOK := shellWordFor(goos, in.cluster)
	path, pathOK := shellWordFor(goos, in.kubeconfig)
	if !clusterOK || (in.kubeconfig != "" && !pathOK) {
		return utils.NextAction{Description: resumeProse(in)}
	}
	flags := ""
	if in.kubeconfig != "" {
		flags += " --kubeconfig " + path
	}
	if in.proxyPort != 0 {
		flags += fmt.Sprintf(" --proxy-port %d", in.proxyPort)
	}
	action := worksession.KubeLoginAction(cluster, id)
	if action.Command == "" { // only the ID could not be rendered, so the rest of the line still can
		action.Description = "once the session is active, run alpacon kube login " + cluster + flags + " with this session's ID in --work-session"
		return action
	}
	action.Command += flags
	return action
}

// resumeProse is the resume step as prose, naming each value as typed, for a line no quoting keeps literal.
func resumeProse(in kubeLoginInput) string {
	text := "once the session is active, run alpacon kube login for the cluster named " + in.cluster
	if in.kubeconfig != "" {
		text += ", with --kubeconfig set to the path " + in.kubeconfig
	}
	if in.proxyPort != 0 {
		text += fmt.Sprintf(", --proxy-port %d", in.proxyPort)
	}
	return text + ", and this session's ID in --work-session"
}

var kubeScopeChoices = []struct {
	scopes []string
	label  string
}{
	{[]string{worksession.ScopeKubeRead}, "kube_read                        Kubernetes read: get, list, watch, logs"},
	{[]string{worksession.ScopeKubeRead, worksession.ScopeKubeWrite}, "kube_read,kube_write             Kubernetes read and write: also create, update, patch, delete"},
	{[]string{worksession.ScopeKubeRead, worksession.ScopeKubeExec}, "kube_read,kube_exec              Kubernetes read and Pod access: also exec, attach, port-forward"},
	{[]string{worksession.ScopeKubeRead, worksession.ScopeKubeWrite, worksession.ScopeKubeExec}, "kube_read,kube_write,kube_exec   Kubernetes read, write and Pod access"},
}

func promptKubeScopes(ios *utils.IOStreams) ([]string, error) {
	_, _ = fmt.Fprintln(ios.ErrOut, "Scopes for the WorkSession:")
	for i, c := range kubeScopeChoices {
		fmt.Fprintf(ios.ErrOut, "  %d) %s\n", i+1, c.label)
	}
	for {
		answer, err := utils.ReadRequiredInput(fmt.Sprintf("Select [1-%d]: ", len(kubeScopeChoices)))
		if err != nil {
			return nil, err
		}
		if n, err := strconv.Atoi(strings.TrimSpace(answer)); err == nil && n >= 1 && n <= len(kubeScopeChoices) {
			return kubeScopeChoices[n-1].scopes, nil
		}
		scopes, err := parseKubeScopes(utils.SplitAndTrim(answer, ","))
		if err == nil {
			return scopes, nil
		}
		if errors.Is(err, worksession.ErrFormerKubeScope) {
			ios.Warning("%s.", err)
			continue
		}
		ios.Warning("Enter a number from 1 to %d, or scopes such as kube_read,kube_write.", len(kubeScopeChoices))
	}
}

func promptDuration(ios *utils.IOStreams) (time.Duration, error) {
	for {
		answer, err := utils.ReadRequiredInput("Duration (e.g. 1h, 2h): ")
		if err != nil {
			return 0, err
		}
		d, err := utils.ParsePositiveDuration("duration", answer)
		if err == nil {
			return d, nil
		}
		ios.Warning("%s.", err)
	}
}

// kubeLoginResult is what 'kube login' reports. It never holds the token.
type kubeLoginResult struct {
	kubeConfigResult
	WorkSessionCreated bool     `json:"work_session_created"`
	Scopes             []string `json:"scopes,omitempty"`

	writesNotGranted bool // warned about on stderr; Scopes says it under --output json
}

func printKubeLoginResult(ios *utils.IOStreams, stdout io.Writer, result kubeLoginResult, insecure bool, now time.Time) error {
	printKubeConfigWarnings(ios, &result.kubeConfigResult, insecure)
	if result.writesNotGranted {
		ios.Warning("Writes were not granted: WorkSession %s became active without kube_write, so Alpacon does not allow create, update, patch and delete on it. To ask for writes again, log in again with kube_write in --scope.", utils.SanitizeTerminalText(result.WorkSessionID))
	}

	if ios.IsJSON() {
		return printKubeResultJSON(stdout, result, result.outputFailure(opKubeLogin, result.WorkSessionCreated))
	}

	ios.Success("Context %q ready (session expires %s)", result.Context, formatExpiry(result.TokenExpiresAt, now))
	printKubeConfigNext(ios, &result.kubeConfigResult)
	return nil
}

// formatExpiry shows the time alone for an expiry later today, and the date
// with it otherwise.
func formatExpiry(t, now time.Time) string {
	local, today := t.Local(), now.Local()
	if local.Year() == today.Year() && local.YearDay() == today.YearDay() {
		return local.Format("15:04")
	}
	return local.Format("2006-01-02 15:04")
}
