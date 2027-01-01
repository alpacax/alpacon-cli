package worksession

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	wsapi "github.com/alpacax/alpacon-cli/api/worksession"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func mustParseTime(ts string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, ts)
	return t
}

func TestFormatTimestamp(t *testing.T) {
	t.Parallel()
	tests := []struct {
		input string
		want  string
	}{
		// RFC3339 with timezone: converted to local
		{"2024-01-15T10:30:00.123456Z", mustParseTime("2024-01-15T10:30:00.123456Z").Local().Format("2006-01-02 15:04:05")},
		{"2024-01-15T10:30:00+09:00", mustParseTime("2024-01-15T10:30:00+09:00").Local().Format("2006-01-02 15:04:05")},
		{"2024-01-15T10:30:00Z", mustParseTime("2024-01-15T10:30:00Z").Local().Format("2006-01-02 15:04:05")},
		// no timezone → fallback string manipulation
		{"2024-01-15T10:30:00", "2024-01-15 10:30:00"},
		// no T separator → return as-is
		{"2024-01-15 10:30:00", "2024-01-15 10:30:00"},
	}
	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			assert.Equal(t, tc.want, formatTimestamp(tc.input))
		})
	}
}

func TestFormatType(t *testing.T) {
	t.Parallel()
	tests := []struct {
		input string
		want  string
	}{
		{"command", "command"},
		{"websh_session", "websh"},
		{"tunnel_session", "tunnel"},
		{"ftp_session", "ftp"},
		{"file_upload", "upload"},
		{"file_download", "download"},
		{"sudo_grant", "sudo grant"},
		{"unknown_type", "unknown_type"},
	}
	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			assert.Equal(t, tc.want, formatType(tc.input))
		})
	}
}

func TestFormatSize(t *testing.T) {
	t.Parallel()
	tests := []struct {
		bytes int64
		want  string
	}{
		{0, "0 B"},
		{512, "512 B"},
		{1023, "1023 B"},
		{1024, "1.0 KB"},
		{1536, "1.5 KB"},
		{1048576, "1.0 MB"},
		{1073741824, "1.0 GB"},
	}
	for _, tc := range tests {
		t.Run(fmt.Sprintf("%d bytes", tc.bytes), func(t *testing.T) {
			assert.Equal(t, tc.want, formatSize(tc.bytes))
		})
	}
}

func TestSessionState(t *testing.T) {
	t.Parallel()
	closed := "2024-01-15T10:30:00Z"
	assert.Equal(t, "closed", sessionState(&closed))
	assert.Equal(t, "opened", sessionState(nil))
}

func TestFormatDetails_Command(t *testing.T) {
	t.Parallel()
	success := true
	failure := false

	tests := []struct {
		name string
		item wsapi.TimelineItem
		want string
	}{
		{
			"ok",
			wsapi.TimelineItem{Type: "command", Success: &success, Line: "ls -la"},
			"[ok] ls -la",
		},
		{
			"failed",
			wsapi.TimelineItem{Type: "command", Success: &failure, Line: "rm -rf /"},
			"[failed] rm -rf /",
		},
		{
			"denied",
			wsapi.TimelineItem{Type: "command", Denied: true, Line: "sudo su"},
			"[denied] sudo su",
		},
		{
			"unknown nil success",
			wsapi.TimelineItem{Type: "command", Line: "some-cmd"},
			"[unknown] some-cmd",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, formatDetails(&tc.item).String())
		})
	}
}

func TestFormatDetails_Sessions(t *testing.T) {
	t.Parallel()
	closed := "2024-01-15T10:30:00Z"
	port := 8080

	tests := []struct {
		name string
		item wsapi.TimelineItem
		want string
	}{
		{
			"websh opened",
			wsapi.TimelineItem{Type: "websh_session"},
			"opened",
		},
		{
			"websh closed with client",
			wsapi.TimelineItem{Type: "websh_session", ClosedAt: &closed, ClientType: "vscode"},
			"closed (client: vscode)",
		},
		{
			"tunnel with port opened",
			wsapi.TimelineItem{Type: "tunnel_session", TargetPort: &port},
			"port 8080 opened",
		},
		{
			"tunnel closed",
			wsapi.TimelineItem{Type: "tunnel_session", ClosedAt: &closed},
			"closed",
		},
		{
			"ftp closed",
			wsapi.TimelineItem{Type: "ftp_session", ClosedAt: &closed},
			"closed",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, formatDetails(&tc.item).String())
		})
	}
}

func TestFormatDetails_Files(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		item wsapi.TimelineItem
		want string
	}{
		{
			"upload",
			wsapi.TimelineItem{Type: "file_upload", Name: "report.pdf", Size: 2048},
			"↑ report.pdf (2.0 KB)",
		},
		{
			"download",
			wsapi.TimelineItem{Type: "file_download", Name: "backup.tar.gz", Size: 512},
			"↓ backup.tar.gz (512 B)",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, formatDetails(&tc.item).String())
		})
	}
}

func TestFormatDetails_SudoGrant(t *testing.T) {
	t.Parallel()
	cmd := "apt-get install vim"
	emptyCmd := ""

	tests := []struct {
		name string
		item wsapi.TimelineItem
		want string
	}{
		{
			"without command",
			wsapi.TimelineItem{Type: "sudo_grant", GrantType: "temporary", Status: "approved"},
			"temporary: approved",
		},
		{
			"with command",
			wsapi.TimelineItem{Type: "sudo_grant", GrantType: "temporary", Status: "approved", Command: &cmd},
			"temporary: approved — apt-get install vim",
		},
		{
			"empty command",
			wsapi.TimelineItem{Type: "sudo_grant", GrantType: "permanent", Status: "approved", Command: &emptyCmd},
			"permanent: approved",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, formatDetails(&tc.item).String())
		})
	}
}

