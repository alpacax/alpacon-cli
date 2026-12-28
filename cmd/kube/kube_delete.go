package kube

import (
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"slices"

	"github.com/alpacax/alpacon-cli/api"
	"github.com/alpacax/alpacon-cli/api/kubernetes"
	"github.com/alpacax/alpacon-cli/api/mfa"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/kubeconfig"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

const opKubeDelete = "kube_delete"

// codePermissionDenied is the generic 403 the server sends a caller who is
// neither a workspace admin nor a manager of the cluster.
const codePermissionDenied = "permission_denied"

// kubeDeleteOptions are the seams a test replaces: the confirmation prompt, and
// what reports whether this machine still holds a login to the deleted cluster.
type kubeDeleteOptions struct {
	confirm  func(msg string, args ...any) (bool, error)
	leftHere func(cluster, clusterID string) bool
}

// kubeDeleteResult is what --output json prints on success.
type kubeDeleteResult struct {
	Cluster string `json:"cluster"`
	ID      string `json:"id"`
	// LocalContext reports that this machine still holds the cluster's
	// kubeconfig context or saved kube session, and that 'kube logout' removes
	// it without removing another cluster's login of the same name.
	LocalContext bool               `json:"local_context"`
	NextActions  []utils.NextAction `json:"next_actions,omitempty"`
}

func newKubeDeleteCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	return newKubeDeleteCmdWith(newClient, ios, kubeDeleteOptions{
		confirm:  utils.Confirm,
		leftHere: loginLeftOnThisMachine,
	})
}

func newKubeDeleteCmdWith(newClient clientFactory, ios *utils.IOStreams, opts kubeDeleteOptions) *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:     "delete CLUSTER",
		Aliases: []string{"rm"},
		Short:   "Delete a Kubernetes cluster",
		Long: `Delete a Kubernetes cluster from the workspace. The server also removes the
cluster's role mappings and ends its open kube sessions. The command asks for
confirmation first unless --yes is given.

A cluster whose agent is connected cannot be deleted. Uninstall the agent from
the cluster first, with kubectl pointed at that cluster. An agent installed with
Helm is removed with the release name and namespace it was installed with; by
default:

  helm uninstall alpamon-kube --namespace alpacon-system

An agent installed from the static manifest is removed with the same file or
URL it was applied from, for example:

  kubectl delete -f alpamon-kube.yaml

Once 'alpacon kube ls' shows the cluster as not connected, run this command
again.

Uninstalling the agent leaves its credentials Secret, alpamon-kube-credentials,
in the agent's namespace. The agent reuses that Secret instead of registering, so
to register the same cluster again, delete it first:

  kubectl delete secret alpamon-kube-credentials --namespace alpacon-system

A registration Secret you created yourself, to hand the agent its registration
token, also stays after the uninstall; it is yours to delete with
'kubectl delete secret'.

Deleting a cluster changes nothing on this machine. When an earlier 'alpacon
kube login' or 'alpacon kube config' left the cluster's context here, the
command names 'alpacon kube logout CLUSTER', which removes it. It skips that
suggestion if logging out by cluster name could also remove a login to a cluster
with the same name in another workspace, as when two kubeconfig files name the
context with different servers.

A workspace admin, or an owner or manager of a group the cluster belongs to, can
delete a cluster.`,
		Example: `  alpacon kube delete prod-cluster
  alpacon kube rm prod-cluster -y
  alpacon kube delete prod-cluster --yes --output json`,
		Args: cobra.ExactArgs(1),
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			return runKubeDelete(newClient, ios, opts, args[0], yes)
		}),
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Skip confirmation prompt")
	return cmd
}

