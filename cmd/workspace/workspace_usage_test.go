package workspace

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/alpacax/alpacon-cli/api/workspace"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/config"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An Essentials fair-use axis (websh, webftp, websh-share) answers the estimate
// with a null limit, which must not print as a raw JSON null.
func TestRenderUsageEstimate_NullLimitRendersFairUseNoCap(t *testing.T) {
	t.Parallel()

	numericLimit := 20.0
	estimate := &workspace.UsageEstimate{
		Currency: "USD",
		Services: map[string]workspace.ServiceUsage{
			"websh": {
				Name:         "Websh",
				Unit:         "hour",
				Limit:        nil,
				CurrentUsage: 42,
				CurrentCost:  "0",
			},
			"server": {
				Name:         "Server",
				Unit:         "count",
				Limit:        &numericLimit,
				CurrentUsage: 5,
				CurrentCost:  "0",
			},
		},
	}

	rendered := renderUsageEstimate(estimate, true)
	require.Contains(t, rendered.Services, "websh")
	require.Contains(t, rendered.Services, "server")
	assert.Equal(t, noLimitText, rendered.Services["websh"].Limit)
	assert.InDelta(t, numericLimit, rendered.Services["server"].Limit, 0)

	// The rendered value must also survive the actual JSON encoding the command
	// sends to PrintJSON: a null limit becomes the string, not `null`.
	data, err := json.Marshal(rendered)
	require.NoError(t, err)

	var decoded struct {
		Services map[string]struct {
			Limit any `json:"limit"`
		} `json:"services"`
	}
	require.NoError(t, json.Unmarshal(data, &decoded))
	assert.Equal(t, noLimitText, decoded.Services["websh"].Limit)
	assert.InDelta(t, numericLimit, decoded.Services["server"].Limit, 0)
}

func TestWorkspaceUsageOverageCost(t *testing.T) {
	const estimate = `{
		"billing_period":{"start":"2026-04-01","end":"2026-04-30","total_days":30},
		"currency":"USD",
		"subscription":{"product_name":"Servers","plan_name":"Example","product_code":"servers","plan_code":"example",
			"base_quantity":2,"unit_price":"30.00","sub_total":"60.00","period":{"start":"2026-04-01","end":"2026-04-30"}},
		"services":{"server":{"name":"Servers","unit":"EA","limit":3,"current_usage":3,"current_cost":"90.00","overage_cost":%s}},
		"metadata":null%s
	}`
	for _, tt := range []struct {
		name, overage, text, summary string
	}{
		{"charge", `{"baseline":2,"unit_price":"1.00","arrears_basis":"count","reserved_server_days":60,"used_server_days":65,"total":"5.00","details":[]}`, `"5.00"`, `{"total":"65.00","sub_total":"60.00","details":{"units":9007199254740993,"rate":1.2300}}`},
		{"zero", `{"baseline":2,"unit_price":"1.00","arrears_basis":null,"reserved_server_days":null,"used_server_days":null,"total":"0.00","details":[]}`, `"0.00"`, `{"total":"0.00"}`},
		{"null", "null", "null", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var field string
			if tt.summary != "" {
				field = `,"summary":` + tt.summary
			}
			body := fmt.Sprintf(estimate, tt.overage, field)
			build := usageCommand(t, http.StatusOK, body)

			out, stderr, code := cmdtest.RunJSON(build)
			require.Zero(t, code, stderr)
			assert.Empty(t, stderr)
			assert.JSONEq(t, body, out)
			if tt.summary != "" {
				var result struct {
					Summary json.RawMessage `json:"summary"`
				}
				require.NoError(t, json.Unmarshal([]byte(out), &result))
				var raw bytes.Buffer
				require.NoError(t, json.Compact(&raw, result.Summary))
				assert.Equal(t, tt.summary, raw.String())
			}

			out, stderr, code = cmdtest.RunCaptured(build)
			require.Zero(t, code, stderr)
			assert.Empty(t, stderr)
			assert.JSONEq(t, fmt.Sprintf(estimate, tt.text, ""), out)
		})
	}
}

