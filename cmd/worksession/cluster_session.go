package worksession

import (
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/alpacax/alpacon-cli/utils"
)

// The scopes a cluster work session holds: kube_read for reading the Kubernetes API
// (get, list, watch, logs), and on top of it kube_write for create, update,
// patch and delete, and kube_exec for exec, attach and port-forward into pods.
// A session still does only what the caller's role mappings on the cluster
// allow.
const (
	ScopeKubeRead  = utils.OperationKube
	ScopeKubeWrite = "kube_write"
	ScopeKubeExec  = "kube_exec"
)

// kubeScopes are the only scopes a cluster session may hold, and the ones a
// server session may not, in the order the server lists them.
var kubeScopes = []string{ScopeKubeRead, ScopeKubeWrite, ScopeKubeExec}

const clusterScopeUsage = "pass --scope kube_read to read, kube_read,kube_write to also change resources, and add kube_exec to exec into pods"

// ErrFormerKubeScope refuses kube, the name kube_read had before the server
// renamed it. The server no longer takes it, so it is not kept as an alias.
var ErrFormerKubeScope = errors.New("the kube scope is now kube_read; use kube_read instead")

func refuseFormerKubeScope(scopes []string) error {
	if slices.Contains(scopes, "kube") {
		return ErrFormerKubeScope
	}
	return nil
}

// IsKubeScope reports whether scope belongs to a cluster session.
func IsKubeScope(scope string) bool {
	return slices.Contains(kubeScopes, scope)
}

// NormalizeClusterScopes checks a scope list for a cluster session and puts
// it in the order the server lists it. kube_write and kube_exec imply
// kube_read, which every cluster session holds, so it is added rather than
// refused, the way --sudo adds the sudo scope; anything but the kube scopes is
// refused.
func NormalizeClusterScopes(scopes []string) ([]string, error) {
	if err := refuseFormerKubeScope(scopes); err != nil {
		return nil, err
	}
	var others []string
	for _, s := range scopes {
		if !IsKubeScope(s) {
			others = append(others, s)
		}
	}
	if len(others) > 0 {
		return nil, fmt.Errorf("a cluster session supports only kube_read, kube_write and kube_exec, not %s; %s", joinOrNone(others), clusterScopeUsage)
	}
	if len(scopes) == 0 {
		return nil, errors.New("a cluster session needs the kube_read scope; " + clusterScopeUsage)
	}
	normalized := []string{ScopeKubeRead}
	for _, s := range kubeScopes {
		if s != ScopeKubeRead && slices.Contains(scopes, s) {
			normalized = append(normalized, s)
		}
	}
	return normalized, nil
}

func validateServerScopes(scopes []string) error {
	for _, s := range scopes {
		if IsKubeScope(s) {
			return fmt.Errorf("%q applies only to a session that targets a cluster; pass --cluster instead of --server", s)
		}
	}
	return nil
}

type clusterSessionFlags struct {
	accountSet bool
	sudoSet    bool
}

// validateClusterSession checks a cluster session's flags before any request
// and returns its scopes normalized. A kube session acts as the caller's own
// user name, so there is no account to name, and sudo has no meaning on a
// cluster.
func validateClusterSession(scopes []string, flags clusterSessionFlags) ([]string, error) {
	if flags.accountSet {
		return nil, errors.New("--account cannot be combined with --cluster; a kube session uses your own username")
	}
	if flags.sudoSet {
		return nil, errors.New("--sudo cannot be combined with --cluster")
	}
	return NormalizeClusterScopes(scopes)
}