func TestFormatDetails_SudoRequestLink(t *testing.T) {
	t.Parallel()
	const filedAt = "2026-12-10T01:00:00Z"
	const decidedAt = "2026-12-10T01:20:00Z"
	cases := []struct {
		name string
		wire string
		want string
	}{
		{
			name: "a re-run names the approval it used",
			wire: `{"type":"sudo_grant","grant_type":"approval","status":"used","entry_outcome":"allowed","entry_kind":"redeemed","request_entry":{"entry_id":"e-1","entry_kind":"filed","entered_at":"` + filedAt + `"}}`,
			want: "approval: allowed, used the approval of " + formatTimestamp(filedAt),
		},
		{
			name: "a wait taken over names the request",
			wire: `{"type":"sudo_grant","grant_type":"approval","status":"used","entry_outcome":"allowed","entry_kind":"adopted","request_entry":{"entry_id":"e-1","entry_kind":"filed","entered_at":"` + filedAt + `"}}`,
			want: "approval: allowed, took over the request of " + formatTimestamp(filedAt),
		},
		{
			name: "a repeat while the request waits",
			wire: `{"type":"sudo_grant","grant_type":"approval","status":"pending_approval","entry_outcome":"held_for_approval","entry_kind":"repeated","request_entry":{"entry_id":"e-1","entry_kind":"filed","entered_at":"` + filedAt + `"}}`,
			want: "approval: not allowed, repeated the request of " + formatTimestamp(filedAt),
		},
		{
			name: "a request from another work session",
			wire: `{"type":"sudo_grant","grant_type":"approval","status":"used","entry_outcome":"allowed","entry_kind":"redeemed","request_entry":{"entry_id":null,"entry_kind":"filed","entered_at":null}}`,
			want: "approval: allowed, used the approval from another work session",
		},
		{
			name: "a held filing says its request is still pending",
			wire: `{"type":"sudo_grant","grant_type":"approval","status":"pending_approval","entry_outcome":"held_for_approval","entry_kind":"filed","decision":"pending","decided_at":null,"request_entry":null}`,
			want: "approval: not allowed, request pending",
		},
		{
			name: "a held filing from an older server says only its outcome",
			wire: `{"type":"sudo_grant","grant_type":"approval","status":"authorized","entry_outcome":"held_for_approval"}`,
			want: "approval: not allowed",
		},
		{
			name: "a filing that ran says when it was approved",
			wire: `{"type":"sudo_grant","grant_type":"approval","status":"used","entry_outcome":"allowed","entry_kind":"filed","decision":"approved","decided_at":"` + decidedAt + `","request_entry":null}`,
			want: "approval: allowed, request approved at " + formatTimestamp(decidedAt),
		},
		{
			name: "a filing that ran keeps a later expiry off its row",
			wire: `{"type":"sudo_grant","grant_type":"approval","status":"expired","entry_outcome":"allowed","entry_kind":"filed","decision":"approved","decided_at":"` + decidedAt + `","refusal_reason":"approval_expired","request_entry":null}`,
			want: "approval: allowed, request approved at " + formatTimestamp(decidedAt),
		},
		{
			name: "a retry still on its MFA step has not used the approval",
			wire: `{"type":"sudo_grant","grant_type":"approval","status":"pending_mfa","entry_outcome":"waiting","entry_kind":"redeemed","request_entry":{"entry_id":"e-1","entry_kind":"filed","entered_at":"` + filedAt + `"}}`,
			want: "approval: pending_mfa, retried with the approval of " + formatTimestamp(filedAt),
		},
		{
			name: "a retry whose MFA timed out has not used the approval",
			wire: `{"type":"sudo_grant","grant_type":"approval","status":"authorized","entry_outcome":"not_allowed","entry_kind":"redeemed","request_entry":{"entry_id":"e-1","entry_kind":"filed","entered_at":"` + filedAt + `"}}`,
			want: "approval: not allowed, retried with the approval of " + formatTimestamp(filedAt),
		},
		{
			name: "a filing whose wait ended says the approval was kept",
			wire: `{"type":"sudo_grant","grant_type":"approval","status":"authorized","entry_outcome":"not_allowed","entry_kind":"filed","decision":"approved","decided_at":"` + decidedAt + `","refusal_reason":"sudo_session_missing","request_entry":null}`,
			want: "approval: not allowed, request approved at " + formatTimestamp(decidedAt) + ", kept for the next run",
		},
		{
			name: "a filing says a check blocked the approval, its code cleaned",
			wire: `{"type":"sudo_grant","grant_type":"approval","status":"rejected","entry_outcome":"held_for_approval","entry_kind":"filed","decision":"approved","decided_at":"` + decidedAt + `","refusal_reason":"new\u001b[31mcode","request_entry":null}`,
			want: "approval: not allowed, request approved at " + formatTimestamp(decidedAt) + ", then blocked (newcode)",
		},
		{
			name: "a held filing whose approval still stands",
			wire: `{"type":"sudo_grant","grant_type":"approval","status":"authorized","entry_outcome":"held_for_approval","entry_kind":"filed","decision":"approved","decided_at":"` + decidedAt + `","request_entry":null}`,
			want: "approval: not allowed, request approved at " + formatTimestamp(decidedAt),
		},
		{
			name: "a held filing whose approval expired unused",
			wire: `{"type":"sudo_grant","grant_type":"approval","status":"expired","entry_outcome":"held_for_approval","entry_kind":"filed","decision":"approved","decided_at":"` + decidedAt + `","request_entry":null}`,
			want: "approval: not allowed, request approved at " + formatTimestamp(decidedAt) + ", expired after approval",
		},
		{
			name: "a request that expired undecided is not an expired approval",
			wire: `{"type":"sudo_grant","grant_type":"approval","status":"expired","entry_outcome":"held_for_approval","entry_kind":"filed","decision":"expired","decided_at":"` + decidedAt + `","request_entry":null}`,
			want: "approval: not allowed, request expired at " + formatTimestamp(decidedAt),
		},
		{
			name: "a session end names its code, not an undecided request",
			wire: `{"type":"sudo_grant","grant_type":"approval","status":"rejected","entry_outcome":"held_for_approval","entry_kind":"filed","decision":"pending","refusal_reason":"work_session_terminated","request_entry":null}`,
			want: "approval: not allowed (work_session_terminated)",
		},
		{
			name: "a rejected request says so, with its code",
			wire: `{"type":"sudo_grant","grant_type":"approval","status":"rejected","entry_outcome":"not_allowed","entry_kind":"filed","decision":"rejected","decided_at":"` + decidedAt + `","refusal_reason":"sudo_approval_rejected","request_entry":null}`,
			want: "approval: not allowed, request rejected at " + formatTimestamp(decidedAt) + " (sudo_approval_rejected)",
		},
		{
			name: "the sudo that filed the request names none",
			wire: `{"type":"sudo_grant","grant_type":"approval","status":"used","entry_outcome":"allowed","entry_kind":"filed","request_entry":null}`,
			want: "approval: allowed",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var item wsapi.TimelineItem
			require.NoError(t, json.Unmarshal([]byte(tc.wire), &item))
			assert.Equal(t, tc.want, formatDetails(&item).String())
		})
	}
}

