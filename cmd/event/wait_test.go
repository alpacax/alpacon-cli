package event

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/gorilla/websocket"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateEventTargetAllowsOmittedTarget(t *testing.T) {
	t.Parallel()

	target, err := validateEventTarget("")

	require.NoError(t, err)
	assert.Empty(t, target)
}

func TestValidateEventTargetRejectsInvalidID(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		target string
	}{
		{name: "whitespace only", target: "   "},
		{name: "parent traversal", target: "../x"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := validateEventTarget(tc.target)

			require.ErrorIs(t, err, utils.ErrInvalidID)
			assert.Empty(t, got)
		})
	}
}

func TestValidateEventTargetReturnsTrimmedID(t *testing.T) {
	t.Parallel()

	target, err := validateEventTarget("  session-id  ")

	require.NoError(t, err)
	assert.Equal(t, "session-id", target)
}

func TestWaitAndWatch_RefuseWhatTheyCannotRun(t *testing.T) {
	t.Parallel()
	newCommands := map[string]func(func() (*client.AlpaconClient, error), *utils.IOStreams) *cobra.Command{opWait: newWaitCommand, opWatch: newWatchCommand}
	cases := []struct {
		name       string
		command    string
		args       []string
		wantCode   int
		wantLine   string
		wantClient bool
	}{
		{name: "wait invalid target", command: opWait, args: []string{"--type", "command", "--target", "../x"}, wantCode: utils.ExitCodeUsageError, wantLine: "invalid target ID"},
		{name: "watch invalid target", command: opWatch, args: []string{"--type", "command", "--target", "../x"}, wantCode: utils.ExitCodeUsageError, wantLine: "invalid target ID"},
		{name: "wait without a type", command: opWait, wantCode: utils.ExitCodeUsageError, wantLine: "--type is required."},
		{name: "watch without a type", command: opWatch, wantCode: utils.ExitCodeUsageError, wantLine: "--type is required."},
		{name: "wait with a blank until", command: opWait, args: []string{"--type", "work_session", "--until", " , "}, wantCode: utils.ExitCodeUsageError, wantLine: "--until needs at least one subtype."},
		{name: "wait with a zero timeout", command: opWait, args: []string{"--type", "work_session", "--timeout", "0s"}, wantCode: utils.ExitCodeUsageError, wantLine: "--timeout must be positive."},
		{name: "wait for an unknown type without until", command: opWait, args: []string{"--type", "notification"}, wantCode: utils.ExitCodeUsageError, wantLine: "--until is required for notification"},
		{name: "wait fail-fast on a type with no failure set", command: opWait, args: []string{"--type", "notification", "--until", "created", "--fail-fast"}, wantCode: utils.ExitCodeUsageError, wantLine: "--fail-fast needs a type with built-in failure subtypes"},
		{name: "wait without a client", command: opWait, args: []string{"--type", "work_session"}, wantCode: utils.ExitCodeGeneralError, wantLine: "Connection to Alpacon API failed: no client. Try logging in again.", wantClient: true},
		{name: "watch without a client", command: opWatch, args: []string{"--type", "work_session"}, wantCode: utils.ExitCodeGeneralError, wantLine: "Connection to Alpacon API failed: no client. Try logging in again.", wantClient: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			clientCalled := false
			newClient := func() (*client.AlpaconClient, error) {
				clientCalled = true
				return nil, errors.New("no client")
			}
			cmd := newCommands[tc.command](newClient, utils.Stdio)
			cmd.SetArgs(append([]string{}, tc.args...)) // never nil, or Cobra reads os.Args[1:]
			var stdout, stderr bytes.Buffer
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)

			err := cmd.Execute()

			exitErr, ok := errors.AsType[*utils.ExitError](err)
			require.True(t, ok, "want an ExitError, got %v", err)
			assert.Equal(t, tc.wantCode, exitErr.Code)
			assert.Equal(t, tc.wantClient, clientCalled)
			assert.Empty(t, stdout.String())
			assert.Empty(t, stderr.String(), "cobra must leave the failure to cmd.Execute")
			var printed bytes.Buffer
			utils.FprintExitError(&printed, exitErr)
			assert.Contains(t, printed.String(), tc.wantLine)
		})
	}
}

