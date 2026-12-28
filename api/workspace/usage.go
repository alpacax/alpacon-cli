package workspace

import (
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/alpacax/alpacon-cli/api"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/utils"
)

const (
	PaymentAPIBaseURL    = "https://pay.alpacax.com"
	paymentWorkspacesURL = "/api/workspaces/workspaces/"
)

// GetWorkspaceID retrieves the workspace UUID from the payment API by matching schema_name.
// It follows pagination until the workspace is found or all pages are exhausted.
// The payment API uses page-number pagination: next/previous are integers, not URLs.
func GetWorkspaceID(ac *client.AlpaconClient, paymentBaseURL, workspaceName string) (api.PathID, error) {
	page := 1

	for {
		pageURL, err := utils.BuildURL(paymentBaseURL, paymentWorkspacesURL, map[string]string{"page": strconv.Itoa(page)})
		if err != nil {
			return api.PathID{}, err
		}
		body, err := ac.SendGetRequestToURL(pageURL)
		if err != nil {
			return api.PathID{}, fmt.Errorf("failed to list workspaces from payment API: %w", err)
		}

		var response struct {
			Next    *int `json:"next"`
			Results []struct {
				ID         string `json:"id"`
				SchemaName string `json:"schema_name"`
			} `json:"results"`
		}
		if err := json.Unmarshal(body, &response); err != nil {
			return api.PathID{}, fmt.Errorf("failed to parse workspace list: %w", err)
		}

		for _, ws := range response.Results {
			if ws.SchemaName == workspaceName {
				return api.RequireResponseID(ws.ID, "workspace")
			}
		}

		if response.Next == nil || *response.Next == 0 {
			break
		}
		page = *response.Next
	}

	return api.PathID{}, fmt.Errorf("workspace %q not found in payment API", workspaceName)
}

// BillingPeriod represents the billing period for a workspace.
type BillingPeriod struct {
	Start     string `json:"start"`
	End       string `json:"end"`
	TotalDays int    `json:"total_days"`
}

// SubscriptionPeriod represents the subscription period.
type SubscriptionPeriod struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

// Subscription represents the subscription details.
type Subscription struct {
	ProductName  string             `json:"product_name"`
	PlanName     string             `json:"plan_name"`
	ProductCode  string             `json:"product_code"`
	PlanCode     string             `json:"plan_code"`
	BaseQuantity int                `json:"base_quantity"`
	UnitPrice    string             `json:"unit_price"`
	SubTotal     string             `json:"sub_total"`
	Period       SubscriptionPeriod `json:"period"`
}

// OverageCost keeps every field of the server's breakdown for JSON output.
// Only the total is displayed separately.
type OverageCost map[string]json.RawMessage

// ServiceUsage represents usage details for a single service.
type ServiceUsage struct {
	Name         string      `json:"name"`
	Unit         string      `json:"unit"`
	Limit        *float64    `json:"limit"`
	CurrentUsage float64     `json:"current_usage"`
	CurrentCost  string      `json:"current_cost"`
	OverageCost  OverageCost `json:"overage_cost"`
}

// UsageMetadata holds account-level metadata for a workspace.
type UsageMetadata struct {
	Plan            string `json:"plan"`
	IsSubscribed    bool   `json:"is_subscribed"`
	IsTrialing      bool   `json:"is_trialing"`
	IsPaid          bool   `json:"is_paid"`
	AvailableCredit string `json:"available_credit"`
}

// UsageEstimate represents the full usage estimate response.
type UsageEstimate struct {
	BillingPeriod BillingPeriod           `json:"billing_period"`
	Currency      string                  `json:"currency"`
	Subscription  Subscription            `json:"subscription"`
	Services      map[string]ServiceUsage `json:"services"`
	Metadata      *UsageMetadata          `json:"metadata"`
}

// GetUsageEstimate retrieves the usage estimate for a workspace from the payment API.
func GetUsageEstimate(ac *client.AlpaconClient, paymentBaseURL string, workspaceID api.PathID) (*UsageEstimate, error) {
	estimateURL := api.IDURL(paymentBaseURL+paymentWorkspacesURL, workspaceID, "estimate", nil)
	body, err := ac.SendGetRequestToURL(estimateURL)
	if err != nil {
		return nil, fmt.Errorf("failed to retrieve usage estimate: %w", err)
	}

	var estimate UsageEstimate
	if err := json.Unmarshal(body, &estimate); err != nil {
		return nil, fmt.Errorf("failed to parse usage estimate: %w", err)
	}

	return &estimate, nil
}
