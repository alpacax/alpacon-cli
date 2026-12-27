package event

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alpacax/alpacon-cli/api"
	"github.com/alpacax/alpacon-cli/api/types"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testPathID(t *testing.T, id string) api.PathID {
	t.Helper()
	pathID, err := api.RequireID(id, "command")
	require.NoError(t, err)
	return pathID
}

// The page walk itself is pinned in api.TestFetchPagesUpTo_*; what is specific to
// GetEventList is that tail reaches the helper as its limit, so a tail larger than the
// server's 100-item page cap still yields exactly tail commands.
func TestGetEventList_PassesTailAsTheLimit(t *testing.T) {
	t.Parallel()
	// Twice the pages the tail needs, so a walk that ignored the limit comes back with 500
	// and fails the length assertion instead of running until the test timeout.
	const lastPage = 5

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		size, sizeErr := strconv.Atoi(r.URL.Query().Get("page_size"))
		page, pageErr := strconv.Atoi(r.URL.Query().Get("page"))
		if sizeErr != nil || pageErr != nil {
			t.Errorf("page and page_size must be integers, got page=%q page_size=%q",
				r.URL.Query().Get("page"), r.URL.Query().Get("page_size"))
			http.Error(w, "bad pagination query", http.StatusBadRequest)
			return
		}

		next := page + 1
		if page >= lastPage {
			next = 0
		}
		results := make([]EventDetails, size)
		_ = json.NewEncoder(w).Encode(api.ListResponse[EventDetails]{Next: next, Results: results})
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	events, err := GetEventList(ac, 250, "", "")

	require.NoError(t, err)
	assert.Len(t, events, 250)
}

func TestGetEventList_SendsTheResolvedFilterIDsAsQueryParams(t *testing.T) {
	t.Parallel()
	// Mirrors the lookup endpoints of api/server and api/iam, whose consts are unexported.
	const (
		serverLookupURL = "/api/servers/servers/"
		userLookupURL   = "/api/iam/users/"
	)

	tests := []struct {
		name       string
		serverName string
		userName   string
		wantQuery  url.Values
	}{
		{name: "no filter", wantQuery: url.Values{}},
		{name: "server only", serverName: "my-server", wantQuery: url.Values{"server": {"srv-uuid"}}},
		{name: "user only", userName: "admin", wantQuery: url.Values{"requested_by": {"usr-uuid"}}},
		{
			name:       "both filters",
			serverName: "my-server",
			userName:   "admin",
			wantQuery:  url.Values{"server": {"srv-uuid"}, "requested_by": {"usr-uuid"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")

				switch {
				case strings.HasPrefix(r.URL.Path, serverLookupURL):
					_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"srv-uuid"}]}`))
				case strings.HasPrefix(r.URL.Path, userLookupURL):
					_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"usr-uuid"}]}`))
				case strings.HasPrefix(r.URL.Path, getEventURL):
					q := r.URL.Query()
					q.Del("page")
					q.Del("page_size")
					assert.Equal(t, getEventURL, r.URL.Path)
					assert.Equal(t, tt.wantQuery, q)
					_, _ = w.Write([]byte(`{"count":0,"results":[]}`))
				default:
					t.Errorf("unexpected request path %q", r.URL.Path)
					http.Error(w, "unexpected path", http.StatusNotFound)
				}
			}))
			defer ts.Close()

			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

			_, err := GetEventList(ac, 25, tt.serverName, tt.userName)

			require.NoError(t, err)
		})
	}
}

func TestPollCommandExecution(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		statusSequence []string
		wantStatus     string
		wantResult     string
		wantRequests   int
	}{
		{
			name:           "running then completed",
			statusSequence: []string{"running", "running", "completed"},
			wantStatus:     "completed",
			wantResult:     "done",
			wantRequests:   3,
		},
		{
			name:           "acked then completed (backwards compat)",
			statusSequence: []string{"acked", "completed"},
			wantStatus:     "completed",
			wantResult:     "done",
			wantRequests:   2,
		},
		{
			name:           "immediate terminal status",
			statusSequence: []string{"error"},
			wantStatus:     "error",
			wantResult:     "done",
			wantRequests:   1,
		},
		{
			name:           "queued then delivered then running then success",
			statusSequence: []string{"queued", "delivered", "running", "success"},
			wantStatus:     "success",
			wantResult:     "done",
			wantRequests:   4,
		},
		{
			name:           "scheduled then queued then success",
			statusSequence: []string{"scheduled", "queued", "success"},
			wantStatus:     "success",
			wantResult:     "done",
			wantRequests:   3,
		},
		{
			name:           "verifying then running then success",
			statusSequence: []string{"verifying", "running", "success"},
			wantStatus:     "success",
			wantResult:     "done",
			wantRequests:   3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var reqCount atomic.Int32

				ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					idx := int(reqCount.Add(1)) - 1
					if idx >= len(tt.statusSequence) {
						idx = len(tt.statusSequence) - 1
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(EventDetails{
						ID:     "cmd-1",
						Status: tt.statusSequence[idx],
						Result: "done",
					})
				}))
				ac := &client.AlpaconClient{
					HTTPClient: ts.Client(),
					BaseURL:    ts.URL,
				}

				start := time.Now()
				result, err := pollCommandExecution(ac, testPathID(t, "cmd-1"), 30*time.Second, CommandPollTick, false, pollSeams{})
				require.NoError(t, err)
				assert.Equal(t, time.Duration(tt.wantRequests)*CommandPollTick, time.Since(start), "one tick before each request")
				assert.Equal(t, tt.wantStatus, result.Status)
				assert.Equal(t, tt.wantResult, result.Result)
				assert.Equal(t, tt.wantRequests, int(reqCount.Load()))
			})
		})
	}
}

// runCommandBodyCapture holds the captured POST body fields; mu guards them because
// the test server handler runs on another goroutine.
type runCommandBodyCapture struct {
	mu                sync.Mutex
	hadWorkSessionKey bool
	workSession       string
	postSeen          bool
}

func (c *runCommandBodyCapture) record(payload map[string]any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := payload["work_session"]
	c.hadWorkSessionKey = ok
	if ok {
		c.workSession, _ = v.(string)
	}
	c.postSeen = true
}

func (c *runCommandBodyCapture) snapshot() (hadKey bool, ws string, seen bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hadWorkSessionKey, c.workSession, c.postSeen
}

// newRunCommandBodyCaptureServer answers the server-name lookup with one server and
// captures the POST body for /api/events/commands/.
func newRunCommandBodyCaptureServer(t *testing.T, capture *runCommandBodyCapture) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/api/servers/servers/") {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(api.ListResponse[map[string]any]{
				Count: 1,
				Results: []map[string]any{
					{"id": "srv-1", "name": "server-x"},
				},
			})
			return
		}
		if r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/api/events/commands/") {
			body, _ := io.ReadAll(r.Body)
			var payload map[string]any
			_ = json.Unmarshal(body, &payload)
			capture.record(payload)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": "cmd-1"}})
			return
		}
		http.NotFound(w, r)
	}))
}

func TestSubmitCommand_BodyIncludesWorkSession_WhenSet(t *testing.T) {
	t.Parallel()
	var capture runCommandBodyCapture
	ts := newRunCommandBodyCaptureServer(t, &capture)
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	_, err := SubmitCommand(ac, "server-x", "ls", "", "", nil, "ses-abc", "")
	require.NoError(t, err)

	hadKey, ws, _ := capture.snapshot()
	require.True(t, hadKey, "body must contain work_session field when ID is set")
	assert.Equal(t, "ses-abc", ws)
}

func TestSubmitCommand_BodyOmitsWorkSession_WhenEmpty(t *testing.T) {
	t.Parallel()
	var capture runCommandBodyCapture
	ts := newRunCommandBodyCaptureServer(t, &capture)
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	_, err := SubmitCommand(ac, "server-x", "ls", "", "", nil, "", "")
	require.NoError(t, err)

	hadKey, _, _ := capture.snapshot()
	assert.False(t, hadKey, "body must omit work_session field when ID is empty")
}

func TestErrorFromDetails_SudoDenialCarriesHeld(t *testing.T) {
	t.Parallel()
	var details EventDetails
	require.NoError(t, json.Unmarshal([]byte(`{"status":"completed","success":false,"exit_code":1,"held":{"approval_request":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","expires_at":null,"status_path":"/api/events/commands/cmd-9/"}}`), &details))

	err := errorFromDetails(testPathID(t, "cmd-9"), details)

	var remoteErr *RemoteCommandError
	require.ErrorAs(t, err, &remoteErr)
	assert.Same(t, details.Held, remoteErr.ErrorHeld())
}

func TestErrorFromDetails_PropagatesExitCode(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		respSuccess    *bool
		respExitCode   *int
		respErrorPhase *string
		respResult     string
		wantExitCode   int
		wantErrorPhase string
		wantOutput     string
	}{
		{
			name:         "exit_1",
			respSuccess:  new(false),
			respExitCode: new(1),
			respResult:   "boom",
			wantExitCode: 1,
			wantOutput:   "boom",
		},
		{
			name:         "exit_23_rsync_partial",
			respSuccess:  new(false),
			respExitCode: new(23),
			respResult:   "rsync: partial transfer",
			wantExitCode: 23,
			wantOutput:   "rsync: partial transfer",
		},
		{
			name:           "exit_124_with_phase",
			respSuccess:    new(false),
			respExitCode:   new(124),
			respErrorPhase: new("remote_command_exceeded_timeout"),
			respResult:     "timed out",
			wantExitCode:   124,
			wantErrorPhase: "remote_command_exceeded_timeout",
			wantOutput:     "timed out",
		},
		{
			name:         "legacy_null_exit_code_falls_back_to_1",
			respSuccess:  new(false),
			respExitCode: nil,
			respResult:   "old alpamon",
			wantExitCode: 1,
			wantOutput:   "old alpamon",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := errorFromDetails(testPathID(t, "cmd-9"), EventDetails{
				Status:     "completed",
				Success:    tt.respSuccess,
				ExitCode:   tt.respExitCode,
				ErrorPhase: tt.respErrorPhase,
				Result:     tt.respResult,
			})
			require.Error(t, err)

			var remoteErr *RemoteCommandError
			require.ErrorAs(t, err, &remoteErr)
			assert.Equal(t, tt.wantOutput, remoteErr.Output)
			assert.Equal(t, tt.respExitCode, remoteErr.ReportedExitCode)
			assert.Equal(t, tt.wantExitCode, remoteErr.ExitCode())
			assert.Equal(t, tt.wantErrorPhase, remoteErr.ErrorPhase)
		})
	}
}

func TestErrorFromDetails_AwaitingApprovalReturnsPendingApprovalError(t *testing.T) {
	t.Parallel()
	err := errorFromDetails(testPathID(t, "cmd-9"), EventDetails{Status: "awaiting_approval"})
	var pending *PendingApprovalError
	require.ErrorAs(t, err, &pending)
	assert.Equal(t, "cmd-9", pending.CommandID)
}

func TestErrorFromDetails_RejectedReturnsCommandRejectedError(t *testing.T) {
	t.Parallel()
	err := errorFromDetails(testPathID(t, "cmd-9"), EventDetails{Status: "rejected"})
	var rejected *CommandRejectedError
	require.ErrorAs(t, err, &rejected)
	assert.Equal(t, "command cmd-9 was rejected; the server did not record why", err.Error())
}

// TestErrorFromDetails_UseFileExecutionCarriesCause pins the gate's refusal of
// a script body on the command line: the cause reaches the error, its text
// names the code, and ErrorCode hands the code to the --output json envelope.
func TestErrorFromDetails_UseFileExecutionCarriesCause(t *testing.T) {
	t.Parallel()
	var d EventDetails
	require.NoError(t, json.Unmarshal([]byte(`{
		"id": "cmd-9",
		"status": "rejected",
		"verification_status": "rejected",
		"rejection_cause": "use_file_execution",
		"rejection_gate": "approval",
 "console_url": "https://console.example/commands/cmd-9",
 "work_session": {"id":"ses-1"},
		"result": "Save the script to a file and run it as a verified file.",
		"server": {"id": "srv-1", "name": "prod"}
	}`), &d))

	err := errorFromDetails(testPathID(t, "cmd-9"), d)
	var rejected *CommandRejectedError
	require.ErrorAs(t, err, &rejected)
	assert.Equal(t, RejectionCauseUseFileExecution, rejected.Cause)
	assert.Equal(t, "approval", rejected.Gate)
	assert.Equal(t, "https://console.example/commands/cmd-9", rejected.ConsoleURL)
	assert.Equal(t, "ses-1", rejected.WorkSessionID)
	assert.Equal(t, "command cmd-9 was refused because its command line contains a script body (use_file_execution)", err.Error())
	code, _ := utils.ParseErrorResponse(err)
	assert.Equal(t, RejectionCauseUseFileExecution, code)
	assert.Nil(t, rejected.NextActions())
}

func TestPollCommandExecution_WaitApprovalResumesAfterApproval(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		// awaiting_approval, then the transient "error" the server emits in the
		// approve→deliver window, then completed: waitApproval must poll through both.
		seq := []string{"awaiting_approval", "awaiting_approval", "error", "completed"}
		var calls atomic.Int32
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			i := int(calls.Add(1)) - 1
			if i >= len(seq) {
				i = len(seq) - 1
			}
			_ = json.NewEncoder(w).Encode(EventDetails{ID: "cmd-1", Status: seq[i], Success: new(true)})
		}))
		defer ts.Close()

		seams, _ := fakePollClock()
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
		resp, err := pollCommandExecution(ac, testPathID(t, "cmd-1"), time.Second, 5*time.Millisecond, true, seams)
		require.NoError(t, err)
		assert.Equal(t, "completed", resp.Status)
	})
}

func TestApprovalTimeoutRefreshHasADeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		cancelled := make(chan struct{})
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
				close(cancelled)
			case <-release:
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		}))
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
		known := EventDetails{Status: "awaiting_approval", WorkSessionPaused: true, FlatWorkSessionID: "550e8400-e29b-41d4-a716-446655440000"}
		cmdID := testPathID(t, "cmd-uuid")
		done := make(chan error, 1)
		go func() {
			details, err := refreshApprovalPoll(ac, cmdID, known, &ClientTimeoutError{}, CommandPollTick, pollSeams{})
			done <- streamPollError(cmdID, details, err, &streamApproval{held: &PendingApprovalError{CommandID: "cmd-uuid"}}, nil)
		}()
		time.Sleep(2 * time.Second)
		var err error
		select {
		case err = <-done:
		default:
			t.Error("the final refresh exceeded two seconds")
			unblock()
			err = <-done
		}
		synctest.Wait()
		var pending *PendingApprovalError
		require.ErrorAs(t, err, &pending)
		assert.True(t, pending.WorkSessionPaused)
		assert.Equal(t, known.FlatWorkSessionID, pending.WorkSessionID)
		select {
		case <-cancelled:
		default:
			t.Error("the stalled refresh request was not cancelled")
		}
	})
}

func TestApprovalTimeoutRefreshStartsOneExecutionWait(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "350ms")
	synctest.Test(t, func(t *testing.T) {
		var reads atomic.Int32
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			status := "running"
			if reads.Add(1) > 5 {
				status = "completed"
			}
			_ = json.NewEncoder(w).Encode(EventDetails{Status: status})
		}))
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
		id := testPathID(t, "cmd-1")

		start := time.Now()
		details, err := refreshApprovalPoll(ac, id, EventDetails{Status: "awaiting_approval"}, &ClientTimeoutError{}, 100*time.Millisecond, pollSeams{})

		var timeout *ClientTimeoutError
		require.ErrorAs(t, err, &timeout)
		assert.Equal(t, "running", details.Status)
		assert.Equal(t, 350*time.Millisecond, time.Since(start))
		assert.Equal(t, int32(5), reads.Load())
	})
}

func TestApprovalTimeoutRefreshReadsCompletedAtExecutionDeadline(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "100ms")
	synctest.Test(t, func(t *testing.T) {
		var reads atomic.Int32
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if reads.Add(1) == 1 {
				_, _ = io.WriteString(w, `{"status":"running"}`)
				return
			}
			_, _ = io.WriteString(w, `{"status":"completed","success":true,"result":"finished"}`)
		}))
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
		id := testPathID(t, "cmd-1")

		start := time.Now()
		details, err := refreshApprovalPoll(ac, id, EventDetails{Status: "awaiting_approval"}, &ClientTimeoutError{}, time.Second, pollSeams{})

		require.NoError(t, err)
		assert.Equal(t, "completed", details.Status)
		assert.Equal(t, "finished", details.Result)
		assert.Equal(t, 100*time.Millisecond, time.Since(start))
		assert.Equal(t, int32(2), reads.Load())
	})
}

func TestApprovalTimeoutKeepsConfirmedRejection(t *testing.T) {
	for _, status := range []string{"denied", "rejected"} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"status":%q,"denial_code":"superseded_by_pause","work_session_paused":true}`, status)
			}))
			t.Cleanup(ts.Close)
			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
			id := testPathID(t, "cmd-1")
			details, pollErr := refreshApprovalPoll(ac, id, EventDetails{Status: "awaiting_approval"}, &ClientTimeoutError{}, CommandPollTick, pollSeams{})
			err := streamPollError(id, details, pollErr, &streamApproval{held: &PendingApprovalError{CommandID: "cmd-1"}}, func(EventDetails) error {
				t.Fatal("a rejected command must skip output retrieval")
				return nil
			})
			var rejected *CommandRejectedError
			require.ErrorAs(t, err, &rejected)
			assert.Equal(t, "superseded_by_pause", utils.StructuredErrorCode(err))
			assert.Equal(t, "cmd-1", rejected.CommandID)
			assert.True(t, rejected.WorkSessionPaused)
			assert.Equal(t, utils.ExitCodeNotApproved, rejected.ExitCode())
		})
	}
}

func TestApprovalPollWithdrawsEarlierSuggestions(t *testing.T) {
	for _, tc := range []struct{ name, field string }{
		{"file", `,"file_execution_suggestion":{"path":"/opt/deploy.sh","interpreter":"/bin/bash"}`},
		{"script body", `,"script_body_suggestion":{"signal":"embedded_script"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var reads atomic.Int32
				ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch reads.Add(1) {
					case 1:
						_, _ = fmt.Fprintf(w, `{"status":"awaiting_approval"%s}`, tc.field)
					case 2:
						_, _ = w.Write([]byte(`{"status":"awaiting_approval"}`))
					default:
						w.WriteHeader(http.StatusServiceUnavailable)
					}
				}))
				t.Cleanup(ts.Close)
				ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
				seams, _ := fakePollClock()
				id := testPathID(t, "cmd-1")
				details, err := pollCommandExecution(ac, id, 3*time.Second, time.Second, true, seams)
				var timeout *ClientTimeoutError
				require.ErrorAs(t, err, &timeout)
				details, err = refreshApprovalPoll(ac, id, details, err, time.Second, seams)
				err = streamPollError(id, details, err, &streamApproval{held: &PendingApprovalError{CommandID: "cmd-1"}}, nil)
				var pending *PendingApprovalError
				require.ErrorAs(t, err, &pending)
				assert.True(t, pending.HasCommandDetails())
				assert.Nil(t, pending.FileSuggestion)
				assert.Nil(t, pending.ScriptBodySuggestion)
			})
		})
	}
}

func TestApprovalPollKeepsTheRunTimeoutWhenDeliveryRollsBackToQueued(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "1s")
	synctest.Test(t, func(t *testing.T) {
		var reads atomic.Int32
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if reads.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"status":"delivered"}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":"queued"}`))
		}))
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
		id := testPathID(t, "cmd-1")
		seams := pollSeams{readFirst: true}
		start := time.Now()

		details, err := pollCommandExecution(ac, id, ExecutionTimeout(), time.Second, true, seams)
		var timeout *ClientTimeoutError
		require.ErrorAs(t, err, &timeout)
		require.True(t, timeout.DuringRun(), "the delivered status starts the execution wait")
		require.Equal(t, "queued", details.Status)
		details, err = refreshApprovalPoll(ac, id, details, err, time.Second, seams)

		assert.Equal(t, "queued", details.Status)
		assert.Equal(t, int32(2), reads.Load(), "the run deadline's read is the last request")
		assert.Equal(t, time.Second, time.Since(start))
		require.ErrorIs(t, err, timeout)
	})
}

