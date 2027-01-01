package worksession

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/alpacax/alpacon-cli/api"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/utils"
)

const workSessionURL = "/api/work-sessions/sessions/"

func GetWorkSessionList(ac *client.AlpaconClient, status, requesterType, assignedUser string) ([]WorkSessionAttributes, error) {
	params := SessionFilter{Status: status, RequesterType: requesterType, AssignedUser: assignedUser}.params()
	sessions, err := api.FetchAllPages[WorkSession](ac, workSessionURL, params)
	if err != nil {
		return nil, err
	}

	var result []WorkSessionAttributes
	for i := range sessions {
		result = append(result, ProjectAttributes(&sessions[i]))
	}
	return result, nil
}

// ProjectAttributes converts a WorkSession into its table row.
func ProjectAttributes(ws *WorkSession) WorkSessionAttributes {
	return WorkSessionAttributes{
		ID:             ws.ID,
		Description:    utils.Truncate(ws.Description, 70),
		Status:         ws.Status,
		Scopes:         strings.Join(ws.Scopes, ", "),
		Servers:        utils.Annotate(strings.Join(ServerNames(ws), ", "), ServerList(ws)),
		Clusters:       utils.Annotate(strings.Join(ClusterNames(ws), ", "), ClusterList(ws)),
		ExpiresAt:      utils.NewTimestamp(ws.ExpiresAt, FormatExpiresAt(ws.ExpiresAt)),
		ServersHidden:  ws.ServersHidden,
		ClustersHidden: ws.ClustersHidden,
		AdmissionState: ws.AdmissionState,
	}
}

// FormatExpiresAt leaves blank the expiry of a session created with a
// duration, which has none until it activates.
func FormatExpiresAt(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Local().Format("2006-01-02 15:04")
}

// ServerNames lists the names of the servers ws targets.
func ServerNames(ws *WorkSession) []string {
	names := make([]string, len(ws.Servers))
	for i, srv := range ws.Servers {
		names[i] = srv.Name
	}
	return names
}

// ClusterNames lists the names of the clusters ws targets.
func ClusterNames(ws *WorkSession) []string {
	names := make([]string, len(ws.Clusters))
	for i, c := range ws.Clusters {
		names[i] = c.Name
	}
	return names
}

// ServerList is the servers ws targets as one line for a reader, saying how many more the
// caller does not reach, such as "web-1 and 1 more".
func ServerList(ws *WorkSession) string {
	return utils.JoinReached(ServerNames(ws), ws.ServersHidden, "server")
}

// ClusterList is ServerList for the cluster a kube session targets.
func ClusterList(ws *WorkSession) string {
	return utils.JoinReached(ClusterNames(ws), ws.ClustersHidden, "cluster")
}

// IsClusterSession reports whether ws targets a cluster, counting one the caller does not
// reach, which the server leaves out of Clusters.
func IsClusterSession(ws *WorkSession) bool {
	return len(ws.Clusters) > 0 || utils.HiddenCount(ws.ClustersHidden) > 0
}

// TargetsCluster reports whether ws names clusterID among its targets.
func TargetsCluster(ws *WorkSession, clusterID string) bool {
	for _, c := range ws.Clusters {
		if strings.EqualFold(c.ID, clusterID) {
			return true
		}
	}
	return false
}

// SessionFilter narrows a work session list. Empty fields are not sent; Status takes several
// statuses separated by commas. A server that ignores a filter still answers, so callers check targets locally.
type SessionFilter struct {
	ClusterID     string
	ServerID      string
	Status        string
	RequesterType string
	AssignedUser  string
}

func (f SessionFilter) params() map[string]string {
	params := map[string]string{}
	for key, value := range map[string]string{
		"cluster":        strings.TrimSpace(f.ClusterID),
		"server":         strings.TrimSpace(f.ServerID),
		"status":         f.Status,
		"requester_type": f.RequesterType,
		"assigned_user":  f.AssignedUser,
	} {
		if value != "" {
			params[key] = value
		}
	}
	return params
}

// ListWorkSessions returns whole work sessions, optionally narrowed to one server or cluster.
func ListWorkSessions(ac *client.AlpaconClient, filter SessionFilter) ([]WorkSession, error) {
	return ListWorkSessionsWithContext(context.Background(), ac, filter)
}

