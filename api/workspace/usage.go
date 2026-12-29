package workspace

import (
	"encoding/json"
	"fmt"

	"github.com/alpacax/alpacon-cli/client"
)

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
	Summary       json.RawMessage         `json:"summary"`
	Metadata      *UsageMetadata          `json:"metadata"`
}

// GetUsageEstimate reads the current workspace's estimate.
func GetUsageEstimate(ac *client.AlpaconClient) (*UsageEstimate, error) {
	body, err := ac.SendGetRequest("/api/workspaces/workspaces/-/estimate/")
	if err != nil {
		return nil, err
	}

	var estimate UsageEstimate
	if err := json.Unmarshal(body, &estimate); err != nil {
		return nil, fmt.Errorf("failed to parse usage estimate: %w", err)
	}

	return &estimate, nil
}