func TestApprovalPollDeadlineCancelsAnInFlightRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		cancelled := make(chan struct{})
		var reads atomic.Int32
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if reads.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"status":"awaiting_approval","work_session_paused":true}`))
				return
			}
			select {
			case <-r.Context().Done():
				close(cancelled)
			case <-release:
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		}))
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
		cmdID := testPathID(t, "cmd-1")
		type result struct {
			details EventDetails
			err     error
		}
		done := make(chan result, 1)
		go func() {
			d, err := pollCommandExecution(ac, cmdID, time.Second, 100*time.Millisecond, true, pollSeams{})
			done <- result{d, err}
		}()
		time.Sleep(2 * time.Second)
		var got result
		select {
		case got = <-done:
		default:
			t.Error("the stalled poll exceeded the approval deadline")
			unblock()
			got = <-done
		}
		synctest.Wait()
		var timeout *ClientTimeoutError
		require.ErrorAs(t, got.err, &timeout)
		assert.True(t, got.details.WorkSessionPaused)
		select {
		case <-cancelled:
		default:
			t.Error("the stalled poll request was not cancelled")
		}
	})
}

func TestStreamApprovedCommand_StreamsAfterApproval(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		stdoutBuf := &bytes.Buffer{}
		var mu sync.Mutex
		var subscriptions [][2]string
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID:    "cmd-uuid",
			serverID: "srv-uuid",
			wsChunks: []ChunkEvent{{Seq: 0, Content: "approved\n"}},
			onSubscribe: func(eventType, targetID string) {
				mu.Lock()
				defer mu.Unlock()
				subscriptions = append(subscriptions, [2]string{eventType, targetID})
			},
			// One for StreamApprovedCommand's server-id lookup, two for the poll loop.
			heldPolls:    3,
			runningPolls: 1,
			terminal:     EventDetails{Status: "completed", Success: new(true)},
		})

		err := StreamApprovedCommand(ac, &PendingApprovalError{CommandID: "cmd-uuid"}, stdoutBuf, 30*time.Second)
		require.NoError(t, err)
		assert.Equal(t, "approved\n", stdoutBuf.String())

		mu.Lock()
		defer mu.Unlock()
		// The server comes from the lookup, the only thing on this path that names it.
		assert.Equal(t, [][2]string{
			{EventTypeCommandOutput, "cmd-uuid"},
			{EventTypeCommandFin, "srv-uuid"},
		}, subscriptions)
	})
}

// The fin subscription needs the server the command ran on, which only a read of
// the command names. A failed read costs the run its fin event, not the run.
func TestStreamApprovedCommand_ServerLookupFailureSkipsFinSubscription(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		stdoutBuf := &bytes.Buffer{}
		var mu sync.Mutex
		var subscriptions [][2]string
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID:    "cmd-uuid",
			serverID: "srv-uuid",
			wsChunks: []ChunkEvent{{Seq: 0, Content: "approved\n"}},
			onSubscribe: func(eventType, targetID string) {
				mu.Lock()
				defer mu.Unlock()
				subscriptions = append(subscriptions, [2]string{eventType, targetID})
			},
			// The lookup is the first read of the command, so this is the one that fails.
			detailFails: 1,
			terminal:    EventDetails{Status: "completed", Success: new(true)},
		})

		err := StreamApprovedCommand(ac, &PendingApprovalError{CommandID: "cmd-uuid"}, stdoutBuf, 30*time.Second)
		require.NoError(t, err)
		assert.Equal(t, "approved\n", stdoutBuf.String())

		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, [][2]string{{EventTypeCommandOutput, "cmd-uuid"}}, subscriptions,
			"with no server to target, the fin subscription must be skipped rather than sent empty")
	})
}

func TestPollCommandExecution_ClientTimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Always fail GETs so SendGetRequest returns an error, and with a status
			// that is not 429 so the poll loop never extends its deadline.
			http.Error(w, "boom", http.StatusInternalServerError)
		}))
		defer ts.Close()

		seams, delays := fakePollClock()
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
		_, err := pollCommandExecution(ac, testPathID(t, "cmd-1"), 50*time.Millisecond, 10*time.Millisecond, false, seams)
		require.Error(t, err)

		var clientTimeout *ClientTimeoutError
		require.ErrorAs(t, err, &clientTimeout, "deadline expiry must surface a client timeout")
		assert.NotEmpty(t, delays(), "the loop must have waited on the fake clock before giving up")
	})
}

func TestPollCommandExecution_StopsAfterMaxConsecutiveFailures(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var reqCount atomic.Int32
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reqCount.Add(1)
			http.Error(w, "boom", http.StatusInternalServerError)
		}))
		defer ts.Close()
		seams, _ := fakePollClock()
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

		_, err := pollCommandExecution(ac, testPathID(t, "cmd-1"), time.Minute, 10*time.Millisecond, false, seams)

		require.Error(t, err)
		assert.Equal(t, int32(utils.MaxConsecutivePollFailures), reqCount.Load())
		assert.Equal(t, http.StatusInternalServerError, utils.HTTPStatusCode(err))
	})
}

// An MFA refusal comes back typed, so a caller that runs the step-up itself can
// poll again after it.
func TestPollCommandExecution_StopsOnNonTransientError(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		status int
		body   string
		code   string
	}{
		{name: "not found", status: http.StatusNotFound, body: `{"detail": "Not found."}`},
		{name: "mfa required", status: http.StatusForbidden, body: `{"code": "auth_mfa_required", "detail": "MFA required"}`, code: utils.AuthMFARequired},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var reqCount atomic.Int32
				ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					reqCount.Add(1)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				}))
				defer ts.Close()
				seams, _ := fakePollClock()
				ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

				_, err := pollCommandExecution(ac, testPathID(t, "cmd-1"), time.Minute, 10*time.Millisecond, false, seams)

				require.Error(t, err)
				assert.Equal(t, int32(1), reqCount.Load())
				assert.Equal(t, tc.status, utils.HTTPStatusCode(err))
				assert.Equal(t, tc.code, utils.StructuredErrorCode(err))
			})
		})
	}
}

// Throttles keep their own backoff counter, so a 5xx after a throttled stretch
// starts from the base tick, and they never count toward the failure cap.
func TestPollCommandExecution_ThrottlesDoNotCountAsFailures(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const tick = 10 * time.Millisecond
		reqCount := &atomic.Int32{}
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			n := reqCount.Add(1)
			switch {
			case n <= 3:
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"detail": "Request was throttled."}`))
			case n <= 3+utils.MaxConsecutivePollFailures-1:
				http.Error(w, "boom", http.StatusInternalServerError)
			default:
				_ = json.NewEncoder(w).Encode(EventDetails{ID: "cmd-1", Status: "completed"})
			}
		}))
		defer ts.Close()
		seams, delays := fakePollClock()
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

		resp, err := pollCommandExecution(ac, testPathID(t, "cmd-1"), time.Minute, tick, false, seams)

		require.NoError(t, err)
		assert.Equal(t, "completed", resp.Status)
		assert.Equal(t, []time.Duration{tick, tick, 2 * tick, 4 * tick, tick, 2 * tick, 4 * tick, 8 * tick}, delays())
	})
}

// A throttle is no successful read, so it leaves a failure streak standing: a
// reset here would let 500s and 429s alternate until the deadline.
func TestPollCommandExecution_ThrottleKeepsTheFailureStreak(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		reqCount := &atomic.Int32{}
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if reqCount.Add(1)%2 == 0 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"detail": "Request was throttled."}`))
				return
			}
			http.Error(w, "boom", http.StatusInternalServerError)
		}))
		defer ts.Close()
		seams, _ := fakePollClock()
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

		_, err := pollCommandExecution(ac, testPathID(t, "cmd-1"), time.Minute, 10*time.Millisecond, false, seams)

		require.Error(t, err)
		assert.Equal(t, http.StatusInternalServerError, utils.HTTPStatusCode(err))
		assert.Equal(t, int32(2*utils.MaxConsecutivePollFailures-1), reqCount.Load())
	})
}

// throttleServer replies 429 to the first throttled requests, then serves a
// terminal status. The returned counter holds the requests it has seen.
func throttleServer(t *testing.T, throttled int, retryAfter string) (*testutil.PipeServer, *atomic.Int32) {
	t.Helper()
	reqCount := &atomic.Int32{}
	ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if int(reqCount.Add(1)) <= throttled {
			if retryAfter != "" {
				w.Header().Set("Retry-After", retryAfter)
			}
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]string{"detail": "Request was throttled."})
			return
		}
		_ = json.NewEncoder(w).Encode(EventDetails{ID: "cmd-1", Status: "completed", Result: "done"})
	}))
	return ts, reqCount
}

func TestPollCommandExecution_FinReadOvertakesAPollRead(t *testing.T) {
	t.Parallel()
	delivered := EventDetails{Status: "delivered"}
	for _, tc := range []struct {
		name         string
		waitApproval bool
		first        string
		finSaw       EventDetails
		overtaken    string
		wantStatus   string
		wantReads    int32
	}{
		{name: "delivery rolled back", first: "queued", finSaw: delivered, overtaken: "error", wantStatus: "completed", wantReads: 3},
		{name: "stale approval hold", waitApproval: true, first: "awaiting_approval", finSaw: delivered, overtaken: "awaiting_approval", wantStatus: "completed", wantReads: 3},
		{name: "terminal result", first: "queued", finSaw: delivered, overtaken: "failed", wantStatus: "failed", wantReads: 2},
		{name: "rejection beside an ended session", waitApproval: true, first: "awaiting_approval", finSaw: EventDetails{Status: "awaiting_approval", WorkSession: &CommandWorkSession{ID: "ses-1", Status: "expired"}}, overtaken: "rejected", wantStatus: "rejected", wantReads: 2},
		{name: "hold in an ended session", waitApproval: true, first: "awaiting_approval", finSaw: EventDetails{Status: "awaiting_approval", WorkSession: &CommandWorkSession{ID: "ses-1", Status: "expired"}}, overtaken: "awaiting_approval", wantStatus: "awaiting_approval", wantReads: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				finReads := make(chan finRead, 1)
				var reads atomic.Int32
				ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					status := "completed"
					switch reads.Add(1) {
					case 1:
						status = tc.first
					case 2:
						finReads <- finRead{details: tc.finSaw, at: time.Now()}
						status = tc.overtaken
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(EventDetails{ID: "cmd-1", Status: status})
				}))
				ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
				seams := submissionSeams(newSubmissionHistory(nil), time.Now().Add(time.Minute))
				seams.finRead = finReads

				details, err := pollCommandExecution(ac, testPathID(t, "cmd-1"), time.Minute, CommandPollTick, tc.waitApproval, seams)

				require.NoError(t, err)
				assert.Equal(t, tc.wantStatus, details.Status)
				assert.Equal(t, tc.wantReads, reads.Load())
			})
		})
	}
}

func TestPollCommandExecution_RunLimitCountsFromTheFinRead(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const runLimit, slowRead = 5 * time.Second, 3 * time.Second
		finReads := make(chan finRead, 1)
		var delivered time.Time
		var once sync.Once
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			once.Do(func() {
				delivered = time.Now()
				finReads <- finRead{details: EventDetails{Status: "delivered"}, at: time.Now()}
				time.Sleep(slowRead)
			})
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(EventDetails{ID: "cmd-1", Status: "running"})
		}))
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
		seams := submissionSeams(newSubmissionHistory(nil), time.Now().Add(time.Minute))
		seams.finRead = finReads

		_, err := pollCommandExecution(ac, testPathID(t, "cmd-1"), runLimit, CommandPollTick, false, seams)

		var timeout *ClientTimeoutError
		require.ErrorAs(t, err, &timeout)
		assert.True(t, timeout.DuringRun(), "the fin's read saw the command delivered")
		assert.Equal(t, runLimit, time.Since(delivered))
	})
}

func TestRefreshApprovalPoll_FinReadArrivesDuringTheRefresh(t *testing.T) {
	t.Parallel()
	const runLimit, slowRead = 5 * time.Second, 800 * time.Millisecond
	delivered := EventDetails{Status: "delivered"}
	expired := EventDetails{Status: "awaiting_approval", WorkSession: &CommandWorkSession{ID: "ses-1", Status: "expired"}}
	active := &CommandWorkSession{ID: "ses-1", Status: "active"}
	for _, tc := range []struct {
		name        string
		finSaw      EventDetails
		refreshCode int
		refreshed   string
		session     *CommandWorkSession
		later       string
		wantStatus  string
		wantSession string
		wantTimeout bool
		wantElapsed time.Duration
	}{
		{name: "ended session", finSaw: expired, refreshCode: 200, refreshed: "awaiting_approval", wantStatus: "awaiting_approval", wantSession: "expired", wantElapsed: slowRead},
		{name: "ended session and a stale active one", finSaw: expired, refreshCode: 200, refreshed: "awaiting_approval", session: active, wantStatus: "awaiting_approval", wantSession: "expired", wantElapsed: slowRead},
		{name: "ended session and a stale verification", finSaw: expired, refreshCode: 200, refreshed: "verifying", wantStatus: "awaiting_approval", wantSession: "expired", wantElapsed: slowRead},
		{name: "ended session and a rejection", finSaw: expired, refreshCode: 200, refreshed: "rejected", session: active, wantStatus: "rejected", wantSession: "active", wantTimeout: true, wantElapsed: slowRead},
		{name: "ended session and a failed refresh", finSaw: expired, refreshCode: 503, wantStatus: "awaiting_approval", wantSession: "expired", wantElapsed: slowRead},
		{name: "delivery and a running refresh", finSaw: delivered, refreshCode: 200, refreshed: "running", later: "running", wantStatus: "running", wantTimeout: true, wantElapsed: runLimit},
		{name: "delivery and a stale hold", finSaw: delivered, refreshCode: 200, refreshed: "awaiting_approval", later: "running", wantStatus: "running", wantTimeout: true, wantElapsed: runLimit},
		{name: "delivery and a refresh with no status", finSaw: delivered, refreshCode: 200, later: "running", wantStatus: "running", wantTimeout: true, wantElapsed: runLimit},
		{name: "delivery and a failed refresh", finSaw: delivered, refreshCode: 503, later: "running", wantStatus: "running", wantTimeout: true, wantElapsed: runLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				finReads := make(chan finRead, 1)
				var finAt time.Time
				var once sync.Once
				ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					code, status := http.StatusOK, tc.later
					var session *CommandWorkSession
					once.Do(func() {
						finAt = time.Now()
						finReads <- finRead{details: tc.finSaw, at: finAt}
						time.Sleep(slowRead)
						code, status, session = tc.refreshCode, tc.refreshed, tc.session
					})
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(code)
					_ = json.NewEncoder(w).Encode(EventDetails{ID: "cmd-1", Status: status, WorkSession: session})
				}))
				ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
				seams := submissionSeams(newSubmissionHistory(nil), time.Time{})
				seams.finRead, seams.runTimeout = finReads, runLimit

				details, err := refreshApprovalPoll(ac, testPathID(t, "cmd-1"), EventDetails{Status: "awaiting_approval"}, &ClientTimeoutError{}, CommandPollTick, seams)

				if tc.wantTimeout {
					var timeout *ClientTimeoutError
					require.ErrorAs(t, err, &timeout)
					assert.Equal(t, tc.wantStatus == "running", timeout.DuringRun())
				} else {
					require.NoError(t, err)
				}
				assert.Equal(t, tc.wantStatus, details.Status)
				assert.Equal(t, tc.wantSession, details.WorkSessionStatus())
				assert.Equal(t, tc.wantElapsed, time.Since(finAt))
			})
		})
	}
}

func TestRefreshApprovalPoll_AReadWithNoStatusFails(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer ts.Close()
	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	_, err := refreshApprovalPoll(ac, testPathID(t, "cmd-1"), EventDetails{Status: "awaiting_approval"}, &ClientTimeoutError{}, CommandPollTick, submissionSeams(newSubmissionHistory(nil), time.Time{}))

	assert.ErrorIs(t, err, ErrNoCommandStatus)
}

// fakePollClock records waits on the synctest clock; call it only inside a bubble.
func fakePollClock() (pollSeams, func() []time.Duration) {
	var delays []time.Duration
	seams := pollSeams{
		after: func(d time.Duration) <-chan time.Time {
			delays = append(delays, d)
			return time.After(d)
		},
	}
	return seams, func() []time.Duration { return delays }
}

func TestPollCommandExecution_RunningRenewsDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var reads atomic.Int32
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			status := "running"
			if reads.Add(1) > 59 {
				status = "completed"
			}
			_ = json.NewEncoder(w).Encode(EventDetails{Status: status})
		}))
		defer ts.Close()

		seams, _ := fakePollClock()
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
		resp, err := pollCommandExecution(ac, testPathID(t, "cmd-1"), 100*time.Second, time.Second, false, seams)
		require.NoError(t, err)
		assert.Equal(t, "completed", resp.Status)
	})
}

func TestPollCommandExecution_RunningDoesNotRefillThrottleBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var reads atomic.Int32
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch reads.Add(1) {
			case 1, 3:
				_ = json.NewEncoder(w).Encode(EventDetails{Status: "running"})
			case 2, 4:
				w.Header().Set("Retry-After", "60")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"detail":"Request was throttled."}`)
			default:
				_ = json.NewEncoder(w).Encode(EventDetails{Status: "completed"})
			}
		}))
		defer ts.Close()

		seams, delays := fakePollClock()
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
		details, err := pollCommandExecution(ac, testPathID(t, "cmd-1"), 50*time.Second, time.Second, false, seams)
		require.NoError(t, err)
		// The first 429 spent the allowance. The second gets only the 40s left before the final read.
		assert.Equal(t, []time.Duration{time.Second, time.Second, 60 * time.Second, 10 * time.Second, 40 * time.Second}, delays())
		assert.Equal(t, int32(5), reads.Load())
		assert.Equal(t, "completed", details.Status)
	})
}

func TestPollCommandExecution_ThrottleBacksOff(t *testing.T) {
	t.Parallel()
	tick := 10 * time.Millisecond
	tests := []struct {
		name       string
		retryAfter string
		want       []time.Duration
	}{
		{
			name: "no Retry-After: exponential backoff",
			want: []time.Duration{tick, tick, 2 * tick, 4 * tick, 8 * tick},
		},
		{
			name:       "Retry-After honored, capped",
			retryAfter: "1",
			want:       []time.Duration{tick, 60 * tick, 60 * tick, 60 * tick, 60 * tick},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ts, _ := throttleServer(t, 4, tt.retryAfter)
				defer ts.Close()

				seams, delays := fakePollClock()

				ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
				resp, err := pollCommandExecution(ac, testPathID(t, "cmd-1"), time.Minute, tick, false, seams)
				require.NoError(t, err)
				assert.Equal(t, "completed", resp.Status)
				assert.Equal(t, tt.want, delays())
			})
		})
	}
}

// A 429 must not starve the deadline: the command may already have finished,
// with only its result GET throttled.
func TestPollCommandExecution_ThrottleDoesNotStarveDeadline(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ts, reqCount := throttleServer(t, 1, "1")
		defer ts.Close()

		// The Retry-After wait (1s, capped to 60 ticks = 300ms) outlasts the 100ms
		// deadline: reachable only if throttled time is not charged to it.
		seams, delays := fakePollClock()

		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
		resp, err := pollCommandExecution(ac, testPathID(t, "cmd-1"), 100*time.Millisecond, 5*time.Millisecond, false, seams)
		require.NoError(t, err)
		assert.Equal(t, "completed", resp.Status)
		assert.Equal(t, int32(2), reqCount.Load(),
			"the result must come from the retry after the throttled wait, not from retrying through it")
		assert.Equal(t, []time.Duration{5 * time.Millisecond, 300 * time.Millisecond}, delays())
	})
}

// Extending the deadline by exactly the wait keeps it ahead of the clock forever,
// so the extension is capped: a token stuck over quota has to give up.
func TestPollCommandExecution_ThrottleExtensionIsBoundedByDuration(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ts, reqCount := throttleServer(t, math.MaxInt, "1")
		defer ts.Close()

		seams, delays := fakePollClock()

		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
		_, err := pollCommandExecution(ac, testPathID(t, "cmd-1"), 100*time.Millisecond, 5*time.Millisecond, false, seams)

		var clientTimeout *ClientTimeoutError
		require.ErrorAs(t, err, &clientTimeout, "a permanently throttled poll must surface a client timeout")
		// The 300ms grant spends the whole budget. The next wait is capped at 95ms,
		// so the deadline is timeout + one grant, not two full backoffs.
		assert.Equal(t, int32(2), reqCount.Load())
		assert.Equal(t, []time.Duration{5 * time.Millisecond, 300 * time.Millisecond, 95 * time.Millisecond}, delays())
	})
}

// A duration budget alone is spent at the server's pace, so short mandated waits
// would trade the whole extension for a request storm.
func TestPollCommandExecution_ThrottleExtensionIsBoundedByCount(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ts, _ := throttleServer(t, math.MaxInt, "1")
		defer ts.Close()

		// Retry-After 1s capped to 60 ticks = a 6ms wait, and a timeout worth 120 of them:
		// the duration budget would grant twice what the count bound does.
		const tick = 100 * time.Microsecond
		const timeout = 720 * time.Millisecond

		seams, delays := fakePollClock()

		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
		_, err := pollCommandExecution(ac, testPathID(t, "cmd-1"), timeout, tick, false, seams)

		var clientTimeout *ClientTimeoutError
		require.ErrorAs(t, err, &clientTimeout, "a permanently throttled poll must surface a client timeout")
		var elapsed time.Duration
		for _, d := range delays() {
			elapsed += d
		}
		// The loop never waits past its deadline, so the waits sum to it exactly.
		assert.Equal(t, timeout+utils.PollMaxThrottleExtensions*(utils.PollMaxBackoffTick*tick), elapsed,
			"the deadline must grow by the capped number of grants, not by the whole duration budget")
	})
}