// runKubeDelete asks for confirmation before any request, so a declined
// prompt sends nothing, then resolves the cluster and deletes it.
func runKubeDelete(newClient clientFactory, ios *utils.IOStreams, opts kubeDeleteOptions, name string, yes bool) error {
	name, err := api.RequireName(name, "cluster name is required")
	if err != nil {
		return utils.NewUsageExitError("%s", err)
	}

	if !yes {
		proceed, err := opts.confirm("Delete cluster '%s', removing its role mappings and ending its open Kubernetes sessions?", name)
		if err != nil || !proceed {
			return err
		}
	}

	ac, err := newClient()
	if err != nil {
		return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
	}

	clusterID, err := kubernetes.GetClusterIDByName(ac, name)
	if err != nil {
		// Only the list endpoint's 404 means the surface is off.
		if kubernetes.IsSurfaceOff(err) {
			return notEnabledError()
		}
		if errors.Is(err, api.ErrNotFound) {
			return clusterNotFoundError(name)
		}
		return utils.NewExitError("Failed to retrieve the cluster: %s.", err)
	}

	del := func() error { return kubernetes.DeleteCluster(ac, clusterID) }
	if err := del(); err != nil {
		// A cluster belongs to the workspace, not a server, so an MFA refusal
		// takes the workspace's step-up.
		if err = utils.HandleCommonErrors(err, "", mfa.WorkspaceErrorCallbacks(ac, del)); err != nil {
			if exitErr, ok := errors.AsType[*utils.ExitError](err); ok {
				return exitErr
			}
			if utils.HTTPStatusCode(err) == http.StatusNotFound && !utils.IsOutcomeUnknown(err) {
				return deleteNotFoundError(ac, name, clusterID, err)
			}
			return deleteClusterError(name, err)
		}
	}

	result := kubeDeleteResult{Cluster: name, ID: clusterID, LocalContext: opts.leftHere(name, clusterID)}
	if result.LocalContext {
		result.NextActions = []utils.NextAction{logoutAction(name)}
	}
	return printKubeDeleteResult(ios, result)
}

// logoutAction names 'kube logout' for the cluster, as a command when the
// name can be written as one shell word on this platform and in words
// otherwise.
func logoutAction(name string) utils.NextAction { return logoutActionFor(runtime.GOOS, name) }

func logoutActionFor(goos, name string) utils.NextAction {
	const what = "remove the cluster's kubeconfig context and saved kube session from this machine"
	if quoted, ok := shellWordFor(goos, name); ok {
		return utils.NextAction{Command: "alpacon kube logout " + quoted, Description: what}
	}
	return utils.NextAction{Description: "run 'alpacon kube logout' with this cluster's name to " + what}
}

// clusterNotFoundError is a name no visible cluster has. The server hides a
// cluster the caller cannot see, so the two cannot be told apart.
func clusterNotFoundError(name string) error {
	return utils.NewExitErrorWithCode(utils.ExitCodeGeneralError,
		"Cluster '%s' does not exist, or you cannot see it. Run 'alpacon kube ls' to list the clusters you can see.", name)
}

// deleteClusterError words a failed delete. A refusal that carries a server
// hint keeps the server's guidance, which the error output prints under this
// line, in place of the CLI's own.
func deleteClusterError(name string, err error) error {
	code, _ := utils.ParseErrorResponse(err)
	ownWords := !utils.KeepsOwnWording(err)
	switch status := utils.HTTPStatusCode(err); {
	case status == http.StatusBadRequest && code == kubernetes.CodeClusterCannotBeDeleted && ownWords:
		again := "this command again"
		if quoted, ok := shellWord(name); ok {
			again = "'alpacon kube delete " + quoted + "' again"
		}
		return utils.NewExitError("%s", utils.Reword(err, fmt.Sprintf(
			"Cluster '%s' is connected, so it cannot be deleted. Uninstall the agent from the cluster first, "+
				"with kubectl pointed at that cluster (by default 'helm uninstall alpamon-kube --namespace alpacon-system', "+
				"or 'kubectl delete -f' with the manifest it was installed from), "+
				"then run %s once 'alpacon kube ls' shows it as not connected.", name, again)))
	case status == http.StatusForbidden && (code == "" || code == codePermissionDenied) && ownWords:
		return utils.NewExitError("%s", utils.Reword(err, fmt.Sprintf(
			"You may not delete cluster '%s'. A workspace admin, or an owner or manager of a group the cluster "+
				"belongs to, can delete it.", name)))
	}
	return utils.NewExitError("Failed to delete the cluster: %s.", err)
}

