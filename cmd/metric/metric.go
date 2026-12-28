package metric

import (
	"net/http"
	"strings"
	"time"

	"github.com/alpacax/alpacon-cli/api/iam"
	"github.com/alpacax/alpacon-cli/api/metric"
	"github.com/alpacax/alpacon-cli/api/server"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

type clientFactory = func() (*client.AlpaconClient, error)

const historyRequirement = "The command needs a server that returns metrics history for several servers."

const historyHelp = historyRequirement + `
With older servers, the CLI explains that this feature requires metric history
for multiple servers.

Select servers with --server, --tag or --group. Repeat a flag to list more
values. Results match any listed server, all listed tags, and any listed group.
As in alpacon server ls, use --tag KEY to check for a tag or --tag KEY=VALUE
to match its value. A key containing a colon needs a nonempty value, as in
--tag cloud:region=us-east-1. Use one flag per tag and omit commas.
Specify --start and optionally --end as RFC 3339 timestamps with offsets.

Hourly history covers up to 31 days and daily history up to 365 days.
Realtime covers the last 12 hours for one --server without tags or groups.
The CLI fetches metric history for all matching servers in order. Use --output
json for one document with the window, limits and measurements grouped by server.`

func NewMetricCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "metric",
		Aliases: []string{"metrics"},
		Short:   "Read metric history by server",
		Long:    historyHelp,
		Example: "  alpacon metric cpu --tag env=prod --tag team --start 2026-12-19T00:00:00Z --end 2026-12-20T00:00:00Z",
		RunE:    func(cmd *cobra.Command, args []string) error { return utils.RequireSubcommand(cmd) },
	}
	cmd.AddCommand(
		newHistoryCmd(newClient, ios, "cpu", "CPU usage", "--tag env=prod --tag team"),
		newHistoryCmd(newClient, ios, "memory", "memory usage", "--group my-group"),
		newHistoryCmd(newClient, ios, "disk-usage", "disk usage", "--server my-server --device /dev/sda1"),
		newHistoryCmd(newClient, ios, "disk-io", "disk I/O", "--server my-server --device sda"),
		newHistoryCmd(newClient, ios, "traffic", "network traffic", "--server my-server --interface eth0"),
	)
	return cmd
}

func newHistoryCmd(newClient clientFactory, ios *utils.IOStreams, family, label, example string) *cobra.Command {
	q := metric.Query{Family: family}
	cmd := &cobra.Command{
		Use:     family,
		Short:   "Read " + label + " history",
		Long:    "Read " + label + " history by server.\n\n" + historyHelp,
		Example: "  alpacon metric " + family + " " + example + " --start 2026-12-19T00:00:00Z --end 2026-12-20T00:00:00Z",
		Args:    cobra.NoArgs,
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			filters, err := utils.ParseTagFilters(q.Tags)
			if err != nil {
				return err
			}
			query := q
			query.Tags = filters
			if err := validate(query); err != nil {
				return err
			}
			ac, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}
			query.Servers, err = resolveIDs(ac, "server", q.Servers, server.GetServerIDByName)
			if err != nil {
				return err
			}
			query.Groups, err = resolveIDs(ac, "group", q.Groups, iam.GetGroupIDByName)
			if err != nil {
				return err
			}
			history, err := metric.FetchAllPages(cmd.Context(), ac, query, func(read, total int) {
				ios.Info("Loaded metric history for %d of %d servers. Fetching more…", read, total)
			})
			return printHistory(ios, history, historyError(err))
		}),
	}
	flags := cmd.Flags()
	flags.StringVar(&q.Resolution, "resolution", "hourly", "Interval between samples (hourly, daily or realtime)")
	flags.StringArrayVar(&q.Servers, "server", nil, "Server name or UUID (repeat for more servers)")
	flags.StringArrayVar(&q.Tags, "tag", nil, "Match KEY or KEY=VALUE (repeat to require every tag)")
	flags.StringArrayVar(&q.Groups, "group", nil, "Group name or UUID (repeat to match any group)")
	flags.StringVar(&q.Start, "start", "", "Inclusive start in RFC 3339 format (required)")
	flags.StringVar(&q.End, "end", "", "Exclusive end in RFC 3339 format (defaults to now)")
	switch family {
	case "disk-usage", "disk-io":
		flags.StringVar(&q.Device, "device", "", "Device name (required)")
	case "traffic":
		flags.StringVar(&q.Interface, "interface", "", "Network interface name (required)")
	}
	return cmd
}

func validate(q metric.Query) error {
	switch q.Resolution {
	case "hourly", "daily":
		if len(q.Servers)+len(q.Tags)+len(q.Groups) == 0 {
			return utils.NewUsageExitError("Specify --server, --tag or --group.")
		}
	case "realtime":
		if len(q.Servers) != 1 || len(q.Tags)+len(q.Groups) != 0 {
			return utils.NewUsageExitError("Realtime requires one --server and does not accept --tag or --group.")
		}
	default:
		return utils.NewUsageExitError("--resolution must be hourly, daily or realtime.")
	}
	for _, entry := range append(q.Servers, q.Groups...) {
		if strings.TrimSpace(entry) == "" {
			return utils.NewUsageExitError("--server and --group require a name or UUID.")
		}
	}
	if (q.Family == "disk-usage" || q.Family == "disk-io") && strings.TrimSpace(q.Device) == "" {
		return utils.NewUsageExitError("--device is required for %s.", q.Family)
	}
	if q.Family == "traffic" && strings.TrimSpace(q.Interface) == "" {
		return utils.NewUsageExitError("--interface is required for traffic.")
	}
	start, err := time.Parse(time.RFC3339, q.Start)
	if err != nil {
		return utils.NewUsageExitError("--start requires an RFC 3339 timestamp with an offset.")
	}
	if q.End != "" {
		end, err := time.Parse(time.RFC3339, q.End)
		if err != nil || !end.After(start) {
			return utils.NewUsageExitError("--end requires an RFC 3339 timestamp after --start.")
		}
	}
	return nil
}

func resolveIDs(ac *client.AlpaconClient, kind string, entries []string, lookup func(*client.AlpaconClient, string) (string, error)) ([]string, error) {
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		id := strings.TrimSpace(entry)
		if !utils.IsUUID(id) {
			var err error
			id, err = lookup(ac, id)
			if err != nil {
				return nil, utils.NewExitError("Failed to resolve %s %q: %s", kind, entry, err)
			}
			if !utils.IsUUID(id) {
				return nil, utils.NewExitError("The server returned an invalid %s UUID.", kind)
			}
		}
		ids = append(ids, id)
	}
	return ids, nil
}

func historyError(err error) error {
	if err == nil {
		return nil
	}
	status := utils.HTTPStatusCode(err)
	code := utils.StructuredErrorCode(err)
	switch {
	case status == http.StatusBadRequest && utils.HasFieldErrorCode(err, "server", "required"):
		return utils.Reword(err, historyRequirement)
	case code == "workspace_extension_plan_required":
		return utils.Reword(err, "The workspace plan does not include Metrics.")
	case code == "workspace_extension_not_enabled":
		return utils.Reword(err, "Metrics is disabled for this workspace.")
	case status == http.StatusBadRequest && (code == "date_range_too_large" || utils.HasFieldErrorCode(err, "non_field_errors", "date_range_too_large")):
		message := "The request exceeds the metric time window or point limit."
		if utils.RefusalHint(err) == "" {
			message += " Shorten the interval with --start and --end."
		}
		return utils.Reword(err, message)
	}
	return err
}
