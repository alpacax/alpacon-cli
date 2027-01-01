package worksession

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alpacax/alpacon-cli/api"
	"github.com/alpacax/alpacon-cli/api/types"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestClient(ts *httptest.Server) *client.AlpaconClient {
	return &client.AlpaconClient{
		HTTPClient: ts.Client(),
		BaseURL:    ts.URL,
	}
}

func TestGetWorkSessionList(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	sessions := []WorkSession{
		{
			ID:            "ses-1",
			Description:   "nginx fix",
			Status:        "active",
			RequesterType: "user",
			Scopes:        []string{"command", "websh"},
			Servers:       []types.ServerSummary{{ID: "srv-1", Name: "web-01"}},
			ExpiresAt:     now.Add(2 * time.Hour),
		},
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/work-sessions/sessions/", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(api.ListResponse[WorkSession]{Count: 1, Results: sessions})
	}))
	defer ts.Close()

	list, err := GetWorkSessionList(newTestClient(ts), "", "", "")
	require.NoError(t, err)
	assert.Len(t, list, 1)
	assert.Equal(t, "ses-1", list[0].ID)
	assert.Equal(t, "active", list[0].Status)
	assert.Equal(t, "command, websh", list[0].Scopes)
	assert.Equal(t, "web-01", list[0].Servers.String())
}

func TestGetWorkSessionList_StatusFilter(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "pending", r.URL.Query().Get("status"))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(api.ListResponse[WorkSession]{Count: 0, Results: nil})
	}))
	defer ts.Close()

	_, err := GetWorkSessionList(newTestClient(ts), "pending", "", "")
	assert.NoError(t, err)
}

func TestGetWorkSessionList_AssignedUserFilter(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "6eaa827d-616a-4fa9-ad42-4fbb67bb007b", r.URL.Query().Get("assigned_user"))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(api.ListResponse[WorkSession]{Count: 0, Results: nil})
	}))
	defer ts.Close()

	_, err := GetWorkSessionList(newTestClient(ts), "", "", "6eaa827d-616a-4fa9-ad42-4fbb67bb007b")
	assert.NoError(t, err)
}

func TestCreateWorkSession(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Add(time.Hour)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/work-sessions/sessions/", r.URL.Path)

		var req WorkSessionCreateRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		assert.Equal(t, "nginx fix", req.Description)
		assert.Equal(t, []string{"command"}, req.Scopes)

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(WorkSession{ID: "ses-new", Status: "pending", ExpiresAt: now})
	}))
	defer ts.Close()

	req := WorkSessionCreateRequest{
		Description:   "nginx fix",
		RequesterType: "user",
		Scopes:        []string{"command"},
		Servers:       []string{"srv-1"},
		ExpiresAt:     now.Format(time.RFC3339),
	}
	session, err := CreateWorkSession(newTestClient(ts), req)
	require.NoError(t, err)
	assert.Equal(t, "ses-new", session.ID)
	assert.Equal(t, "pending", session.Status)
}

func TestCreateWorkSessionRefusesAnUnusableCreatedID(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(WorkSession{ID: "../x"})
	}))
	defer ts.Close()

	session, err := CreateWorkSession(newTestClient(ts), WorkSessionCreateRequest{})

	require.ErrorIs(t, err, api.ErrUnusableID)
	require.NotErrorIs(t, err, utils.ErrInvalidID)
	assert.Nil(t, session)
	assert.Contains(t, err.Error(), "the server created the work session")
}

func TestCreateWorkSessionTrimsTheCreatedID(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(WorkSession{ID: " ses-new "})
	}))
	defer ts.Close()

	session, err := CreateWorkSession(newTestClient(ts), WorkSessionCreateRequest{})

	require.NoError(t, err)
	assert.Equal(t, "ses-new", session.ID)
}

func TestGetWorkSession(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Add(time.Hour)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/work-sessions/sessions/ses-abc/", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(WorkSession{ID: "ses-abc", Status: "approved", ExpiresAt: now})
	}))
	defer ts.Close()

	session, err := GetWorkSession(newTestClient(ts), "ses-abc")
	require.NoError(t, err)
	assert.Equal(t, "ses-abc", session.ID)
	assert.Equal(t, "approved", session.Status)
}

func TestActivateWorkSession(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/work-sessions/sessions/ses-abc/activate/", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(WorkSession{ID: "ses-abc", Status: "active"})
	}))
	defer ts.Close()

	err := ActivateWorkSession(newTestClient(ts), "ses-abc")
	assert.NoError(t, err)
}

func TestCompleteWorkSession(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/work-sessions/sessions/ses-abc/complete/", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(WorkSession{ID: "ses-abc", Status: "completed"})
	}))
	defer ts.Close()

	err := CompleteWorkSession(newTestClient(ts), "ses-abc")
	assert.NoError(t, err)
}

