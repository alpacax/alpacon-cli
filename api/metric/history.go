package metric

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/alpacax/alpacon-cli/api"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/utils"
)

type Query struct {
	Family, Resolution    string
	Servers, Tags, Groups []string
	Start, End            string
	Device, Interface     string
}

func (q Query) endpoint() string {
	switch q.Resolution + "/" + q.Family {
	case "hourly/cpu":
		return "/api/metrics/hourly/cpu/"
	case "hourly/memory":
		return "/api/metrics/hourly/memory/"
	case "hourly/disk-usage":
		return "/api/metrics/hourly/disk-usage/"
	case "hourly/disk-io":
		return "/api/metrics/hourly/disk-io/"
	case "hourly/traffic":
		return "/api/metrics/hourly/traffic/"
	case "daily/cpu":
		return "/api/metrics/daily/cpu/"
	case "daily/memory":
		return "/api/metrics/daily/memory/"
	case "daily/disk-usage":
		return "/api/metrics/daily/disk-usage/"
	case "daily/disk-io":
		return "/api/metrics/daily/disk-io/"
	case "daily/traffic":
		return "/api/metrics/daily/traffic/"
	case "realtime/cpu":
		return "/api/metrics/realtime/cpu/"
	case "realtime/memory":
		return "/api/metrics/realtime/memory/"
	case "realtime/disk-usage":
		return "/api/metrics/realtime/disk-usage/"
	case "realtime/disk-io":
		return "/api/metrics/realtime/disk-io/"
	case "realtime/traffic":
		return "/api/metrics/realtime/traffic/"
	}
	return ""
}

type Window struct {
	Start          string `json:"start"`
	End            string `json:"end"`
	EffectiveStart string `json:"effective_start"`
	EffectiveEnd   string `json:"effective_end"`
}

type Limits struct {
	MaxWindowSeconds  int `json:"max_window_seconds"`
	MaxServersPerPage int `json:"max_servers_per_page"`
	MaxPoints         int `json:"max_points"`
}

type metadata struct {
	Window        Window
	Limits        Limits
	RetentionDays *int `json:"retention_days"`
}

type History struct {
	metadata
	Results []json.RawMessage
	fields  map[string]json.RawMessage
}

// JSON keeps the server's measurements, device fields and extensions intact.
// The combined document has no further pages, even for a partial read.
func (h History) JSON() ([]byte, error) {
	results, err := json.Marshal(h.Results)
	if err != nil {
		return nil, err
	}
	h.fields["results"] = results
	h.fields["current"] = json.RawMessage("1")
	h.fields["last"] = json.RawMessage("1")
	h.fields["next"] = json.RawMessage("null")
	h.fields["previous"] = json.RawMessage("null")
	return json.Marshal(h.fields)
}

// FetchAllPages uses the history endpoint's own page size and freezes the
// first window. The standard list walker requests 100 servers and discards
// both the window and completed results on error.
func FetchAllPages(ctx context.Context, ac *client.AlpaconClient, q Query, progress func(read, total int)) (History, error) {
	var history History
	endpoint := q.endpoint()
	if endpoint == "" {
		return history, fmt.Errorf("unknown metric or resolution")
	}
	params := map[string]string{"start": q.Start}
	for key, value := range map[string]string{
		"end":            q.End,
		"servers":        strings.Join(q.Servers, ","),
		"tag":            strings.Join(q.Tags, ","),
		"device":         q.Device,
		"interface_name": q.Interface,
	} {
		if value != "" {
			params[key] = value
		}
	}
	var total int
	seen := make(map[string]bool)
	for page := 1; ; page++ {
		params["page"] = strconv.Itoa(page)
		requestURL, err := utils.BuildURL(endpoint, "", params, url.Values{"groups": q.Groups})
		if err != nil {
			return history, err
		}
		body, err := ac.SendGetRequestWithContext(ctx, requestURL)
		if err != nil {
			return history, err
		}
		var response struct {
			api.ListResponse[json.RawMessage]
			metadata
		}
		if err := json.Unmarshal(body, &response); err != nil {
			return history, fmt.Errorf("decoding metric history: %w", err)
		}
		if response.Current != page || response.Results == nil || (response.Next != 0 && (response.Next != page+1 || len(response.Results) == 0)) {
			return history, fmt.Errorf("invalid metric history page %d", page)
		}
		if page == 1 {
			if response.Window.Start == "" || response.Window.End == "" {
				return history, fmt.Errorf("missing metric history window")
			}
			if err := json.Unmarshal(body, &history.fields); err != nil {
				return history, err
			}
			delete(history.fields, "results")
			history.metadata = response.metadata
			history.Results = make([]json.RawMessage, 0, len(response.Results))
			params["start"], params["end"] = response.Window.Start, response.Window.End
			total = response.Count
		}
		if response.Count != total || len(history.Results)+len(response.Results) > total {
			return history, fmt.Errorf("the number of matching servers changed during the request")
		}
		// A change to server ordering can repeat a server across pages even
		// when the count stays the same. Keep only complete, distinct pages.
		for _, raw := range response.Results {
			var item struct{ Server struct{ ID string } }
			if err := json.Unmarshal(raw, &item); err != nil || item.Server.ID == "" {
				return history, fmt.Errorf("invalid server in metric history page %d", page)
			}
			if seen[item.Server.ID] {
				return history, fmt.Errorf("repeated server in metric history page %d", page)
			}
			seen[item.Server.ID] = true
		}
		history.Results = append(history.Results, response.Results...)
		if response.Next == 0 {
			if len(history.Results) != total {
				return history, fmt.Errorf("the number of matching servers changed during the request")
			}
			return history, nil
		}
		if len(history.Results) >= total {
			return history, fmt.Errorf("invalid metric history count")
		}
		if progress != nil {
			progress(len(history.Results), total)
		}
	}
}