// ListWorkSessionsWithContext is ListWorkSessions ended early by ctx.
func ListWorkSessionsWithContext(ctx context.Context, ac *client.AlpaconClient, filter SessionFilter) ([]WorkSession, error) {
	sessions, err := api.FetchAllPagesWithContext[WorkSession](ctx, ac, workSessionURL, filter.params())
	if err != nil {
		return nil, err
	}
	// A listed ID goes on to a read or an approval wait, so it is held to what
	// a server-sent ID must be before any of it reaches a path.
	for i := range sessions {
		pathID, err := api.RequireResponseID(sessions[i].ID, "work session")
		if err != nil {
			return nil, err
		}
		sessions[i].ID = pathID.String()
	}
	return sessions, nil
}

// FormatDuration renders d the way the server reads a duration, HH:MM:SS
// with the hours left unbounded, rounding up to the whole second so a
// sub-second remainder is never dropped to zero.
func FormatDuration(d time.Duration) string {
	seconds := int64((d + time.Second - 1) / time.Second)
	return fmt.Sprintf("%02d:%02d:%02d", seconds/3600, seconds/60%60, seconds%60)
}

func CreateWorkSession(ac *client.AlpaconClient, req WorkSessionCreateRequest) (*WorkSession, error) {
	return CreateWorkSessionWithContext(context.Background(), ac, req)
}

// CreateWorkSessionWithContext is CreateWorkSession ended early by ctx; a request cut off without an
// answer may still have created the session.
func CreateWorkSessionWithContext(ctx context.Context, ac *client.AlpaconClient, req WorkSessionCreateRequest) (*WorkSession, error) {
	req.SudoPolicies = sudoPoliciesForRequest(req.SudoPolicies)
	body, err := ac.SendPostRequestWithContext(ctx, workSessionURL, req)
	if err != nil {
		return nil, err
	}
	var session WorkSession
	if err = json.Unmarshal(body, &session); err != nil {
		return nil, err
	}
	pathID, err := api.RequireResponseID(session.ID, "work session")
	if err != nil {
		return nil, fmt.Errorf("the server created the work session, but its ID is unusable (%w); check for it before creating another", err)
	}
	session.ID = pathID.String()
	return &session, nil
}

// UpdateWorkSessionWithStatus patches a work session and returns the HTTP status.
// A 200 can still include a pending modification from an earlier request.
func UpdateWorkSessionWithStatus(ac *client.AlpaconClient, id string, req WorkSessionUpdateRequest) (*WorkSession, int, error) {
	pathID, err := api.RequireID(id, "work session")
	if err != nil {
		return nil, 0, err
	}
	req.SudoPolicies = sudoPoliciesForRequest(req.SudoPolicies)
	body, status, err := ac.SendPatchRequestWithStatus(api.IDURL(workSessionURL, pathID, "", nil), req)
	if err != nil {
		return nil, status, err
	}
	var session WorkSession
	if err = json.Unmarshal(body, &session); err != nil {
		return nil, status, err
	}
	return &session, status, nil
}

func GetWorkSession(ac *client.AlpaconClient, id string) (*WorkSession, error) {
	return GetWorkSessionWithContext(context.Background(), ac, id)
}

// GetWorkSessionWithContext is GetWorkSession bounded by ctx.
func GetWorkSessionWithContext(ctx context.Context, ac *client.AlpaconClient, id string) (*WorkSession, error) {
	pathID, err := api.RequireID(id, "work session")
	if err != nil {
		return nil, err
	}
	body, err := ac.SendGetRequestWithContext(ctx, api.IDURL(workSessionURL, pathID, "", nil))
	if err != nil {
		return nil, err
	}
	var session WorkSession
	if err = json.Unmarshal(body, &session); err != nil {
		return nil, err
	}
	return &session, nil
}

func ActivateWorkSession(ac *client.AlpaconClient, id string) error {
	pathID, err := api.RequireID(id, "work session")
	if err != nil {
		return err
	}
	_, err = ac.SendPostRequest(api.IDURL(workSessionURL, pathID, "activate", nil), struct{}{})
	return err
}

func CompleteWorkSession(ac *client.AlpaconClient, id string) error {
	pathID, err := api.RequireID(id, "work session")
	if err != nil {
		return err
	}
	_, err = ac.SendPostRequest(api.IDURL(workSessionURL, pathID, "complete", nil), struct{}{})
	return err
}