func TestExtendWorkSession(t *testing.T) {
	t.Parallel()
	newExpiry := time.Now().UTC().Add(4 * time.Hour).Format(time.RFC3339)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/work-sessions/sessions/ses-abc/extend/", r.URL.Path)

		var req WorkSessionExtendRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		assert.Equal(t, newExpiry, req.ExpiresAt)
		assert.Empty(t, req.Reason)

		w.Header().Set("Content-Type", "application/json")
		expiresAt, _ := time.Parse(time.RFC3339, newExpiry)
		_ = json.NewEncoder(w).Encode(WorkSession{ID: "ses-abc", Status: "active", ExpiresAt: expiresAt})
	}))
	defer ts.Close()

	session, status, err := ExtendWorkSession(newTestClient(ts), "ses-abc", WorkSessionExtendRequest{ExpiresAt: newExpiry})
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, "ses-abc", session.ID)
	assert.Nil(t, session.PendingExtensionRequest)
}

func TestExtendWorkSession_ReasonSent(t *testing.T) {
	t.Parallel()
	newExpiry := time.Now().UTC().Add(4 * time.Hour).Format(time.RFC3339)
	var gotBody WorkSessionExtendRequest
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(WorkSession{ID: "ses-abc", Status: "active"})
	}))
	defer ts.Close()

	_, _, err := ExtendWorkSession(newTestClient(ts), "ses-abc", WorkSessionExtendRequest{ExpiresAt: newExpiry, Reason: "customer escalation"})
	require.NoError(t, err)
	assert.Equal(t, "customer escalation", gotBody.Reason)
}

func TestExtendWorkSession_PendingApproval(t *testing.T) {
	t.Parallel()
	addedAt := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	requested := time.Now().UTC().Add(4 * time.Hour).Truncate(time.Second)
	requestDeadline := time.Now().UTC().Add(10 * time.Minute).Truncate(time.Second)
	currentExpiry := time.Now().UTC().Add(time.Hour).Truncate(time.Second)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(WorkSession{
			ID:        "ses-abc",
			Status:    "active",
			ExpiresAt: currentExpiry,
			PendingExtensionRequest: &PendingExtensionRequest{
				ID:                 "apr-1",
				RequestedExpiresAt: requested,
				ExpiresAt:          requestDeadline,
				Reason:             "customer escalation",
				AddedAt:            addedAt,
			},
		})
	}))
	defer ts.Close()

	session, status, err := ExtendWorkSession(newTestClient(ts), "ses-abc", WorkSessionExtendRequest{
		ExpiresAt: requested.Format(time.RFC3339),
		Reason:    "customer escalation",
	})
	require.NoError(t, err)
	assert.Equal(t, http.StatusAccepted, status)
	require.NotNil(t, session.PendingExtensionRequest)
	assert.Equal(t, "apr-1", session.PendingExtensionRequest.ID)
	assert.True(t, requested.Equal(session.PendingExtensionRequest.RequestedExpiresAt))
	assert.True(t, requestDeadline.Equal(session.PendingExtensionRequest.ExpiresAt))
	assert.Equal(t, "customer escalation", session.PendingExtensionRequest.Reason)
	assert.True(t, addedAt.Equal(session.PendingExtensionRequest.AddedAt))
	assert.True(t, currentExpiry.Equal(session.ExpiresAt))
}

func TestGetWorkSessionList_RequesterTypeFilter(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "agent", r.URL.Query().Get("requester_type"))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(api.ListResponse[WorkSession]{Count: 0, Results: nil})
	}))
	defer ts.Close()

	_, err := GetWorkSessionList(newTestClient(ts), "", "agent", "")
	assert.NoError(t, err)
}

func TestGetWorkSessionList_ScopesJoined(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Add(time.Hour)
	sessions := []WorkSession{
		{ID: "s1", Scopes: []string{"command", "websh", "webftp"}, ExpiresAt: now},
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(api.ListResponse[WorkSession]{Count: 1, Results: sessions})
	}))
	defer ts.Close()

	list, err := GetWorkSessionList(newTestClient(ts), "", "", "")
	require.NoError(t, err)
	assert.Equal(t, "command, websh, webftp", list[0].Scopes)
}

func TestRevokeWorkSession(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/work-sessions/sessions/ses-abc/revoke/", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(WorkSession{ID: "ses-abc", Status: "revoked"})
	}))
	defer ts.Close()

	err := RevokeWorkSession(newTestClient(ts), "ses-abc")
	assert.NoError(t, err)
}

func TestCancelWorkSession(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/work-sessions/sessions/ses-abc/cancel/", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(WorkSession{ID: "ses-abc", Status: "cancelled"})
	}))
	defer ts.Close()

	err := CancelWorkSession(newTestClient(ts), "ses-abc")
	assert.NoError(t, err)
}