// Reported progress refreshes the deadline, and the throttle allowance goes back
// with it: a throttle late in a long command must not be refused an extension
// because an unrelated one early on spent the budget.
func TestPollCommandExecution_ProgressRestoresThrottleAllowance(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		reqCount := &atomic.Int32{}
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch reqCount.Add(1) {
			case 1, 3:
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				_ = json.NewEncoder(w).Encode(map[string]string{"detail": "Request was throttled."})
			case 2:
				_ = json.NewEncoder(w).Encode(EventDetails{ID: "cmd-1", Status: "running"})
			default:
				_ = json.NewEncoder(w).Encode(EventDetails{ID: "cmd-1", Status: "completed"})
			}
		}))
		defer ts.Close()

		seams, delays := fakePollClock()

		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
		resp, err := pollCommandExecution(ac, testPathID(t, "cmd-1"), 100*time.Millisecond, 5*time.Millisecond, false, seams)
		require.NoError(t, err)
		assert.Equal(t, "completed", resp.Status)
		assert.Equal(t, int32(4), reqCount.Load())
		assert.Equal(t, []time.Duration{
			5 * time.Millisecond, 300 * time.Millisecond, 50 * time.Millisecond, 300 * time.Millisecond,
		}, delays())
	})
}

// The count belongs to the deadline it protects: held across a refresh, one early
// stretch would leave a long command no grants for the next.
func TestPollCommandExecution_ProgressRestoresThrottleExtensions(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const tick = 100 * time.Microsecond
		// One timeout is worth exactly one round of capped grants, so a second round is
		// only reachable through the reset.
		const timeout = utils.PollMaxThrottleExtensions * (utils.PollMaxBackoffTick * tick)

		reqCount := &atomic.Int32{}
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if reqCount.Add(1) == utils.PollMaxThrottleExtensions+1 {
				_ = json.NewEncoder(w).Encode(EventDetails{ID: "cmd-1", Status: "running"})
				return
			}
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]string{"detail": "Request was throttled."})
		}))
		defer ts.Close()

		seams, delays := fakePollClock()

		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
		_, err := pollCommandExecution(ac, testPathID(t, "cmd-1"), timeout, tick, false, seams)

		var clientTimeout *ClientTimeoutError
		require.ErrorAs(t, err, &clientTimeout, "a permanently throttled poll must surface a client timeout")
		var elapsed time.Duration
		for _, d := range delays() {
			elapsed += d
		}
		// One round of grants, then the refreshed deadline and the round it made room for:
		// three timeouts on top of the first tick. Without the reset, two.
		assert.Equal(t, tick+3*timeout, elapsed,
			"the second throttled stretch must get its own grants back with the refreshed deadline")
	})
}

// The loop paces by how long the poll has been running, not by the gap since the
// last poll—measured the latter way a command never leaves the fast window.
func TestPollCommandExecution_PacingWidensWithPollAge(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tick := 10 * time.Millisecond
		// The 21st request answers terminal, so the reply that earns the slow tick is
		// still polled for.
		const running = 20

		reqCount := &atomic.Int32{}
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			status := "completed"
			if int(reqCount.Add(1)) <= running {
				status = "running"
			}
			_ = json.NewEncoder(w).Encode(EventDetails{ID: "cmd-1", Status: status})
		}))
		defer ts.Close()

		seams, delays := fakePollClock()

		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
		resp, err := pollCommandExecution(ac, testPathID(t, "cmd-1"), time.Hour, tick, false, seams)
		require.NoError(t, err)
		assert.Equal(t, "completed", resp.Status)
		assert.Equal(t, slices.Concat(
			slices.Repeat([]time.Duration{tick}, 10),
			slices.Repeat([]time.Duration{5 * tick}, 10),
			[]time.Duration{10 * tick},
		), delays())
	})
}

func TestPollCommandExecution_TerminalStatusReturnsBeforeTimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(EventDetails{ID: "cmd-1", Status: "completed"})
		}))
		defer ts.Close()

		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
		// Keep request deadlines off wall time as well as poll pacing.
		seams, _ := fakePollClock()
		resp, err := pollCommandExecution(ac, testPathID(t, "cmd-1"), 50*time.Millisecond, 5*time.Millisecond, false, seams)
		require.NoError(t, err)
		assert.Equal(t, "completed", resp.Status)
	})
}

// A cancelled poll is the stream's only way to stop one it no longer reads. A cancel
// before the first wait must send no request: the command may be over, and the request
// would spend throttle budget nobody reads.
func TestPollCommandExecution_CancelledBeforeTheFirstWaitNeverRequests(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		// Terminal, so a poll that ignores the cancel still ends here: a running status
		// refreshes the deadline on every answer and would run out the package timeout.
		_, _ = w.Write([]byte(`{"id":"cmd-1","status":"completed"}`))
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	cancel := make(chan struct{})
	close(cancel)

	// A deadline the loop would reach quickly, so a poll that ignores the cancel
	// fails here instead of running until the package timeout.
	_, err := pollCommandExecution(ac, testPathID(t, "cmd-1"), 50*time.Millisecond, time.Millisecond, false, pollSeams{cancel: cancel})

	require.ErrorIs(t, err, errPollCancelled)
	assert.Zero(t, calls.Load(), "a poll cancelled before its first wait must not request at all")
}

// The other half: a cancel that lands while the loop is parked in its backoff wait.
// The seam's timer never fires, so only the cancel branch can end this poll—no
// sleep, and nothing for a loaded machine to stretch.
func TestPollCommandExecution_CancelEndsAWaitAlreadyRunning(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		// Terminal, so a poll that ignores the cancel still ends here: a running status
		// refreshes the deadline on every answer and would run out the package timeout.
		_, _ = w.Write([]byte(`{"id":"cmd-1","status":"completed"}`))
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	cancel := make(chan struct{})
	var once sync.Once
	seams := pollSeams{
		cancel: cancel,
		after: func(time.Duration) <-chan time.Time {
			once.Do(func() { close(cancel) })
			// Cancel is closed before this timer is returned, so the wait can only end on cancel.
			// Two seconds is beyond any scheduling delay yet short enough that a poll ignoring
			// the cancel fails here rather than hanging.
			return time.After(2 * time.Second)
		},
	}

	_, err := pollCommandExecution(ac, testPathID(t, "cmd-1"), 3*time.Second, time.Millisecond, false, seams)

	require.ErrorIs(t, err, errPollCancelled)
	assert.Zero(t, calls.Load(), "the wait was cancelled, so no request follows it")
}

func TestSubmitCommand_ReturnsJobID(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/api/servers/servers/"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(api.ListResponse[map[string]any]{
				Count:   1,
				Results: []map[string]any{{"id": "srv-1", "name": "server-x"}},
			})
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/api/events/commands/"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": "job-abc-123"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	resp, err := SubmitCommand(ac, "server-x", "apt upgrade", "", "", nil, "", "")
	require.NoError(t, err)
	assert.Equal(t, "job-abc-123", resp.ID)
}

func TestSubmitCommandWhoseResponseIsLostIsNotResentAndNamesTheListingToCheck(t *testing.T) {
	t.Parallel()
	var posts atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/api/servers/servers/"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(api.ListResponse[map[string]any]{
				Count:   1,
				Results: []map[string]any{{"id": "550e8400-e29b-41d4-a716-446655440000", "name": "my-server"}},
			})
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/api/events/commands/"):
			posts.Add(1)
			testutil.DropAfterReading(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	_, err := SubmitCommand(ac, "my-server", "apt upgrade", "", "", nil, "", "")

	require.Error(t, err)
	assert.True(t, utils.IsOutcomeUnknown(err), "error: %v", err)
	assert.Equal(t, int32(1), posts.Load())
	assert.Equal(t, []utils.NextAction{{Command: "alpacon exec ls --server my-server", Description: "Check whether the command was submitted before running it again"}}, utils.RefusalNextActions(err))
}

func TestPostCommandWhoseServerNameNoShellCanQuoteNamesTheUnfilteredListing(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(testutil.DropAfterReading))
	defer ts.Close()
	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	_, err := postCommand(ac, `my"server`, &CommandRequest{})

	require.Error(t, err)
	assert.True(t, utils.IsOutcomeUnknown(err), "error: %v", err)
	assert.Equal(t, []utils.NextAction{{Command: "alpacon exec ls", Description: "Check whether the command was submitted before running it again"}}, utils.RefusalNextActions(err))
}

func TestPostCommandWhoseCreatedBodyIsCutShortCarriesOutcomeUnknownAndTheCheck(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 201 Created\r\nContent-Type: application/json\r\nConnection: close\r\n\r\n[{\"id\":")
		_ = conn.Close()
	}))
	defer ts.Close()
	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	_, err := postCommand(ac, "my-server", &CommandRequest{})

	require.Error(t, err)
	assert.True(t, utils.IsOutcomeUnknown(err), "error: %v", err)
	assert.Equal(t, []utils.NextAction{{Command: "alpacon exec ls --server my-server", Description: "Check whether the command was submitted before running it again"}}, utils.RefusalNextActions(err))
}