// TestFormatDetails_TwoWaitersOnOneGrant covers approval after both terminals closed.
func TestFormatDetails_TwoWaitersOnOneGrant(t *testing.T) {
	t.Parallel()
	const filedAt = "2026-12-10T01:05:00Z"
	const decidedAt = "2026-12-10T01:20:00Z"
	rows := []string{
		`{"type":"sudo_grant","grant_type":"approval","sudo_grant_id":"g-1","status":"authorized","entry_outcome":"not_allowed","entry_kind":"filed","decision":"approved","decided_at":"` + decidedAt + `","refusal_reason":"sudo_session_missing","request_entry":null}`,
		`{"type":"sudo_grant","grant_type":"approval","sudo_grant_id":"g-1","status":"authorized","entry_outcome":"not_allowed","entry_kind":"adopted","decision":null,"refusal_reason":"sudo_session_missing","request_entry":{"entry_id":"e-1","entry_kind":"filed","entered_at":"` + filedAt + `"}}`,
	}
	want := []string{
		"approval: not allowed, request approved at " + formatTimestamp(decidedAt) + ", kept for the next run",
		"approval: not allowed, took over the request of " + formatTimestamp(filedAt),
	}
	for i, wire := range rows {
		var item wsapi.TimelineItem
		require.NoError(t, json.Unmarshal([]byte(wire), &item))
		assert.Equal(t, want[i], formatDetails(&item).String())
	}
}

// TestFormatDetails_TwoWaitersOnARejectedGrant covers a rejection after the
// first terminal had stopped waiting and a second took over.
func TestFormatDetails_TwoWaitersOnARejectedGrant(t *testing.T) {
	t.Parallel()
	const filedAt = "2026-12-10T01:05:00Z"
	const decidedAt = "2026-12-10T01:20:00Z"
	rows := []string{
		`{"type":"sudo_grant","grant_type":"approval","sudo_grant_id":"g-1","status":"rejected","entry_outcome":"not_allowed","entry_kind":"filed","decision":"rejected","decided_at":"` + decidedAt + `","refusal_reason":"sudo_approval_rejected","request_entry":null}`,
		`{"type":"sudo_grant","grant_type":"approval","sudo_grant_id":"g-1","status":"rejected","entry_outcome":"not_allowed","entry_kind":"adopted","decision":null,"refusal_reason":"sudo_approval_rejected","request_entry":{"entry_id":"e-1","entry_kind":"filed","entered_at":"` + filedAt + `"}}`,
	}
	want := []string{
		"approval: not allowed, request rejected at " + formatTimestamp(decidedAt) + " (sudo_approval_rejected)",
		"approval: not allowed, took over the request of " + formatTimestamp(filedAt),
	}
	for i, wire := range rows {
		var item wsapi.TimelineItem
		require.NoError(t, json.Unmarshal([]byte(wire), &item))
		assert.Equal(t, want[i], formatDetails(&item).String())
	}
}

func TestTimelineJSONCarriesSudoFlow(t *testing.T) {
	t.Parallel()
	wire := `{"type":"sudo_grant","grant_type":"approval","status":"rejected","sudo_grant_id":"g-1","entry_kind":"filed","entry_outcome":"not_allowed","decision":"pending","decided_at":null,"request_entry":null,"refusal_reason":"work_session_terminated","requires_mfa":true}`
	var item wsapi.TimelineItem
	require.NoError(t, json.Unmarshal([]byte(wire), &item))

	raw, err := json.Marshal(projectTimelineAttributes(&item, nil))

	require.NoError(t, err)
	assert.JSONEq(t, `{"id":"","timestamp":null,"type":"sudo grant","server":"","user":"","details":"approval: not allowed (work_session_terminated)","sudo":{"sudo_grant_id":"g-1","entry_kind":"filed","entry_outcome":"not_allowed","decision":"pending","refusal_reason":"work_session_terminated","requires_mfa":true,"grant_status":"rejected"}}`, string(raw))
}