// Serial: it reads every goroutine's stack, so a parallel neighbor's runWait would count.
func TestRunWait_LeavesNoGoroutineBehindOnceItReturns(t *testing.T) {
	ts := newRejectingEventServer(t)
	newClient := func() (*client.AlpaconClient, error) {
		return &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}, nil
	}
	cmd := newWaitCommand(newClient, utils.Stdio)
	cmd.SetArgs([]string{"--type", "notification", "--until", "created", "--timeout", "5s"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})

	err := cmd.Execute()

	exitErr, ok := errors.AsType[*utils.ExitError](err)
	require.True(t, ok, "want an ExitError, got %v", err)
	assert.Equal(t, utils.ExitCodeGeneralError, exitErr.Code)
	assert.Empty(t, waitGoroutines(false), "joined before runWait returns")
	assert.Eventually(t, func() bool { return len(waitGoroutines(true)) == 0 }, 2*time.Second, 10*time.Millisecond,
		"the signal goroutine is still running")
}

func TestRunWait_JSONEndsARefusedWaitWithOneEnvelope(t *testing.T) {
	t.Parallel()
	const sessionID = "550e8400-e29b-41d4-a716-446655440000"
	ts := newEventServer(t, http.StatusCreated, `{}`)
	ts.Config.Handler.(*http.ServeMux).HandleFunc("GET /api/work-sessions/sessions/"+url.PathEscape(sessionID)+"/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"` + sessionID + `","status":"rejected"}`))
	})
	newClient := func() (*client.AlpaconClient, error) {
		return &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}, nil
	}

	stdout, stderr, code := cmdtest.RunJSON(func(ios *utils.IOStreams) *cobra.Command { return newWaitCommand(newClient, ios) },
		"--type", "work_session", "--target", sessionID, "--timeout", "30s")

	assert.Equal(t, utils.ExitCodeNotApproved, code)
	assert.Contains(t, stdout, "rejected")
	lines := strings.Split(strings.TrimRight(stderr, "\n"), "\n")
	require.Len(t, lines, 2, "want the waiting notice and one envelope: %q", stderr)
	assert.JSONEq(t, `{"ok":false,"exit_code":6,"error_code":"not_approved","message":"the wait ended on a work_session event in its failure set","context":{"operation":"wait"}}`, lines[1])
}

// newRejectingEventServer opens an event session and its WebSocket, then refuses the subscription,
// so Wait returns at once with the server's message.
func newRejectingEventServer(t *testing.T) *httptest.Server {
	t.Helper()
	return newEventServer(t, http.StatusBadRequest, `{"detail":"Invalid input."}`)
}

// newEventServer opens an event session and its WebSocket, then answers the subscription with status and body.
func newEventServer(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	return newPushingEventServer(t, status, body, nil)
}

func newPushingEventServer(t *testing.T, status int, body string, push <-chan string) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(eventMux(status, body, push))
	t.Cleanup(ts.Close)
	return ts
}

func eventMux(status int, body string, push <-chan string) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/events/sessions/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"id": "session", "websocket_url": "ws://" + r.Host + "/ws/", "channel_id": "channel"})
	})
	mux.HandleFunc("DELETE /api/events/sessions/{id}/", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/api/events/subscriptions/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	})
	upgrader := websocket.Upgrader{}
	mux.HandleFunc("/ws/", func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		closed := make(chan struct{})
		go func() {
			defer close(closed)
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		}()
		for {
			select {
			case <-closed:
				return
			case frame := <-push:
				_ = conn.WriteMessage(websocket.TextMessage, []byte(frame))
			}
		}
	})
	return mux
}

// waitGoroutines returns the stacks of live goroutines runWait started: with signal, the signal
// goroutine, which ends on its own once runWait returns; without, the reporter and every
// goroutine of the waiter, which runWait joins.
func waitGoroutines(signal bool) []string {
	buf := make([]byte, 1<<20)
	var found []string
	for g := range strings.SplitSeq(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
		isSignal := strings.Contains(g, "cmd/event.runWait.func") && !strings.Contains(g, "reportOutages")
		joined := strings.Contains(g, "cmd/event.reportOutages") || strings.Contains(g, "alpacon-cli/api/event.")
		if (signal && isSignal) || (!signal && joined) {
			found = append(found, g)
		}
	}
	return found
}