func TestEventDetails_DecodesHeld(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, body string
		wantHeld   bool
		wantExpiry bool
	}{
		{name: "a held object", body: `{"held":{"approval_request":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","expires_at":"2026-11-06T17:20:00+09:00","status_path":"/api/events/commands/550e8400-e29b-41d4-a716-446655440000/"}}`, wantHeld: true, wantExpiry: true},
		{name: "a null expiry", body: `{"held":{"approval_request":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","expires_at":null,"status_path":"/api/events/commands/550e8400-e29b-41d4-a716-446655440000/"}}`, wantHeld: true},
		{name: "held null", body: `{"held":null}`},
		{name: "an older server sends no key", body: `{}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var details EventDetails

			require.NoError(t, json.Unmarshal([]byte(tt.body), &details))

			if !tt.wantHeld {
				assert.Nil(t, details.Held)
				return
			}
			require.NotNil(t, details.Held)
			assert.Equal(t, "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47", details.Held.ApprovalRequest)
			assert.Equal(t, "/api/events/commands/550e8400-e29b-41d4-a716-446655440000/", details.Held.StatusPath)
			assert.Equal(t, tt.wantExpiry, details.Held.ExpiresAt != nil)
		})
	}
}

func TestEventDetails_DecodesScriptBodySuggestion(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		body string
		want *ScriptBodySuggestion
	}{
		{"present", `{"script_body_suggestion":{"signal":"embedded_script"}}`, &ScriptBodySuggestion{Signal: "embedded_script"}},
		{"null", `{"script_body_suggestion":null}`, nil},
		{"absent on an older server", `{}`, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var details EventDetails
			require.NoError(t, json.Unmarshal([]byte(tt.body), &details))
			assert.Equal(t, tt.want, details.ScriptBodySuggestion)
		})
	}
}

func TestGetCommandByID_ReturnsEventDetails(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/api/events/commands/") {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(EventDetails{
				ID:     "job-abc-123",
				Status: "completed",
				Result: "Packages updated.",
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	details, err := GetCommandByID(ac, "job-abc-123")
	require.NoError(t, err)
	assert.Equal(t, "job-abc-123", details.ID)
	assert.Equal(t, "completed", details.Status)
	assert.Equal(t, "Packages updated.", details.Result)
}

func TestGetCommandByID_PropagatesError(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "server error", http.StatusInternalServerError)
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	_, err := GetCommandByID(ac, "job-abc-123")
	require.Error(t, err)
}

func TestExecTimeout_Default(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "")
	assert.Equal(t, 30*time.Minute, ExecutionTimeout())
}

func TestExecTimeout_EnvVar(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "1h")
	assert.Equal(t, time.Hour, ExecutionTimeout())
}

func TestExecTimeoutWithSurroundingSpaces(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		want        time.Duration
	}{
		{"duration", " 45m ", 45 * time.Minute},
		{"blank", "  ", 30 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ALPACON_EXEC_TIMEOUT", tc.value)
			_, stderr := testutil.CaptureOutput(t, func() {
				assert.Equal(t, tc.want, ExecutionTimeout())
			})
			assert.Empty(t, stderr)
		})
	}
}

func TestExecTimeout_InvalidEnvFallsBackToDefault(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "not-a-duration")
	assert.Equal(t, 30*time.Minute, ExecutionTimeout())
}

func TestSubmitCommand_401WithDetailSurfacesServerReason(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/api/servers/servers/"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(api.ListResponse[map[string]any]{
				Count:   1,
				Results: []map[string]any{{"id": "srv-1", "name": "server-x"}},
			})
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/api/events/commands/"):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"detail": "user 'root' on server-x: denied by policy (no matching sudo/role rule)"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	_, err := SubmitCommand(ac, "server-x", "id", "root", "", nil, "ses-abc", "")
	require.Error(t, err)

	assert.Contains(t, err.Error(), "denied by policy")
	assert.NotContains(t, err.Error(), "authentication failed")
	assert.Contains(t, err.Error(), "alpacon login")
}

func TestRunCommandStreaming_NormalFlow(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		stdoutBuf := &bytes.Buffer{}
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID:        "cmd-uuid",
			serverID:     "srv-uuid",
			wsChunks:     []ChunkEvent{{Seq: 0, Content: "hello\n"}, {Seq: 1, Content: "world\n"}},
			runningPolls: 2,
			terminal:     EventDetails{Status: "completed", Success: new(true)},
		})

		err := runCommandStreamingWithWriter(ac, "srv", "echo hi", "", "", nil, "", "", stdoutBuf)
		require.NoError(t, err)
		assert.Equal(t, "hello\nworld\n", stdoutBuf.String())
	})
}

type submissionRecorder struct {
	bytes.Buffer
	ids           []string
	outputAtStart []int
}

func (r *submissionRecorder) CommandSubmitted(commandID string) {
	r.ids = append(r.ids, commandID)
	r.outputAtStart = append(r.outputAtStart, r.Len())
}

func TestCommandStreamNamesTheSubmittedCommandBeforeItsOutput(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name          string
		sessionStatus int
		file          bool
	}{
		{name: "streaming"},
		{name: "polling fallback", sessionStatus: http.StatusInternalServerError},
		{name: "file lane", file: true},
		{name: "file lane polling fallback", sessionStatus: http.StatusInternalServerError, file: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ac := newStreamingServers(t, streamingServerConfig{
					cmdID:         "550e8400-e29b-41d4-a716-446655440000",
					serverID:      "srv-uuid",
					wsChunks:      []ChunkEvent{{Seq: 0, Content: "hello\n"}},
					runningPolls:  1,
					terminal:      EventDetails{Status: "completed", Success: new(true), Result: "hello\n"},
					sessionStatus: tc.sessionStatus,
				})
				out := &submissionRecorder{}

				var err error
				if tc.file {
					err = RunFileCommandStreaming(ac, "srv", FileExecution{Path: "/opt/run.sh", Content: "echo hello\n"}, "", "", "", "", out)
				} else {
					err = runCommandStreamingWithWriter(ac, "srv", "echo hello", "", "", nil, "", "", out)
				}

				require.NoError(t, err)
				assert.Equal(t, []string{"550e8400-e29b-41d4-a716-446655440000"}, out.ids)
				assert.Equal(t, []int{0}, out.outputAtStart)
				assert.Equal(t, "hello\n", out.String())
			})
		})
	}
}

func TestCommandStreamNamesNoCommandForARefusedSubmission(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name          string
		sessionStatus int
	}{
		{name: "streaming"},
		{name: "polling fallback", sessionStatus: http.StatusInternalServerError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ac := newStreamingServers(t, streamingServerConfig{
					cmdID:          "550e8400-e29b-41d4-a716-446655440000",
					serverID:       "srv-uuid",
					runningPolls:   1,
					terminal:       EventDetails{Status: "completed", Success: new(true)},
					submitRefusals: 1,
					sessionStatus:  tc.sessionStatus,
				})
				stream := NewCommandStream(ac)
				defer stream.Close()
				out := &submissionRecorder{}

				refused := stream.RunCommand("srv", "uptime", "", "", nil, "", "", out)
				idsAfterRefusal := slices.Clone(out.ids)
				accepted := stream.RunCommand("srv", "uptime", "", "", nil, "", "", out)

				require.Error(t, refused)
				assert.Empty(t, idsAfterRefusal)
				require.NoError(t, accepted)
				assert.Equal(t, []string{"550e8400-e29b-41d4-a716-446655440000"}, out.ids)
			})
		})
	}
}

// startStream connects a listener the way the streaming entry points do and runs
// streamSubscribed on it, so a test can drive the stream past the submission.
func startStream(t *testing.T, ac *client.AlpaconClient, cmdID, serverID string, out io.Writer, waitApproval bool) <-chan error {
	t.Helper()
	listener := NewCommandOutputListener(ac)
	listener.Start()
	t.Cleanup(listener.Stop)
	require.True(t, listener.WaitConnected(commandOutputConnectTimeout), "listener should connect")

	pathID := testPathID(t, cmdID)
	done := make(chan error, 1)
	go func() {
		var approval *streamApproval
		if waitApproval {
			approval = &streamApproval{held: &PendingApprovalError{CommandID: cmdID}}
		}
		done <- streamSubscribed(ac, listener, pathID, serverID, out, 30*time.Second, approval)
	}()
	return done
}

// awaitStream fails the test rather than letting a run that never ends hang until
// the package timeout.
func awaitStream(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Minute): // past a throttled wait's longest backoff
		t.Fatal("the run never ended")
		return nil
	}
}

// Chunks carry no end marker, so the poll is otherwise the only thing that notices
// a finished command—a tick away at best, ten once it is a minute old. The run here
// ends at the instant it starts, a tick before the poll could, so only the fin event ends it.
func TestStreamSubscribed_FinEndsRunWithoutThePoll(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		stdoutBuf := &bytes.Buffer{}
		var mu sync.Mutex
		var subscriptions [][2]string
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID:    "cmd-uuid",
			serverID: "srv-uuid",
			wsFinFor: "cmd-uuid",
			onSubscribe: func(eventType, targetID string) {
				mu.Lock()
				defer mu.Unlock()
				subscriptions = append(subscriptions, [2]string{eventType, targetID})
			},
			runningPolls: 1, // the read right after subscribing finds it still running
			// A command that prints nothing, so the run can only end on a terminal signal,
			// never on output.
			terminal: EventDetails{Status: "completed", Success: new(true), Result: "done\n"},
		})

		start := time.Now()
		err := awaitStream(t, startStream(t, ac, "cmd-uuid", "srv-uuid", stdoutBuf, false))
		require.NoError(t, err)
		assert.Equal(t, "done\n", stdoutBuf.String())
		assert.Zero(t, time.Since(start), "the fin ended the run before the poll's first tick")

		mu.Lock()
		defer mu.Unlock()
		assert.Contains(t, subscriptions, [2]string{EventTypeCommandFin, "srv-uuid"},
			"fin is published against the server, so that is what the subscription targets")
	})
}

// A run that ended on the fin must take its poll with it. Left alive, the poll goes
// on requesting a command that is already over—spending the throttle budget this
// pacing exists to protect, and outliving the process's other streams.
func TestStreamSubscribed_FinCancelsThePoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		details := &atomic.Int32{}
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID:        "cmd-uuid",
			serverID:     "srv-uuid",
			wsFinFor:     "cmd-uuid",
			onDetail:     func() { details.Add(1) },
			runningPolls: 1, // the read right after subscribing; the fin ends the run
			terminal:     EventDetails{Status: "completed", Success: new(true), Result: "done\n"},
		})

		err := awaitStream(t, startStream(t, ac, "cmd-uuid", "srv-uuid", &bytes.Buffer{}, false))
		require.NoError(t, err)

		// Cancel can land while a request is already out, and pollSeams says the poll
		// outlives its stream by exactly that one. What must not happen is another
		// tick's worth: a poll still running would spend one request per tick over
		// the window below.
		atEnd := details.Load()
		time.Sleep(10 * streamPollTick)
		assert.LessOrEqual(t, details.Load()-atEnd, int32(1),
			"the poll must stop with the run, not keep requesting")
	})
}

// detailReads records when each command read arrived, measured from when it was built.
type detailReads struct {
	start time.Time
	mu    sync.Mutex
	at    []time.Duration
}

func newDetailReads() *detailReads { return &detailReads{start: time.Now()} }

func (r *detailReads) record() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.at = append(r.at, time.Since(r.start))
}

func (r *detailReads) snapshot() []time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]time.Duration(nil), r.at...)
}

// gapsAfter returns the spacing between consecutive reads made after from.
func gapsAfter(at []time.Duration, from time.Duration) []time.Duration {
	var out []time.Duration
	for i := 1; i < len(at); i++ {
		if at[i-1] >= from {
			out = append(out, at[i]-at[i-1])
		}
	}
	return out
}

// A service token's hourly quota is spent per request, so a poll that reads every
// second beside a connected stream costs a short command as much as polling alone.
// While the stream can deliver the fin, no read may go out between the one right
// after subscribing and the fin.
func TestStreamSubscribed_ConnectedStreamReadsNothingBeforeTheFin(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		reads := newDetailReads()
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID:      "cmd-uuid",
			serverID:   "srv-uuid",
			wsFinFor:   "cmd-uuid",
			runningFor: 9 * time.Second,
			onDetail:   reads.record,
			terminal:   EventDetails{Status: "completed", Success: new(true), Result: "done\n"},
		})

		err := awaitStream(t, startStream(t, ac, "cmd-uuid", "srv-uuid", &bytes.Buffer{}, false))
		require.NoError(t, err)
		assert.Equal(t, 9*time.Second, time.Since(reads.start), "the fin ended the run")

		var beforeFin []time.Duration
		for _, at := range reads.snapshot() {
			if at > 0 && at < 9*time.Second {
				beforeFin = append(beforeFin, at)
			}
		}
		assert.Empty(t, beforeFin, "no status read may go out between subscribing and the fin")
	})
}

// Once the connection drops, a fin sent before the reconnect is gone for good, so
// the poll is the only terminal signal left and goes back to the one-second pace.
func TestStreamSubscribed_DroppedStreamPollsEverySecond(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		reads := newDetailReads()
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID:      "cmd-uuid",
			serverID:   "srv-uuid",
			runningFor: 6 * time.Second,
			dropAfter:  2 * time.Second,
			onDetail:   reads.record,
			terminal:   EventDetails{Status: "completed", Success: new(true), Result: "done\n"},
		})

		err := awaitStream(t, startStream(t, ac, "cmd-uuid", "srv-uuid", &bytes.Buffer{}, false))
		require.NoError(t, err)
		assert.Equal(t, 6*time.Second, time.Since(reads.start),
			"a read at the drop, then one per second until the command is done")

		after := gapsAfter(reads.snapshot(), 2*time.Second)
		require.NotEmpty(t, after)
		for _, gap := range after {
			assert.Equal(t, streamPollTick, gap)
		}
	})
}

// A drop past the fast window must not push the next read out: the poll reads at
// the drop rather than starting a fresh, already widened gap from there.
func TestStreamSubscribed_LateDropReadsAtOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		reads := newDetailReads()
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID:      "cmd-uuid",
			serverID:   "srv-uuid",
			runningFor: 25 * time.Second,
			dropAfter:  15 * time.Second,
			onDetail:   reads.record,
			terminal:   EventDetails{Status: "completed", Success: new(true), Result: "done\n"},
		})

		err := awaitStream(t, startStream(t, ac, "cmd-uuid", "srv-uuid", &bytes.Buffer{}, false))
		require.NoError(t, err)

		at := reads.snapshot()
		i := slices.IndexFunc(at, func(d time.Duration) bool { return d > finDeliverablePollTick })
		require.GreaterOrEqual(t, i, 0)
		assert.Equal(t, 15*time.Second, at[i], "the first read after the drop goes out at the drop")
	})
}

// A fin subscription that never went in leaves the poll as the only terminal
// signal from the start, so it keeps the one-second pace.
func TestStreamSubscribed_NoFinSubscriptionPollsEverySecond(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		reads := newDetailReads()
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID:      "cmd-uuid",
			serverID:   "srv-uuid",
			runningFor: 3 * time.Second,
			onDetail:   reads.record,
			terminal:   EventDetails{Status: "completed", Success: new(true), Result: "done\n"},
		})

		err := awaitStream(t, startStream(t, ac, "cmd-uuid", "", &bytes.Buffer{}, false))
		require.NoError(t, err)
		assert.Equal(t, 3*time.Second, time.Since(reads.start))
	})
}

// Same when the server is known but refuses the fin subscription alone: the output
// still streams, and the poll keeps the one-second pace.
func TestStreamSubscribed_RefusedFinSubscriptionPollsEverySecond(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		reads := newDetailReads()
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID:              "cmd-uuid",
			serverID:           "srv-uuid",
			finSubscribeStatus: http.StatusServiceUnavailable,
			runningFor:         3 * time.Second,
			onDetail:           reads.record,
			terminal:           EventDetails{Status: "completed", Success: new(true), Result: "done\n"},
		})

		err := awaitStream(t, startStream(t, ac, "cmd-uuid", "srv-uuid", &bytes.Buffer{}, false))
		require.NoError(t, err)
		assert.Equal(t, 3*time.Second, time.Since(reads.start))
	})
}

// The approval wait follows the same rule: parked behind a connected stream, the
// command is read at the fin-deliverable pace, not every second.
func TestStreamApprovedCommand_ConnectedHoldPollsAtTheFinDeliverablePace(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		reads := newDetailReads()
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID:     "cmd-uuid",
			serverID:  "srv-uuid",
			onDetail:  reads.record,
			heldPolls: 4,
			terminal:  EventDetails{Status: "completed", Success: new(true), Result: "done\n"},
		})

		err := StreamApprovedCommand(ac, &PendingApprovalError{CommandID: "cmd-uuid"}, &bytes.Buffer{}, 5*time.Minute)
		require.NoError(t, err)

		after := gapsAfter(reads.snapshot(), 0)
		require.NotEmpty(t, after)
		for _, gap := range after {
			if gap > 0 {
				assert.Equal(t, finDeliverablePollTick, gap)
			}
		}
	})
}

// A command that finished before its fin subscription went in sent its fin to
// nobody. The run must still end at once, not a connected tick later.
func TestStreamSubscribed_CommandDoneBeforeSubscribingEndsAtOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		stdoutBuf := &bytes.Buffer{}
		start := time.Now()
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID:    "cmd-uuid",
			serverID: "srv-uuid",
			terminal: EventDetails{Status: "completed", Success: new(true), Result: "done\n"},
		})

		err := awaitStream(t, startStream(t, ac, "cmd-uuid", "srv-uuid", stdoutBuf, false))
		require.NoError(t, err)
		assert.Equal(t, "done\n", stdoutBuf.String())
		assert.Zero(t, time.Since(start))
	})
}

// The read right after subscribing must not hold up the stream: a fin that lands
// while that read is still out ends the run when it lands.
func TestStreamSubscribed_SlowFirstReadDoesNotDelayTheFin(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID:            "cmd-uuid",
			serverID:         "srv-uuid",
			wsFinFor:         "cmd-uuid",
			runningFor:       3 * time.Second,
			firstDetailDelay: 20 * time.Second,
			terminal:         EventDetails{Status: "completed", Success: new(true), Result: "done\n"},
		})

		err := awaitStream(t, startStream(t, ac, "cmd-uuid", "srv-uuid", &bytes.Buffer{}, false))
		require.NoError(t, err)
		assert.Equal(t, 3*time.Second, time.Since(start), "the fin ended the run")
		time.Sleep(20 * time.Second) // let the held read finish, or the bubble deadlocks
	})
}

// A 429 on the read right after subscribing is a throttle like any other: the next
// read waits out its Retry-After instead of going out a fin-deliverable tick later.
func TestStreamSubscribed_ThrottledFirstReadHonorsRetryAfter(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		reads := newDetailReads()
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID:                 "cmd-uuid",
			serverID:              "srv-uuid",
			firstDetailRetryAfter: "60",
			onDetail:              reads.record,
			terminal:              EventDetails{Status: "completed", Success: new(true), Result: "done\n"},
		})

		err := awaitStream(t, startStream(t, ac, "cmd-uuid", "srv-uuid", &bytes.Buffer{}, false))
		require.NoError(t, err)
		assert.Equal(t, []time.Duration{0, time.Minute}, reads.snapshot())
	})
}

// The fin channel is the command's server, which on this path only the submit
// response names—the command's own id would subscribe to nothing that fires.
func TestRunCommandStreaming_FinSubscriptionTargetsTheCommandsServer(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var subscriptions [][2]string
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID:    "cmd-uuid",
			serverID: "srv-uuid",
			wsFinFor: "cmd-uuid",
			onSubscribe: func(eventType, targetID string) {
				mu.Lock()
				defer mu.Unlock()
				subscriptions = append(subscriptions, [2]string{eventType, targetID})
			},
			terminal: EventDetails{Status: "completed", Success: new(true), Result: "done\n"},
		})

		err := runCommandStreamingWithWriter(ac, "srv", "echo hi", "", "", nil, "", "", &bytes.Buffer{})
		require.NoError(t, err)

		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, [][2]string{
			{EventTypeCommandOutput, "cmd-uuid"},
			{EventTypeCommandFin, "srv-uuid"},
		}, subscriptions)
	})
}

// A fin racing a status the server has not written yet must not end the run on a
// half-finished read. The fin is spent, so the poll takes over at once.
func TestStreamSubscribed_FinOnStillRunningStatusWaitsForPoll(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		stdoutBuf := &bytes.Buffer{}
		details := &atomic.Int32{}
		start := time.Now()
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID:    "cmd-uuid",
			serverID: "srv-uuid",
			wsFinFor: "cmd-uuid",
			onDetail: func() { details.Add(1) },
			// The poll's first read and the read the fin triggers, in either order; the
			// terminal one goes to the poll.
			runningPolls: 2,
			terminal:     EventDetails{Status: "completed", Success: new(true), Result: "done\n"},
		})

		err := awaitStream(t, startStream(t, ac, "cmd-uuid", "srv-uuid", stdoutBuf, false))
		require.NoError(t, err)
		assert.Equal(t, "done\n", stdoutBuf.String())
		assert.GreaterOrEqual(t, details.Load(), int32(3),
			"the running read must not have ended the run: a second read, the poll's, did")
		assert.LessOrEqual(t, time.Since(start), streamPollTick, "not a finDeliverablePollTick later")
	})
}

func TestStreamSubscribed_FinReadSeesTheSessionEnd(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const slowPollRead = 3 * time.Second
		start := time.Now()
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID:            "cmd-uuid",
			serverID:         "srv-uuid",
			wsFinFor:         "cmd-uuid",
			runningFor:       time.Second, // the fin arrives while the poll's first read is still open
			firstDetailDelay: slowPollRead,
			heldPolls:        1, // the fin's read, the only one that names the session
			heldFields:       `,"work_session":{"id":"ses-1","status":"expired"}`,
			terminal:         EventDetails{Status: "awaiting_approval"},
		})

		err := awaitStream(t, startStream(t, ac, "cmd-uuid", "srv-uuid", io.Discard, true))

		var pending *PendingApprovalError
		require.ErrorAs(t, err, &pending)
		assert.Equal(t, "expired", pending.WorkSessionStatus)
		assert.Equal(t, slowPollRead, time.Since(start))
	})
}

// Same fallback when the read the fin triggers fails outright.
func TestStreamSubscribed_FinWithFailedReadWaitsForPoll(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		stdoutBuf := &bytes.Buffer{}
		details := &atomic.Int32{}
		start := time.Now()
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID:       "cmd-uuid",
			serverID:    "srv-uuid",
			wsFinFor:    "cmd-uuid",
			onDetail:    func() { details.Add(1) },
			detailFails: 2, // the poll's first read and the read the fin triggers, in either order
			terminal:    EventDetails{Status: "completed", Success: new(true), Result: "done\n"},
		})

		err := awaitStream(t, startStream(t, ac, "cmd-uuid", "srv-uuid", stdoutBuf, false))
		require.NoError(t, err)
		assert.Equal(t, "done\n", stdoutBuf.String())
		assert.GreaterOrEqual(t, details.Load(), int32(3),
			"a failed read must not surface as the result: a second read, the poll's, ended the run")
		assert.LessOrEqual(t, time.Since(start), streamPollTick, "not a finDeliverablePollTick later")
	})
}

// runStream runs streamSubscribed to its end and returns the listener it used.
func runStream(t *testing.T, ac *client.AlpaconClient, out io.Writer) (*CommandOutputListener, error) {
	t.Helper()
	listener := NewCommandOutputListener(ac)
	listener.Start()
	t.Cleanup(listener.Stop)
	require.True(t, listener.WaitConnected(commandOutputConnectTimeout), "listener should connect")
	return listener, streamSubscribed(ac, listener, testPathID(t, "cmd-uuid"), "srv-uuid", out, 5*time.Minute, nil)
}

// A run of 5xx on the result read ends no run while the stream can still deliver
// the fin, so a short API outage costs a long command neither output nor exit code.
func TestStreamSubscribed_FailedReadsPastTheCapKeepTheRun(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		stdoutBuf := &bytes.Buffer{}
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID:       "cmd-uuid",
			serverID:    "srv-uuid",
			wsFinFor:    "cmd-uuid",
			detailFails: utils.MaxConsecutivePollFailures + 2,
			terminal:    EventDetails{Status: "completed", Success: new(true), Result: "done\n"},
		})

		_, err := runStream(t, ac, stdoutBuf)

		require.NoError(t, err)
		assert.Equal(t, "done\n", stdoutBuf.String())
	})
}

// A 404 will repeat on every poll, so it ends the run with the stream still open.
func TestStreamSubscribed_NonTransientPollErrorEndsTheRun(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID:        "cmd-uuid",
			serverID:     "srv-uuid",
			detailStatus: http.StatusNotFound,
		})

		listener, err := runStream(t, ac, &bytes.Buffer{})

		var pollFailure *CommandPollError
		require.ErrorAs(t, err, &pollFailure)
		assert.Equal(t, "cmd-uuid", pollFailure.CommandID)
		assert.Equal(t, http.StatusNotFound, utils.HTTPStatusCode(err))
		select {
		case <-listener.done:
		default:
			t.Error("the run must stop its listener")
		}
	})
}

// Resuming through an approval hold, the poll waits out the hold and the transient
// "error" the approve→deliver window emits. The fin path reads the same command, so
// it has to wait on the same statuses or it reports a run that has not started.
func TestStreamSubscribed_FinOnApprovalHoldWaitsForPoll(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"awaiting_approval", "error"} {
		t.Run(status, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stdoutBuf := &bytes.Buffer{}
				details := &atomic.Int32{}
				ac := newStreamingServers(t, streamingServerConfig{
					cmdID:      "cmd-uuid",
					serverID:   "srv-uuid",
					wsFinFor:   "cmd-uuid",
					onDetail:   func() { details.Add(1) },
					heldPolls:  2, // the read right after subscribing and the read the fin triggers
					heldStatus: status,
					terminal:   EventDetails{Status: "completed", Success: new(true), Result: "done\n"},
				})

				err := awaitStream(t, startStream(t, ac, "cmd-uuid", "srv-uuid", stdoutBuf, true))
				require.NoError(t, err)
				assert.Equal(t, "done\n", stdoutBuf.String())
				assert.GreaterOrEqual(t, details.Load(), int32(3),
					"the held reads must not have ended the run: the poll's read did")
			})
		})
	}
}

// A --wait-approval that runs out while the command is still held reports it
// pending, and carries the file suggestion the held command detail names so the
// timed-out wait prints what a run without --wait does.
func TestStreamSubscribed_WaitTimeoutCarriesTheFileSuggestion(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID:      "cmd-uuid",
			serverID:   "srv-uuid",
			heldPolls:  1 << 20,
			heldFields: `,"file_execution_suggestion":{"path":"/opt/deploy.sh","interpreter":"/bin/bash","args":["--fast"]}`,
		})
		listener := NewCommandOutputListener(ac)
		listener.Start()
		t.Cleanup(listener.Stop)
		require.True(t, listener.WaitConnected(commandOutputConnectTimeout), "listener should connect")

		pathID := testPathID(t, "cmd-uuid")
		done := make(chan error, 1)
		go func() {
			done <- streamSubscribed(ac, listener, pathID, "srv-uuid", &bytes.Buffer{}, 5*time.Second, &streamApproval{held: &PendingApprovalError{CommandID: "cmd-uuid"}})
		}()

		var pending *PendingApprovalError
		require.ErrorAs(t, awaitStream(t, done), &pending)
		assert.Equal(t, "cmd-uuid", pending.CommandID)
		assert.Equal(t, &FileExecutionSuggestion{Path: "/opt/deploy.sh", Interpreter: "/bin/bash", Args: []string{"--fast"}}, pending.FileSuggestion)
	})
}

// The same timed-out wait carries the script body suggestion too.
func TestStreamSubscribed_WaitTimeoutCarriesTheScriptBodySuggestion(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID:      "cmd-uuid",
			serverID:   "srv-uuid",
			heldPolls:  1 << 20,
			heldFields: `,"script_body_suggestion":{"signal":"embedded_script"}`,
		})
		listener := NewCommandOutputListener(ac)
		listener.Start()
		t.Cleanup(listener.Stop)
		require.True(t, listener.WaitConnected(commandOutputConnectTimeout), "listener should connect")

		pathID := testPathID(t, "cmd-uuid")
		done := make(chan error, 1)
		go func() {
			done <- streamSubscribed(ac, listener, pathID, "srv-uuid", &bytes.Buffer{}, 5*time.Second, &streamApproval{held: &PendingApprovalError{CommandID: "cmd-uuid"}})
		}()

		var pending *PendingApprovalError
		require.ErrorAs(t, awaitStream(t, done), &pending)
		assert.Equal(t, &ScriptBodySuggestion{Signal: "embedded_script"}, pending.ScriptBodySuggestion)
		assert.Nil(t, pending.FileSuggestion)
	})
}

func TestStreamApprovedCommand_UsesRemainingWait(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		setup     time.Duration
		timeout   time.Duration
		wantReads int32
	}{
		{"setup spends most of the remaining wait", 1900 * time.Millisecond, 2 * time.Second, 3},
		{"poll receives the remaining wait", time.Second, 5 * time.Second, 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var reads atomic.Int32
				cfg := streamingServerConfig{
					cmdID: "cmd-uuid", serverID: "srv-uuid",
					firstDetailDelay: tt.setup,
					onDetail:         func() { reads.Add(1) },
					heldPolls:        8,
					heldFields:       `,"username":"alice","file_execution_suggestion":{"path":"/opt/run.sh"}`,
				}
				ac := newStreamingServers(t, cfg)
				start := time.Now()
				err := StreamApprovedCommand(ac, &PendingApprovalError{CommandID: cfg.cmdID}, io.Discard, tt.timeout)
				var pending *PendingApprovalError
				require.ErrorAs(t, err, &pending)
				assert.Equal(t, "alice", pending.Username)
				assert.Equal(t, &FileExecutionSuggestion{Path: "/opt/run.sh"}, pending.FileSuggestion)
				assert.Equal(t, tt.timeout, time.Since(start))
				assert.Equal(t, tt.wantReads, reads.Load())
			})
		})
	}
}

func TestStreamApprovedCommand_SetupReadUsesApprovalDeadline(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID: "cmd-uuid", serverID: "srv-uuid", firstDetailDelay: 4 * time.Second, heldPolls: 8,
			completedBeforeSubscription: true,
		})
		start := time.Now()
		err := StreamApprovedCommand(ac, &PendingApprovalError{CommandID: "cmd-uuid"}, io.Discard, 2*time.Second)
		var pending *PendingApprovalError
		require.ErrorAs(t, err, &pending)
		assert.LessOrEqual(t, time.Since(start), 2*time.Second+approvalRefreshTimeout)
		time.Sleep(4 * time.Second) // let the delayed handler finish
	})
}

func TestStreamApprovedCommand_PollObservesRunningAfterHeldSetup(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "11s")
	synctest.Test(t, func(t *testing.T) {
		cfg := streamingServerConfig{
			cmdID: "cmd-uuid", serverID: "srv-uuid",
			firstDetailDelay: 2 * time.Second, heldPolls: 1, runningPolls: 1,
			terminal: EventDetails{Status: "completed", Success: new(true), Result: "finished"},
		}
		ac := newStreamingServers(t, cfg)
		var out bytes.Buffer
		require.NoError(t, StreamApprovedCommand(ac, &PendingApprovalError{CommandID: cfg.cmdID}, &out, 11*time.Second))
		assert.Equal(t, "finished", out.String())
	})
}

func TestStreamApprovedCommand_FinalRefreshStartsExecutionWait(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "11s")
	synctest.Test(t, func(t *testing.T) {
		cfg := streamingServerConfig{
			cmdID: "cmd-uuid", serverID: "srv-uuid",
			completedBeforeSubscription: true, heldPolls: 2, runningPolls: 1,
			terminal: EventDetails{Status: "completed", Success: new(true), Result: "finished"},
		}
		ac := newStreamingServers(t, cfg)
		var out bytes.Buffer
		require.NoError(t, StreamApprovedCommand(ac, &PendingApprovalError{CommandID: cfg.cmdID}, &out, 2*time.Second))
		assert.Equal(t, "finished", out.String())
	})
}

func TestStreamApprovedCommand_SetupReturnsCompletedResult(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		cfg := streamingServerConfig{
			cmdID: "cmd-uuid", serverID: "srv-uuid",
			firstDetailDelay: 1900 * time.Millisecond, completedBeforeSubscription: true,
			terminal: EventDetails{Status: "completed", Success: new(true), Result: "finished"},
		}
		ac := newStreamingServers(t, cfg)
		var out bytes.Buffer
		require.NoError(t, StreamApprovedCommand(ac, &PendingApprovalError{CommandID: cfg.cmdID}, &out, 2*time.Second))
		assert.Equal(t, "finished", out.String())
	})
}

func TestStreamApprovedCommand_SetupReadsRunningNearDeadline(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "11s")
	synctest.Test(t, func(t *testing.T) {
		cfg := streamingServerConfig{
			cmdID: "cmd-uuid", serverID: "srv-uuid",
			firstDetailDelay: 1900 * time.Millisecond, runningPolls: 2,
			terminal: EventDetails{Status: "completed", Success: new(true), Result: "finished"},
		}
		ac := newStreamingServers(t, cfg)
		var out bytes.Buffer
		require.NoError(t, StreamApprovedCommand(ac, &PendingApprovalError{CommandID: cfg.cmdID}, &out, 2*time.Second))
		assert.Equal(t, "finished", out.String())
	})
}

func TestStreamPollError(t *testing.T) {
	t.Parallel()
	timeout := &ClientTimeoutError{}
	failed := errors.New("read failed")
	original := &PendingApprovalError{CommandID: "cmd-1", FileSuggestion: &FileExecutionSuggestion{Path: "/example"}}
	for _, tt := range []struct {
		name        string
		approval    *streamApproval
		status      string
		cause       error
		wantPending bool
	}{
		{"nil detail", nil, "", timeout, false},
		{"only setup detail", &streamApproval{setup: EventDetails{Status: "awaiting_approval", Username: "alice"}}, "", timeout, true},
		{"both empty", &streamApproval{held: original}, "", timeout, true},
		{"non-timeout error", &streamApproval{}, "", failed, false},
		{"error status", &streamApproval{}, "error", timeout, true},
		{"running", &streamApproval{setup: EventDetails{Status: "awaiting_approval"}}, "running", timeout, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := streamPollError(testPathID(t, "cmd-1"), EventDetails{Status: tt.status}, tt.cause, tt.approval, nil)
			if tt.wantPending {
				var pending *PendingApprovalError
				require.ErrorAs(t, err, &pending)
				assert.Equal(t, "cmd-1", pending.CommandID)
				assert.Equal(t, tt.approval.setup.Username, pending.Username)
				if tt.approval.held != nil {
					assert.Same(t, original, pending)
				}
			} else {
				assert.ErrorIs(t, err, tt.cause)
			}
		})
	}
}

func TestStreamPollError_FinalRefreshResult(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		body  string
		phase string
	}{
		{"terminal error", `{"status":"error","error_phase":"file_too_large"}`, "file_too_large"},
		{"completed", `{"status":"completed","success":true,"result":"finished"}`, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/api/events/commands/held-1/" {
					_, _ = io.WriteString(w, tt.body)
					return
				}
				http.NotFound(w, r)
			}))
			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
			approval := &streamApproval{held: &PendingApprovalError{CommandID: "held-1"}}
			id := testPathID(t, "held-1")
			var out bytes.Buffer
			details, pollErr := refreshApprovalPoll(ac, id, EventDetails{}, &ClientTimeoutError{}, CommandPollTick, pollSeams{})
			err := streamPollError(id, details, pollErr, approval, func(details EventDetails) error {
				return writePolledResult(ac, id, &out, details)
			})
			if tt.phase != "" {
				var statusErr *CommandStatusError
				require.ErrorAs(t, err, &statusErr)
				assert.Equal(t, tt.phase, statusErr.ErrorPhase)
			} else {
				require.NoError(t, err)
				assert.Equal(t, "finished", out.String())
			}
		})
	}
}

func TestPollingFallback_TerminalPhaseEndsApprovalWait(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"status":"error","error_phase":"file_too_large"}`)
		}))
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
		start := time.Now()
		approval := &streamApproval{held: &PendingApprovalError{CommandID: "held-1"}}
		err := runCommandFallbackFromID(ac, testPathID(t, "held-1"), io.Discard, 2*time.Second, time.Second, approval, errors.New("no stream"))
		var statusErr *CommandStatusError
		require.ErrorAs(t, err, &statusErr)
		assert.Equal(t, "file_too_large", statusErr.ErrorPhase)
		assert.Zero(t, time.Since(start))
	})
}