// timelineSessionID is the session every timeline contract server answers for,
// so the handler can pin the whole path instead of its tail.
const timelineSessionID = "ses-abc"

// newTimelineContractServer serves the paged timeline, pageSize items per page, leaving the
// recordings out as a paging server does.
func newTimelineContractServer(t *testing.T, items []TimelineItem, pageSize int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/work-sessions/sessions/"+timelineSessionID+"/timeline/", r.URL.Path)
		query := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")

		paged := filterTimelineRecords(items, false)
		start := 0
		if cursor := query.Get("cursor"); cursor != "" {
			parsed, err := strconv.Atoi(cursor)
			if err != nil || parsed < 0 || parsed > len(paged) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"code": "api_invalid_cursor"}`))
				return
			}
			start = parsed
		}
		end := min(start+pageSize, len(paged))
		next := ""
		if end < len(paged) {
			next = strconv.Itoa(end)
		}
		_ = json.NewEncoder(w).Encode(api.CursorListResponse[TimelineItem]{Next: next, Results: paged[start:end]})
	}))
}

func filterTimelineRecords(items []TimelineItem, keepRecords bool) []TimelineItem {
	out := make([]TimelineItem, 0, len(items))
	for _, item := range items {
		if item.Type == "websh_record" && !keepRecords {
			continue
		}
		out = append(out, item)
	}
	return out
}

func timelineFixture() []TimelineItem {
	ts := new("2024-01-15T10:30:00Z")
	return []TimelineItem{
		{Type: "command", Timestamp: ts, Line: "ls -la"},
		{Type: "websh_session", Timestamp: ts, ID: "wsh-1"},
		{Type: "command", Timestamp: ts, Line: "systemctl status nginx"},
		{Type: "websh_record", Timestamp: ts},
	}
}

func TestGetWorkSessionTimeline_FollowsTheCursor(t *testing.T) {
	t.Parallel()
	srv := newTimelineContractServer(t, timelineFixture(), 1)
	defer srv.Close()

	result, _, err := GetWorkSessionTimeline(newTestClient(srv), timelineSessionID)
	require.NoError(t, err)
	require.Len(t, result, 3)
	assert.Equal(t, "ls -la", result[0].Line)
	assert.Equal(t, "wsh-1", result[1].ID)
	assert.Equal(t, "systemctl status nginx", result[2].Line)
}

// The one-response answer would hold the same items as the walk, so only the
// wire can tell them apart; `Has` because `Get` reads an absent key and an empty
// value alike. include_records=true would ask an unpaginated server for the
// recordings, which the timeline never reads.
func TestGetWorkSessionTimeline_NamesAnEmptyCursorThenTheMintedOne(t *testing.T) {
	t.Parallel()
	var sent []url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent = append(sent, r.URL.Query())
		w.Header().Set("Content-Type", "application/json")
		var next any
		if len(sent) == 1 {
			next = "page-2"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"next":    next,
			"results": []TimelineItem{{Type: "command", Line: "ls"}},
		})
	}))
	defer srv.Close()

	result, _, err := GetWorkSessionTimeline(newTestClient(srv), timelineSessionID)
	require.NoError(t, err)
	require.Len(t, result, 2)

	require.Len(t, sent, 2)
	assert.True(t, sent[0].Has("cursor"), "first request must name cursor to opt in, sent %q", sent[0].Encode())
	assert.Empty(t, sent[0].Get("cursor"))
	assert.NotEmpty(t, sent[0].Get("page_size"))
	assert.Equal(t, "page-2", sent[1].Get("cursor"))
	assert.NotEmpty(t, sent[1].Get("page_size"))
	for _, q := range sent {
		assert.Equal(t, "false", q.Get("include_records"))
	}
}

func TestGetWorkSessionTimeline_HistoryStartFollowsTheCompletedWalk(t *testing.T) {
	t.Parallel()
	const cutoff = "2024-01-15T10:30:00Z"
	const earlierCutoff = "2024-01-15T10:01:00Z"
	type page struct {
		cursor string
		status int
		body   string
	}
	pages := []page{
		{"", http.StatusOK, `{"next":"page-2","history_start":"` + cutoff + `","results":[{"id":"a"}]}`},
		{"page-2", http.StatusOK, `{"history_start":"` + earlierCutoff + `","results":[{"id":"b"}]}`},
	}
	brokenWalk := []page{
		{"", http.StatusOK, `{"next":"expired","history_start":"` + earlierCutoff + `","results":[{"id":"discarded"}]}`},
		{"expired", http.StatusBadRequest, `{"code":"` + utils.APICursorExpired + `"}`},
	}
	tests := []struct {
		name  string
		pages []page
		want  *string
	}{
		{name: "first page wins", pages: pages, want: new(cutoff)},
		{name: "restart reads its first page", pages: slices.Concat(brokenWalk, pages), want: new(cutoff)},
		{name: "restart clears the old cutoff", pages: slices.Concat(brokenWalk, []page{
			{"", http.StatusOK, `{"next":"page-2","history_start":null,"results":[{"id":"a"}]}`}, pages[1],
		})},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var requests atomic.Int32
				srv := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					i := int(requests.Add(1)) - 1
					if i >= len(tc.pages) {
						t.Errorf("unexpected timeline request: %s", r.URL)
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					p := tc.pages[i]
					assert.Equal(t, p.cursor, r.URL.Query().Get("cursor"))
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(p.status)
					_, _ = w.Write([]byte(p.body))
				}))
				ac := &client.AlpaconClient{HTTPClient: srv.Client(), BaseURL: srv.URL}

				items, historyStart, err := GetWorkSessionTimeline(ac, timelineSessionID)
				require.NoError(t, err)
				require.Len(t, items, 2)
				assert.Equal(t, "a", items[0].ID)
				assert.Equal(t, "b", items[1].ID)
				assert.Equal(t, tc.want, historyStart)
				assert.EqualValues(t, len(tc.pages), requests.Load())
			})
		})
	}
}

// A null count and a missing one (a server that predates it) both decode to nil,
// apart from 0, which says there is no recording.
func TestGetWorkSessionTimeline_DecodesTheRecordChunkCount(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"next":null,"results":[
			{"type":"websh_session","id":"a","record_chunks_total":3,"max_cols":120,"max_rows":40},
			{"type":"websh_session","id":"b","record_chunks_total":0},
			{"type":"websh_session","id":"c","record_chunks_total":null},
			{"type":"websh_session","id":"d"}]}`))
	}))
	defer srv.Close()

	result, _, err := GetWorkSessionTimeline(newTestClient(srv), timelineSessionID)
	require.NoError(t, err)
	require.Len(t, result, 4)
	require.NotNil(t, result[0].RecordChunksTotal)
	assert.Equal(t, 3, *result[0].RecordChunksTotal)
	require.NotNil(t, result[1].RecordChunksTotal)
	assert.Equal(t, 0, *result[1].RecordChunksTotal)
	assert.Nil(t, result[2].RecordChunksTotal)
	assert.Nil(t, result[3].RecordChunksTotal)
}