func TestRunWait_TimeoutOnATargetedSessionGivesTheSameAdviceWhateverTheRunSaw(t *testing.T) {
	t.Parallel()
	const sessionID = "550e8400-e29b-41d4-a716-446655440000"
	tests := []struct {
		name   string
		status int
		body   string
		until  string
	}{
		{"read pending", http.StatusOK, `{"id":"` + sessionID + `","status":"pending"}`, "activated,resumed"},
		{"read paused", http.StatusOK, `{"id":"` + sessionID + `","status":"paused"}`, "activated,resumed"},
		{"read paused waiting on a transition", http.StatusOK, `{"id":"` + sessionID + `","status":"paused"}`, "resumed"},
		{"read active waiting on completed", http.StatusOK, `{"id":"` + sessionID + `","status":"active"}`, "completed"},
		{"read keeps failing", http.StatusServiceUnavailable, `{"detail":"no"}`, "activated,resumed"},
		{"read refused", http.StatusForbidden, `{"detail":"no"}`, "activated,resumed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := newEventServer(t, http.StatusCreated, `{}`)
			ts.Config.Handler.(*http.ServeMux).HandleFunc("GET /api/work-sessions/sessions/"+sessionID+"/", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			})
			newClient := func() (*client.AlpaconClient, error) {
				return &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}, nil
			}

			stdout, _, code := cmdtest.RunJSON(func(ios *utils.IOStreams) *cobra.Command { return newWaitCommand(newClient, ios) },
				"--type", "work_session", "--target", sessionID, "--until", tt.until, "--timeout", "1s")

			assert.Equal(t, utils.ExitCodePendingApproval, code)
			assert.JSONEq(t, `{"ok":false,"status":"pending_approval","exit_code":4,"message":"Timed out after 1s with no matching work_session event. The outcome is still unknown.","context":{},"next_actions":[`+
				`{"description":"run alpacon work-session describe with the --target ID to see the session's current state: it may already be active or ended, and a paused session needs an authorized person to select Resume in the Alpacon web console before it can be used again. describe shows only the current state, not the changes the session went through to reach it"},`+
				`{"description":"if alpacon work-session describe shows the session has not ended, run the same command again, or raise --timeout, to wait for the next matching change. Events are not replayed: the new run sees a change made before it subscribes only through its current-state read, which finds the state the session is in, never a resume"}]}`, stdout)
		})
	}
}

func newSessionDetailServer(t *testing.T, sessionID, detail string, push <-chan string, served chan<- struct{}) *httptest.Server {
	t.Helper()
	ts := newPushingEventServer(t, http.StatusCreated, `{}`, push)
	ts.Config.Handler.(*http.ServeMux).HandleFunc("GET /api/work-sessions/sessions/"+url.PathEscape(sessionID)+"/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(detail))
		if served != nil {
			select {
			case served <- struct{}{}:
			default:
			}
		}
	})
	return ts
}

func TestRunWait_ResumeEndsAWaitThatStartedOnAPausedSession(t *testing.T) {
	t.Parallel()
	const sessionID = "550e8400-e29b-41d4-a716-446655440000"
	push := make(chan string, 1)
	served := make(chan struct{}, 1)
	ts := newSessionDetailServer(t, sessionID, `{"id":"`+sessionID+`","status":"paused"}`, push, served)
	go func() {
		<-served
		push <- `{"event_type":"work_session","payload":{"sub_type":"resumed"}}`
	}()
	newClient := func() (*client.AlpaconClient, error) {
		return &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}, nil
	}

	stdout, _, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command { return newWaitCommand(newClient, ios) },
		"--type", "work_session", "--target", sessionID, "--until", "activated,resumed", "--timeout", "30s")

	assert.Equal(t, 0, code)
	assert.Contains(t, stdout, "resumed")
}

func TestRunWait_CatchUpNamingAnotherSessionEndsTheWait(t *testing.T) {
	t.Parallel()
	const sessionID = "550e8400-e29b-41d4-a716-446655440000"
	const otherID = "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47"
	ts := newSessionDetailServer(t, sessionID, `{"id":"`+otherID+`","status":"active"}`, nil, nil)
	newClient := func() (*client.AlpaconClient, error) {
		return &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}, nil
	}

	stdout, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command { return newWaitCommand(newClient, ios) },
		"--type", "work_session", "--target", sessionID, "--until", "activated", "--timeout", "30s")

	assert.Equal(t, utils.ExitCodeGeneralError, code)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, `work session "`+otherID+`" instead of "`+sessionID+`"`)
}