func TestPollingFallback_KeepsWaitingWhenVerificationTurnsIntoAnApprovalHold(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		reads := []string{`{"status":"awaiting_approval"}`, `{"status":"completed","success":true,"exit_code":0,"result":"ok"}`}
		var count atomic.Int32
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, reads[min(int(count.Add(1)), len(reads))-1])
		}))
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
		approval := &streamApproval{held: &PendingApprovalError{CommandID: "held-1"}, setup: EventDetails{Status: "verifying"}}
		var out strings.Builder

		err := runCommandFallbackFromID(ac, testPathID(t, "held-1"), &out, time.Minute, time.Second, approval, errors.New("no stream"))

		require.NoError(t, err)
		assert.Equal(t, "ok", out.String())
	})
}

func TestStreamPollError_KeepsAHoldThatFollowedVerification(t *testing.T) {
	t.Parallel()
	approval := &streamApproval{held: &PendingApprovalError{CommandID: "held-1"}, setup: EventDetails{Status: "verifying"}}

	err := streamPollError(testPathID(t, "held-1"), EventDetails{Status: "awaiting_approval"}, &ClientTimeoutError{}, approval, func(EventDetails) error { return nil })

	var pending *PendingApprovalError
	require.ErrorAs(t, err, &pending)
}

func TestStreamPollError_MarksATimeoutAfterTheApprovalAsApproved(t *testing.T) {
	t.Parallel()
	approval := &streamApproval{held: &PendingApprovalError{CommandID: "held-1"}, setup: EventDetails{Status: "awaiting_approval"}}

	err := streamPollError(testPathID(t, "held-1"), EventDetails{Status: "error"}, &ClientTimeoutError{}, approval, func(EventDetails) error { return nil })

	var pending *PendingApprovalError
	require.ErrorAs(t, err, &pending)
	assert.True(t, pending.Approved, "the error status after an approval is not a hold that awaits approval")
}

func TestPollingFallback_ExpiredReadKeepsAWorkSessionRefusal(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"code":"work_session_required","source":"command","detail":"WorkSession required"}`)
		}))
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
		held := &PendingApprovalError{CommandID: "held-1"}

		err := runCommandFallbackFromID(ac, testPathID(t, "held-1"), io.Discard, 0, time.Second, &streamApproval{held: held}, errors.New("no stream"))

		assert.True(t, utils.IsWorkSessionRefusal(err), "err: %v", err)
	})
}

func TestPollingFallback_ExpiredReadKeepsKnownHold(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		status int
		body   string
	}{
		{"failed GET", http.StatusNotFound, "{}"},
		{"invalid body", http.StatusOK, "{"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var reads atomic.Int32
				ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					reads.Add(1)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tt.status)
					_, _ = io.WriteString(w, tt.body)
				}))
				ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
				held := &PendingApprovalError{CommandID: "held-1", WorkSessionStatus: "paused"}
				err := runCommandFallbackFromID(ac, testPathID(t, "held-1"), io.Discard, 0, time.Second, &streamApproval{held: held}, errors.New("no stream"))
				assert.Same(t, held, err)
				assert.Equal(t, int32(1), reads.Load())
			})
		})
	}
}

func TestPollingFallback_ExpiredReadWithNoStatusFails(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var reads atomic.Int32
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reads.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "{}")
		}))
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

		err := runCommandFallbackFromID(ac, testPathID(t, "held-1"), io.Discard, 0, time.Second, &streamApproval{held: &PendingApprovalError{CommandID: "held-1"}}, errors.New("no stream"))

		var failed *CommandPollError
		require.ErrorAs(t, err, &failed)
		assert.Equal(t, "held-1", failed.CommandID)
		require.ErrorIs(t, err, ErrNoCommandStatus)
		assert.Equal(t, int32(1), reads.Load())
	})
}

func TestPollingFallback_FinishedDuringApprovalWait(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var reads atomic.Int32
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/events/commands/held-1/" {
				reads.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"status":"completed","success":true,"result":"finished"}`)
				return
			}
			http.NotFound(w, r)
		}))
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
		var out bytes.Buffer
		err := runCommandFallbackFromID(ac, testPathID(t, "held-1"), &out, time.Nanosecond, time.Second, &streamApproval{held: &PendingApprovalError{CommandID: "held-1"}}, errors.New("no stream"))
		require.NoError(t, err)
		assert.Equal(t, "finished", out.String())
		assert.Equal(t, int32(1), reads.Load())
	})
}

func TestPollingFallback_PhasedErrorAfterRunningEndsExecution(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var reads atomic.Int32
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/events/commands/held-1/" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if reads.Add(1) == 1 {
				_, _ = io.WriteString(w, `{"status":"running"}`)
				return
			}
			_, _ = io.WriteString(w, `{"status":"error","error_phase":"file_too_large"}`)
		}))
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
		approval := &streamApproval{held: &PendingApprovalError{CommandID: "held-1"}}
		err := runCommandFallbackFromID(ac, testPathID(t, "held-1"), io.Discard, time.Second, time.Second, approval, errors.New("no stream"))
		var commandError *CommandStatusError
		require.ErrorAs(t, err, &commandError)
		assert.Equal(t, "file_too_large", commandError.ErrorPhase)
		assert.Equal(t, int32(2), reads.Load())
	})
}

func TestPollingFallback_HeldCommandUsesRemainingWait(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		reads := 0
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reads++
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"status":"awaiting_approval","username":"alice"}`)
		}))
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
		started := time.Now()
		err := runCommandFallbackFromID(ac, testPathID(t, "held-1"), io.Discard, 1500*time.Millisecond, time.Second, &streamApproval{held: &PendingApprovalError{CommandID: "held-1"}}, errors.New("no stream"))
		var pending *PendingApprovalError
		require.ErrorAs(t, err, &pending)
		assert.Equal(t, "alice", pending.Username)
		assert.Equal(t, 1500*time.Millisecond, time.Since(started))
		assert.Equal(t, 3, reads)
	})
}

func TestRunCommandStreaming_GapFilledByREST(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		stdoutBuf := &bytes.Buffer{}
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID:    "cmd-uuid",
			serverID: "srv-uuid",
			// WS delivers seq 0 then 3; the missing 1,2 come from the gap-fill fetch.
			wsChunks: []ChunkEvent{{Seq: 0, Content: "s0\n"}, {Seq: 3, Content: "s3\n"}},
			chunksFor: func(fromSeq int) []Chunk {
				if fromSeq == 1 {
					return []Chunk{{Seq: 1, Content: "s1\n"}, {Seq: 2, Content: "s2\n"}}
				}
				return nil
			},
			runningPolls: 2,
			terminal:     EventDetails{Status: "completed", Success: new(true)},
		})

		err := runCommandStreamingWithWriter(ac, "srv", "echo hi", "", "", nil, "", "", stdoutBuf)
		require.NoError(t, err)
		assert.Equal(t, "s0\ns1\ns2\ns3\n", stdoutBuf.String())
	})
}

// Persisted seqs 0, 1 and 3: warm-fire must stop lastSeq at 1, so seq 2 arriving over
// the WS is still written rather than skipped as a duplicate; seq 3 then comes from the
// terminal drain.
func TestRunCommandStreaming_WarmFireGapDoesNotSkipLaterChunk(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		stdoutBuf := &bytes.Buffer{}
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID:    "cmd-uuid",
			serverID: "srv-uuid",
			// seq 2 is absent from the persisted set; it arrives only over the WS.
			wsChunks: []ChunkEvent{{Seq: 2, Content: "s2\n"}},
			chunksFor: func(fromSeq int) []Chunk {
				persisted := []Chunk{{Seq: 0, Content: "s0\n"}, {Seq: 1, Content: "s1\n"}, {Seq: 3, Content: "s3\n"}}
				var out []Chunk
				for _, c := range persisted {
					if c.Seq >= fromSeq {
						out = append(out, c)
					}
				}
				return out
			},
			runningPolls: 1,
			terminal:     EventDetails{Status: "completed", Success: new(true)},
		})

		err := runCommandStreamingWithWriter(ac, "srv", "echo hi", "", "", nil, "", "", stdoutBuf)
		require.NoError(t, err)
		assert.Equal(t, "s0\ns1\ns2\ns3\n", stdoutBuf.String())
	})
}

func TestRunCommandStreaming_DuplicateSeqIgnored(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		stdoutBuf := &bytes.Buffer{}
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID:    "cmd-uuid",
			serverID: "srv-uuid",
			// The second seq 1 must be dropped.
			wsChunks: []ChunkEvent{
				{Seq: 0, Content: "s0\n"},
				{Seq: 1, Content: "s1\n"},
				{Seq: 1, Content: "s1\n"},
				{Seq: 2, Content: "s2\n"},
			},
			runningPolls: 2,
			terminal:     EventDetails{Status: "completed", Success: new(true)},
		})

		err := runCommandStreamingWithWriter(ac, "srv", "echo hi", "", "", nil, "", "", stdoutBuf)
		require.NoError(t, err)
		assert.Equal(t, "s0\ns1\ns2\n", stdoutBuf.String())
	})
}

func TestRunCommandStreaming_FailedStatusPropagatesExitCode(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		stdoutBuf := &bytes.Buffer{}
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID:        "cmd-uuid",
			serverID:     "srv-uuid",
			wsChunks:     []ChunkEvent{{Seq: 0, Content: "before-exit\n"}},
			runningPolls: 1,
			terminal:     EventDetails{Status: "failed", Success: new(false), ExitCode: new(23)},
		})

		err := runCommandStreamingWithWriter(ac, "srv", "exit 23", "", "", nil, "", "", stdoutBuf)
		require.Error(t, err)
		var remoteErr *RemoteCommandError
		require.ErrorAs(t, err, &remoteErr)
		assert.Equal(t, 23, remoteErr.ExitCode())
		assert.Equal(t, "before-exit\n", stdoutBuf.String())
	})
}

func TestRunCommandStreaming_GapFillRaceDoesNotDropChunk(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		stdoutBuf := &bytes.Buffer{}
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID:    "cmd-uuid",
			serverID: "srv-uuid",
			// WS order 0,3,2: seq 3 opens a gap; seq 2 arrives only afterwards.
			wsChunks: []ChunkEvent{{Seq: 0, Content: "s0\n"}, {Seq: 3, Content: "s3\n"}, {Seq: 2, Content: "s2\n"}},
			chunksFor: func(fromSeq int) []Chunk {
				persisted := []Chunk{{Seq: 1, Content: "s1\n"}, {Seq: 2, Content: "s2\n"}, {Seq: 3, Content: "s3\n"}}
				if fromSeq == 1 {
					// Race: seq 2 is not yet persisted when the gap-fill fetch runs.
					return []Chunk{{Seq: 1, Content: "s1\n"}, {Seq: 3, Content: "s3\n"}}
				}
				var out []Chunk
				for _, c := range persisted {
					if c.Seq >= fromSeq {
						out = append(out, c)
					}
				}
				return out
			},
			runningPolls: 3,
			terminal:     EventDetails{Status: "completed", Success: new(true)},
		})

		err := runCommandStreamingWithWriter(ac, "srv", "seq", "", "", nil, "", "", stdoutBuf)
		require.NoError(t, err)
		assert.Equal(t, "s0\ns1\ns2\ns3\n", stdoutBuf.String())
	})
}

func TestRunCommandStreaming_FallbackOnSubscribeFailureReusesCommand(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		stdoutBuf := &bytes.Buffer{}
		cmdID := "cmd-uuid"
		serverID := "srv-uuid"

		upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
		// Subscribe fails below, so this WS server only upgrades and waits.
		wsHandler := func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		}
		server := testutil.NewPipeServer(t, nil)
		wsURL := server.WebsocketURL("/ws/")

		var submitCount int
		var pollCount int
		var mu sync.Mutex

		server.SetHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/ws/":
				wsHandler(w, r)
			case "/api/servers/servers/":
				_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"` + serverID + `","name":"srv"}]}`))
			case "/api/events/sessions/":
				_, _ = w.Write([]byte(`{"id":"s","websocket_url":"` + wsURL + `","channel_id":"ch"}`))
			case "/api/events/commands/":
				mu.Lock()
				submitCount++
				mu.Unlock()
				_, _ = w.Write([]byte(`[{"id":"` + cmdID + `"}]`))
			case "/api/events/subscriptions/":
				// force the fallback with the existing cmdID
				w.WriteHeader(http.StatusInternalServerError)
			case "/api/events/commands/" + cmdID + "/chunks/":
				// No chunks persisted: fallback must use the buffered Result.
				_ = json.NewEncoder(w).Encode(api.ListResponse[Chunk]{})
			case "/api/events/commands/" + cmdID + "/":
				mu.Lock()
				pollCount++
				n := pollCount
				mu.Unlock()
				if n < 2 {
					_, _ = w.Write([]byte(`{"id":"` + cmdID + `","status":"running"}`))
				} else {
					success := true
					resp := EventDetails{ID: cmdID, Status: "completed", Success: &success, Result: "reused-output\n"}
					_ = json.NewEncoder(w).Encode(resp)
				}
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))

		ac := &client.AlpaconClient{HTTPClient: server.Client(), BaseURL: server.URL}

		err := runCommandStreamingWithWriter(ac, "srv", "echo hi", "", "", nil, "", "", stdoutBuf)
		require.NoError(t, err)
		assert.Equal(t, "reused-output\n", stdoutBuf.String())

		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, 1, submitCount, "fallback must not re-submit the command")
	})
}

func TestRunCommandStreaming_FallbackDrainsChunks(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		stdoutBuf := &bytes.Buffer{}
		cmdID := "cmd-uuid"
		serverID := "srv-uuid"

		var pollCount int
		var mu sync.Mutex
		apiServer := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/servers/servers/":
				_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"` + serverID + `","name":"srv"}]}`))
			case "/api/events/sessions/":
				w.WriteHeader(http.StatusInternalServerError) // Force the fallback.
			case "/api/events/commands/":
				_, _ = w.Write([]byte(`[{"id":"` + cmdID + `"}]`))
			case "/api/events/commands/" + cmdID + "/chunks/":
				resp := api.ListResponse[Chunk]{Count: 2, Results: []Chunk{{Seq: 0, Content: "chunk-a\n"}, {Seq: 1, Content: "chunk-b\n"}}}
				_ = json.NewEncoder(w).Encode(resp)
			case "/api/events/commands/" + cmdID + "/":
				mu.Lock()
				pollCount++
				n := pollCount
				mu.Unlock()
				if n < 2 {
					_, _ = w.Write([]byte(`{"id":"` + cmdID + `","status":"running"}`))
				} else {
					// Result empty: output lives only in chunks (server contract).
					_ = json.NewEncoder(w).Encode(EventDetails{ID: cmdID, Status: "completed", Success: new(true), Result: ""})
				}
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))

		ac := &client.AlpaconClient{HTTPClient: apiServer.Client(), BaseURL: apiServer.URL}

		err := runCommandStreamingWithWriter(ac, "srv", "echo hi", "", "", nil, "", "", stdoutBuf)
		require.NoError(t, err)
		assert.Equal(t, "chunk-a\nchunk-b\n", stdoutBuf.String())
	})
}

func TestRunCommandStreaming_FallbackOnSessionFailure(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		stdoutBuf := &bytes.Buffer{}
		cmdID := "cmd-uuid"
		serverID := "srv-uuid"

		var pollCount int
		var mu sync.Mutex
		apiServer := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/servers/servers/":
				_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"` + serverID + `","name":"srv"}]}`))
			case "/api/events/sessions/":
				w.WriteHeader(http.StatusInternalServerError) // Force the fallback.
			case "/api/events/commands/":
				_, _ = w.Write([]byte(`[{"id":"` + cmdID + `"}]`))
			case "/api/events/commands/" + cmdID + "/chunks/":
				// No chunks persisted: fallback must use the buffered Result.
				_ = json.NewEncoder(w).Encode(api.ListResponse[Chunk]{})
			case "/api/events/commands/" + cmdID + "/":
				mu.Lock()
				pollCount++
				n := pollCount
				mu.Unlock()
				if n < 2 {
					_, _ = w.Write([]byte(`{"id":"` + cmdID + `","status":"running"}`))
				} else {
					success := true
					resp := EventDetails{ID: cmdID, Status: "completed", Success: &success, Result: "fallback-output\n"}
					_ = json.NewEncoder(w).Encode(resp)
				}
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))

		ac := &client.AlpaconClient{HTTPClient: apiServer.Client(), BaseURL: apiServer.URL}

		err := runCommandStreamingWithWriter(ac, "srv", "echo hi", "", "", nil, "", "", stdoutBuf)
		require.NoError(t, err)
		assert.Equal(t, "fallback-output\n", stdoutBuf.String())
	})
}

