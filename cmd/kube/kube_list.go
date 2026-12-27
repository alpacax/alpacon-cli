package kube

import (
	"github.com/alpacax/alpacon-cli/api/kubernetes"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newKubeListCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	return &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List Kubernetes clusters",
		Long: `List the Kubernetes clusters registered in the workspace, with each
cluster's provider, Kubernetes version, node count, and whether its agent is
connected. A version or node count the agent has not reported yet is blank.

` + rbacDriftHelp,
		Example: `  alpacon kube ls
  alpacon k8s ls --output json`,
		Args: cobra.NoArgs,
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			ac, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			clusterList, err := kubernetes.GetClusterList(ac)
			if err != nil {
				if kubernetes.IsSurfaceOff(err) {
					return notEnabledError()
				}
				return utils.NewExitError("Failed to retrieve the clusters: %s.", err)
			}

			return ios.PrintTable(clusterList)
		}),
	}
}