func TestIsTerminal(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		item TimelineItem
		want bool
	}{
		{"websh session", TimelineItem{Type: "websh_session"}, true},
		{"websh session flagged as tunnel", TimelineItem{Type: "websh_session", IsTunnel: true}, false},
		{"tunnel session", TimelineItem{Type: "tunnel_session", IsTunnel: true}, false},
		{"command", TimelineItem{Type: "command"}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, IsTerminal(&tc.item))
		})
	}
}

func TestGetWorkSessionTimeline_LeavesRecordingsOutOnAnUnpaginatedServer(t *testing.T) {
	t.Parallel()
	items := timelineFixture()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/work-sessions/sessions/"+timelineSessionID+"/timeline/", r.URL.Path)
		keepRecords := r.URL.Query().Get("include_records") != "false"
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"results": filterTimelineRecords(items, keepRecords)})
	}))
	defer srv.Close()

	result, _, err := GetWorkSessionTimeline(newTestClient(srv), timelineSessionID)
	require.NoError(t, err)
	require.Len(t, result, 3)
	for _, item := range result {
		assert.NotEqual(t, "websh_record", item.Type)
	}
}

func TestUpdateWorkSessionWithStatus(t *testing.T) {
	t.Parallel()
	var gotBody WorkSessionUpdateRequest
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPatch, r.Method)
		assert.Equal(t, "/api/work-sessions/sessions/ses-abc/", r.URL.Path)
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(WorkSession{ID: "ses-abc", Status: "active"})
	}))
	defer ts.Close()

	req := WorkSessionUpdateRequest{SudoPolicies: []SudoPolicyInline{
		{ID: "pol-1", Commands: []string{"systemctl restart nginx"}, SessionAuthorized: true},
		{Commands: []string{"tail -f /var/log/nginx/*.log"}, SessionAuthorized: true},
	}}
	session, status, err := UpdateWorkSessionWithStatus(newTestClient(ts), "ses-abc", req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, "ses-abc", session.ID)
	assert.Len(t, gotBody.SudoPolicies, 2)
	assert.Equal(t, "pol-1", gotBody.SudoPolicies[0].ID)
	assert.Empty(t, gotBody.SudoPolicies[1].ID)
}

