package workspace

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetUsageEstimate(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/workspaces/workspaces/-/estimate/", r.URL.Path)

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"currency": "KRW",
			"billing_period": map[string]any{
				"start":      "2026-04-01T00:00:00Z",
				"end":        "2026-04-30T23:59:59Z",
				"total_days": float64(30),
			},
			"subscription": map[string]any{
				"product_name": "Alpacon Core",
				"plan_name":    "Essentials",
				"sub_total":    "360000",
			},
			"services": map[string]any{},
			"metadata": nil,
		})
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	estimate, err := GetUsageEstimate(ac)
	require.NoError(t, err)
	assert.Equal(t, "KRW", estimate.Currency)
	assert.Equal(t, 30, estimate.BillingPeriod.TotalDays)
	assert.Equal(t, "Alpacon Core", estimate.Subscription.ProductName)
}

func TestGetUsageEstimate_ServerError(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"detail":"permission denied"}`))
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	_, err := GetUsageEstimate(ac)
	assert.Error(t, err)
}