func TestTimelineJSONKeepsFalseAndEmptySudoValues(t *testing.T) {
	t.Parallel()
	wire := `{"type":"sudo_grant","grant_type":"approval","status":"used","entry_outcome":"allowed","refusal_reason":"","requires_mfa":false}`
	var item wsapi.TimelineItem
	require.NoError(t, json.Unmarshal([]byte(wire), &item))

	raw, err := json.Marshal(projectTimelineAttributes(&item, nil))

	require.NoError(t, err)
	assert.JSONEq(t, `{"id":"","timestamp":null,"type":"sudo grant","server":"","user":"","details":"approval: allowed","sudo":{"entry_outcome":"allowed","refusal_reason":"","requires_mfa":false,"grant_status":"used"}}`, string(raw))
}

func TestTimelineJSONOmitsSudoFlowForOtherItems(t *testing.T) {
	t.Parallel()
	raw, err := json.Marshal(projectTimelineAttributes(&wsapi.TimelineItem{Type: "file_upload", Name: "a", Size: 1}, nil))
	require.NoError(t, err)
	assert.JSONEq(t, `{"id":"","timestamp":null,"type":"upload","server":"","user":"","details":"↑ a (1 B)"}`, string(raw))
}

func TestFormatDetails_SudoEntryOutcome(t *testing.T) {
	t.Parallel()
	sudo := func(status, outcome string) wsapi.TimelineItem {
		return wsapi.TimelineItem{Type: "sudo_grant", GrantType: "approval", Status: status, EntryOutcome: outcome}
	}

	tests := []struct {
		name string
		item wsapi.TimelineItem
		want string
	}{
		{"no outcome from an older server", sudo("used", ""), "approval: used"},
		{"allowed", sudo("used", "allowed"), "approval: allowed"},
		{"not allowed", sudo("rejected", "not_allowed"), "approval: not allowed"},
		{"held, then approved", sudo("used", "held_for_approval"), "approval: not allowed"},
		{"held, then expired", sudo("expired", "held_for_approval"), "approval: not allowed"},
		{"held, not yet decided", sudo("pending_approval", "held_for_approval"), "approval: not allowed"},
		{"held, then refused", sudo("rejected", "held_for_approval"), "approval: not allowed"},
		{"waiting after the approval landed", sudo("authorized", "waiting"), "approval: waiting"},
		{"waiting on a decision", sudo("pending_approval", "waiting"), "approval: pending_approval"},
		{"waiting on MFA", sudo("pending_mfa", "waiting"), "approval: pending_mfa"},
		{"waiting ended by expiry", sudo("expired", "waiting"), "approval: not allowed"},
		{"waiting ended by refusal", sudo("rejected", "waiting"), "approval: not allowed"},
		{"unknown outcome", sudo("used", "something_new"), "approval: used"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, formatDetails(&tc.item).String())
		})
	}
}

func TestFormatDetails_SudoRefusalReason(t *testing.T) {
	t.Parallel()
	sudo := func(status, outcome string, reason *string) wsapi.TimelineItem {
		return wsapi.TimelineItem{Type: "sudo_grant", GrantType: "approval", Status: status, EntryOutcome: outcome, RefusalReason: reason}
	}
	reason := func(s string) *string { return &s }
	repeat := func(item wsapi.TimelineItem) wsapi.TimelineItem {
		kind := "repeated"
		item.EntryKind = &kind
		item.RequestEntry = &wsapi.SudoEntryLink{EntryKind: "filed"}
		return item
	}

	tests := []struct {
		name string
		item wsapi.TimelineItem
		want string
	}{
		{"refused with a code", sudo("rejected", "not_allowed", reason("sudo_approval_rejected")), "approval: not allowed (sudo_approval_rejected)"},
		{"refused with no code", sudo("expired", "not_allowed", reason("")), "approval: not allowed"},
		{"an older server", sudo("rejected", "not_allowed", nil), "approval: not allowed"},
		{"allowed rows name no code", sudo("used", "allowed", reason("sudo_approval_rejected")), "approval: allowed"},
		{"a filing's kept approval is the request's", sudo("authorized", "not_allowed", reason("sudo_session_missing")), "approval: not allowed, kept for the next run"},
		{"an older server's row reads the kept approval", sudo("authorized", "", reason("sudo_session_missing")), "approval: kept for the next run"},
		{"a repeat held before another terminal's close kept the approval", repeat(sudo("authorized", "held_for_approval", reason("sudo_session_missing"))), "approval: not allowed, repeated the request from another work session"},
		{"a repeat held before a check refused the approval", repeat(sudo("rejected", "held_for_approval", reason("sudo_target_other_person"))), "approval: not allowed, repeated the request from another work session"},
		{"a repeat held for the approval it waits on", repeat(sudo("pending_approval", "held_for_approval", reason("sudo_approval_required"))), "approval: not allowed, repeated the request from another work session"},
		{"held for the approval it needed", sudo("pending_approval", "held_for_approval", reason("sudo_approval_required")), "approval: not allowed (sudo_approval_required)"},
		{"ran before the approval was kept", sudo("authorized", "allowed", reason("sudo_session_missing")), "approval: allowed"},
		{"a code from a later server, cleaned", sudo("expired", "not_allowed", reason("new\x1b[31mcode")), "approval: not allowed (newcode)"},
		{"a check after the approval is told as the request's", sudo("rejected", "not_allowed", reason("sudo_session_missing")), "approval: not allowed, then blocked (sudo_session_missing)"},
		{"a session end is every waiting attempt's", sudo("rejected", "not_allowed", reason("work_session_terminated")), "approval: not allowed (work_session_terminated)"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, formatDetails(&tc.item).String())
		})
	}
}

func TestFormatDetails_Unknown(t *testing.T) {
	t.Parallel()
	item := wsapi.TimelineItem{Type: "unknown_event"}
	assert.Empty(t, formatDetails(&item).String())
}

