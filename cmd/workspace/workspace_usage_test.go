package workspace

import (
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
	t.Setenv("HOME", t.TempDir())
	require.NoError(t, config.CreateConfig("https://demo.us1.alpacon.io", "demo", "", "", "access-token", "refresh-token", "", 3600, false))

	const estimate = `{
		"billing_period":{"start":"2026-04-01","end":"2026-04-30","total_days":30},
		"currency":"USD",
		"subscription":{"product_name":"Servers","plan_name":"Example","product_code":"servers","plan_code":"example",
			"base_quantity":2,"unit_price":"30.00","sub_total":"60.00","period":{"start":"2026-04-01","end":"2026-04-30"}},
		"services":{"server":{"name":"Servers","unit":"EA","limit":3,"current_usage":3,"current_cost":"90.00","overage_cost":%s}},
		"metadata":null
	}`
	for _, tt := range []struct {
		name, overage, text string
	}{
		{"charge", `{"baseline":2,"unit_price":"1.00","arrears_basis":"count","reserved_server_days":60,"used_server_days":65,"total":"5.00","details":[]}`, `"5.00"`},
		{"zero", `{"baseline":2,"unit_price":"1.00","arrears_basis":null,"reserved_server_days":null,"used_server_days":null,"total":"0.00","details":[]}`, `"0.00"`},
		{"null", "null", "null"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := fmt.Sprintf(estimate, tt.overage)
			factory := func() (*client.AlpaconClient, error) {
				httpClient := testutil.StubClient(func(r *http.Request) (int, string) {
					switch r.URL.Path {
					case "/api/workspaces/workspaces/":
						return http.StatusOK, `{"results":[{"id":"ws-1","schema_name":"demo"}]}`
					case "/api/workspaces/workspaces/ws-1/estimate/":
						return http.StatusOK, body
					default:
						t.Errorf("unexpected path %s", r.URL.Path)
						return http.StatusNotFound, ""
					}
				})
				return &client.AlpaconClient{HTTPClient: httpClient, WorkspaceName: "demo"}, nil
			}
			build := func(ios *utils.IOStreams) *cobra.Command {
				return newWorkspaceUsageCmd(factory, ios)
			}

			out, stderr, code := cmdtest.RunJSON(build)
			require.Zero(t, code, stderr)
			assert.JSONEq(t, body, out)

			out, stderr, code = cmdtest.RunCaptured(build)
			require.Zero(t, code, stderr)
			assert.JSONEq(t, fmt.Sprintf(estimate, tt.text), out)
		})
	}
}