func TestWorkSessionUnmarshalAdjustmentsAndRecommendations(t *testing.T) {
	t.Parallel()
	body := []byte(`{
		"id": "ses-1",
		"status": "approved",
		"adjustments": {
			"scopes": {"old": ["command", "websh"], "new": ["command"]},
			"servers": {
				"old": [{"id": "srv-1", "name": "web-01"}, {"id": "srv-2", "name": "db-01"}],
				"new": [{"id": "srv-1", "name": "web-01"}]
			}
		},
		"recommendations": [
			{"id": "r1", "text": "Rotate the key", "severity": "high", "source": "admin_added", "auto_checkable": false},
			{"id": "r2", "text": "Prefer reload", "severity": "low", "source": "ai_suggested", "auto_checkable": true}
		]
	}`)

	var ws WorkSession
	require.NoError(t, json.Unmarshal(body, &ws))

	assert.NotNil(t, ws.Adjustments)
	assert.Equal(t, []string{"command", "websh"}, ws.Adjustments.Scopes.Old)
	assert.Equal(t, []string{"command"}, ws.Adjustments.Scopes.New)
	assert.Equal(t, "web-01", ws.Adjustments.Servers.Old[0].Name)
	assert.Len(t, ws.Adjustments.Servers.New, 1)

	assert.Len(t, ws.Recommendations, 2)
	assert.Equal(t, "high", ws.Recommendations[0].Severity)
	assert.Equal(t, "Rotate the key", ws.Recommendations[0].Text)
	assert.True(t, ws.Recommendations[1].AutoCheckable)
}

func TestWorkSessionUnmarshalNoAdjustments(t *testing.T) {
	t.Parallel()
	var ws WorkSession
	require.NoError(t, json.Unmarshal([]byte(`{"id":"ses-1","adjustments":null,"recommendations":[]}`), &ws))
	assert.Nil(t, ws.Adjustments)
	assert.Empty(t, ws.Recommendations)
}

func TestWorkSessionCallsRefuseAPathTraversingIDBeforeAnyRequest(t *testing.T) {
	t.Parallel()
	const badID = "../../etc/test"
	tests := []struct {
		name string
		call func(ac *client.AlpaconClient) error
	}{
		{"UpdateWorkSessionWithStatus", func(ac *client.AlpaconClient) error {
			_, _, err := UpdateWorkSessionWithStatus(ac, badID, WorkSessionUpdateRequest{})
			return err
		}},
		{"GetWorkSession", func(ac *client.AlpaconClient) error {
			_, err := GetWorkSession(ac, badID)
			return err
		}},
		{"ActivateWorkSession", func(ac *client.AlpaconClient) error { return ActivateWorkSession(ac, badID) }},
		{"CompleteWorkSession", func(ac *client.AlpaconClient) error { return CompleteWorkSession(ac, badID) }},
		{"ExtendWorkSession", func(ac *client.AlpaconClient) error {
			_, _, err := ExtendWorkSession(ac, badID, WorkSessionExtendRequest{})
			return err
		}},
		{"RevokeWorkSession", func(ac *client.AlpaconClient) error { return RevokeWorkSession(ac, badID) }},
		{"CancelWorkSession", func(ac *client.AlpaconClient) error { return CancelWorkSession(ac, badID) }},
		{"GetWorkSessionRaw", func(ac *client.AlpaconClient) error {
			_, err := GetWorkSessionRaw(ac, badID)
			return err
		}},
		{"GetWorkSessionTimeline", func(ac *client.AlpaconClient) error {
			_, _, err := GetWorkSessionTimeline(ac, badID)
			return err
		}},
		{"GetTerminalRecording", func(ac *client.AlpaconClient) error {
			_, _, _, err := GetTerminalRecording(ac, badID, "wsh-1")
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := testutil.NewNoRequestServer(t)

			err := tt.call(newTestClient(ts))

			require.ErrorIs(t, err, utils.ErrInvalidID)
		})
	}
}