// TargetErrorHint says what to do about the server's refusal of a work session's
// targets, scopes, lifetime or sudo patterns, or returns "" for any other error.
func TargetErrorHint(err error) string {
	if utils.IsOutcomeUnknown(err) { // the code answers a redirect hop, not the create
		return ""
	}
	code, _ := utils.ParseErrorResponse(err)
	switch code {
	case utils.WorkSessionMixedTargets:
		return "a work session targets servers or one cluster, never both"
	case utils.WorkSessionNoServers:
		return "a work session needs a target; pass --server or --cluster"
	case utils.WorkSessionTooManyClusters:
		return "a work session targets one cluster at most"
	case utils.WorkSessionInvalidScope:
		return scopeTargetHint
	case utils.ClusterNotFound:
		return "no cluster you can reach has that name; check 'alpacon kube ls'"
	case utils.WorkSessionTargetAccountNotApplicable:
		return "a cluster session uses your own username, so you can't specify an account"
	case utils.WorkSessionExpiresExceedsMaxTTL:
		return "the requested lifetime is longer than this workspace allows; ask for a shorter one"
	case utils.SudoPolicyPatternHasSudoPrefix:
		return "a --sudo pattern is the command without its leading sudo; remove the leading sudo from each pattern and run it again"
	}
	return ""
}

// scopeTargetHint words a scope list that does not fit the session's target.
const scopeTargetHint = "the scopes do not match the target: a cluster session always includes kube_read and may also include kube_write and kube_exec. A server session supports none of these scopes"

// olderServerScopeHint says what to do when a server that predates kube_read
// refused it. Such a server names the read scope kube, which the CLI no longer
// sends, so its sessions are created and changed elsewhere.
const olderServerScopeHint = "this workspace's Alpacon server is older and does not know the kube_read scope; until it is updated, create or change the session in the Alpacon web console, log in with 'alpacon login' without -t if you use an API token, and open the session with 'alpacon kube login CLUSTER --work-session SESSION_ID'"

// tokenKubeExecHint words a refused kube_exec on a session created with a
// personal API token, which the server makes an agent session.
const tokenKubeExecHint = "a work session created with a personal API token is an agent session, which cannot hold kube_exec; leave kube_exec out, or log in with 'alpacon login' to create a session of your own"

// agentKubeExecHint words a refused kube_exec on an existing agent session.
const agentKubeExecHint = "this is an agent session, which cannot hold kube_exec; it may hold kube_read and kube_write"

// refusedKubeRead reports whether err is the server's 400 refusal of a scope
// list that holds kube_read: the work_session_invalid_scope code, or a scopes
// field error coded invalid_choice, the way a server answers a preset it does
// not know. On a cluster session only a server older than kube_read answers so.
func refusedKubeRead(err error, scopes []string) bool {
	if !slices.Contains(scopes, ScopeKubeRead) || utils.KeepsOwnWording(err) || utils.HTTPStatusCode(err) != http.StatusBadRequest {
		return false
	}
	code, _ := utils.ParseErrorResponse(err)
	return code == utils.WorkSessionInvalidScope || utils.HasFieldErrorCodeUnder(err, "scopes", utils.WorkSessionInvalidScope, "invalid_choice")
}

// refusedAgentKubeExec reports whether err refuses kube_exec in scopes because
// the session is an agent's. The server checks that only after it knows every
// scope in the list, so an older server's refusal never reads as this one.
func refusedAgentKubeExec(err error, scopes []string) bool {
	if !slices.Contains(scopes, ScopeKubeExec) || utils.KeepsOwnWording(err) || utils.HTTPStatusCode(err) != http.StatusBadRequest {
		return false
	}
	code, _ := utils.ParseErrorResponse(err)
	return code == utils.WorkSessionScopeNotAllowed
}

// ClusterTargetErrorHint is TargetErrorHint for a create that targets a cluster
// with scopes already checked by NormalizeClusterScopes. Such a list fits a
// cluster, so a refusal of it can only come from a server that does not know
// kube_read yet, and says so instead of calling the scopes wrong.
func ClusterTargetErrorHint(err error, scopes []string) string {
	if refusedKubeRead(err, scopes) {
		return olderServerScopeHint
	}
	return TargetErrorHint(err)
}