func TestPrintTimelineTableTo_StripsControlSequences(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	printTimelineTableTo(&buf, []wsapi.TimelineAttributes{{
		Time:    utils.ParseLocalTimestamp("2024-01-15T10:30:00Z"),
		Type:    "websh",
		Server:  "web-01\x1b[2K\rdb-prod",
		User:    "alice\nroot",
		Details: utils.Truncate("opened", 6),
	}})

	got := buf.String()
	assert.NotContains(t, got, "\x1b")
	assert.NotContains(t, got, "\r")
	assert.Equal(t, 2, strings.Count(got, "\n"), "header and one row only — a newline must not forge a timeline entry")
	assert.Contains(t, got, "web-01db-prod")
	assert.Contains(t, got, "aliceroot")
}

func TestPrintRecordingsSectionTo_StripsControlSequences(t *testing.T) {
	t.Parallel()
	serverID := "srv-1"
	timestamp := "2024-01-15T10:30:00Z"
	var buf bytes.Buffer
	printRecordingsSectionTo(&buf, []wsapi.TimelineItem{{
		Type:      "websh_session",
		ID:        "wsh-1",
		Timestamp: &timestamp,
		ServerID:  &serverID,
	}}, "ses-1\x1b[2J", map[string]string{serverID: "web-01\x1b[2K\rdb-prod"})

	got := buf.String()
	assert.NotContains(t, got, "\x1b")
	assert.NotContains(t, got, "\r")
	assert.Contains(t, got, "web-01db-prod")
}

// A bidi override in a server name reaches the terminal through --output json
// too, so the JSON goes out escaped rather than verbatim.
func TestOutputTimelineJSON_EscapesFormatChars(t *testing.T) {
	t.Parallel()
	rows := []wsapi.TimelineAttributes{{Server: "prod\u202edb"}}
	ios, stdout, _ := utils.TestIOStreams()

	err := outputTimelineJSON(ios, rows, nil, "ses-1", nil, nil)
	out := stdout.String()
	require.NoError(t, err)
	assert.NotContains(t, out, "\u202e")
	assert.Contains(t, out, `\u202e`)
}

// outputTimelineJSON must emit recordings as [] not null when the session has no
// terminal.
func TestOutputTimelineJSON_RecordingsEmptyArrayNotNull(t *testing.T) {
	t.Parallel()
	ios, stdout, _ := utils.TestIOStreams()

	err := outputTimelineJSON(ios, []wsapi.TimelineAttributes{}, nil, "ses-1", nil, nil)
	out := stdout.String()
	require.NoError(t, err)
	var result map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(out), &result))
	assert.Equal(t, "[]", string(result["recordings"]), "recordings must be [] not null")
}

func TestOutputTimelineJSON_KeysPresent(t *testing.T) {
	t.Parallel()
	ios, stdout, _ := utils.TestIOStreams()

	err := outputTimelineJSON(ios, []wsapi.TimelineAttributes{}, nil, "ses-1", nil, nil)
	out := stdout.String()
	require.NoError(t, err)
	var keys map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(out), &keys))
	_, hasTimeline := keys["timeline"]
	_, hasRecordings := keys["recordings"]
	assert.True(t, hasTimeline, "timeline key must be present in JSON output")
	assert.True(t, hasRecordings, "recordings key must be present in JSON output")
	assert.Equal(t, "null", string(keys["history_start"]))
}

func TestRecordingStatus(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		total *int
		want  string
	}{
		{"several chunks", new(3), "3 chunks"},
		{"one chunk", new(1), "1 chunk"},
		{"no recording", new(0), "no recording"},
		{"count unknown", nil, "unknown"},
		{"negative count", new(-1), "unknown"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, recordingStatus(tc.total))
		})
	}
}

