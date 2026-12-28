package metric

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strconv"

	"github.com/alpacax/alpacon-cli/api/metric"
	"github.com/alpacax/alpacon-cli/utils"
)

func printHistory(ios *utils.IOStreams, h metric.History, readErr error) error {
	count := len(h.Results)
	if readErr != nil && count == 0 {
		return utils.NewExitError("Failed to read metric history: %s", readErr)
	}
	var printErr error
	if ios.IsJSON() {
		if err := utils.PrintJSONValue(ios.Out, h.Document()); err != nil {
			printErr = utils.NewExitError("Failed to write metric history: %s", err)
		}
	} else {
		printErr = printTable(ios, h)
	}
	if readErr == nil || (printErr != nil && !errors.Is(printErr, utils.ErrOutput)) {
		return printErr
	}
	if printErr != nil {
		return utils.WithOutputError(utils.NewExitError("Failed to read metric history: %s", readErr), printErr)
	}
	const msg = "Partial metric history (servers loaded: %d): %s"
	if !ios.IsJSON() {
		ios.Warning(msg, count, readErr)
	}
	return utils.NewPartialExitError(count, msg, count, readErr)
}

type metricAttributes struct {
	Server    string
	ID        string `table:"server ID"`
	SampledAt string `table:"sampled at (UTC)"`
	Metric    string
	Value     string
	Unit      string
}

type series struct {
	Server struct{ ID, Name string }
	Points []struct {
		SampledAt string `json:"sampled_at"`
		Values    map[string]struct {
			Value json.Number
			Unit  string
		}
	}
}

func printTable(ios *utils.IOStreams, h metric.History) error {
	retention := "unspecified"
	if h.RetentionDays != nil {
		retention = strconv.Itoa(*h.RetentionDays) + " days"
	}
	ios.Info("Limits: %d seconds per window, %d servers and %d points per page. Retention: %s.", h.Limits.MaxWindowSeconds, h.Limits.MaxServersPerPage, h.Limits.MaxPoints, retention)
	w := h.Window
	if w.EffectiveStart == "" || w.EffectiveEnd == "" {
		ios.Info("No data: the requested window falls outside the available history.")
	} else {
		ios.Info("Effective window: %s (inclusive) to %s (exclusive).", utils.SanitizeTerminalText(w.EffectiveStart), utils.SanitizeTerminalText(w.EffectiveEnd))
	}
	if len(h.Results) == 0 {
		ios.Info("No visible servers matched the filters.")
		return nil
	}
	var rows []metricAttributes
	for _, raw := range h.Results {
		var s series
		if err := json.Unmarshal(raw, &s); err != nil {
			return utils.NewExitError("Failed to decode metric history: %s", err)
		}
		row := metricAttributes{Server: s.Server.Name, ID: s.Server.ID}
		if len(s.Points) == 0 {
			row.Metric = "No data"
			rows = append(rows, row)
			continue
		}
		for _, point := range s.Points {
			row.SampledAt = point.SampledAt
			for _, key := range slices.Sorted(maps.Keys(point.Values)) {
				v := point.Values[key]
				row.Metric, row.Value, row.Unit = key, v.Value.String(), v.Unit
				rows = append(rows, row)
			}
		}
	}
	return ios.PrintTable(rows)
}
