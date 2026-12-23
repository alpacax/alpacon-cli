package worksession

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"

	"github.com/alpacax/alpacon-cli/utils"
)

// The scopes a cluster work session holds: kube for reading the Kubernetes API
// (get, list, watch, logs), and on top of it kube_write for create, update,
// patch and delete, and kube_exec for exec, attach and port-forward into pods.
// A session still does only what the caller's role mappings on the cluster
// allow.
const (
	ScopeKube      = "kube"
	ScopeKubeWrite = "kube_write"
	ScopeKubeExec  = "kube_exec"
)

// kubeScopes are the only scopes a cluster session may hold, and the ones a
// server session may not, in the order the server lists them.
var kubeScopes = []string{ScopeKube, ScopeKubeWrite, ScopeKubeExec}

const clusterScopeUsage = "pass --scope kube to read, kube,kube_write to also change resources, and add kube_exec to exec into pods"

// IsKubeScope reports whether scope belongs to a cluster session.
func IsKubeScope(scope string) bool {
	return slices.Contains(kubeScopes, scope)
}

// NormalizeClusterScopes checks a scope list for a cluster session and puts
// it in the order the server lists it. kube_write and kube_exec imply kube,
// which every cluster session holds and the server requires in the list, so it
// is added rather than refused, the way --sudo adds the sudo scope; anything
// but the kube scopes is refused.
func NormalizeClusterScopes(scopes []string) ([]string, error) {
	var others []string
	for _, s := range scopes {
		if !IsKubeScope(s) {
			others = append(others, s)
		}
	}
	if len(others) > 0 {
		return nil, fmt.Errorf("a cluster session supports only kube, kube_write and kube_exec, not %s; %s", joinOrNone(others), clusterScopeUsage)
	}
	if len(scopes) == 0 {
		return nil, errors.New("a cluster session needs the kube scope; " + clusterScopeUsage)
	}
	normalized := []string{ScopeKube}
	for _, s := range kubeScopes {
		if s != ScopeKube && slices.Contains(scopes, s) {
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
const scopeTargetHint = "the scopes do not match the target: a cluster session always includes kube and may also include kube_write and kube_exec. A server session supports none of these scopes"

// olderServerScopeHint says what to do when a server that predates kube_write
// refused it. On such a server kube still covers writes.
const olderServerScopeHint = "this workspace's Alpacon server is older and does not know the kube_write scope; on that server kube still covers create, update, patch and delete, so run it again without kube_write"

// tokenKubeExecHint words a refused kube_exec on a session created with a
// personal API token, which the server makes an agent session.
const tokenKubeExecHint = "a work session created with a personal API token is an agent session, which cannot hold kube_exec; leave kube_exec out, or log in with 'alpacon login' to create a session of your own"

// refusedScopeList reports whether err is the server's 400 refusal of the
// scope list: the work_session_invalid_scope code, or a scopes field error
// coded invalid_choice, the way a server answers a preset it does not know.
func refusedScopeList(err error) bool {
	if utils.HTTPStatusCode(err) != http.StatusBadRequest {
		return false
	}
	code, _ := utils.ParseErrorResponse(err)
	return code == utils.WorkSessionInvalidScope || utils.HasFieldErrorCodeUnder(err, "scopes", utils.WorkSessionInvalidScope, "invalid_choice")
}

// refusedUnknownKubeWrite reports whether err names kube_write in scopes as an
// unknown choice, the one refusal that points at it rather than the list.
func refusedUnknownKubeWrite(err error, scopes []string) bool {
	i := slices.Index(scopes, ScopeKubeWrite)
	return i >= 0 && utils.HTTPStatusCode(err) == http.StatusBadRequest &&
		utils.HasFieldErrorCodeUnder(err, "scopes."+strconv.Itoa(i), "invalid_choice")
}

// refusedKubeWrite reports whether err refuses a scope list that asks for
// kube_write. It does not check the rest of the list.
func refusedKubeWrite(err error, scopes []string) bool {
	return slices.Contains(scopes, ScopeKubeWrite) && refusedScopeList(err)
}

// ClusterTargetErrorHint is TargetErrorHint for a create that targets a cluster
// with scopes already checked by NormalizeClusterScopes. Such a list fits a
// cluster, so a refusal of a list that asks for kube_write can only come from a
// server that does not know the scope yet, and says so instead of calling the
// scopes wrong.
func ClusterTargetErrorHint(err error, scopes []string) string {
	if refusedKubeWrite(err, scopes) {
		return olderServerScopeHint
	}
	return TargetErrorHint(err)
}