// timelinePagingServer answers the paged timeline in two pages and logs every
// request. Its terminals, in order, count 3 chunks, 0, null, no key at all, and
// 1; the tunnel rows between them carry a count a terminal filter must not see,
// and the websh_record row is what a server too old for include_records embeds.
func timelinePagingServer(t *testing.T) (*httptest.Server, func() []*url.URL) {
	t.Helper()
	var (
		mu  sync.Mutex
		log []*url.URL
	)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		log = append(log, r.URL)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/work-sessions/sessions/ses-1/":
			_, _ = w.Write([]byte(`{"id":"ses-1","status":"active","servers":[{"id":"srv-1","name":"web-01"}]}`))
		case "/api/work-sessions/sessions/ses-1/timeline/":
			if r.URL.Query().Get("cursor") == "" {
				_, _ = w.Write([]byte(`{"next":"p2","results":[
					{"type":"command","id":"c1","server_id":"srv-1","timestamp":"2024-01-15T10:30:00Z","line":"ls"},
					{"type":"websh_session","id":"wsh-1","server_id":"srv-1","timestamp":"2024-01-15T10:30:01Z","record_chunks_total":3,"max_cols":120,"max_rows":40},
					{"type":"websh_record","id":"rec-1","session_id":"wsh-1","server_id":"srv-1","timestamp":"2024-01-15T10:30:01Z","record":"$ ls\r\n"},
					{"type":"websh_session","id":"wsh-2","server_id":"srv-1","timestamp":"2024-01-15T10:30:02Z","record_chunks_total":0}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"next":null,"results":[
				{"type":"tunnel_session","id":"tun-1","server_id":"srv-1","timestamp":"2024-01-15T10:30:03Z","is_tunnel":true,"target_port":5432},
				{"type":"websh_session","id":"wsh-t","server_id":"srv-1","timestamp":"2024-01-15T10:30:04Z","is_tunnel":true,"record_chunks_total":7},
				{"type":"websh_session","id":"wsh-3","server_id":"srv-1","timestamp":"2024-01-15T10:30:05Z","record_chunks_total":null},
				{"type":"websh_session","id":"wsh-4","server_id":"srv-1","timestamp":"2024-01-15T10:30:06Z"},
				{"type":"websh_session","id":"wsh-5","server_id":"srv-1","timestamp":"2024-01-15T10:30:07Z","record_chunks_total":1}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	return ts, func() []*url.URL {
		mu.Lock()
		defer mu.Unlock()
		return append([]*url.URL(nil), log...)
	}
}

// The default timeline reads by cursor: it names an empty cursor first, follows
// `next`, asks every page to leave the recordings out, reads no recording, and
// drops the recording an old server embeds anyway.
func TestTimelineDefaultWalksTheCursorAndFetchesNoRecording(t *testing.T) {
	ts, requests := timelinePagingServer(t)

	stdout, stderr, exitCode := runWorkSessionHelper(t, utils.OutputFormatTable, ts.URL, "timeline", "ses-1")
	require.Equal(t, 0, exitCode, "stderr: %s", stderr)
	assert.Contains(t, stdout, "[unknown] ls", "the first page must be rendered")
	assert.Contains(t, stdout, "port 5432 opened", "the second page must be rendered")
	assert.NotContains(t, stdout, "websh_record", "an embedded recording is not a timeline row")

	var timeline []*url.URL
	for _, u := range requests() {
		assert.NotContains(t, u.Path, "/records/", "timeline must not read a recording")
		if strings.HasSuffix(u.Path, "/timeline/") {
			assert.Equal(t, "false", u.Query().Get("include_records"))
			timeline = append(timeline, u)
		}
	}
	require.Len(t, timeline, 2)
	assert.True(t, timeline[0].Query().Has("cursor"), "first request must name cursor, sent %q", timeline[0].RawQuery)
	assert.Empty(t, timeline[0].Query().Get("cursor"))
	assert.Equal(t, "p2", timeline[1].Query().Get("cursor"))
}

func TestTimelineHistoryStart(t *testing.T) {
	t.Parallel()
	const cutoff = "2024-01-15T19:30:00.123456+09:00"
	const timelineBody = `"next":null,"results":[{"type":"command","id":"c1","timestamp":"` + cutoff + `","line":"ls"}]`
	tests := []struct {
		name       string
		field      string
		wantJSON   string
		wantNotice string
	}{
		{
			name:       "set",
			field:      `"history_start":"` + cutoff + `",`,
			wantJSON:   `"2024-01-15T10:30:00.123456Z"`,
			wantNotice: "Info: Entries before " + mustParseTime(cutoff).Local().Format("2006-01-02 15:04:05") + " are older than this plan's viewing period and aren't listed.\n",
		},
		{name: "null", field: `"history_start":null,`, wantJSON: "null"},
		{name: "missing", wantJSON: "null"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := cmdtest.Server(t, map[string]cmdtest.Reply{
				"GET /api/work-sessions/sessions/ses-1/timeline/": {Status: http.StatusOK, Body: "{" + tc.field + timelineBody + "}"},
				"GET /api/work-sessions/sessions/ses-1/":          {Status: http.StatusOK, Body: `{"id":"ses-1"}`},
			})
			build := func(ios *utils.IOStreams) *cobra.Command {
				return newWorkSessionTimelineCmd(server.Factory(), ios)
			}

			stdout, stderr, code := cmdtest.RunCaptured(build, "ses-1")
			require.Equal(t, 0, code, stderr)
			assert.Equal(t, tc.wantNotice, stderr)
			assert.Contains(t, stdout, "[unknown] ls")
			assert.NotContains(t, stdout, "viewing period")

			stdout, stderr, code = cmdtest.RunJSON(build, "ses-1")
			require.Equal(t, 0, code, stderr)
			assert.Empty(t, stderr)
			var keys map[string]json.RawMessage
			require.NoError(t, json.Unmarshal([]byte(stdout), &keys))
			assert.Equal(t, tc.wantJSON, string(keys["history_start"]))
			assert.Contains(t, keys, "timeline")
			assert.Equal(t, "[]", string(keys["recordings"]))
		})
	}
}

func TestTimelineRecordingsSectionReadsTheChunkCount(t *testing.T) {
	ts, _ := timelinePagingServer(t)

	stdout, stderr, exitCode := runWorkSessionHelper(t, utils.OutputFormatTable, ts.URL, "timeline", "ses-1")
	require.Equal(t, 0, exitCode, "stderr: %s", stderr)

	_, section, found := strings.Cut(stdout, "─── Recordings (5 terminals)")
	require.True(t, found, "stdout: %s", stdout)
	lines := strings.Split(strings.TrimSpace(section), "\n")[1:] // drop the rest of the rule
	hint := func(n int) string { return fmt.Sprintf("     alpacon work-session recording ses-1 --index %d", n) }
	want := []struct {
		timestamp, status string
		hint              bool
	}{
		{"2024-01-15T10:30:01Z", "3 chunks", true},
		{"2024-01-15T10:30:02Z", "no recording", false},
		{"2024-01-15T10:30:05Z", "unknown", true},
		{"2024-01-15T10:30:06Z", "unknown", true},
		{"2024-01-15T10:30:07Z", "1 chunk", true},
	}
	i := 0
	for n, w := range want {
		require.Less(t, i, len(lines), "section ended before [%d]:\n%s", n+1, section)
		assert.Equal(t, fmt.Sprintf("[%d]  %s  web-01  %s", n+1, formatTimestamp(w.timestamp), w.status), lines[i])
		i++
		if w.hint {
			require.Less(t, i, len(lines))
			assert.Equal(t, hint(n+1), lines[i])
			i++
		}
	}
	assert.Len(t, lines, i, "section has extra lines:\n%s", section)
	assert.NotContains(t, stdout, "7 chunks", "a tunnel is not a terminal")
}

func TestTimelineJSONRecordingsReadTheChunkCount(t *testing.T) {
	ts, _ := timelinePagingServer(t)

	stdout, stderr, exitCode := runWorkSessionHelper(t, utils.OutputFormatJSON, ts.URL, "timeline", "ses-1")
	require.Equal(t, 0, exitCode, "stderr: %s", stderr)

	var out struct {
		Recordings json.RawMessage `json:"recordings"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &out), "stdout: %s", stdout)
	assert.NotContains(t, stdout, "websh_record", "an embedded recording is not a timeline row")
	entry := func(index int, id, timestamp, total, status string) string {
		return fmt.Sprintf(`{"index":%d,"websh_session_id":%q,"time":%q,"server":"web-01","record_chunks_total":%s,"status":%q}`,
			index, id, timestamp, total, status)
	}
	assert.JSONEq(t, "["+strings.Join([]string{
		entry(1, "wsh-1", "2024-01-15T10:30:01Z", "3", "3 chunks"),
		entry(2, "wsh-2", "2024-01-15T10:30:02Z", "0", "no recording"),
		entry(3, "wsh-3", "2024-01-15T10:30:05Z", "null", "unknown"),
		entry(4, "wsh-4", "2024-01-15T10:30:06Z", "null", "unknown"),
		entry(5, "wsh-5", "2024-01-15T10:30:07Z", "1", "1 chunk"),
	}, ",")+"]", string(out.Recordings))
}

func TestTimelineNoRecordsHidesTheTableSection(t *testing.T) {
	ts, _ := timelinePagingServer(t)

	stdout, stderr, exitCode := runWorkSessionHelper(t, utils.OutputFormatTable, ts.URL, "timeline", "ses-1", "--no-records")
	require.Equal(t, 0, exitCode, "stderr: %s", stderr)
	assert.Contains(t, stdout, "TIME")
	assert.NotContains(t, stdout, "Recordings (")
	assert.NotContains(t, stdout, "work-session recording")
	assert.Empty(t, stderr)
}

func TestTimelineNoRecordsGivesAnEmptyJSONRecordingsList(t *testing.T) {
	ts, _ := timelinePagingServer(t)

	stdout, stderr, exitCode := runWorkSessionHelper(t, utils.OutputFormatJSON, ts.URL, "timeline", "ses-1", "--no-records")
	require.Equal(t, 0, exitCode, "stderr: %s", stderr)
	var out struct {
		Timeline   []json.RawMessage `json:"timeline"`
		Recordings json.RawMessage   `json:"recordings"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &out))
	assert.NotEmpty(t, out.Timeline)
	assert.JSONEq(t, `[]`, string(out.Recordings))
}

// The pages read before a failure are not the timeline: the command fails and prints none of them.
func TestTimelineFailsWhenALaterPageFails(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/work-sessions/sessions/ses-1/":
			_, _ = w.Write([]byte(`{"id":"ses-1","status":"active"}`))
		case r.URL.Path == "/api/work-sessions/sessions/ses-1/timeline/" && r.URL.Query().Get("cursor") == "":
			_, _ = w.Write([]byte(`{"next":"p2","results":[{"type":"command","id":"c1","timestamp":"2024-01-15T10:30:00Z","line":"ls"}]}`))
		default:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"detail":"page failed"}`))
		}
	}))
	t.Cleanup(ts.Close)

	stdout, stderr, exitCode := runWorkSessionHelper(t, utils.OutputFormatTable, ts.URL, "timeline", "ses-1")
	assert.Equal(t, 1, exitCode)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "Failed to retrieve work session timeline")
}

