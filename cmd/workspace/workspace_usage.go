package workspace

import (
	"encoding/json"

	"github.com/alpacax/alpacon-cli/api/workspace"
	"github.com/alpacax/alpacon-cli/config"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

// noLimitText replaces a null service limit for display: null means unlimited or
// fair use (never a plan-limit refusal on that axis), and a raw JSON null reads as
// a bug in the terminal.
const noLimitText = "fair use / no cap"

type renderedServiceUsage struct {
	Name         string  `json:"name"`
	Unit         string  `json:"unit"`
	Limit        any     `json:"limit"`
	CurrentUsage float64 `json:"current_usage"`
	CurrentCost  string  `json:"current_cost"`
	OverageCost  any     `json:"overage_cost"`
}

type renderedUsageEstimate struct {
	BillingPeriod workspace.BillingPeriod         `json:"billing_period"`
	Currency      string                          `json:"currency"`
	Subscription  workspace.Subscription          `json:"subscription"`
	Services      map[string]renderedServiceUsage `json:"services"`
	Metadata      *workspace.UsageMetadata        `json:"metadata"`
}

func renderUsageEstimate(estimate *workspace.UsageEstimate, jsonOutput bool) renderedUsageEstimate {
	services := make(map[string]renderedServiceUsage, len(estimate.Services))
	for key, svc := range estimate.Services {
		var limit any = noLimitText
		if svc.Limit != nil {
			limit = *svc.Limit
		}
		var overage any = svc.OverageCost
		if !jsonOutput {
			overage = svc.OverageCost["total"]
		}
		services[key] = renderedServiceUsage{
			Name:         svc.Name,
			Unit:         svc.Unit,
			Limit:        limit,
			CurrentUsage: svc.CurrentUsage,
			CurrentCost:  svc.CurrentCost,
			OverageCost:  overage,
		}
	}
	return renderedUsageEstimate{
		BillingPeriod: estimate.BillingPeriod,
		Currency:      estimate.Currency,
		Subscription:  estimate.Subscription,
		Services:      services,
		Metadata:      estimate.Metadata,
	}
}

func newWorkspaceUsageCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	return &cobra.Command{
		Use:   "usage",
		Short: "Retrieve workspace usage and billing estimate",
		Long:  "Display the current billing period usage and cost estimate for the workspace.",
		Example: `
	alpacon workspace usage
	alpacon ws usage`,
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			cfg, err := config.LoadConfig()
			if err != nil {
				return utils.NewExitError("Not logged in. Run 'alpacon login' first.")
			}
			if !cfg.IsSaaS() {
				return utils.NewExitError("This command is only available on Alpacon Cloud workspaces.")
			}

			alpaconClient, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			paymentBaseURL := workspace.PaymentAPIBaseURL

			workspaceID, err := workspace.GetWorkspaceID(alpaconClient, paymentBaseURL, alpaconClient.WorkspaceName)
			if err != nil {
				return utils.NewExitError("Failed to find workspace: %s.", err)
			}

			estimate, err := workspace.GetUsageEstimate(alpaconClient, paymentBaseURL, workspaceID)
			if err != nil {
				return utils.NewExitError("Failed to retrieve usage estimate: %s.", err)
			}

			data, err := json.Marshal(renderUsageEstimate(estimate, ios.IsJSON()))
			if err != nil {
				return utils.NewExitError("Failed to format usage data: %s.", err)
			}
			return ios.PrintJSON(data)
		}),
	}
}