func TestRunCommandStreaming_FallbackQuietWhenChunksUnavailable(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		stdoutBuf := &bytes.Buffer{}
		cmdID := "cmd-uuid"
		serverID := "srv-uuid"

		var pollCount int
		var mu sync.Mutex
		apiServer := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/servers/servers/":
				_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"` + serverID + `","name":"srv"}]}`))
			case "/api/events/sessions/":
				w.WriteHeader(http.StatusInternalServerError) // Force the fallback.
			case "/api/events/commands/":
				_, _ = w.Write([]byte(`[{"id":"` + cmdID + `"}]`))
			case "/api/events/commands/" + cmdID + "/chunks/":
				w.WriteHeader(http.StatusNotFound) // server without chunk support
			case "/api/events/commands/" + cmdID + "/":
				mu.Lock()
				pollCount++
				n := pollCount
				mu.Unlock()
				if n < 2 {
					_, _ = w.Write([]byte(`{"id":"` + cmdID + `","status":"running"}`))
				} else {
					success := true
					resp := EventDetails{ID: cmdID, Status: "completed", Success: &success, Result: "buffered-output\n"}
					_ = json.NewEncoder(w).Encode(resp)
				}
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))

		ac := &client.AlpaconClient{HTTPClient: apiServer.Client(), BaseURL: apiServer.URL}

		err := runCommandStreamingWithWriter(ac, "srv", "echo hi", "", "", nil, "", "", stdoutBuf)
		require.NoError(t, err)
		assert.Equal(t, "buffered-output\n", stdoutBuf.String())
	})
}

type streamingServerConfig struct {
	cmdID       string
	serverID    string
	wsChunks    []ChunkEvent      // emitted over the WS once subscribed
	wsFinFor    string            // command id of a command_fin frame sent after the chunks; none when empty
	chunksFor   func(int) []Chunk // REST chunk endpoint, keyed by seq__gte (warm-fire / gap-fill / drain)
	onSubscribe func(eventType, targetID string)
	onDetail    func() // every detail-endpoint request, failing ones included
	detailFails int    // leading detail GETs answered 500, before the held/running sequence starts
	// detailStatus, when set, answers every detail request with it.
	detailStatus int
	// Detail-endpoint responses in order: heldPolls "awaiting_approval", then
	// runningPolls "running", then terminal. The approval-resume path spends the
	// first one on its server-id lookup, so its poll loop sees one held fewer.
	heldPolls    int
	heldStatus   string // status the held responses carry; "awaiting_approval" when empty
	heldFields   string // extra JSON members, each led by a comma, the held responses carry
	runningPolls int
	terminal     EventDetails // returned by the detail poll once held+running elapse
	// submitRefusals is how many leading command submissions are refused with
	// 403 auth_mfa_required before one is accepted.
	submitRefusals int
	// sessionStatus, when set, answers every event session request with it.
	sessionStatus int
	sessions      *atomic.Int32 // counts event session requests when set
	submits       *atomic.Int32 // counts command submissions when set
	// subscribeStatus, when set, answers every subscription request with it.
	subscribeStatus int
	// finSubscribeStatus, when set, answers the command_fin subscription with it.
	finSubscribeStatus int
	// chunkStatus, when set, answers every chunk request with it.
	chunkStatus int
	// chunkRefusal answers the chunk requests refusesChunks picks with 403 and this body.
	chunkRefusal  string
	refusesChunks func(url.Values) bool
	// runningFor, when set, answers the detail endpoint "running" until that long
	// after the first subscription and terminal from then on, and sends the
	// wsFinFor frame at that moment instead of right after the chunks.
	runningFor time.Duration
	// dropAfter, when set, closes the first WebSocket that long after the first
	// subscription; a reconnect stays open and sends nothing.
	dropAfter time.Duration
	// firstDetailDelay holds the first detail response that long before answering it.
	firstDetailDelay            time.Duration
	completedBeforeSubscription bool
	// firstDetailRetryAfter, when set, answers the first detail request 429 with it.
	firstDetailRetryAfter string
	// answersDetail, when set, may answer the nth detail request itself, counted from 1, and reports whether it did.
	answersDetail func(n int, w http.ResponseWriter, r *http.Request) bool
}

// newStreamingServers starts a WS + API server pair and returns a client for
// them. The WS emits cfg.wsChunks after the subscription POST arrives.
func newStreamingServers(t *testing.T, cfg streamingServerConfig) *client.AlpaconClient {
	t.Helper()
	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	subscribed := make(chan struct{})
	var subOnce sync.Once
	var subscribedAt time.Time // written before subscribed closes
	var wsConns atomic.Int32
	delivered, wsGone := make(chan struct{}), make(chan struct{})
	var deliveredOnce, wsGoneOnce sync.Once

	wsHandler := func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if !assert.NoError(t, err) {
			return
		}
		defer func() { _ = conn.Close() }()
		if (wsConns.Add(1) > 1 && cfg.dropAfter > 0) || cfg.completedBeforeSubscription {
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		}
		defer wsGoneOnce.Do(func() { close(wsGone) })
		// A pong means the client has handled every frame sent before the ping.
		conn.SetPongHandler(func(string) error {
			deliveredOnce.Do(func() { close(delivered) })
			return nil
		})
		select {
		case <-subscribed:
		case <-time.After(10 * time.Second):
			t.Error("timeout waiting for subscription signal")
			return
		}
		for _, c := range cfg.wsChunks {
			env := map[string]any{
				"event_type": "command_output",
				"payload":    map[string]any{"command_id": cfg.cmdID, "seq": c.Seq, "content": c.Content},
			}
			b, _ := json.Marshal(env)
			_ = conn.WriteMessage(websocket.TextMessage, b)
		}
		if cfg.wsFinFor != "" {
			time.Sleep(cfg.runningFor)
			b, _ := json.Marshal(map[string]any{
				"event_type": "command_fin",
				"payload":    map[string]any{"type": "event", "id": cfg.wsFinFor},
			})
			_ = conn.WriteMessage(websocket.TextMessage, b)
		}
		_ = conn.WriteControl(websocket.PingMessage, nil, time.Time{})
		if cfg.dropAfter > 0 {
			// Keep reading until the drop: an unread pipe would fail the client's pong
			// write and drop the connection early.
			_ = conn.SetReadDeadline(time.Now().Add(cfg.dropAfter))
		}
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}
	server := testutil.NewPipeServer(t, nil)
	wsURL := server.WebsocketURL("/ws/")

	var pollCount, failCount, submitN, detailN int
	var mu sync.Mutex
	server.SetHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ws/" {
			wsHandler(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/servers/servers/" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"` + cfg.serverID + `","name":"srv"}]}`))
		case r.URL.Path == "/api/events/sessions/" && r.Method == http.MethodPost:
			if cfg.sessions != nil {
				cfg.sessions.Add(1)
			}
			if cfg.sessionStatus != 0 {
				w.WriteHeader(cfg.sessionStatus)
				_, _ = w.Write([]byte(`{"detail":"refused"}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":"s","websocket_url":"` + wsURL + `","channel_id":"ch"}`))
		case r.URL.Path == "/api/events/commands/" && r.Method == http.MethodPost:
			mu.Lock()
			submitN++
			n := submitN
			mu.Unlock()
			if cfg.submits != nil {
				cfg.submits.Add(1)
			}
			if n <= cfg.submitRefusals {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"code":"auth_mfa_required","source":"command"}`))
				return
			}
			_, _ = w.Write([]byte(`[{"id":"` + cfg.cmdID + `","server":{"id":"` + cfg.serverID + `"}}]`))
		case r.URL.Path == "/api/events/subscriptions/" && r.Method == http.MethodPost:
			var req EventSubscriptionRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if cfg.onSubscribe != nil {
				cfg.onSubscribe(string(req.EventType), req.TargetID)
			}
			subOnce.Do(func() {
				subscribedAt = time.Now()
				close(subscribed)
			})
			status := cfg.subscribeStatus
			if req.EventType == EventTypeCommandFin && cfg.finSubscribeStatus != 0 {
				status = cfg.finSubscribeStatus
			}
			if status != 0 {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"detail":"unavailable"}`))
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{}`))
		case r.URL.Path == "/api/events/commands/"+cfg.cmdID+"/chunks/" && r.Method == http.MethodGet:
			if cfg.chunkStatus != 0 {
				w.WriteHeader(cfg.chunkStatus)
				_, _ = w.Write([]byte(`{"detail":"unavailable"}`))
				return
			}
			if cfg.refusesChunks != nil && cfg.refusesChunks(r.URL.Query()) {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(cfg.chunkRefusal))
				return
			}
			fromSeq, _ := strconv.Atoi(r.URL.Query().Get("seq__gte"))
			var results []Chunk
			if cfg.chunksFor != nil {
				results = cfg.chunksFor(fromSeq)
			}
			_ = json.NewEncoder(w).Encode(api.ListResponse[Chunk]{Count: len(results), Results: results})
		case r.URL.Path == "/api/events/commands/"+cfg.cmdID+"/" && r.Method == http.MethodGet:
			if cfg.onDetail != nil {
				cfg.onDetail()
			}
			mu.Lock()
			detailN++
			nth := detailN
			first := nth == 1
			mu.Unlock()
			if cfg.answersDetail != nil && cfg.answersDetail(nth, w, r) {
				return
			}
			if first && cfg.firstDetailDelay > 0 {
				time.Sleep(cfg.firstDetailDelay)
			}
			if first && cfg.firstDetailRetryAfter != "" {
				w.Header().Set("Retry-After", cfg.firstDetailRetryAfter)
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"detail":"Request was throttled."}`))
				return
			}
			if cfg.detailStatus != 0 {
				w.WriteHeader(cfg.detailStatus)
				_, _ = w.Write([]byte(`{"detail":"unavailable"}`))
				return
			}
			mu.Lock()
			failing := failCount < cfg.detailFails
			if failing {
				failCount++
			} else {
				pollCount++
			}
			n := pollCount
			mu.Unlock()
			if failing {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			if n <= cfg.heldPolls {
				held := cfg.heldStatus
				if held == "" {
					held = "awaiting_approval"
				}
				_, _ = w.Write([]byte(`{"id":"` + cfg.cmdID + `","status":"` + held + `","server":{"id":"` + cfg.serverID + `"}` + cfg.heldFields + `}`))
				return
			}
			select {
			case <-subscribed:
				if cfg.runningFor > 0 && time.Since(subscribedAt) < cfg.runningFor {
					_, _ = w.Write([]byte(`{"id":"` + cfg.cmdID + `","status":"running","server":{"id":"` + cfg.serverID + `"}}`))
					return
				}
			default:
			}
			if n <= cfg.heldPolls+cfg.runningPolls {
				_, _ = w.Write([]byte(`{"id":"` + cfg.cmdID + `","status":"running","server":{"id":"` + cfg.serverID + `"}}`))
				return
			}
			if cfg.sessionStatus == 0 && !cfg.completedBeforeSubscription { // wait for any live output
				select {
				case <-delivered:
				case <-wsGone:
				}
			}
			term := cfg.terminal
			term.ID = cfg.cmdID
			term.Server.ID = cfg.serverID
			_ = json.NewEncoder(w).Encode(term)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/events/sessions/"):
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Logf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	return &client.AlpaconClient{HTTPClient: server.Client(), BaseURL: server.URL}
}

// A failed command's buffered Result must not be written again after its chunks
// streamed; it stays on the error for inspection, such as the sudo-denial hint.
func TestRunCommandStreaming_NoDuplicateOutputOnFailure(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		stdoutBuf := &bytes.Buffer{}
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID:        "cmd-uuid",
			serverID:     "srv-uuid",
			wsChunks:     []ChunkEvent{{Seq: 0, Content: "hello\n"}, {Seq: 1, Content: "world\n"}},
			runningPolls: 2,
			terminal:     EventDetails{Status: "completed", Success: new(false), Result: "hello\nworld\n"},
		})

		err := runCommandStreamingWithWriter(ac, "srv", "echo hi", "", "", nil, "", "", stdoutBuf)

		assert.Equal(t, "hello\nworld\n", stdoutBuf.String())
		var remoteErr *RemoteCommandError
		require.ErrorAs(t, err, &remoteErr)
		assert.Equal(t, "hello\nworld\n", remoteErr.Output)
	})
}

func TestRunCommandStreaming_TerminalStatusErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		terminal EventDetails
		check    func(t *testing.T, err error)
	}{
		{
			name:     "success false returns RemoteCommandError with exit code",
			terminal: EventDetails{Status: "completed", Success: new(false), ExitCode: new(7)},
			check: func(t *testing.T, err error) {
				t.Helper()
				var re *RemoteCommandError
				require.ErrorAs(t, err, &re)
				assert.Equal(t, 7, re.ExitCode())
			},
		},
		{
			name:     "stuck status without phase keeps legacy message",
			terminal: EventDetails{Status: "stuck"},
			check: func(t *testing.T, err error) {
				t.Helper()
				require.Error(t, err)
				assert.Contains(t, err.Error(), "command failed with status: stuck")
			},
		},
		{
			name:     "error status without phase is a delivery taken back",
			terminal: EventDetails{Status: "error"},
			check: func(t *testing.T, err error) {
				t.Helper()
				var timeout *ClientTimeoutError
				require.ErrorAs(t, err, &timeout)
				assert.Equal(t, "cmd-uuid", timeout.CommandID)
				assert.Empty(t, timeout.CommandStatus, "nothing says the command is still running")
			},
		},
		{
			name:     "cancelled status without phase keeps legacy message",
			terminal: EventDetails{Status: "cancelled"},
			check: func(t *testing.T, err error) {
				t.Helper()
				require.Error(t, err)
				assert.Contains(t, err.Error(), "command failed with status: cancelled")
			},
		},
		{
			name:     "acknowledged command outlasts the wait",
			terminal: EventDetails{Status: "stuck", ErrorPhase: new("agent_timeout")},
			check: func(t *testing.T, err error) {
				t.Helper()
				var timeout *ClientTimeoutError
				require.ErrorAs(t, err, &timeout)
				assert.Equal(t, "cmd-uuid", timeout.CommandID)
				assert.Equal(t, "running", timeout.CommandStatus)
			},
		},
		{
			name:     "unrecognized status returns unexpected-status error",
			terminal: EventDetails{Status: "future_status"},
			check: func(t *testing.T, err error) {
				t.Helper()
				require.Error(t, err)
				assert.Contains(t, err.Error(), "unexpected command status")
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stdoutBuf := &bytes.Buffer{}
				ac := newStreamingServers(t, streamingServerConfig{
					cmdID:        "cmd-uuid",
					serverID:     "srv-uuid",
					runningPolls: 1,
					terminal:     tt.terminal,
				})
				err := runCommandStreamingWithWriter(ac, "srv", "echo hi", "", "", nil, "", "", stdoutBuf)
				tt.check(t, err)
			})
		})
	}
}

func TestRunCommandStreaming_DrainsTrailingChunksOnTerminal(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		stdoutBuf := &bytes.Buffer{}
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID:    "cmd-uuid",
			serverID: "srv-uuid",
			wsChunks: []ChunkEvent{{Seq: 0, Content: "s0\n"}},
			chunksFor: func(fromSeq int) []Chunk {
				// Warm-fire (seq>=0) is empty; the final drain (seq>=1) yields the tail.
				if fromSeq >= 1 {
					return []Chunk{{Seq: 1, Content: "s1\n"}, {Seq: 2, Content: "s2\n"}}
				}
				return nil
			},
			runningPolls: 2,
			terminal:     EventDetails{Status: "completed", Success: new(true)},
		})

		err := runCommandStreamingWithWriter(ac, "srv", "echo hi", "", "", nil, "", "", stdoutBuf)
		require.NoError(t, err)
		assert.Equal(t, "s0\ns1\ns2\n", stdoutBuf.String())
	})
}

func TestRunCommandStreaming_FallbackToResultWhenNothingStreamed(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		stdoutBuf := &bytes.Buffer{}
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID:        "cmd-uuid",
			serverID:     "srv-uuid",
			runningPolls: 1,
			terminal:     EventDetails{Status: "completed", Success: new(true), Result: "buffered-only\n"},
		})

		err := runCommandStreamingWithWriter(ac, "srv", "echo hi", "", "", nil, "", "", stdoutBuf)
		require.NoError(t, err)
		assert.Equal(t, "buffered-only\n", stdoutBuf.String())
	})
}

func TestCommandACLRejectionStdout(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		subscribeStatus int
		denialCode      string
		wantOutput      string
	}{
		{name: "coded live stream", denialCode: "command_acl_no_match"},
		{name: "coded polling fallback", subscribeStatus: http.StatusForbidden, denialCode: "command_acl_no_match"},
		{name: "legacy live stream", wantOutput: "command ACL result"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ac := newStreamingServers(t, streamingServerConfig{
					cmdID: "cmd-uuid", serverID: "srv-uuid", subscribeStatus: tc.subscribeStatus,
					terminal: rejectedDetails(t, `,"rejection_cause":"command_acl_denied","result":"command ACL result","denial_code":`+strconv.Quote(tc.denialCode)),
				})
				var out bytes.Buffer
				err := runCommandStreamingWithWriter(ac, "srv", "echo hi", "", "", nil, "", "", &out)
				var rejected *CommandRejectedError
				require.ErrorAs(t, err, &rejected)
				assert.Equal(t, utils.ExitCodeNotApproved, rejected.ExitCode())
				assert.Equal(t, tc.wantOutput, out.String())
			})
		})
	}
}

func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	_, stderr := testutil.CaptureOutput(t, fn)
	return stderr
}

// parseSeqLte reads the optional seq__lte upper bound. An absent value means
// "no upper bound". An unparseable value is ignored here too, unlike the real
// server, whose strict integer filter rejects it—the CLI never sends one.
func parseSeqLte(r *http.Request) (to int, hasLte bool) {
	if lte := r.URL.Query().Get("seq__lte"); lte != "" {
		if v, err := strconv.Atoi(lte); err == nil {
			return v, true
		}
	}
	return 0, false
}

// holeServer serves the chunks endpoint with every seq up to maxSeq in the requested
// window except those in hole, simulating seqs never persisted. fetches counts the
// chunk requests.
func holeServer(t *testing.T, maxSeq int, hole map[int]bool, fetches *atomic.Int32) *client.AlpaconClient {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		from, _ := strconv.Atoi(r.URL.Query().Get("seq__gte"))
		to, hasLte := parseSeqLte(r)
		var results []Chunk
		for s := from; s <= maxSeq; s++ {
			if hasLte && s > to {
				break
			}
			if hole[s] {
				continue
			}
			results = append(results, Chunk{Seq: s, Content: fmt.Sprintf("c%d\n", s)})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(api.ListResponse[Chunk]{Count: len(results), Results: results})
	}))
	t.Cleanup(ts.Close)
	return &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
}

// chunkServer serves an explicit chunk list (filtered by seq__gte and optional
// seq__lte), for tests that need specific or out-of-range seqs holeServer's
// contiguous range can't express.
func chunkServer(t *testing.T, chunks []Chunk) *client.AlpaconClient {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		from, _ := strconv.Atoi(r.URL.Query().Get("seq__gte"))
		to, hasLte := parseSeqLte(r)
		var results []Chunk
		for _, c := range chunks {
			if c.Seq < from || (hasLte && c.Seq > to) {
				continue
			}
			results = append(results, c)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(api.ListResponse[Chunk]{Count: len(results), Results: results})
	}))
	t.Cleanup(ts.Close)
	return &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
}

func swapGapFillNow(fn func() time.Time) func() {
	old := gapFillNow
	gapFillNow = fn
	return func() { gapFillNow = old }
}

func swapMaxGapWidth(n int) func() {
	old := maxGapWidth
	maxGapWidth = n
	return func() { maxGapWidth = old }
}

func swapGapFillVars(initial time.Duration, factor int, max time.Duration, maxNoProgress int) func() {
	oi, of, om, on := gapFillInitialInterval, gapFillBackoffFactor, gapFillMaxInterval, gapFillMaxNoProgress
	gapFillInitialInterval, gapFillBackoffFactor, gapFillMaxInterval, gapFillMaxNoProgress = initial, factor, max, maxNoProgress
	return func() {
		gapFillInitialInterval, gapFillBackoffFactor, gapFillMaxInterval, gapFillMaxNoProgress = oi, of, om, on
	}
}

func TestApplyChunk_ThrottlesRefetchWithinBackoffWindow(t *testing.T) {
	var fetches atomic.Int32
	ac := holeServer(t, 20, map[int]bool{1: true}, &fetches)

	now := time.Unix(0, 0)
	defer swapGapFillNow(func() time.Time { return now })()

	g := &gapFillState{}
	out := &bytes.Buffer{}
	lastSeq := 0
	// Clock frozen: after the first (immediate) attempt, every further gapped
	// chunk is inside the window and must be skipped without a fetch.
	for seq := 2; seq <= 10; seq++ {
		lastSeq = applyChunk(ac, testPathID(t, "cmd"), lastSeq, ChunkEvent{Seq: seq, Content: fmt.Sprintf("c%d\n", seq)}, out, g)
	}

	assert.Equal(t, int32(1), fetches.Load(), "only the first gapped chunk should fetch; rest throttled")
	assert.Equal(t, 0, lastSeq, "lastSeq stays behind the permanent hole")
}