func TestTimelineShowsRejectionCauseAndGate(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		wire        string
		wantDetails string
		wantExtra   string
	}{
		{
			name:        "gated cause",
			wire:        `{"type":"command","line":"sudo su","success":false,"verification_status":"rejected","rejection_cause":"risk_denied","rejection_gate":"risk"}`,
			wantDetails: "[rejected: risk_denied, gate risk] sudo su",
			wantExtra:   `,"rejection_cause":"risk_denied","rejection_gate":"risk"`,
		},
		{
			name:        "signature cause has a null gate",
			wire:        `{"type":"command","line":"./run.sh","success":false,"verification_status":"rejected","rejection_cause":"signature_invalid","rejection_gate":null}`,
			wantDetails: "[rejected: signature_invalid] ./run.sh",
			wantExtra:   `,"rejection_cause":"signature_invalid","rejection_gate":null`,
		},
		{
			name:        "cause on a command not marked rejected keeps its result",
			wire:        `{"type":"command","line":"ls","success":true,"verification_status":"verified","rejection_cause":"unsigned_file","rejection_gate":null}`,
			wantDetails: "[ok] ls",
			wantExtra:   `,"rejection_cause":"unsigned_file","rejection_gate":null`,
		},
		{
			name:        "row without the fields is unchanged",
			wire:        `{"type":"command","line":"sudo su","denied":true}`,
			wantDetails: "[denied] sudo su",
			wantExtra:   ``,
		},
		{
			name:        "null cause on a timeline row does not imply a rejection",
			wire:        `{"type":"command","line":"ls","rejection_cause":null,"rejection_gate":null}`,
			wantDetails: "[unknown] ls",
			wantExtra:   `,"rejection_cause":null,"rejection_gate":null`,
		},
		{
			name:        "rejected command with a null cause says the cause was not recorded",
			wire:        `{"type":"command","line":"sudo su","success":false,"verification_status":"rejected","rejection_cause":null,"rejection_gate":null}`,
			wantDetails: "[rejected: cause not recorded] sudo su",
			wantExtra:   `,"rejection_cause":null,"rejection_gate":null`,
		},
		{
			name:        "succeeded command with null fields keeps its status",
			wire:        `{"type":"command","line":"ls","success":true,"rejection_cause":null,"rejection_gate":null}`,
			wantDetails: "[ok] ls",
			wantExtra:   `,"rejection_cause":null,"rejection_gate":null`,
		},
		{
			name:        "denied command with a null cause stays denied",
			wire:        `{"type":"command","line":"sudo su","denied":true,"rejection_cause":null,"rejection_gate":null}`,
			wantDetails: "[denied] sudo su",
			wantExtra:   `,"rejection_cause":null,"rejection_gate":null`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var item wsapi.TimelineItem
			require.NoError(t, json.Unmarshal([]byte(tc.wire), &item))

			row := projectTimelineAttributes(&item, nil)

			assert.Equal(t, tc.wantDetails, row.Details.String())
			raw, err := json.Marshal(row)
			require.NoError(t, err)
			assert.JSONEq(t, fmt.Sprintf(`{"id":"","timestamp":null,"type":"command","server":"","user":"","details":%q%s}`, tc.wantDetails, tc.wantExtra), string(raw))
		})
	}
}