func TestWorkSessionCallsTrimAValidIDIntoOnePathSegment(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		call func(ac *client.AlpaconClient) error
		want string
	}{
		{"GetWorkSessionRaw", func(ac *client.AlpaconClient) error {
			_, err := GetWorkSessionRaw(ac, " 42 ")
			return err
		}, "GET /api/work-sessions/sessions/42/"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var rec atomic.Value
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rec.Store(r.Method + " " + r.URL.Path)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{}`))
			}))
			t.Cleanup(ts.Close)

			err := tt.call(newTestClient(ts))

			require.NoError(t, err)
			assert.Equal(t, tt.want, rec.Load())
		})
	}
}

func TestIsEndedStatus(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		status string
		want   bool
	}{
		{name: "completed", status: "completed", want: true},
		{name: "expired", status: "expired", want: true},
		{name: "revoked", status: "revoked", want: true},
		{name: "rejected", status: "rejected", want: true},
		{name: "cancelled", status: "cancelled", want: true},
		{name: "active", status: "active", want: false},
		{name: "approved", status: "approved", want: false},
		{name: "pending", status: "pending", want: false},
		{name: "empty", status: "", want: false},
		{name: "unknown", status: "unknown", want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, IsEndedStatus(tc.status))
		})
	}
}

func TestEndedStatuses_ListsEveryEndedStatus(t *testing.T) {
	t.Parallel()
	assert.ElementsMatch(t, []string{StatusCompleted, StatusExpired, StatusRevoked, StatusRejected, StatusCancelled}, EndedStatuses())
}

func TestEndedStatuses_CallerCannotChangeTheList(t *testing.T) {
	t.Parallel()
	statuses := EndedStatuses()

	statuses[0] = "active"

	assert.False(t, IsEndedStatus("active"), "mutating the returned slice must not reach the shared list")
	assert.Len(t, EndedStatuses(), 5)
}

func TestProjectAttributesShowsTheCluster(t *testing.T) {
	t.Parallel()
	row := ProjectAttributes(&WorkSession{
		ID:       "ses-k",
		Scopes:   []string{"kube_read", "kube_exec"},
		Clusters: []types.ClusterSummary{{ID: "c-1", Name: "prod-east"}},
	})
	assert.Equal(t, "prod-east", row.Clusters.String())
	assert.Empty(t, row.Servers)
	assert.Empty(t, row.ExpiresAt.String(), "no expiry until a duration session activates")
	assert.Equal(t, "kube_read, kube_exec", row.Scopes)
}

func TestListWorkSessions(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/work-sessions/sessions/", r.URL.Path)
		q := r.URL.Query()
		assert.Equal(t, "c-1", q.Get("cluster"))
		assert.Equal(t, "user", q.Get("requester_type"))
		assert.Equal(t, "u-1", q.Get("assigned_user"))
		assert.False(t, q.Has("status"), "an empty filter is not sent")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"ses-k","status":"pending","clusters":[{"id":"c-1","name":"prod-east"}]}]}`))
	}))
	defer ts.Close()

	sessions, err := ListWorkSessions(newTestClient(ts), SessionFilter{ClusterID: "c-1", RequesterType: "user", AssignedUser: "u-1"})
	require.NoError(t, err)
	require.Len(t, sessions, 1)
	assert.True(t, TargetsCluster(&sessions[0], "C-1"), "clusters %v", sessions[0].Clusters)
	assert.False(t, TargetsCluster(&sessions[0], "c-2"), "clusters %v", sessions[0].Clusters)

}

func TestListWorkSessionsOmitsAnEmptyCluster(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.False(t, r.URL.Query().Has("cluster"), "an empty optional cluster filter must not be sent")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"count":0,"results":[]}`))
	}))
	defer ts.Close()

	sessions, err := ListWorkSessions(newTestClient(ts), SessionFilter{ClusterID: " \t"})

	require.NoError(t, err)
	assert.Empty(t, sessions)
}

func TestFormatDuration(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in   time.Duration
		want string
	}{
		{90 * time.Minute, "01:30:00"},
		{30 * time.Hour, "30:00:00"},
		{45 * time.Second, "00:00:45"},
		{1500 * time.Millisecond, "00:00:02"},
		{400 * time.Millisecond, "00:00:01"},
	}
	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, FormatDuration(tt.in))
		})
	}
}

func TestListWorkSessionsRefusesAnUnusableID(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"../other","status":"pending"}]}`))
	}))
	defer ts.Close()

	_, err := ListWorkSessions(newTestClient(ts), SessionFilter{ClusterID: "c-1"})

	require.ErrorIs(t, err, api.ErrUnusableID)
}

func TestSudoPolicyInlineMarshalJSON(t *testing.T) {
	t.Parallel()
	for _, enabled := range []bool{false, true} {
		t.Run(strconv.FormatBool(enabled), func(t *testing.T) {
			t.Parallel()
			policy := SudoPolicyInline{ID: "pol-1", Commands: []string{"systemctl restart nginx"}, Reason: "maintenance", SessionAuthorized: enabled}
			body, err := json.Marshal(policy)
			require.NoError(t, err)
			assert.JSONEq(t, fmt.Sprintf(`{"id":"pol-1","commands":["systemctl restart nginx"],"reason":"maintenance","allow_bypass_mfa":%t,"session_authorized":%t}`, enabled, enabled), string(body))
		})
	}
	t.Run("optional fields stay omitted", func(t *testing.T) {
		t.Parallel()
		body, err := json.Marshal(SudoPolicyInline{})
		require.NoError(t, err)
		assert.JSONEq(t, `{"commands":null,"allow_bypass_mfa":false,"session_authorized":false}`, string(body))
	})
}