func TestRunWait_CatchUpRetriesAFailedReadOnAHealthyChannel(t *testing.T) {
	t.Parallel()
	const sessionID = "550e8400-e29b-41d4-a716-446655440000"
	ts := newPushingEventServer(t, http.StatusCreated, `{}`, nil)
	var reads atomic.Int32
	ts.Config.Handler.(*http.ServeMux).HandleFunc("GET /api/work-sessions/sessions/"+sessionID+"/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if reads.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"detail":"try again"}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"` + sessionID + `","status":"active"}`))
	})
	newClient := func() (*client.AlpaconClient, error) {
		return &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}, nil
	}

	stdout, _, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command { return newWaitCommand(newClient, ios) },
		"--type", "work_session", "--target", sessionID, "--until", "activated,resumed", "--fail-fast", "--timeout", "10s")

	// The session activated before the subscription, so no frame will come: only a second read ends this.
	assert.Equal(t, 0, code)
	assert.Contains(t, stdout, "activated")
	assert.Equal(t, int32(2), reads.Load())
}

func TestRunWait_CatchUpMatchesATargetTheServerSpellsDifferently(t *testing.T) {
	t.Parallel()
	const sessionID = "550e8400-e29b-41d4-a716-446655440000"
	tests := []struct {
		name    string
		typedID string
	}{
		{"uppercase hex", "550E8400-E29B-41D4-A716-446655440000"},
		{"no hyphens", "550e8400e29b41d4a716446655440000"},
		{"urn prefix", "urn:uuid:550e8400-e29b-41d4-a716-446655440000"},
		{"braces", "{550e8400-e29b-41d4-a716-446655440000}"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := newSessionDetailServer(t, tt.typedID, `{"id":"`+sessionID+`","status":"active"}`, nil, nil)
			newClient := func() (*client.AlpaconClient, error) {
				return &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}, nil
			}

			_, _, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command { return newWaitCommand(newClient, ios) },
				"--type", "work_session", "--target", tt.typedID, "--until", "activated", "--timeout", "30s")

			assert.Equal(t, 0, code)
		})
	}
}

func TestRunWait_TimeoutWithoutCatchUpPointsAtTheSourceFirst(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		eventType string
		args      []string
	}{
		{"type with no state reader", "notification", []string{"--until", "created"}},
		{"work session with no target", "work_session", nil},
		{"type with no state reader and a target", "notification", []string{"--target", "550e8400-e29b-41d4-a716-446655440000", "--until", "created"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := newEventServer(t, http.StatusCreated, `{}`)
			newClient := func() (*client.AlpaconClient, error) {
				return &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}, nil
			}

			stdout, _, code := cmdtest.RunJSON(func(ios *utils.IOStreams) *cobra.Command { return newWaitCommand(newClient, ios) },
				append([]string{"--type", tt.eventType, "--timeout", "1s"}, tt.args...)...)

			// With no target or no state reader there is nothing to describe, so the source check is the whole guidance.
			assert.Equal(t, utils.ExitCodePendingApproval, code)
			assert.JSONEq(t, `{"ok":false,"status":"pending_approval","exit_code":4,"message":"Timed out after 1s with no matching `+tt.eventType+` event. The outcome is still unknown.","context":{},"next_actions":[{"description":"an event published before the next run starts is not delivered to it, so check its source for one first; then run the same command again to wait for later events, or raise --timeout"}]}`, stdout)
		})
	}
}

func TestRunWait_FailFastEndsAnUntilActivatedWaitOnARejectedSession(t *testing.T) {
	t.Parallel()
	const sessionID = "550e8400-e29b-41d4-a716-446655440000"
	ts := newSessionDetailServer(t, sessionID, `{"id":"`+sessionID+`","status":"rejected"}`, nil, nil)
	newClient := func() (*client.AlpaconClient, error) {
		return &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}, nil
	}

	_, _, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command { return newWaitCommand(newClient, ios) },
		"--type", "work_session", "--target", sessionID, "--until", "activated", "--fail-fast", "--timeout", "30s")

	assert.Equal(t, utils.ExitCodeNotApproved, code)
}

// slowWarningWriter records each write in order, holding a write that carries slow for delay first,
// as a terminal that blocks mid-warning would.
type slowWarningWriter struct {
	mu     sync.Mutex
	writes []string
	slow   string
	delay  time.Duration
}

func (w *slowWarningWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), w.slow) {
		time.Sleep(w.delay)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writes = append(w.writes, string(p))
	return len(p), nil
}