func TestTimelineShowsSudoRefusal(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		wire        string
		wantDetails string
		wantExtra   string
	}{
		{
			name:        "refused sudo on a failed command",
			wire:        `{"type":"command","line":"sudo systemctl restart chronyd","success":false,"verification_status":"approved","sudo_refusal_reason":"work_session_scope_not_allowed"}`,
			wantDetails: "[sudo denied: work_session_scope_not_allowed] sudo systemctl restart chronyd",
			wantExtra:   `,"sudo_refusal_reason":"work_session_scope_not_allowed"`,
		},
		{
			name:        "refused sudo on a command that still exited 0",
			wire:        `{"type":"command","line":"sudo a; sudo b","success":true,"sudo_refusal_reason":"sudo_risk_denied"}`,
			wantDetails: "[sudo denied: sudo_risk_denied] sudo a; sudo b",
			wantExtra:   `,"sudo_refusal_reason":"sudo_risk_denied"`,
		},
		{
			name:        "a rejection before the run wins over the refusal",
			wire:        `{"type":"command","line":"sudo su","success":false,"verification_status":"rejected","rejection_cause":"risk_denied","rejection_gate":"risk","sudo_refusal_reason":"sudo_risk_denied"}`,
			wantDetails: "[rejected: risk_denied, gate risk] sudo su",
			wantExtra:   `,"rejection_cause":"risk_denied","rejection_gate":"risk","sudo_refusal_reason":"sudo_risk_denied"`,
		},
		{
			name:        "a denied command stays denied",
			wire:        `{"type":"command","line":"sudo su","denied":true,"sudo_refusal_reason":"sudo_risk_denied"}`,
			wantDetails: "[denied] sudo su",
			wantExtra:   `,"sudo_refusal_reason":"sudo_risk_denied"`,
		},
		{
			name:        "null reason keeps the result and the null",
			wire:        `{"type":"command","line":"ls","success":false,"sudo_refusal_reason":null}`,
			wantDetails: "[failed] ls",
			wantExtra:   `,"sudo_refusal_reason":null`,
		},
		{
			name:        "server without the field is unchanged",
			wire:        `{"type":"command","line":"ls","success":false}`,
			wantDetails: "[failed] ls",
			wantExtra:   ``,
		},
		{
			name:        "control characters in the reason are stripped",
			wire:        `{"type":"command","line":"ls","success":false,"sudo_refusal_reason":"bad\u001b[2Jcode"}`,
			wantDetails: "[sudo denied: badcode] ls",
			wantExtra:   `,"sudo_refusal_reason":"bad\u001b[2Jcode"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var item wsapi.TimelineItem
			require.NoError(t, json.Unmarshal([]byte(tc.wire), &item))

			row := projectTimelineAttributes(&item, nil)

			assert.Equal(t, tc.wantDetails, row.Details.String())
			raw, err := json.Marshal(row)
			require.NoError(t, err)
			assert.JSONEq(t, fmt.Sprintf(`{"id":"","timestamp":null,"type":"command","server":"","user":"","details":%q%s}`, tc.wantDetails, tc.wantExtra), string(raw))
		})
	}
}

func TestProjectTimelineAttributes_JSONKeepsUTCTimeAndFullDetails(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("y", 80)
	tests := []struct {
		name      string
		wire      string
		wantTable string
		wantJSON  string
	}{
		{
			name:      "command line is whole and time is UTC",
			wire:      `{"type":"command","id":"550e8400-e29b-41d4-a716-446655440000","line":"` + long + `","success":true,"timestamp":"2026-11-07T18:30:45+09:00"}`,
			wantTable: "[ok] " + strings.Repeat("y", 60) + "...",
			wantJSON:  `{"id":"550e8400-e29b-41d4-a716-446655440000","timestamp":"2026-11-07T09:30:45Z","type":"command","server":"","user":"","details":"[ok] ` + long + `"}`,
		},
		{
			name:      "sudo command is whole",
			wire:      `{"type":"sudo_grant","grant_type":"once","status":"granted","command":"` + long + `"}`,
			wantTable: "once: granted — " + strings.Repeat("y", 40) + "...",
			wantJSON:  `{"id":"","timestamp":null,"type":"sudo grant","server":"","user":"","details":"once: granted — ` + long + `"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var item wsapi.TimelineItem
			require.NoError(t, json.Unmarshal([]byte(tt.wire), &item))

			row := projectTimelineAttributes(&item, nil)

			raw, err := json.Marshal(row)
			require.NoError(t, err)
			assert.JSONEq(t, tt.wantJSON, string(raw))
			assert.Equal(t, tt.wantTable, row.Details.String())
		})
	}
}
