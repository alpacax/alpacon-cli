package metric

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	serverID    = "550e8400-e29b-41d4-a716-446655440000"
	otherID     = "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47"
	start       = "2026-12-19T00:00:00Z"
	end         = "2026-12-20T00:00:00.123456Z"
	metadata    = `"window":{"start":"` + start + `","end":"` + end + `","effective_start":"2026-12-19T01:00:00Z","effective_end":"` + end + `"},"limits":{"max_window_seconds":2678400,"max_servers_per_page":10,"max_points":8000},"retention_days":30`
	emptyServer = `{"server":{"id":"` + otherID + `","name":"my-other-server"},"points":[]}`
	pointServer = `{"server":{"id":"` + serverID + `","name":"my-server"},"points":[{"sampled_at":"2026-12-19T01:00:00Z","device":"sda","disk":"` + otherID + `","values":{"avg_read_bps":{"value":9007199254740993,"unit":"bytes_per_sec"},"peak_write_bps":{"value":12.500,"unit":"bytes_per_sec"}}}]}`
)

func buildMetric(factory clientFactory) cmdtest.Build {
	return func(ios *utils.IOStreams) *cobra.Command { return NewMetricCmd(factory, ios) }
}

type closedOutput struct{}

func (closedOutput) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestMetricJSONWriteFailure(t *testing.T) {
	t.Parallel()
	fake := cmdtest.Server(t, map[string]cmdtest.Reply{
		"GET /api/metrics/hourly/cpu/": {Status: 200, Body: `{"current":1,"count":1,"results":[` + emptyServer + `],` + metadata + `}`},
	})
	_, stderr, code := cmdtest.RunJSON(func(ios *utils.IOStreams) *cobra.Command {
		ios.Out = closedOutput{}
		return NewMetricCmd(fake.Factory(), ios)
	}, "cpu", "--tag", "env=prod", "--start", start)
	require.Equal(t, 1, code, stderr)
	assert.Contains(t, stderr, io.ErrClosedPipe.Error())
}

func TestMetricTagFilters(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, tag, want string }{
		{"key only", "team", "team"},
		{"colon in key", "cloud:region=us-east-1", "cloud:region:us-east-1"},
		{"separators in value", "ref=a:b=c", "ref:a:b=c"},
		{"empty value", "env=", "env:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := cmdtest.Server(t, map[string]cmdtest.Reply{
				"GET /api/metrics/daily/cpu/": {
					Status: http.StatusOK,
					Body:   `{"current":1,"count":1,"results":[` + emptyServer + `],` + metadata + `}`,
					Inspect: func(r *http.Request) {
						assert.Equal(t, []string{tc.want}, r.URL.Query()["tag"])
					},
				},
			})
			_, stderr, code := cmdtest.RunJSON(buildMetric(fake.Factory()), "cpu", "--resolution", "daily", "--tag", tc.tag, "--start", start)
			require.Equal(t, 0, code, stderr)
		})
	}
}

func TestMetricCombinesServersAndFreezesTheFirstWindow(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/metrics/hourly/disk-io/", r.URL.Path)
		q := r.URL.Query()
		want := url.Values{"servers": {serverID + "," + otherID}, "groups": {otherID, serverID}, "tag": {"env:prod,cloud:region:us-east-1"}, "device": {"sda"}}
		switch q.Get("page") {
		case "1":
			want.Set("page", "1")
			want.Set("start", "2026-12-19T09:00:00+09:00")
			_, _ = fmt.Fprint(w, `{"count":2,"current":1,"last":2,"previous":null,"next":2,"results":[`+pointServer+`],"extra":true,`+metadata+`}`)
		case "2":
			want.Set("page", "2")
			want.Set("start", start)
			want.Set("end", end)
			_, _ = fmt.Fprint(w, `{"count":2,"current":2,"last":2,"previous":1,"next":null,"results":[`+emptyServer+`],"retention_days":null,"limits":{},"window":{}}`)
		default:
			t.Errorf("unexpected page %q", q.Get("page"))
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		assert.Equal(t, want, q)
	}))
	defer ts.Close()
	out, stderr, code := cmdtest.RunJSON(buildMetric(cmdtest.ClientFactory(ts)), "disk-io", "--server", serverID, "--server", otherID, "--tag", "env=prod", "--tag", "cloud:region=us-east-1", "--group", otherID, "--group", serverID, "--device", "sda", "--start", "2026-12-19T09:00:00+09:00")
	require.Equal(t, 0, code, stderr)
	assert.Contains(t, stderr, "1 of 2 servers")
	assert.JSONEq(t, `{"count":2,"current":1,"last":1,"previous":null,"next":null,"results":[`+pointServer+","+emptyServer+`],"extra":true,`+metadata+`}`, out)
	assert.Contains(t, out, "9007199254740993")
	assert.Contains(t, out, "12.500")
}