func TestSudoPolicyInlineUnmarshalJSON(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, fields string
		want         bool
	}{
		{"old true", `"allow_bypass_mfa":true`, true},
		{"old false", `"allow_bypass_mfa":false`, false},
		{"new true", `"session_authorized":true`, true},
		{"new false", `"session_authorized":false`, false},
		{"both true", `"allow_bypass_mfa":true,"session_authorized":true`, true},
		{"both false", `"allow_bypass_mfa":false,"session_authorized":false`, false},
		{"new false wins", `"allow_bypass_mfa":true,"session_authorized":false`, false},
		{"new true wins", `"session_authorized":true,"allow_bypass_mfa":false`, true},
		{"new key ignores invalid old value", `"session_authorized":true,"allow_bypass_mfa":"unused"`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var policy SudoPolicyInline
			err := json.Unmarshal([]byte(`{"id":"pol-1","commands":["systemctl restart nginx"],"reason":"maintenance",`+tt.fields+`}`), &policy)
			require.NoError(t, err)
			assert.Equal(t, SudoPolicyInline{ID: "pol-1", Commands: []string{"systemctl restart nginx"}, Reason: "maintenance", SessionAuthorized: tt.want}, policy)
		})
	}
}

func TestProjectAttributesKeepsRawJSON(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		expiresAt time.Time
		want      string
	}{
		{"non UTC", time.Date(2026, 11, 7, 18, 30, 45, 0, time.FixedZone("UTC+9", 9*60*60)), `"2026-11-07T09:30:45Z"`},
		{"zero", time.Time{}, `null`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ws := WorkSession{ID: "session-1", Description: strings.Repeat("x", 80), ExpiresAt: tt.expiresAt}
			row := ProjectAttributes(&ws)
			body, err := json.Marshal(row)
			require.NoError(t, err)
			assert.JSONEq(t, `{"id":"session-1","status":"","scopes":"","servers":"","clusters":"","expires_at":`+tt.want+`,"description":"`+strings.Repeat("x", 80)+`"}`, string(body))
			assert.Equal(t, strings.Repeat("x", 70)+"...", row.Description.String())
		})
	}
}

func TestProjectAttributesKeepsLocalExpiryTableText(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		expiry time.Time
		want   string
	}{
		{"local expiry", time.Date(2026, 11, 7, 18, 30, 45, 0, time.Local), "2026-11-07 18:30"},
		{"zero expiry", time.Time{}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ws := WorkSession{ExpiresAt: tt.expiry}

			row := ProjectAttributes(&ws)

			assert.Equal(t, tt.want, row.ExpiresAt.String())
		})
	}
}

// hiddenCountsDetail is a work session detail as Alpacon Server 2.48.0 renders it for a caller
// who reaches one of two servers.
const hiddenCountsDetail = `{
	"id": "550e8400-e29b-41d4-a716-446655440000",
	"status": "active",
	"servers": [{"id": "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47", "name": "web-1"}],
	"servers_hidden": 1,
	"clusters": [],
	"clusters_hidden": 0,
	"adjustments": {"servers": {
		"old": [{"id": "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47", "name": "web-1"}],
		"new": [],
		"old_hidden": 1,
		"new_hidden": 1
	}},
	"pending_modification_request": {
		"id": "6ba7b810-9dad-11d1-80b4-00c04fd430c8",
		"changes": {"servers": [{"id": "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47", "name": "web-1"}], "servers_hidden": 2, "scopes": ["command"]},
		"added_at": "2026-11-07T09:30:45Z",
		"can_cancel": false
	},
	"account_flag": {"code": "account_bound_to_other_person", "servers": ["3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47"], "servers_hidden": 1}
}`

func TestWorkSessionDecodesHiddenCounts(t *testing.T) {
	t.Parallel()
	var ws WorkSession
	require.NoError(t, json.Unmarshal([]byte(hiddenCountsDetail), &ws))

	require.NotNil(t, ws.ServersHidden)
	assert.Equal(t, 1, *ws.ServersHidden)
	require.NotNil(t, ws.ClustersHidden)
	assert.Equal(t, 0, *ws.ClustersHidden)
	require.NotNil(t, ws.Adjustments.Servers.OldHidden)
	assert.Equal(t, 1, *ws.Adjustments.Servers.OldHidden)
	require.NotNil(t, ws.Adjustments.Servers.NewHidden)
	assert.Equal(t, 1, *ws.Adjustments.Servers.NewHidden)
	require.NotNil(t, ws.AccountFlag)
	assert.Equal(t, "account_bound_to_other_person", ws.AccountFlag.Code)
	require.NotNil(t, ws.AccountFlag.ServersHidden)
	assert.Equal(t, 1, *ws.AccountFlag.ServersHidden)
	require.NotNil(t, ws.PendingModificationRequest)
	assert.JSONEq(t, `{"servers": [{"id": "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47", "name": "web-1"}], "servers_hidden": 2, "scopes": ["command"]}`,
		string(ws.PendingModificationRequest.Changes))

	assert.Equal(t, "web-1 and 1 more", ServerList(&ws))
	assert.Empty(t, ClusterList(&ws))
	assert.False(t, IsClusterSession(&ws))
}