func TestApplyChunk_GivesUpAndSkipsPermanentGap(t *testing.T) {
	var fetches atomic.Int32
	ac := holeServer(t, 20, map[int]bool{1: true}, &fetches)

	defer swapGapFillVars(1*time.Millisecond, 2, 2*time.Millisecond, 3)()
	now := time.Unix(0, 0)
	defer swapGapFillNow(func() time.Time { return now })()

	g := &gapFillState{}
	out := &bytes.Buffer{}
	lastSeq := 0
	for seq := 2; seq <= 6; seq++ {
		now = now.Add(10 * time.Millisecond) // advance past the window each time
		lastSeq = applyChunk(ac, testPathID(t, "cmd"), lastSeq, ChunkEvent{Seq: seq, Content: fmt.Sprintf("c%d\n", seq)}, out, g)
	}

	assert.LessOrEqual(t, fetches.Load(), int32(3), "fetches bounded by gapFillMaxNoProgress")
	assert.Equal(t, []int{1}, g.skipped, "seq 1 recorded as skipped")
	assert.Equal(t, 6, lastSeq, "streaming resumes past the skipped hole")
	assert.Equal(t, "c2\nc3\nc4\nc5\nc6\n", out.String(), "c1 lost, everything else printed in order")
}

func TestApplyChunk_ResetsBackoffWhenGapHeals(t *testing.T) {
	var fetches atomic.Int32
	// No hole: the gap-fill fetch immediately returns the missing seq.
	ac := holeServer(t, 20, map[int]bool{}, &fetches)

	now := time.Unix(0, 0)
	defer swapGapFillNow(func() time.Time { return now })()

	g := &gapFillState{}
	out := &bytes.Buffer{}
	lastSeq := 0
	lastSeq = applyChunk(ac, testPathID(t, "cmd"), lastSeq, ChunkEvent{Seq: 3, Content: "c3\n"}, out, g)

	assert.Equal(t, 3, lastSeq)
	assert.Equal(t, 0, g.noProgress, "progress resets the no-progress counter")
	assert.Empty(t, g.skipped)
	assert.Equal(t, "c1\nc2\nc3\n", out.String())
}

// A failing gap-fill fetch must back off but never give up: only a successful fetch
// confirming the hole may skip it, so a transient error can't drop output or warn
// "not arrived" for seqs that exist.
func TestApplyChunk_FetchErrorBacksOffButNeverGivesUp(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	t.Cleanup(ts.Close)
	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	defer swapGapFillVars(1*time.Millisecond, 2, 2*time.Millisecond, 3)()
	now := time.Unix(0, 0)
	defer swapGapFillNow(func() time.Time { return now })()

	g := &gapFillState{}
	out := &bytes.Buffer{}
	lastSeq := 0
	stderr := captureStderr(t, func() {
		for seq := 2; seq <= 8; seq++ {
			now = now.Add(10 * time.Millisecond) // advance past the window each time
			lastSeq = applyChunk(ac, testPathID(t, "cmd"), lastSeq, ChunkEvent{Seq: seq, Content: fmt.Sprintf("c%d\n", seq)}, out, g)
		}
	})

	assert.Empty(t, g.skipped, "fetch errors never record a skip")
	assert.Equal(t, 0, lastSeq, "lastSeq stays behind the unfetchable hole")
	assert.Greater(t, g.noProgress, gapFillMaxNoProgress, "errors still back off past the give-up threshold")
	assert.Empty(t, out.String(), "no chunk delivered while the fetch keeps failing")
	assert.Contains(t, stderr, "failed to fetch missing chunks")
	assert.NotContains(t, stderr, "not arrived after", "fetch errors must not emit the give-up warning")
}

// Skipped seqs that got persisted late are recovered and printed at command
// end (out of order); no output is written for seqs still missing.
func TestRecoverSkippedChunks_RecoversLatePersistedSeq(t *testing.T) {
	var fetches atomic.Int32
	// seq 1 now exists (arrived late); seq 4 is still a permanent hole.
	ac := holeServer(t, 10, map[int]bool{4: true}, &fetches)

	g := &gapFillState{skipped: []int{1, 4}}
	out := &bytes.Buffer{}
	stderr := captureStderr(t, func() {
		g.recoverSkipped(ac, testPathID(t, "cmd"), out)
	})

	assert.Equal(t, "c1\n", out.String(), "recovered seq 1 printed; seq 4 stays missing")
	assert.Contains(t, stderr, "late chunk seq(s) [1] recovered at command end")
	assert.Contains(t, stderr, "chunk seq(s) [4] never arrived")
}

func TestRecoverSkippedChunks_NoopWhenNothingSkipped(t *testing.T) {
	t.Parallel()
	var fetches atomic.Int32
	ac := holeServer(t, 10, map[int]bool{}, &fetches)

	g := &gapFillState{}
	out := &bytes.Buffer{}
	g.recoverSkipped(ac, testPathID(t, "cmd"), out)

	assert.Equal(t, int32(0), fetches.Load(), "no skipped seqs means no recovery fetch")
	assert.Empty(t, out.String())
}

// A permanent gap that was never given up on mid-stream (command finished
// before the backoff limit) must be surfaced by the terminal drain, not
// silently jumped over.
func TestDrainRemainingChunks_WarnsOnPermanentGap(t *testing.T) {
	var fetches atomic.Int32
	ac := holeServer(t, 8, map[int]bool{5: true}, &fetches)

	out := &bytes.Buffer{}
	var lastSeq int
	stderr := captureStderr(t, func() {
		lastSeq = drainRemainingChunks(ac, testPathID(t, "cmd"), 4, out)
	})

	assert.Equal(t, 8, lastSeq)
	assert.Equal(t, "c6\nc7\nc8\n", out.String(), "seq 5 missing, 6-8 still delivered")
	assert.Contains(t, stderr, "chunk seq(s) [5] never arrived")
}

// A hostile/buggy server can set a chunk seq arbitrarily high; giveUpGap must
// not enumerate the whole hole (which would spin the CLI and grow g.skipped
// without bound), yet still deliver the chunks it did fetch and resume past it.
func TestGiveUpGap_BoundsHugeServerSeq(t *testing.T) {
	g := &gapFillState{}
	out := &bytes.Buffer{}
	nextSeq := 1 << 30 // far above maxGapWidth; would hang if enumerated seq-by-seq (fits 32-bit int)
	fetched := []Chunk{{Seq: 100, Content: "kept\n"}}

	var last int
	stderr := captureStderr(t, func() {
		last = g.giveUpGap(0, nextSeq, fetched, out)
	})

	assert.Equal(t, nextSeq-1, last, "resumes just before the live chunk")
	assert.Empty(t, g.skipped, "oversized gap is not enumerated into skipped")
	assert.Equal(t, "kept\n", out.String(), "persisted chunks in the gap are still delivered")
	assert.Contains(t, stderr, "gap too large to recover")
}

func TestGiveUpGap_BoundsCumulativeSkipped(t *testing.T) {
	defer swapMaxGapWidth(4)()

	g := &gapFillState{}
	out := &bytes.Buffer{}
	last := 0
	stderr := captureStderr(t, func() {
		for range 4 {
			next := last + 3 + 1 // gap of 3 seqs, each under maxGapWidth=4
			last = g.giveUpGap(last, next, nil, out)
		}
	})

	assert.Len(t, g.skipped, maxGapWidth)
	// Gap 1 is fully recorded (retryable), gap 2 fills the cap mid-gap (partial
	// retry), and later gaps must not claim a retry they won't get.
	assert.Contains(t, stderr, "will retry at command end")
	assert.Contains(t, stderr, "recorded 1 of 3 for retry at command end")
	assert.Contains(t, stderr, "skip budget exhausted, no retry")
}

// The terminal drain must bound its missing accumulator cumulatively too, while
// still delivering every chunk's content that the server did return.
func TestDrainRemainingChunks_BoundsCumulativeMissing(t *testing.T) {
	defer swapMaxGapWidth(2)()

	// Chunks at seq 3,6,9,12: the first 2-seq gap fills missing to the cap, then
	// the later gaps are summarized as truncated rather than enumerated.
	ac := chunkServer(t, []Chunk{
		{Seq: 3, Content: "c3\n"},
		{Seq: 6, Content: "c6\n"},
		{Seq: 9, Content: "c9\n"},
		{Seq: 12, Content: "c12\n"},
	})

	out := &bytes.Buffer{}
	var last int
	_ = captureStderr(t, func() {
		last = drainRemainingChunks(ac, testPathID(t, "cmd"), 0, out)
	})

	assert.Equal(t, 12, last)
	assert.Equal(t, "c3\nc6\nc9\nc12\n", out.String(), "all delivered chunks still printed")
}

func TestDrainRemainingChunks_BoundsHugeServerSeq(t *testing.T) {
	huge := 1 << 30 // far above maxGapWidth; fits 32-bit int so 386 builds compile
	ac := chunkServer(t, []Chunk{{Seq: huge, Content: "x\n"}})

	out := &bytes.Buffer{}
	var last int
	stderr := captureStderr(t, func() {
		last = drainRemainingChunks(ac, testPathID(t, "cmd"), 0, out)
	})

	assert.Equal(t, huge, last)
	assert.Equal(t, "x\n", out.String(), "the delivered chunk is still printed")
	assert.Contains(t, stderr, "never arrived")
}

// A sub-maxGapWidth gap can still hold thousands of seqs; warnings must
// collapse them to a range instead of dumping the full slice.
func TestFormatSeqs_CollapsesLargeLists(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "[3 5 7]", formatSeqs([]int{3, 5, 7}))

	seqs := make([]int, 1000)
	for i := range seqs {
		seqs[i] = i + 10
	}
	assert.Equal(t, "10..1009 (1000 seqs)", formatSeqs(seqs))
}

func TestDrainRemainingChunks_NoWarnWhenContiguous(t *testing.T) {
	var fetches atomic.Int32
	ac := holeServer(t, 6, map[int]bool{}, &fetches)

	out := &bytes.Buffer{}
	var lastSeq int
	stderr := captureStderr(t, func() {
		lastSeq = drainRemainingChunks(ac, testPathID(t, "cmd"), 2, out)
	})

	assert.Equal(t, 6, lastSeq)
	assert.Equal(t, "c3\nc4\nc5\nc6\n", out.String())
	assert.NotContains(t, stderr, "never arrived")
}

// lteCapturingServer serves results and records the seq__gte/seq__lte query
// params of the last request, so a caller can assert the fetch was bounded.
// bounds() is read after the fetch completes, so the plain vars need no lock.
func lteCapturingServer(t *testing.T, results []Chunk) (ac *client.AlpaconClient, bounds func() (gte, lte string)) {
	t.Helper()
	var gte, lte string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gte = r.URL.Query().Get("seq__gte")
		lte = r.URL.Query().Get("seq__lte")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(api.ListResponse[Chunk]{Count: len(results), Results: results})
	}))
	t.Cleanup(ts.Close)
	ac = &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	return ac, func() (string, string) { return gte, lte }
}

func TestApplyChunk_SendsSeqLteBound(t *testing.T) {
	t.Parallel()
	// Return the whole gap so applyChunk can advance contiguously.
	ac, bounds := lteCapturingServer(t, []Chunk{{Seq: 1, Content: "c1\n"}, {Seq: 2, Content: "c2\n"}})

	g := &gapFillState{}
	out := &bytes.Buffer{}
	// lastSeq=0, live chunk seq=3 -> gap [1,2], bounds seq__gte=1, seq__lte=2.
	_ = applyChunk(ac, testPathID(t, "cmd"), 0, ChunkEvent{Seq: 3, Content: "c3\n"}, out, g)

	gte, lte := bounds()
	assert.Equal(t, "1", gte)
	assert.Equal(t, "2", lte)
}

func TestRecoverSkippedChunks_SendsSeqLteBound(t *testing.T) {
	ac, bounds := lteCapturingServer(t, nil)

	g := &gapFillState{skipped: []int{1, 4}}
	out := &bytes.Buffer{}
	_ = captureStderr(t, func() {
		g.recoverSkipped(ac, testPathID(t, "cmd"), out)
	})

	gte, lte := bounds()
	assert.Equal(t, "1", gte)
	assert.Equal(t, "4", lte)
}

func TestApplyChunk_OldServerIgnoringSeqLte_OutputIdentical(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Old server: ignores seq__lte, returns everything from seq__gte on.
		from, _ := strconv.Atoi(r.URL.Query().Get("seq__gte"))
		var results []Chunk
		for s := from; s <= 5; s++ {
			results = append(results, Chunk{Seq: s, Content: fmt.Sprintf("c%d\n", s)})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(api.ListResponse[Chunk]{Count: len(results), Results: results})
	}))
	t.Cleanup(ts.Close)
	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	g := &gapFillState{}
	out := &bytes.Buffer{}
	// Gap [1,2] exposed by live chunk seq=3; server also returns 4,5 (ignored).
	lastSeq := applyChunk(ac, testPathID(t, "cmd"), 0, ChunkEvent{Seq: 3, Content: "c3\n"}, out, g)

	assert.Equal(t, 3, lastSeq, "advances only through the live chunk, not the extra tail")
	assert.Equal(t, "c1\nc2\nc3\n", out.String(), "extra tail beyond the bound is not emitted")
}

func TestRecoverSkippedChunks_OldServerIgnoringSeqLte_OutputIdentical(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Old server: ignores seq__lte, returns everything from seq__gte on.
		from, _ := strconv.Atoi(r.URL.Query().Get("seq__gte"))
		var results []Chunk
		for s := from; s <= 6; s++ {
			results = append(results, Chunk{Seq: s, Content: fmt.Sprintf("c%d\n", s)})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(api.ListResponse[Chunk]{Count: len(results), Results: results})
	}))
	t.Cleanup(ts.Close)
	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	g := &gapFillState{skipped: []int{1, 4}}
	out := &bytes.Buffer{}
	// Server returns 1..6 (ignoring seq__lte=4); only skipped 1 and 4 are emitted.
	_ = captureStderr(t, func() {
		g.recoverSkipped(ac, testPathID(t, "cmd"), out)
	})

	assert.Equal(t, "c1\nc4\n", out.String(), "only skipped seqs emitted, extra tail ignored")
}

func TestErrorFromDetails_RemoteCommandErrorCarriesCommandID(t *testing.T) {
	t.Parallel()
	exitCode := 1
	success := false
	details := EventDetails{
		Status:   "failed",
		Result:   "sudo: approval required",
		Success:  &success,
		ExitCode: &exitCode,
	}

	err := errorFromDetails(testPathID(t, "cmd-1"), details)

	var remoteErr *RemoteCommandError
	require.ErrorAs(t, err, &remoteErr)
	assert.Equal(t, "cmd-1", remoteErr.CommandID)
}

func TestGetCommandByID_ReadsSudoGrantFields(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"cmd-1","status":"failed","sudo_approval_request_id":"req-9","sudo_grant_status":"pending_approval"}`))
	}))
	defer ts.Close()
	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	details, err := GetCommandByID(ac, "cmd-1")

	require.NoError(t, err)
	require.NotNil(t, details.SudoGrantStatus)
	assert.Equal(t, "pending_approval", *details.SudoGrantStatus)
	require.NotNil(t, details.SudoApprovalRequestID)
	assert.Equal(t, "req-9", *details.SudoApprovalRequestID)
}

func TestGetCommandByID_MissingSudoFieldsStayNil(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"cmd-1","status":"failed"}`))
	}))
	defer ts.Close()
	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	details, err := GetCommandByID(ac, "cmd-1")

	require.NoError(t, err)
	assert.Nil(t, details.SudoGrantStatus)
	assert.Nil(t, details.SudoApprovalRequestID)
}

// TestRunCommandFallbackFromID_ChunkFetchFailure pins what the polling fallback
// owes the caller when the chunk store is the thing that failed. The warning
// this path prints first says the stream was lost; a successful command that
// then prints nothing and returns nil says the command produced no output.
func TestRunCommandFallbackFromID_ChunkFetchFailure(t *testing.T) {
	t.Parallel()
	const cmdID = "a1b2c3d4-1234-5678-abcd-000000000000"
	tests := []struct {
		name       string
		result     string
		success    bool
		wantOut    string
		wantErrMsg string
		wantRemote bool
	}{
		{
			name:       "a successful command with nothing to print",
			success:    true,
			wantErrMsg: "failed to read command output",
		},
		{
			name:    "a legacy result stands in for the chunks",
			result:  "legacy output\n",
			success: true,
			wantOut: "legacy output\n",
		},
		{
			name:       "the command's own failure outranks the read failure",
			wantRemote: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case strings.Contains(r.URL.Path, "/chunks/"):
						w.WriteHeader(http.StatusInternalServerError)
					case r.URL.Path == "/api/events/commands/"+cmdID+"/":
						w.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(w).Encode(map[string]any{
							"id": cmdID, "status": "completed", "success": tt.success,
							"exit_code": 0, "result": tt.result,
						})
					default:
						http.NotFound(w, r)
					}
				}))
				ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

				var out bytes.Buffer
				err := runCommandFallbackFromID(ac, testPathID(t, cmdID), &out, ExecutionTimeout(), CommandPollTick, nil, fmt.Errorf("websocket dial failed"))

				assert.Equal(t, tt.wantOut, out.String())
				switch {
				case tt.wantRemote:
					var remoteErr *RemoteCommandError
					require.ErrorAs(t, err, &remoteErr)
				case tt.wantErrMsg != "":
					require.Error(t, err)
					assert.Contains(t, err.Error(), tt.wantErrMsg)
				default:
					require.NoError(t, err)
				}
			})
		})
	}
}

func TestRunCommandFallbackFromIDNamesTheCheckedIDWhenTheServerEchoesAnUnusableOne(t *testing.T) {
	t.Parallel()
	const cmdID = "a1b2c3d4-1234-5678-abcd-000000000000"
	synctest.Test(t, func(t *testing.T) {
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.Contains(r.URL.Path, "/chunks/"):
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"count":0,"results":[]}`))
			case r.URL.Path == "/api/events/commands/"+cmdID+"/":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"..","status":"rejected"}`))
			default:
				http.NotFound(w, r)
			}
		}))
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

		err := runCommandFallbackFromID(ac, testPathID(t, cmdID), io.Discard, ExecutionTimeout(), CommandPollTick, nil, fmt.Errorf("websocket dial failed"))

		var rejected *CommandRejectedError
		require.ErrorAs(t, err, &rejected)
		assert.Equal(t, cmdID, rejected.CommandID)
	})
}

// A submission refused for MFA is retried once a second for minutes. The stream
// keeps its one connected listener across those refusals, so the whole wait
// opens a single event session, and the accepted submission still streams.
func TestCommandStream_RefusedSubmissionsShareOneSession(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var sessions, submits atomic.Int32
		stdoutBuf := &bytes.Buffer{}
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID:          "cmd-uuid",
			serverID:       "srv-uuid",
			wsChunks:       []ChunkEvent{{Seq: 0, Content: "hello\n"}},
			terminal:       EventDetails{Status: "completed", Success: new(true)},
			submitRefusals: 3,
			sessions:       &sessions,
			submits:        &submits,
		})

		stream := NewCommandStream(ac)
		defer stream.Close()
		for range 3 {
			err := stream.RunCommand("srv", "echo hi", "", "", nil, "", "", stdoutBuf)
			code, _ := utils.ParseErrorResponse(err)
			require.Equal(t, utils.AuthMFARequired, code, "got %v", err)
		}
		require.NoError(t, stream.RunCommand("srv", "echo hi", "", "", nil, "", "", stdoutBuf))

		assert.Equal(t, "hello\n", stdoutBuf.String())
		assert.Equal(t, int32(4), submits.Load())
		assert.Equal(t, int32(1), sessions.Load(), "one event session for the attempt and all its retries")
	})
}

func TestCommandStream_DoesNotRedialAListenerThatFailed(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var sessions, submits atomic.Int32
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID:          "cmd-uuid",
			serverID:       "srv-uuid",
			terminal:       EventDetails{Status: "completed", Success: new(true), Result: "hello\n"},
			submitRefusals: 1,
			// A 403 is fatal before the first subscribe, so the connect gives up at once.
			sessionStatus: http.StatusForbidden,
			sessions:      &sessions,
			submits:       &submits,
		})

		stream := NewCommandStream(ac)
		defer stream.Close()
		stdoutBuf := &bytes.Buffer{}
		err := stream.RunCommand("srv", "echo hi", "", "", nil, "", "", stdoutBuf)
		code, _ := utils.ParseErrorResponse(err)
		require.Equal(t, utils.AuthMFARequired, code, "got %v", err)
		sessionsAfterFirst := sessions.Load()

		require.NoError(t, stream.RunCommand("srv", "echo hi", "", "", nil, "", "", stdoutBuf))

		assert.Equal(t, "hello\n", stdoutBuf.String())
		assert.Equal(t, int32(2), submits.Load())
		assert.Equal(t, sessionsAfterFirst, sessions.Load(), "the failed listener must not be dialed again")
	})
}