func TestWorkspaceUsageNoEstimate(t *testing.T) {
	const usage = `{
		"billing_period":{"start":"2026-04-01","end":"2026-04-30","total_days":30},
		"currency":"USD",
		"subscription":{"product_name":"Alpacon Core","plan_name":"Essentials","product_code":"core","plan_code":"essentials",
			"base_quantity":2,"unit_price":"30.00","sub_total":"60.00","period":{"start":"2026-04-01","end":"2026-04-30"}},
		"services":%s,
		"metadata":%s%s
	}`
	for _, tt := range []struct {
		name, services, rendered, metadata string
	}{
		{
			name:     "Free",
			services: `{"server":{"name":"Alpacon Core","unit":"EA","limit":3,"current_usage":2,"current_cost":"0.00"}}`,
			rendered: `{"server":{"name":"Alpacon Core","unit":"EA","limit":3,"current_usage":2,"current_cost":"0.00","overage_cost":null}}`,
			metadata: `{"plan":"Free","is_subscribed":false,"is_trialing":false,"is_paid":false,"available_credit":"12.50"}`,
		},
		{
			name:     "prepaid",
			services: `{"websh":{"name":"Websh","unit":"minutes","limit":null,"current_usage":42,"current_cost":"0.00"}}`,
			rendered: `{"websh":{"name":"Websh","unit":"minutes","limit":"fair use / no cap","current_usage":42,"current_cost":"0.00","overage_cost":null}}`,
			metadata: `{"plan":"Essentials","is_subscribed":true,"is_trialing":false,"is_paid":true,"available_credit":"7.25"}`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			build := usageCommand(t, http.StatusOK, fmt.Sprintf(usage, tt.services, tt.metadata, `,"summary":null`))

			out, stderr, code := cmdtest.RunCaptured(build)
			require.Zero(t, code, stderr)
			assert.JSONEq(t, fmt.Sprintf(usage, tt.rendered, tt.metadata, ""), out)
			assert.Equal(t, "There is no cost estimate for this plan.\n", stderr)

			out, stderr, code = cmdtest.RunJSON(build)
			require.Zero(t, code, stderr)
			assert.Empty(t, stderr)
			assert.JSONEq(t, fmt.Sprintf(usage, tt.rendered, tt.metadata, `,"summary":null`), out)
		})
	}
}

func TestWorkspaceUsageRefusals(t *testing.T) {
	for _, tt := range []struct {
		name                     string
		status                   int
		body, errorCode, message string
	}{
		{"forbidden", http.StatusForbidden, `{"code":"permission_denied"}`, "permission_denied", "You don't have permission to view billing for this workspace."},
		{"missing route", http.StatusNotFound, "", "http_404", "This server doesn't provide usage estimates yet."},
		{"unavailable", http.StatusServiceUnavailable, `{"code":"workspace_estimate_unavailable"}`, "workspace_estimate_unavailable", "The usage estimate is unavailable right now. Try again later."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			build := usageCommand(t, tt.status, tt.body)
			out, stderr, code := cmdtest.RunCaptured(build)
			assert.Equal(t, utils.ExitCodeGeneralError, code)
			assert.Empty(t, out)
			assert.Equal(t, "Error: "+tt.message+"\n", stderr)

			out, stderr, code = cmdtest.RunJSON(build)
			assert.Equal(t, utils.ExitCodeGeneralError, code)
			assert.Empty(t, out)
			var failure struct {
				ErrorCode string `json:"error_code"`
				Status    int    `json:"http_status"`
				Message   string `json:"message"`
			}
			require.NoError(t, json.Unmarshal([]byte(stderr), &failure))
			assert.Equal(t, tt.errorCode, failure.ErrorCode)
			assert.Equal(t, tt.status, failure.Status)
			assert.Equal(t, tt.message, failure.Message)
		})
	}
}

func TestWorkspaceUsageBillingHint(t *testing.T) {
	build := usageCommand(t, http.StatusForbidden, `{"code":"permission_denied","hint":"Check your permissions."}`)

	out, stderr, code := cmdtest.RunCaptured(build)
	assert.Equal(t, utils.ExitCodeGeneralError, code)
	assert.Empty(t, out)
	assert.Contains(t, stderr, "billing for this workspace")
	assert.Contains(t, stderr, "Hint: Check your permissions.")

	out, stderr, code = cmdtest.RunJSON(build)
	assert.Equal(t, utils.ExitCodeGeneralError, code)
	assert.Empty(t, out)
	var failure struct {
		Message   string `json:"message"`
		ErrorCode string `json:"error_code"`
		Server    struct {
			Hint string `json:"hint"`
		} `json:"server"`
	}
	require.NoError(t, json.Unmarshal([]byte(stderr), &failure))
	assert.Contains(t, failure.Message, "billing for this workspace")
	assert.Equal(t, "permission_denied", failure.ErrorCode)
	assert.Equal(t, "Check your permissions.", failure.Server.Hint)
}

func usageCommand(t *testing.T, status int, body string) cmdtest.Build {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	const host = "https://demo.us1.alpacon.io"
	require.NoError(t, config.CreateConfig(host, "demo", "", "", "access-token", "refresh-token", "", 3600, false))
	return func(ios *utils.IOStreams) *cobra.Command {
		var requests []string
		t.Cleanup(func() {
			assert.Equal(t, []string{"GET " + host + "/api/workspaces/workspaces/-/estimate/"}, requests)
		})
		httpClient := testutil.StubClient(func(r *http.Request) (int, string) {
			requests = append(requests, r.Method+" "+r.URL.String())
			return status, body
		})
		return newWorkspaceUsageCmd(func() (*client.AlpaconClient, error) {
			return &client.AlpaconClient{BaseURL: host, HTTPClient: httpClient, WorkspaceName: "demo"}, nil
		}, ios)
	}
}