// A typed re-marshal, as the create, update and use envelopes do, keeps every count as sent.
func TestWorkSessionRemarshalKeepsHiddenCounts(t *testing.T) {
	t.Parallel()
	var ws WorkSession
	require.NoError(t, json.Unmarshal([]byte(hiddenCountsDetail), &ws))
	body, err := json.Marshal(ws)
	require.NoError(t, err)

	var got map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body, &got))
	assert.JSONEq(t, `1`, string(got["servers_hidden"]))
	assert.JSONEq(t, `0`, string(got["clusters_hidden"]))
	var adj struct {
		Servers map[string]json.RawMessage `json:"servers"`
	}
	require.NoError(t, json.Unmarshal(got["adjustments"], &adj))
	assert.JSONEq(t, `1`, string(adj.Servers["old_hidden"]))
	assert.JSONEq(t, `1`, string(adj.Servers["new_hidden"]))
	assert.JSONEq(t, `{
		"id": "6ba7b810-9dad-11d1-80b4-00c04fd430c8",
		"changes": {"servers": [{"id": "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47", "name": "web-1"}], "servers_hidden": 2, "scopes": ["command"]},
		"added_at": "2026-11-07T09:30:45Z",
		"can_cancel": false
	}`, string(got["pending_modification_request"]))
	assert.JSONEq(t, `{"code": "account_bound_to_other_person", "servers": ["3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47"], "servers_hidden": 1}`,
		string(got["account_flag"]))
}

// A server that predates the counts sends none, and a re-marshal invents none.
func TestWorkSessionRemarshalInventsNoCountForAnOlderServer(t *testing.T) {
	t.Parallel()
	var ws WorkSession
	require.NoError(t, json.Unmarshal([]byte(`{
		"id": "550e8400-e29b-41d4-a716-446655440000",
		"servers": [{"id": "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47", "name": "web-1"}],
		"clusters": [],
		"adjustments": {"servers": {"old": [], "new": []}},
		"pending_modification_request": null
	}`), &ws))
	body, err := json.Marshal(ws)
	require.NoError(t, err)

	for _, key := range []string{`"servers_hidden"`, `"clusters_hidden"`, `"old_hidden"`, `"new_hidden"`, `"account_flag"`} {
		assert.NotContains(t, string(body), key)
	}
	assert.Contains(t, string(body), `"pending_modification_request":null`)
	assert.Equal(t, "web-1", ServerList(&ws))
}

func TestProjectAttributesSaysHowManyTheCallerDoesNotReach(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		ws           WorkSession
		servers      string
		clusters     string
		jsonServers  string
		jsonClusters string
		jsonCounts   string
	}{
		{
			name:        "names and one hidden",
			ws:          WorkSession{Servers: []types.ServerSummary{{Name: "web-1"}}, ServersHidden: new(1), ClustersHidden: new(0)},
			servers:     "web-1 and 1 more",
			jsonServers: "web-1",
			jsonCounts:  `,"servers_hidden":1,"clusters_hidden":0`,
		},
		{
			name:       "every server hidden",
			ws:         WorkSession{ServersHidden: new(2), ClustersHidden: new(0)},
			servers:    "2 servers you cannot access",
			jsonCounts: `,"servers_hidden":2,"clusters_hidden":0`,
		},
		{
			name:       "cluster hidden",
			ws:         WorkSession{ServersHidden: new(0), ClustersHidden: new(1)},
			clusters:   "1 cluster you cannot access",
			jsonCounts: `,"servers_hidden":0,"clusters_hidden":1`,
		},
		{
			name:        "older server",
			ws:          WorkSession{Servers: []types.ServerSummary{{Name: "web-1"}}},
			servers:     "web-1",
			jsonServers: "web-1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			row := ProjectAttributes(&tt.ws)
			assert.Equal(t, tt.servers, row.Servers.String())
			assert.Equal(t, tt.clusters, row.Clusters.String())
			body, err := json.Marshal(row)
			require.NoError(t, err)
			assert.JSONEq(t, `{"id":"","status":"","scopes":"","servers":"`+tt.jsonServers+`","clusters":"`+tt.jsonClusters+`","expires_at":null,"description":""`+tt.jsonCounts+`}`, string(body))
		})
	}
}

func TestIsClusterSession(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		ws   WorkSession
		want bool
	}{
		{"named cluster", WorkSession{Clusters: []types.ClusterSummary{{Name: "prod-east"}}}, true},
		{"hidden cluster", WorkSession{ClustersHidden: new(1)}, true},
		{"server session", WorkSession{Servers: []types.ServerSummary{{Name: "web-1"}}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, IsClusterSession(&tt.ws))
		})
	}
}