func TestCommandCallsRefuseAPathTraversingIDBeforeAnyRequest(t *testing.T) {
	t.Parallel()
	const badID = "../../etc/test"
	tests := []struct {
		name string
		call func(ac *client.AlpaconClient) error
	}{
		{"AnswerPurposeDemand", func(ac *client.AlpaconClient) error { return AnswerPurposeDemand(ac, badID, "rotate logs") }},
		{"GetCommandByID", func(ac *client.AlpaconClient) error {
			_, err := GetCommandByID(ac, badID)
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := testutil.NewNoRequestServer(t)
			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

			err := tt.call(ac)

			require.ErrorIs(t, err, utils.ErrInvalidID)
		})
	}
}

func TestPostCommand_ReturnsOnlyAOneSegmentCommandID(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, id, want string }{
		{name: "padded_id", id: " cmd-1 ", want: "cmd-1"},
		{name: "parent_traversal", id: "../x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode([]CommandResponse{{ID: tc.id}})
			}))
			defer ts.Close()
			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

			created, err := postCommand(ac, "my-server", &CommandRequest{})

			if tc.want == "" {
				require.ErrorIs(t, err, api.ErrUnusableID)
				assert.Contains(t, err.Error(), "the server created the command")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, created.ID)
		})
	}
}

func TestStreamApprovedCommand_RefusesACommandIDThatIsNotOneSegment(t *testing.T) {
	t.Parallel()
	ts := testutil.NewNoRequestServer(t)
	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	err := StreamApprovedCommand(ac, &PendingApprovalError{CommandID: "../x"}, io.Discard, time.Second)

	require.ErrorIs(t, err, utils.ErrInvalidID)
}

func TestPendingCommandCarriesConsoleURL(t *testing.T) {
	t.Parallel()
	err := errorFromDetails(testPathID(t, "cmd-1"), EventDetails{Status: "awaiting_approval", ConsoleURL: "https://console.example/commands/1", WorkSession: &CommandWorkSession{ID: "ses-1"}})
	var pending *PendingApprovalError
	require.ErrorAs(t, err, &pending)
	assert.Equal(t, "https://console.example/commands/1", pending.ConsoleURL)
	assert.Equal(t, "ses-1", pending.WorkSessionID)
}

func TestRejectedCommandLocalSignal(t *testing.T) {
	for _, tc := range []struct {
		name      string
		rejection CommandRejectedError
		want      bool
	}{
		{"reviewer refusal", CommandRejectedError{Gate: "approval", Cause: RejectionCauseApprovalRejected}, true},
		{"expired flag", CommandRejectedError{Gate: "approval", Expired: true}, false},
		{"non-lapse cause overrides expired flag", CommandRejectedError{Gate: "approval", Expired: true, Cause: RejectionCauseApprovalRejected}, true},
		{"expired cause", CommandRejectedError{Gate: "approval", Cause: RejectionCauseApprovalExpired}, false},
		{"cancelled", CommandRejectedError{Gate: "approval", Cause: "approval_cancelled"}, false},
		{"rule changed", CommandRejectedError{Gate: "approval", Cause: RejectionCauseApprovalRuleChanged}, false},
		{"unknown gate", CommandRejectedError{Gate: "future_gate", Cause: RejectionCauseApprovalRejected}, true},
		{"network gate", CommandRejectedError{Gate: "network", Cause: RejectionCauseApprovalRejected}, true},
		{"plan gate", CommandRejectedError{Gate: "plan", Cause: RejectionCauseApprovalRejected}, true},
		{"without rejection metadata", *(&EventDetails{Status: "rejected"}).Rejection(), true},
		{"signature_invalid", *(&EventDetails{Status: "completed", CommandRejection: CommandRejection{RejectionCause: types.SentString{Value: RejectionCauseSignatureInvalid, Sent: true}}}).Rejection(), true},
		{"unsigned_file", *(&EventDetails{Status: "rejected", CommandRejection: CommandRejection{RejectionCause: types.SentString{Value: "unsigned_file", Sent: true}}}).Rejection(), true},
		{"account_bound_to_other_person", *(&EventDetails{Status: "rejected", CommandRejection: CommandRejection{RejectionCause: types.SentString{Value: "account_bound_to_other_person", Sent: true}}}).Rejection(), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			_, stderr := testutil.CaptureOutput(t, func() { utils.SignalRefusal(&tc.rejection) })
			state := filepath.Join(home, ".alpacon", "state", "signals.json")
			if tc.want {
				assert.Contains(t, stderr, "==== ALPACON: COMMAND DENIED ====")
				if tc.rejection.Gate == "" {
					assert.NotContains(t, stderr, "gate")
				}
				data, err := os.ReadFile(state)
				require.NoError(t, err)
				var signals map[string]any
				require.NoError(t, json.Unmarshal(data, &signals))
				assert.Contains(t, signals, "denied")
			} else {
				assert.Empty(t, stderr)
				assert.NoFileExists(t, state)
			}
		})
	}
}

func TestSuccessfulCommandWithPendingSudoApprovalSignals(t *testing.T) {
	for _, lane := range []string{"polling", "streaming"} {
		t.Run(lane, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			const output = "Alpacon denied this sudo command (SUDO_APPROVAL_REQUIRED).\n"
			pending := "pending_approval"
			details := EventDetails{
				ID: "cmd-1", Status: "completed", Success: new(true), ExitCode: new(0),
				Result: output, Line: "sudo id", Username: "alice",
				Server:      types.ServerSummary{Name: "my-server"},
				WorkSession: &CommandWorkSession{ID: "ses-1"}, SudoGrantStatus: &pending,
			}
			var out bytes.Buffer
			_, stderr := testutil.CaptureOutput(t, func() {
				synctest.Test(t, func(t *testing.T) {
					if lane == "streaming" {
						ac := newStreamingServers(t, streamingServerConfig{
							cmdID: "cmd-1", serverID: "srv-1", terminal: details,
							wsChunks: []ChunkEvent{{Seq: 0, Content: output}},
						})
						require.NoError(t, RunCommandStreaming(ac, "my-server", "sudo id", "alice", "", nil, "ses-1", "", &out))
						return
					}
					ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						if strings.Contains(r.URL.Path, "/chunks/") {
							_ = json.NewEncoder(w).Encode(api.ListResponse[Chunk]{})
							return
						}
						_ = json.NewEncoder(w).Encode(details)
					}))
					ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
					for range 2 {
						require.NoError(t, runCommandFallbackFromID(ac, testPathID(t, "cmd-1"), &out, ExecutionTimeout(), time.Millisecond, nil, errors.New("no stream")))
					}
				})
			})
			want := output
			if lane == "polling" {
				want += output
			}
			assert.Equal(t, want, out.String())
			banners := 1
			if lane == "polling" {
				banners = 2
			}
			assert.Equal(t, banners, strings.Count(stderr, "==== ALPACON: APPROVAL PENDING ===="))
			assert.Contains(t, stderr, "sudo on my-server as alice is waiting for approval. Session ses-1.")
		})
	}
}

func TestSignalAccountFromCommandDetails(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"rejected", "awaiting_approval", "failed"} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			success := false
			err := errorFromDetails(testPathID(t, "cmd-1"), EventDetails{Status: status, Username: "deploy", Success: &success})
			require.Error(t, err)
			var carrier interface{ LocalSignalAccount() string }
			require.ErrorAs(t, err, &carrier)
			assert.Equal(t, "deploy", carrier.LocalSignalAccount())
		})
	}
}

func TestGetEventListShowsRejectionInStatusCell(t *testing.T) {
	t.Parallel()
	rows := []string{
		`{"id":"1","status":"rejected","success":null,"rejection_cause":"risk_denied","rejection_gate":"risk","server":{"name":"prod"}}`,
		`{"id":"2","status":"rejected","success":null,"rejection_cause":null,"rejection_gate":null,"server":{"name":"prod"}}`,
		`{"id":"3","status":"rejected","success":null,"server":{"name":"prod"}}`,
		`{"id":"4","status":"completed","success":true,"rejection_cause":null,"rejection_gate":null,"server":{"name":"prod"}}`,
		`{"id":"5","status":"completed","success":false,"rejection_cause":"signature_invalid","rejection_gate":null,"server":{"name":"prod"}}`,
		`{"id":"6","status":"denied","success":null,"denial_code":"account_not_resolved","server":{"name":"prod"}}`,
		`{"id":"7","status":"denied","success":null,"rejection_cause":"risk_denied","server":{"name":"prod"}}`,
		`{"id":"8","status":"denied","success":null,"server":{"name":"prod"}}`,
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"count":8,"results":[` + strings.Join(rows, ",") + `]}`))
	}))
	defer ts.Close()
	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	list, err := GetEventList(ac, 10, "", "")

	require.NoError(t, err)
	require.Len(t, list, 8)
	assert.Equal(t, "rejected: risk_denied, gate risk", list[0].StatusCell)
	assert.Equal(t, "null", list[0].Status)
	assert.Equal(t, types.SentString{Value: "risk_denied", Sent: true}, list[0].RejectionCause)
	assert.Equal(t, types.SentString{Value: "risk", Sent: true}, list[0].RejectionGate)
	assert.Equal(t, "rejected: cause not recorded", list[1].StatusCell)
	assert.Equal(t, "null", list[1].Status)
	assert.Equal(t, "rejected: cause not recorded", list[2].StatusCell)
	assert.False(t, list[2].Reported())
	assert.Equal(t, "true", list[3].StatusCell)
	assert.Equal(t, "true", list[3].Status)
	assert.Equal(t, "rejected: signature_invalid", list[4].StatusCell)
	assert.Equal(t, "false", list[4].Status)
	assert.Equal(t, "denied: account_not_resolved", list[5].StatusCell)
	assert.Equal(t, types.SentString{Value: "account_not_resolved", Sent: true}, list[5].DenialCode)
	assert.Equal(t, "denied: risk_denied", list[6].StatusCell)
	assert.Equal(t, "denied: cause not recorded", list[7].StatusCell)
}

func TestEventAttributesJSONKeepsStatusAndSentNulls(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		row  EventAttributes
		want string
	}{
		{
			name: "rejected row keeps status and carries both fields",
			row: EventAttributes{
				Status:           "null",
				StatusCell:       "rejected: risk_denied, gate risk",
				CommandRejection: rejectionOf(types.SentString{Value: "risk_denied", Sent: true}, types.SentString{Value: "risk", Sent: true}),
			},
			want: `{"id":"","server":"","shell":"","command":"","result":"","status":"null","exit_code":null,"error_phase":null,"operator":"","requested_at":null,"rejection_cause":"risk_denied","rejection_gate":"risk"}`,
		},
		{
			name: "denied row keeps its denial code",
			row: EventAttributes{
				Status:     "null",
				StatusCell: "denied: account_not_resolved",
				DenialCode: types.SentString{Value: "account_not_resolved", Sent: true},
			},
			want: `{"id":"","server":"","shell":"","command":"","result":"","status":"null","exit_code":null,"error_phase":null,"operator":"","requested_at":null,"denial_code":"account_not_resolved"}`,
		},
		{
			name: "sent nulls stay null",
			row: EventAttributes{
				Status:           "true",
				StatusCell:       "true",
				CommandRejection: rejectionOf(types.SentString{Sent: true}, types.SentString{Sent: true}),
			},
			want: `{"id":"","server":"","shell":"","command":"","result":"","status":"true","exit_code":null,"error_phase":null,"operator":"","requested_at":null,"rejection_cause":null,"rejection_gate":null}`,
		},
		{
			name: "older server row has no rejection keys",
			row:  EventAttributes{Status: "false", StatusCell: "false"},
			want: `{"id":"","server":"","shell":"","command":"","result":"","status":"false","exit_code":null,"error_phase":null,"operator":"","requested_at":null}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw, err := json.Marshal(tc.row)
			require.NoError(t, err)
			assert.JSONEq(t, tc.want, string(raw))
		})
	}
}

func rejectionOf(cause, gate types.SentString) CommandRejection {
	return CommandRejection{RejectionCause: cause, RejectionGate: gate}
}

// TestEventAttributesTableKeepsItsColumns runs serially: PrintTable writes to os.Stdout.
func TestEventAttributesTableKeepsItsColumns(t *testing.T) {
	out := testutil.CaptureStdout(t, func() {
		assert.NoError(t, utils.PrintTable([]EventAttributes{{
			ID: "550e8400-e29b-41d4-a716-446655440000", Server: "prod", Shell: "bash", Command: "uptime", Result: utils.Truncate("ok", 70), Status: "null", StatusCell: "rejected: risk_denied, gate risk",
			Operator: "alice", RequestedAt: utils.NewTimestamp(time.Time{}, "now"),
			CommandRejection: CommandRejection{
				RejectionCause: types.SentString{Value: "risk_denied", Sent: true},
				RejectionGate:  types.SentString{Value: "risk", Sent: true},
			},
		}}))
	})

	header, _, _ := strings.Cut(out, "\n")
	assert.Equal(t, []string{"ID", "SERVER", "SHELL", "COMMAND", "RESULT", "STATUS", "OPERATOR", "REQUESTED", "AT"}, strings.Fields(header))
	assert.Contains(t, out, "550e8400-e29b-41d4-a716-446655440000")
	assert.Contains(t, out, "rejected: risk_denied, gate risk")
	assert.NotContains(t, out, "null")
	assert.NotContains(t, out, "REJECTION")
}

func TestDeniedCommandDoesNotPrintRefusalAsRemoteOutput(t *testing.T) {
	for _, tc := range []struct {
		name          string
		sessionStatus int
	}{{"stream", 0}, {"poll fallback", http.StatusInternalServerError}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var output bytes.Buffer
				var submissions atomic.Int32
				ac := newStreamingServers(t, streamingServerConfig{
					cmdID: "cmd-1", serverID: "srv-1", sessionStatus: tc.sessionStatus,
					terminal: EventDetails{Status: "denied", Result: "refused\x1b[2J\u202ehidden"},
					submits:  &submissions,
				})

				err := runCommandStreamingWithWriter(ac, "srv", "whoami", "", "", nil, "", "", &output)

				require.Error(t, err)
				assert.Empty(t, output.String(), "a refusal reason belongs in the sanitized error, not raw command output")
				assert.Equal(t, int32(1), submissions.Load(), "a refused command must not be resubmitted")
			})
		})
	}
}

func TestGetEventList_JSONKeepsCommandIDAndFailureDetail(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[
			{"id":"550e8400-e29b-41d4-a716-446655440000","line":"uptime","success":false,"exit_code":127,"error_phase":"exec"},
			{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","line":"uptime"}
		]}`))
	}))
	defer ts.Close()
	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

	events, err := GetEventList(ac, 2, "", "")

	require.NoError(t, err)
	body, err := json.Marshal(events)
	require.NoError(t, err)
	assert.JSONEq(t, `[
		{"id":"550e8400-e29b-41d4-a716-446655440000","server":"","shell":"","command":"uptime","result":"","status":"false","exit_code":127,"error_phase":"exec","operator":"","requested_at":null},
		{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","server":"","shell":"","command":"uptime","result":"","status":"null","exit_code":null,"error_phase":null,"operator":"","requested_at":null}
	]`, string(body))
}

func TestErrorFromDetails_StatusOnlyKeepsTheReportedExitCode(t *testing.T) {
	t.Parallel()

	err := errorFromDetails(testPathID(t, "cmd-9"), EventDetails{Status: "cancelled", ExitCode: new(23), Result: "partial"})

	var statusErr *CommandStatusError
	require.ErrorAs(t, err, &statusErr)
	assert.Equal(t, &CommandStatusError{Status: "cancelled", Output: "partial", ReportedExitCode: new(23)}, statusErr)
}

func TestWritePolledResult_PrintsTheMaskedResultOverRawChunks(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, result, want string
		wantChunkReads     int32
	}{
		{name: "result and chunks print the result", result: "token=****\n", want: "token=****\n"},
		{name: "no result prints the chunks", want: "token=s3cret\n", wantChunkReads: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var chunkReads atomic.Int32
			ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/events/commands/cmd-1/chunks/" {
					http.NotFound(w, r)
					return
				}
				chunkReads.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(api.ListResponse[Chunk]{Count: 1, Results: []Chunk{{Seq: 0, Content: "token=s3cret\n"}}})
			}))
			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
			var out bytes.Buffer

			err := writePolledResult(ac, testPathID(t, "cmd-1"), &out, EventDetails{Status: "completed", Success: new(true), Result: tt.result})

			require.NoError(t, err)
			assert.Equal(t, tt.want, out.String())
			assert.Equal(t, tt.wantChunkReads, chunkReads.Load())
		})
	}
}

type settlementRecorder struct {
	io.Writer
	settled []EventDetails
}

type unwrappingWriter struct{ w io.Writer }

func (r *settlementRecorder) CommandSettled(details EventDetails) {
	r.settled = append(r.settled, details)
}

func (u unwrappingWriter) Write(p []byte) (int, error) { return u.w.Write(p) }
func (u unwrappingWriter) Unwrap() io.Writer           { return u.w }

func TestNotifySettledReachesAnObserverBehindAWrappingWriter(t *testing.T) {
	t.Parallel()
	recorder := &settlementRecorder{Writer: io.Discard}
	details := EventDetails{Status: "completed"}

	notifySettled(unwrappingWriter{w: unwrappingWriter{w: recorder}}, details)

	assert.Equal(t, []EventDetails{details}, recorder.settled)
}

func TestStreamWaitsForDeliveryAfterApproval(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID: "cmd-1", serverID: "srv-1", wsFinFor: "cmd-1",
			heldPolls: 2, heldStatus: "error", heldFields: `,"verification_status":"approved"`,
			terminal: EventDetails{Status: "completed", Success: new(true), Result: "done"},
		})
		var out bytes.Buffer
		err := awaitStream(t, startStream(t, ac, "cmd-1", "srv-1", &out, false))
		require.NoError(t, err)
		assert.Equal(t, "done", out.String())
	})
}

func TestStreamReadsTheResultAtTheExecutionDeadline(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "500ms")
	for _, tc := range []struct {
		name      string
		approved  bool
		wantPosts int32
	}{
		{"no finish event", false, 1},
		{"approval setup uses the remaining wait", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				reads := newDetailReads()
				var posts atomic.Int32
				cfg := streamingServerConfig{
					cmdID: "cmd-1", serverID: "srv-1", submits: &posts, onDetail: reads.record,
					runningFor: 100 * time.Millisecond,
					terminal:   EventDetails{Status: "completed", Success: new(true), Result: "done"},
				}
				if tc.approved {
					cfg.runningPolls = 1
					cfg.runningFor = 0
					cfg.onSubscribe = func(kind, _ string) {
						if kind == string(EventTypeCommandOutput) {
							time.Sleep(500 * time.Millisecond)
						}
					}
				}
				ac := newStreamingServers(t, cfg)
				var out bytes.Buffer
				var err error
				if tc.approved {
					err = StreamApprovedCommand(ac, &PendingApprovalError{CommandID: cfg.cmdID}, &out, time.Minute)
				} else {
					err = RunCommandStreaming(ac, "srv", "uptime", "", "", nil, "", "", &out)
				}
				assert.Equal(t, tc.wantPosts, posts.Load())
				assert.Equal(t, []time.Duration{0, 500 * time.Millisecond}, reads.snapshot())
				require.NoError(t, err)
				assert.Equal(t, "done", out.String())
			})
		})
	}
}

func TestStreamWaitsForResultAfterAcknowledgementTimeout(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		approved  bool
		wantPosts int32
	}{
		{"fin before result", false, 1},
		{"approval setup", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var posts atomic.Int32
				cfg := streamingServerConfig{
					cmdID: "cmd-1", serverID: "srv-1", wsFinFor: "cmd-1", submits: &posts,
					completedBeforeSubscription: tc.approved,
					heldPolls:                   2, heldStatus: "stuck", heldFields: `,"error_phase":"agent_timeout"`,
					terminal: EventDetails{Status: "completed", Result: "done"},
				}
				ac := newStreamingServers(t, cfg)
				var out bytes.Buffer
				var err error
				if tc.approved {
					err = StreamApprovedCommand(ac, &PendingApprovalError{CommandID: cfg.cmdID}, &out, time.Minute)
				} else {
					err = RunCommandStreaming(ac, "srv", "uptime", "", "", nil, "", "", &out)
				}
				assert.Equal(t, tc.wantPosts, posts.Load())
				require.NoError(t, err)
				assert.Equal(t, "done", out.String())
			})
		})
	}
}

func TestWaitHintIsReadOnlyWhileTheCommandAwaitsApproval(t *testing.T) {
	t.Parallel()
	const hint = "Run the command on its own line first."
	for status, want := range map[string]string{"awaiting_approval": hint, "queued": "", "completed": "", "rejected": ""} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, want, EventDetails{Status: status, Hint: hint}.WaitHint())
		})
	}
}