// ExtendWorkSession requests a new expires_at for a running session and returns the HTTP status:
// 200 when the session is already extended, 202 when the workspace's approval policy holds the
// request and PendingExtensionRequest is populated. Branch on the status, not the field: a 200
// body can still carry a stale request, such as a lapsed one the server has not yet cleared.
func ExtendWorkSession(ac *client.AlpaconClient, id string, req WorkSessionExtendRequest) (*WorkSession, int, error) {
	pathID, err := api.RequireID(id, "work session")
	if err != nil {
		return nil, 0, err
	}
	body, status, err := ac.SendPostRequestWithStatus(api.IDURL(workSessionURL, pathID, "extend", nil), req)
	if err != nil {
		return nil, status, err
	}
	var session WorkSession
	if err = json.Unmarshal(body, &session); err != nil {
		return nil, status, err
	}
	return &session, status, nil
}

func RevokeWorkSession(ac *client.AlpaconClient, id string) error {
	pathID, err := api.RequireID(id, "work session")
	if err != nil {
		return err
	}
	_, err = ac.SendPostRequest(api.IDURL(workSessionURL, pathID, "revoke", nil), struct{}{})
	return err
}

// CancelWorkSession withdraws a pending session. Unlike the superuser-only RevokeWorkSession, the
// server restricts it to the creator or a superuser, and it rejects a session no longer pending.
func CancelWorkSession(ac *client.AlpaconClient, id string) error {
	pathID, err := api.RequireID(id, "work session")
	if err != nil {
		return err
	}
	_, err = ac.SendPostRequest(api.IDURL(workSessionURL, pathID, "cancel", nil), struct{}{})
	return err
}

func GetWorkSessionRaw(ac *client.AlpaconClient, id string) ([]byte, error) {
	pathID, err := api.RequireID(id, "work session")
	if err != nil {
		return nil, err
	}
	body, err := ac.SendGetRequest(api.IDURL(workSessionURL, pathID, "", nil))
	if err != nil {
		return nil, err
	}
	return withAdmissionState(body), nil
}

// GetWorkSessionTimeline reads a work session's timeline by cursor and returns
// the viewing cutoff from the first page of the completed walk, if set. Read
// recording content separately with GetTerminalRecording.
func GetWorkSessionTimeline(ac *client.AlpaconClient, id string) ([]TimelineItem, *string, error) {
	pathID, err := api.RequireID(id, "work session")
	if err != nil {
		return nil, nil, err
	}
	endpoint := api.IDURL(workSessionURL, pathID, "timeline", nil)
	var historyStart *string
	items, err := api.FetchAllCursorPagesWithFirstPage[TimelineItem](ac, endpoint, map[string]string{"include_records": "false"}, func(body []byte) error {
		var page struct {
			HistoryStart *string `json:"history_start"`
		}
		err := json.Unmarshal(body, &page)
		historyStart = page.HistoryStart
		return err
	})
	if err != nil {
		return items, nil, err
	}
	return items, historyStart, nil
}

// IsTerminal reports whether a timeline item is a Websh terminal, the unit that
// `recording --index` counts. Tunnels are Websh sessions the server lists under
// their own type and have no recording, so they are not terminals.
func IsTerminal(item *TimelineItem) bool {
	return item.Type == "websh_session" && !item.IsTunnel
}

// ListTerminalSessionIDs returns the IDs of a work session's Websh terminals in
// timeline order and the timeline's viewing cutoff, if set.
func ListTerminalSessionIDs(ac *client.AlpaconClient, id string) ([]string, *string, error) {
	items, historyStart, err := GetWorkSessionTimeline(ac, id)
	if err != nil {
		return nil, nil, err
	}
	var ids []string
	for i := range items {
		if IsTerminal(&items[i]) {
			ids = append(ids, items[i].ID)
		}
	}
	return ids, historyStart, nil
}

// GetTerminalRecording reads one Websh session's recording through the work session's records
// route, joining the chunks in order. addedAt is the first chunk's added_at, and found is false
// when the session has no recording.
func GetTerminalRecording(ac *client.AlpaconClient, id, webshSessionID string) (record, addedAt string, found bool, err error) {
	pathID, err := api.RequireID(id, "work session")
	if err != nil {
		return "", "", false, err
	}
	endpoint := api.IDURL(workSessionURL, pathID, "records", nil)
	chunks, err := api.FetchAllCursorPages[RecordChunk](ac, endpoint, map[string]string{"session": webshSessionID})
	if err != nil {
		return "", "", false, err
	}
	if len(chunks) == 0 {
		return "", "", false, nil
	}
	var b strings.Builder
	for _, chunk := range chunks {
		b.WriteString(chunk.Record)
	}
	return b.String(), chunks[0].AddedAt, true, nil
}