func TestMetricStopsWithPartialServers(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		run  func(cmdtest.Build, ...string) (string, string, int)
	}{
		{"json", cmdtest.RunJSON}, {"table", cmdtest.RunCaptured},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Query().Get("page") == "1" {
					_, _ = fmt.Fprint(w, `{"count":3,"current":1,"next":2,"last":3,"results":[`+pointServer+`],`+metadata+`}`)
					return
				}
				assert.Equal(t, "2", r.URL.Query().Get("page"))
				w.WriteHeader(http.StatusForbidden)
				_, _ = fmt.Fprint(w, `{"code":"permission_denied","detail":"Access denied"}`)
			}))
			defer ts.Close()
			out, stderr, code := tc.run(buildMetric(cmdtest.ClientFactory(ts)), "disk-io", "--tag", "env=prod", "--device", "sda", "--start", start)
			require.Equal(t, 1, code, stderr)
			assert.Contains(t, stderr, "1 of 3 servers")
			if tc.name == "table" {
				assert.Contains(t, out, "my-server")
				assert.Contains(t, out, "bytes_per_sec")
				assert.Contains(t, stderr, "Partial metric history (servers loaded: 1)")
				return
			}
			assert.JSONEq(t, `{"count":3,"current":1,"last":1,"previous":null,"next":null,"results":[`+pointServer+`],`+metadata+`}`, out)
			lines := strings.Split(strings.TrimSpace(stderr), "\n")
			var failure struct {
				Partial    struct{ Count int }
				HTTPStatus int `json:"http_status"`
			}
			require.NoError(t, json.Unmarshal([]byte(lines[len(lines)-1]), &failure))
			assert.Equal(t, 1, failure.Partial.Count)
			assert.Equal(t, 403, failure.HTTPStatus)
		})
	}
}

func TestMetricTable(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ family, resolution, selector, query, key, unit string }{
		{"cpu", "hourly", "", "", "peak", "percent"},
		{"memory", "realtime", "", "", "usage", "percent"},
		{"disk-usage", "daily", "--device", "device", "free", "bytes"},
		{"disk-io", "hourly", "--device", "device", "peak_read_bps", "bytes_per_sec"},
		{"traffic", "daily", "--interface", "interface_name", "avg_input_bps", "bits_per_sec"},
		{"traffic", "hourly", "--interface", "interface_name", "avg_output_pps", "packets_per_sec"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			t.Parallel()
			args := []string{tc.family, "--resolution", tc.resolution, "--server", "my-server", "--start", start, "--end", end}
			want := url.Values{"servers": {serverID}, "start": {start}, "end": {end}, "page": {"1"}}
			if tc.selector != "" {
				args = append(args, tc.selector, "device-1")
				want.Set(tc.query, "device-1")
			}
			if tc.resolution != "realtime" {
				args = append(args, "--group", "my-group")
				want.Set("groups", otherID)
			}
			fake := cmdtest.Server(t, map[string]cmdtest.Reply{
				"GET /api/servers/servers/":                                 {Status: 200, Body: `{"count":1,"results":[{"id":"` + serverID + `","name":"my-server"}]}`},
				"GET /api/iam/groups/":                                      {Status: 200, Body: `{"count":1,"results":[{"id":"` + otherID + `","name":"my-group"}]}`},
				"GET /api/metrics/" + tc.resolution + "/" + tc.family + "/": {Status: 200, Inspect: func(r *http.Request) { assert.Equal(t, want, r.URL.Query()) }, Body: `{"count":1,"current":1,"next":null,"results":[{"server":{"id":"` + serverID + `","name":"my-server"},"points":[{"sampled_at":"` + end + `","values":{"` + tc.key + `":{"value":12.5,"unit":"` + tc.unit + `"}}}]}],` + metadata + `}`},
			})
			out, stderr, code := cmdtest.RunCaptured(buildMetric(fake.Factory()), args...)
			require.Equal(t, 0, code, stderr)
			assert.Contains(t, strings.Join(strings.Fields(out), " "), "my-server "+serverID+" "+end+" "+tc.key+" 12.5 "+tc.unit)
			assert.Contains(t, stderr, "2026-12-19T01:00:00Z")
			assert.Contains(t, stderr, "8000 points")
			assert.Contains(t, stderr, "30 days")
			assert.NotContains(t, stderr, "Fetching more")
		})
	}
}