func TestRunWait_AWarningStillBeingWrittenFinishesBeforeTheTimeoutLine(t *testing.T) {
	t.Parallel()
	testutil.StartSignalLoop()
	synctest.Test(t, func(t *testing.T) {
		const sessionID = "550e8400-e29b-41d4-a716-446655440000"
		mux := eventMux(http.StatusCreated, `{}`, nil)
		mux.HandleFunc("GET /api/work-sessions/sessions/"+sessionID+"/", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"detail":"no"}`))
		})
		ts := testutil.NewPipeServer(t, mux)
		newClient := func() (*client.AlpaconClient, error) {
			return &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}, nil
		}
		ios, _, _ := utils.TestIOStreams()
		errOut := &slowWarningWriter{slow: "Could not read the current state", delay: 1500 * time.Millisecond}
		ios.ErrOut = errOut
		cmd := newWaitCommand(newClient, ios)
		cmd.SetArgs([]string{"--type", "work_session", "--target", sessionID, "--until", "activated,resumed", "--fail-fast", "--timeout", "1s"})
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)

		_ = cmd.Execute()
		time.Sleep(errOut.delay) // a warning the command did not wait for is recorded too, after the outcome

		errOut.mu.Lock()
		defer errOut.mu.Unlock()
		joined := strings.Join(errOut.writes, "")
		warning, timeout := strings.Index(joined, "Could not read the current state"), strings.Index(joined, "Timed out after")
		require.NotEqual(t, -1, warning, "%q", joined)
		require.NotEqual(t, -1, timeout, "%q", joined)
		assert.Less(t, warning, timeout, "the warning must land before the outcome: %q", joined)
	})
}

func TestWaitReportsRejectedEventInTableMode(t *testing.T) {
	t.Parallel()
	const id = "550e8400-e29b-41d4-a716-446655440000"
	const row = "\twork_session\trejected\t" + id + "\n"
	for _, tc := range []struct {
		name     string
		writeErr error
	}{
		{"written", nil},
		{"partial write", errors.New("disk full")},
		{"closed pipe", syscall.EPIPE},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts := newSessionDetailServer(t, id, `{"id":"`+id+`","status":"rejected"}`, nil, nil)
			stdout, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command {
				if tc.writeErr != nil {
					ios.Out = &testutil.LimitedOutput{Remaining: 2, Err: tc.writeErr}
				}
				return newWaitCommand(cmdtest.ClientFactory(ts), ios)
			}, "--type", "work_session", "--target", id, "--timeout", "5s")
			assert.Equal(t, utils.ExitCodeNotApproved, code, stderr)
			if tc.writeErr == nil {
				assert.Contains(t, stdout, row)
			}
			if tc.writeErr != nil && tc.writeErr != syscall.EPIPE {
				assert.Contains(t, stderr, "disk full")
				assert.Contains(t, stderr, row)
			} else {
				assert.NotContains(t, stderr, "rejected")
				assert.NotContains(t, stderr, "could not write")
			}
		})
	}
}

func TestWaitReportsOutputFailure(t *testing.T) {
	t.Parallel()
	const id = "550e8400-e29b-41d4-a716-446655440000"
	for _, tc := range []struct {
		status string
		code   int
	}{
		{"active", 1},
		{"rejected", 6},
	} {
		t.Run(tc.status, func(t *testing.T) {
			t.Parallel()
			ts := newSessionDetailServer(t, id, `{"id":"`+id+`","status":"`+tc.status+`"}`, nil, nil)
			_, stderr, code := cmdtest.RunJSON(func(ios *utils.IOStreams) *cobra.Command {
				ios.Out = &testutil.LimitedOutput{Remaining: 2, Err: errors.New("disk full")}
				return newWaitCommand(cmdtest.ClientFactory(ts), ios)
			}, "--type", "work_session", "--target", id, "--timeout", "5s")
			assert.Equal(t, tc.code, code, stderr)
			lines := strings.Split(strings.TrimSpace(stderr), "\n")
			var envelope utils.JSONErrorEnvelope[map[string]any]
			require.NoError(t, json.Unmarshal([]byte(lines[len(lines)-1]), &envelope), stderr)
			assert.Contains(t, envelope.Message, "disk full")
			if tc.code == 6 {
				assert.Equal(t, "not_approved", envelope.ErrorCode)
			}
		})
	}
}
