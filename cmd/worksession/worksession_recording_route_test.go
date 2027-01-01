package worksession

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordingRouteServer pages the timeline two items at a time and the records of
// wsh-2 as short pages that still carry a `next`, logging every request URL. wsh-1
// has no recording, and ses-none has no terminal.
func recordingRouteServer(t *testing.T, recordsStatus int) (*httptest.Server, func() []string) {
	t.Helper()
	var (
		mu  sync.Mutex
		log []string
	)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		log = append(log, r.URL.Path+"?"+r.URL.RawQuery)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		q := r.URL.Query()
		switch r.URL.Path {
		case "/api/work-sessions/sessions/ses-1/timeline/":
			if q.Get("cursor") == "" {
				_, _ = w.Write([]byte(`{"next":"p2","results":[{"type":"command","id":"c1"},{"type":"websh_session","id":"wsh-1"}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"next":null,"results":[{"type":"tunnel_session","id":"tun-1","is_tunnel":true},{"type":"websh_session","id":"wsh-2"}]}`))
		case "/api/work-sessions/sessions/ses-none/timeline/":
			_, _ = w.Write([]byte(`{"next":null,"results":[{"type":"command","id":"c1"}]}`))
		case "/api/work-sessions/sessions/ses-1/records/":
			if recordsStatus == http.StatusPaymentRequired {
				w.WriteHeader(recordsStatus)
				_, _ = w.Write([]byte(`{"code":"workspace_plan_update_required","gate":"plan"}`))
				return
			}
			if recordsStatus != 0 {
				w.WriteHeader(recordsStatus)
				_, _ = w.Write([]byte(`{}`))
				return
			}
			switch {
			case q.Get("session") == "wsh-1":
				_, _ = w.Write([]byte(`{"next":null,"results":[]}`))
			case q.Get("session") != "wsh-2":
				w.WriteHeader(http.StatusNotFound)
			case q.Get("cursor") == "":
				_, _ = w.Write([]byte(`{"next":"r2","results":[{"added_at":"2024-01-15T10:30:00Z","record":"one "}]}`))
			case q.Get("cursor") == "r2":
				_, _ = w.Write([]byte(`{"next":"r3","results":[{"added_at":"2024-01-15T10:30:01Z","record":"two "}]}`))
			default:
				_, _ = w.Write([]byte(`{"next":null,"results":[{"added_at":"2024-01-15T10:30:02Z","record":"three\n"}]}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	return ts, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), log...)
	}
}

func TestRecordingIndex_WalksTimelineOnceThenOnlyThatSessionsRecords(t *testing.T) {
	ts, requests := recordingRouteServer(t, 0)

	stdout, stderr, exitCode := runWorkSessionHelper(t, utils.OutputFormatTable, ts.URL,
		"recording", "ses-1", "--index", "2")

	require.Equal(t, 0, exitCode, "stderr: %s", stderr)
	assert.Contains(t, stdout, "Terminal 2/2")
	assert.Contains(t, stdout, "one two three\n")

	var timeline, records []string
	for _, req := range requests() {
		assert.NotContains(t, req, "include_records=true")
		if strings.Contains(req, "/timeline/") {
			timeline = append(timeline, req)
		} else {
			records = append(records, req)
		}
	}
	require.Len(t, timeline, 2)
	assert.Contains(t, timeline[0], "cursor=")
	assert.Contains(t, timeline[1], "cursor=p2")
	require.Len(t, records, 3)
	for _, req := range records {
		assert.Contains(t, req, "session=wsh-2")
	}
	assert.Contains(t, records[0], "cursor=&")
	assert.Contains(t, records[1], "cursor=r2")
	assert.Contains(t, records[2], "cursor=r3")
}

func TestRecordingIndexHistoryStart(t *testing.T) {
	t.Parallel()
	const cutoff = "2024-01-15T10:30:00Z"
	const records = "GET /api/work-sessions/sessions/ses-1/records/"
	local := mustParseTime(cutoff).Local().Format("2006-01-02 15:04:05")
	notice := "Info: This plan's viewing period starts at " + local + ". Earlier terminals aren't listed and earlier recording output isn't shown.\n"
	tests := []struct {
		name       string
		run        func(cmdtest.Build, ...string) (string, string, int)
		cutoffJSON string
		wantStderr string
	}{
		{"table with cutoff", cmdtest.RunCaptured, `"` + cutoff + `"`, notice},
		{"JSON with cutoff", cmdtest.RunJSON, `"` + cutoff + `"`, notice},
		{"JSON without cutoff", cmdtest.RunJSON, "null", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := cmdtest.Server(t, map[string]cmdtest.Reply{
				"GET /api/work-sessions/sessions/ses-1/timeline/": {
					Status: http.StatusOK,
					Body:   `{"history_start":` + tc.cutoffJSON + `,"results":[{"id":"wsh-1","type":"websh_session"},{"id":"wsh-2","type":"websh_session"}]}`,
				},
				records: {
					Status: http.StatusOK,
					Body:   `{"results":[{"record":"second terminal\n"}]}`,
					Inspect: func(r *http.Request) {
						assert.Equal(t, "wsh-2", r.URL.Query().Get("session"))
					},
				},
			})
			build := func(ios *utils.IOStreams) *cobra.Command {
				return newWorkSessionRecordingCmd(server.Factory(), ios)
			}

			stdout, stderr, code := tc.run(build, "ses-1", "--index", "2")
			require.Equal(t, 0, code, stderr)
			assert.Equal(t, "Terminal 2/2\n\nsecond terminal\n", stdout)
			assert.Equal(t, tc.wantStderr, stderr)
			assert.Equal(t, 1, server.Hits(records))
		})
	}
}

func TestRecordingIndexHistoryStartOnError(t *testing.T) {
	t.Parallel()
	const cutoff = "2024-01-15T10:30:00Z"
	local := mustParseTime(cutoff).Local().Format("2006-01-02 15:04:05")
	notice := "Info: This plan's viewing period starts at " + local + ". Earlier terminals aren't listed and earlier recording output isn't shown.\n"
	tests := []struct {
		name      string
		results   string
		wantCode  int
		wantError string
	}{
		{"no terminals", `[]`, utils.ExitCodeGeneralError, "No recordings found for session ses-1."},
		{"index past the last terminal", `[{"id":"wsh-1","type":"websh_session"}]`, utils.ExitCodeUsageError, "Terminal index 2 out of range (session has 1 terminal(s))."},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := cmdtest.Server(t, map[string]cmdtest.Reply{
				"GET /api/work-sessions/sessions/ses-1/timeline/": {
					Status: http.StatusOK,
					Body:   `{"history_start":"` + cutoff + `","results":` + tc.results + `}`,
				},
			})
			build := func(ios *utils.IOStreams) *cobra.Command {
				return newWorkSessionRecordingCmd(server.Factory(), ios)
			}

			stdout, stderr, code := cmdtest.RunCaptured(build, "ses-1", "--index", "2")
			require.Equal(t, tc.wantCode, code, stderr)
			assert.Empty(t, stdout)
			assert.Equal(t, 1, strings.Count(stderr, notice))
			assert.Contains(t, stderr, tc.wantError)

			stdout, stderr, code = cmdtest.RunJSON(build, "ses-1", "--index", "2")
			require.Equal(t, tc.wantCode, code, stderr)
			assert.Empty(t, stdout)
			assert.True(t, json.Valid([]byte(stderr)), stderr)
			assert.Contains(t, stderr, tc.wantError)
		})
	}
}

func TestRecordingIndex_PlanLimitOnRecordsRoute(t *testing.T) {
	ts, _ := recordingRouteServer(t, http.StatusPaymentRequired)

	stdout, stderr, exitCode := runWorkSessionHelper(t, utils.OutputFormatTable, ts.URL,
		"recording", "ses-1", "--index", "2")

	assert.Equal(t, 1, exitCode)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "This action needs a higher plan.")
	assert.NotContains(t, stderr, "workspace_plan_update_required")
}

func TestRecordingIndex_PastLastTerminalMakesNoRecordsRequest(t *testing.T) {
	ts, requests := recordingRouteServer(t, 0)

	stdout, stderr, exitCode := runWorkSessionHelper(t, utils.OutputFormatTable, ts.URL,
		"recording", "ses-1", "--index", "3")

	assert.Equal(t, utils.ExitCodeUsageError, exitCode)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "Terminal index 3 out of range (session has 2 terminal(s))")
	for _, req := range requests() {
		assert.NotContains(t, req, "/records/")
	}
}

func TestRecordingIndex_BelowOneMakesNoRecordsRequest(t *testing.T) {
	for _, tc := range []struct {
		name  string
		index string
	}{
		{name: "zero", index: "0"},
		{name: "negative", index: "-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, requests := recordingRouteServer(t, 0)

			stdout, stderr, exitCode := runWorkSessionHelper(t, utils.OutputFormatTable, ts.URL,
				"recording", "ses-1", "--index", tc.index)

			assert.Equal(t, utils.ExitCodeUsageError, exitCode)
			assert.Empty(t, stdout)
			assert.Contains(t, stderr, "Terminal index "+tc.index+" out of range (session has 2 terminal(s))")
			for _, req := range requests() {
				assert.NotContains(t, req, "/records/")
			}
		})
	}
}

func TestRecordingIndex_TerminalWithoutRecording(t *testing.T) {
	ts, _ := recordingRouteServer(t, 0)

	stdout, stderr, exitCode := runWorkSessionHelper(t, utils.OutputFormatTable, ts.URL,
		"recording", "ses-1", "--index", "1")

	assert.Equal(t, 1, exitCode)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "Terminal 1 of 2 in session ses-1 has no recording; try another --index.")
}

func TestRecordingIndex_SessionWithoutTerminals(t *testing.T) {
	ts, requests := recordingRouteServer(t, 0)

	stdout, stderr, exitCode := runWorkSessionHelper(t, utils.OutputFormatTable, ts.URL,
		"recording", "ses-none")

	assert.Equal(t, 1, exitCode)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "No recordings found for session ses-none.")
	for _, req := range requests() {
		assert.NotContains(t, req, "/records/")
	}
}

func TestRecordingIndex_RecordsRouteServerError(t *testing.T) {
	ts, _ := recordingRouteServer(t, http.StatusInternalServerError)

	stdout, stderr, exitCode := runWorkSessionHelper(t, utils.OutputFormatTable, ts.URL,
		"recording", "ses-1", "--index", "2")

	assert.Equal(t, 1, exitCode)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "Failed to retrieve recording")
}