func TestMetricNoData(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, body, wantOut, wantErr string }{
		{"empty selection", `{"current":1,"count":0,"results":[],` + metadata + `}`, "", "No visible servers matched"},
		{"outside retention", `{"current":1,"count":1,"results":[` + emptyServer + `],"window":{"start":"` + start + `","end":"` + end + `","effective_start":null,"effective_end":null},"limits":{"max_window_seconds":2678400,"max_servers_per_page":10,"max_points":8000},"retention_days":null}`, "my-other-server " + otherID + " No data", "outside the available history"},
		{"no samples", `{"current":1,"count":1,"results":[` + emptyServer + `],` + metadata + `}`, "my-other-server " + otherID + " No data", "Effective window"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := cmdtest.Server(t, map[string]cmdtest.Reply{"GET /api/metrics/hourly/cpu/": {Status: 200, Body: tc.body}})
			out, stderr, code := cmdtest.RunCaptured(buildMetric(fake.Factory()), "cpu", "--tag", "env=prod", "--start", start)
			require.Equal(t, 0, code, stderr)
			if tc.wantOut == "" {
				assert.Empty(t, out)
			} else {
				assert.Contains(t, strings.Join(strings.Fields(out), " "), tc.wantOut)
			}
			assert.Contains(t, stderr, tc.wantErr)
		})
	}
}

func TestMetricHelpDescribesServerSupport(t *testing.T) {
	t.Parallel()
	out, stderr, code := cmdtest.RunCaptured(buildMetric(cmdtest.NoClient), "cpu", "--help")
	require.Equal(t, 0, code, stderr)
	assert.Contains(t, out, "Match KEY or KEY=VALUE")
	assert.Contains(t, out, "--tag env=prod")
	assert.Contains(t, out, "The command needs a server that returns metrics history for several servers.")
}

func TestMetricRefusals(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		status     int
		body, want string
	}{
		{"older server", 400, `{"code":"required","field_errors":{"server":[{"code":"required","message":"This field is required."}]}}`, "The command needs a server that returns metrics history for several servers."},
		{"time or point limit", 400, `{"code":"date_range_too_large","detail":"Range too large."}`, "Shorten the interval"},
		{"server guidance", 403, `{"code":"workspace_extension_not_enabled","detail":"Extension disabled.","hint":"Ask an administrator to enable Metrics."}`, "Ask an administrator to enable Metrics."},
		{"plan", 402, `{"code":"workspace_extension_plan_required","detail":"Upgrade required."}`, "plan does not include Metrics"},
		{"extension", 403, `{"code":"workspace_extension_not_enabled","detail":"Extension disabled."}`, "Metrics is disabled"},
		{"permission", 403, `{"code":"permission_denied","detail":"Access denied."}`, "Access denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := cmdtest.Server(t, map[string]cmdtest.Reply{"GET /api/metrics/hourly/cpu/": {Status: tc.status, Body: tc.body}})
			out, stderr, code := cmdtest.RunJSON(buildMetric(fake.Factory()), "cpu", "--tag", "env=prod", "--start", start)
			require.Equal(t, 1, code, stderr)
			assert.Empty(t, out)
			assert.Contains(t, stderr, tc.want)
			assert.Contains(t, stderr, fmt.Sprintf(`"http_status":%d`, tc.status))
		})
	}
}

func TestMetricUsageBeforeLogin(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, args, want string }{
		{"selector", "cpu --start " + start, "--server"},
		{"missing start", "cpu --tag env=prod", "--start"},
		{"missing offset", "cpu --tag env=prod --start 2026-12-19T00:00:00", "--start"},
		{"empty window", "cpu --tag env=prod --start " + start + " --end " + start, "--end"},
		{"missing device", "disk-io --server my-server", "--device"},
		{"missing interface", "traffic --server my-server", "--interface"},
		{"tag separator", "cpu --tag env=prod,team=ops", "comma"},
		{"missing key", "cpu --tag =prod", "nonempty KEY"},
		{"colon separator", "cpu --tag env:prod", "KEY=VALUE"},
		{"multiple colons", "cpu --tag cloud:region:us-east-1", "KEY=VALUE"},
		{"empty value for colon key", "cpu --tag env=prod --tag cloud:region=", "nonempty value"},
		{"missing tag value", "cpu --tag env:", "--tag"},
		{"realtime filters", "cpu --resolution realtime --tag env=prod", "--server"},
		{"realtime fleet", "cpu --resolution realtime --server a --server b", "--server"},
		{"resolution", "memory --resolution weekly", "--resolution"},
		{"manual page", "cpu --page 2", "--page"},
		{"manual size", "cpu --page-size 1", "--page-size"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, stderr, code := cmdtest.RunCaptured(buildMetric(cmdtest.NoClient), strings.Fields(tc.args)...)
			require.Equal(t, 2, code, stderr)
			assert.Empty(t, out)
			assert.Contains(t, stderr, tc.want)
		})
	}
}
