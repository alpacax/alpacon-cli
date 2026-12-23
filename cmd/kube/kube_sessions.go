package kube

import (
	"errors"
	"strings"
	"time"

	"github.com/alpacax/alpacon-cli/api/kubernetes"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

const opKubeSessions = "kube_sessions"

func newKubeSessionsCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	var (
		clusterFlag string
		all         bool
	)
	cmd := &cobra.Command{
		Use:   "sessions",
		Short: "List kube sessions",
		Long: `List the open kube sessions you can see, newest first: your own, and on a
cluster you manage, everyone's, which is why each row names its user. Use --all
to include closed sessions.

A session shows as open until the server closes it, which can be a few minutes
after its token has expired.

The kind column says what the session was used for: api when it opened no
exec, attach or port-forward stream, otherwise the kind of its newest stream
(exec, attach or port_forward), or unknown when the server has not recorded
that kind.

The external grants column marks a session that opened even though its
cluster grants sessions more than Alpacon does through RBAC bindings made
outside Alpacon: it counts those grants, cluster-wide and namespaced, with a
"+" when the cluster's check did not finish, or shows 'unknown' when the server's
counts are unavailable.`,
		Example: `  alpacon kube sessions
  alpacon kube sessions --cluster prod-east
  alpacon kube sessions --all --output json`,
		Args: cobra.NoArgs,
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			cluster := strings.TrimSpace(clusterFlag)
			if cmd.Flags().Changed("cluster") && cluster == "" {
				return utils.NewUsageEnvelopeExitError(opKubeSessions, "--cluster must name a cluster.")
			}

			ac, err := newClient()
			if err != nil {
				return utils.NewEnvelopeExitError(opKubeSessions, err, "Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			rows, err := listKubeSessions(ios, ac, cluster, all)
			if err != nil {
				// Both lists answer 404 only when the surface is off. A named exit code keeps that
				// expected refusal free of the "report an issue" footer.
				if kubernetes.IsSurfaceOff(err) {
					return utils.NewEnvelopeExitErrorWithCode(utils.ExitCodeGeneralError, opKubeSessions, err, "%s", kubernetes.SurfaceNotEnabledMessage)
				}
				if lookupErr, ok := errors.AsType[*clusterLookupError](err); ok {
					return utils.NewEnvelopeExitError(opKubeSessions, lookupErr.err, "Failed to find the cluster: %s.", lookupErr.err)
				}
				return utils.NewEnvelopeExitError(opKubeSessions, err, "Failed to retrieve the kube sessions: %s.", err)
			}

			return ios.PrintTable(rows)
		}),
	}
	cmd.Flags().StringVar(&clusterFlag, "cluster", "", "only sessions on this cluster")
	cmd.Flags().BoolVar(&all, "all", false, "include closed sessions")
	return cmd
}

// listKubeSessions reads the rows. A cluster name goes to the server as its ID,
// so the filtering stays on the server. The session list names clusters by ID
// alone, so without --cluster the names come from one read of the cluster list;
// if that fails the rows show the IDs.
func listKubeSessions(ios *utils.IOStreams, ac *client.AlpaconClient, cluster string, all bool) ([]kubernetes.KubeSessionAttributes, error) {
	status := kubernetes.SessionStatusOpen
	if all {
		status = ""
	}

	var clusterID string
	var names map[string]string
	if cluster != "" {
		id, err := kubernetes.GetClusterIDByName(ac, cluster)
		if err != nil {
			return nil, &clusterLookupError{err: err}
		}
		clusterID = id
		names = map[string]string{id: cluster}
	}

	sessions, err := kubernetes.GetSessionList(ac, clusterID, status)
	if err != nil {
		return nil, err
	}

	if cluster == "" && len(sessions) > 0 {
		found, err := kubernetes.GetClusterNames(ac)
		if err != nil {
			ios.Warning("Could not resolve cluster names; showing IDs instead: %s", err)
		}
		names = found
	}
	return kubernetes.ProjectSessions(sessions, names, time.Local), nil
}