// deleteNotFoundError words a 404 on the DELETE of a cluster the name lookup
// had just found. The server answers 404 for a cluster that is gone or no
// longer visible to the caller, and for every path under /api/kubernetes/
// once the Kubernetes surface is off, so the lookup runs again to tell them
// apart, and to catch another cluster that took the name meanwhile. The 404
// itself means the server deleted nothing.
func deleteNotFoundError(ac *client.AlpaconClient, name, clusterID string, deleteErr error) error {
	foundID, err := kubernetes.GetClusterIDByName(ac, name)
	switch {
	case err == nil && foundID != clusterID:
		// Another cluster took the name: a retry by name would delete it.
		return utils.NewEnvelopeExitErrorWithCode(utils.ExitCodeGeneralError, opKubeDelete, deleteErr,
			"Cluster '%s' was not deleted by this command: the cluster it looked up (ID %s) no longer exists or you "+
				"can no longer see it, and another cluster (ID %s) now has that name. Run 'alpacon kube describe' with "+
				"that name to check it before deleting anything.",
			name, clusterID, foundID)
	case err == nil:
		return utils.NewExitError("Failed to delete the cluster: %s.", deleteErr)
	case utils.IsAgentBlocked(err):
		return utils.NewExitError("Failed to delete the cluster: %s.", err)
	case kubernetes.IsSurfaceOff(err):
		return notEnabledError()
	case errors.Is(err, api.ErrNotFound):
		// The envelope keeps the DELETE's 404 for --output json.
		return utils.NewEnvelopeExitErrorWithCode(utils.ExitCodeGeneralError, opKubeDelete, deleteErr,
			"Cluster '%s' was not deleted by this command: it no longer exists, or you can no longer see it. "+
				"Run 'alpacon kube ls' to list the clusters you can see.", name)
	}
	return utils.NewExitError("Failed to delete the cluster: %s.", deleteErr)
}

func printKubeDeleteResult(ios *utils.IOStreams, result kubeDeleteResult) error {
	if ios.IsJSON() {
		return printKubeResultJSON(ios.Out, result, utils.Failure{
			Operation: opKubeDelete, Message: fmt.Sprintf("Cluster %q was deleted", result.Cluster), NextActions: result.NextActions,
		})
	}
	ios.Success("Cluster deleted: %s", result.Cluster)
	for _, action := range result.NextActions {
		if action.Command != "" {
			ios.Info("This machine still has a kubeconfig context or saved kube session for the cluster; run '%s' to remove it.", action.Command)
			continue
		}
		ios.Info("This machine still has a kubeconfig context or saved kube session for the cluster; %s.", action.Description)
	}
	return nil
}

// loginLeftOnThisMachine reports whether this machine still holds a login to
// the deleted cluster, looking where kubectl reads without --kubeconfig. A
// file or store it cannot read counts as holding nothing: the answer only
// decides whether to name 'kube logout'.
func loginLeftOnThisMachine(cluster, clusterID string) bool {
	paths, err := kubeconfig.SearchPaths("")
	if err != nil {
		paths = nil
	}
	store, err := defaultKubeSessionStore()
	if err != nil {
		return loginLeftIn(paths, nil, cluster, clusterID)
	}
	records, _ := store.records(cluster)
	return loginLeftIn(paths, records, cluster, clusterID)
}

// loginLeftIn reports whether 'kube logout CLUSTER' would clean up a login to
// the cluster named cluster with ID clusterID that records or the kubeconfig
// files at paths still hold, and nothing else. kube logout works by name in
// every file, so each server an alpacon-CLUSTER context or cluster reaches has
// to be this cluster's: a saved kube session for clusterID names it. A server a
// saved session of another cluster names, as a login to another workspace
// leaves, makes the answer false, and so does a server no saved session names
// beside one that this cluster's names, or beside another such server, since
// any of those may be another cluster's. A lone server no saved session
// names, as 'kube config' leaves, counts as this cluster's only when no saved
// session of this cluster exists: a login to it would have written the
// session's server. An entry that reaches no server leaves kube logout to pick
// a saved session by workspace, or the only one there is, so a saved session
// of another cluster makes the answer false there too.
func loginLeftIn(paths []string, records []kubeSessionRecord, cluster, clusterID string) bool {
	ours := slices.ContainsFunc(records, func(r kubeSessionRecord) bool { return r.ClusterID == clusterID })
	name := contextPrefix + cluster
	held := slices.ContainsFunc(paths, func(path string) bool {
		h, err := kubeconfig.Inspect(path, name)
		return err == nil && h.Entry
	})
	if !held {
		return ours
	}
	var servers []string
	for _, target := range kubeconfig.ContextTargets(paths, name) {
		servers = append(servers, target.Server)
	}
	servers = append(servers, kubeconfig.ClusterServers(paths, name)...)
	reached := false
	var unknown []string // servers no saved session names
	for _, server := range servers {
		if server == "" {
			continue
		}
		reached = true
		r := pickRecord(records, server, "")
		switch {
		case r != nil && r.ClusterID != clusterID:
			return false
		case r == nil && !slices.Contains(unknown, server):
			unknown = append(unknown, server)
		}
	}
	if !reached {
		return !slices.ContainsFunc(records, func(r kubeSessionRecord) bool { return r.ClusterID != clusterID })
	}
	return len(unknown) == 0 || (!ours && len(unknown) == 1)
}
