package event

import (
	"encoding/json"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWaitCommandFollowsAnApprovalAtTheHoldDeadlineToTheResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			status := "awaiting_approval"
			switch elapsed := time.Since(start); {
			case elapsed >= 600*time.Millisecond:
				status = "completed"
			case elapsed >= 250*time.Millisecond:
				status = "running"
			}
			_ = json.NewEncoder(w).Encode(EventDetails{Status: status})
		}))
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

		details, err := waitCommand(ac, testPathID(t, "cmd-1"), EventDetails{Status: "awaiting_approval"}, 250*time.Millisecond, 100*time.Millisecond, nil)

		require.NoError(t, err)
		assert.Equal(t, "completed", details.Status)
	})
}

func TestWaitCommandKeepsTheLastReadWhenTheHoldOutlastsTheTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"awaiting_approval","approval_lane":"assignee"}`))
		}))
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

		details, err := waitCommand(ac, testPathID(t, "cmd-1"), EventDetails{Status: "awaiting_approval"}, 250*time.Millisecond, 100*time.Millisecond, nil)

		var timeout *ClientTimeoutError
		require.ErrorAs(t, err, &timeout)
		assert.Equal(t, "awaiting_approval", details.Status)
		assert.Equal(t, ApprovalLaneAssignee, details.ApprovalLane, "the wait reports what it last read, not the read it started from")
	})
}

func TestWaitCommandWaitsOnARunLongerThanTheHoldTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			status := "running"
			if time.Since(start) >= 5*time.Second {
				status = "completed"
			}
			_ = json.NewEncoder(w).Encode(EventDetails{Status: status})
		}))
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

		details, err := waitCommand(ac, testPathID(t, "cmd-1"), EventDetails{Status: "running"}, 250*time.Millisecond, 100*time.Millisecond, nil)

		require.NoError(t, err)
		assert.Equal(t, "completed", details.Status)
	})
}

// A command already running has no hold left, so a --timeout shorter than one poll gap must not end it.
func TestWaitCommandIgnoresTheHoldTimeoutForACommandAlreadyRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"completed"}`))
		}))
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

		details, err := waitCommand(ac, testPathID(t, "cmd-1"), EventDetails{Status: "running"}, 50*time.Millisecond, 100*time.Millisecond, nil)

		require.NoError(t, err)
		assert.Equal(t, "completed", details.Status)
	})
}

// A run whose execution timeout ends before the first read still reports what was known, not an empty status.
func TestWaitCommandKeepsTheKnownRunWhenTheExecTimeoutEndsBeforeTheFirstRead(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "50ms")
	synctest.Test(t, func(t *testing.T) {
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"running"}`))
		}))
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

		details, err := waitCommand(ac, testPathID(t, "cmd-1"), EventDetails{Status: "running"}, time.Minute, 100*time.Millisecond, nil)

		var timeout *ClientTimeoutError
		require.ErrorAs(t, err, &timeout)
		assert.Equal(t, "running", details.Status)
	})
}

// A read that names no status is not the command's outcome, so it must not pass for the status known before it.
func TestWaitCommandFailsOnAReadWithNoStatus(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		known string
	}{
		{name: "running", known: "running"},
		{name: "held", known: "awaiting_approval"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{}`))
				}))
				ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

				details, err := waitCommand(ac, testPathID(t, "cmd-1"), EventDetails{Status: tc.known}, time.Minute, 100*time.Millisecond, nil)

				require.ErrorIs(t, err, ErrNoCommandStatus)
				assert.Equal(t, tc.known, details.Status)
			})
		})
	}
}

// ALPACON_EXEC_TIMEOUT bounds the run once: a command that keeps reading running must not renew it.
func TestWaitCommandEndsARunThatOutlastsTheExecTimeout(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "1s")
	for _, tc := range []struct {
		name  string
		known string
	}{
		{name: "already_running", known: "running"},
		{name: "approved_while_waiting", known: "awaiting_approval"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					status := "running"
					switch elapsed := time.Since(start); {
					case elapsed >= 10*time.Second:
						status = "completed"
					case elapsed < 100*time.Millisecond && tc.known != "running":
						status = tc.known
					}
					_ = json.NewEncoder(w).Encode(EventDetails{Status: status})
				}))
				ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

				details, err := waitCommand(ac, testPathID(t, "cmd-1"), EventDetails{Status: tc.known}, time.Minute, 100*time.Millisecond, nil)

				var timeout *ClientTimeoutError
				require.ErrorAs(t, err, &timeout)
				assert.Equal(t, "running", details.Status)
				assert.Less(t, time.Since(start), 3*time.Second)
			})
		})
	}
}

// A WorkSession refusal on the read after the hold times out is the answer, not a pending hold.
func TestWaitCommandReturnsAWorkSessionRefusalFromTheFinalRead(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if time.Since(start) >= 250*time.Millisecond {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"code":"work_session_required","source":"command","detail":"WorkSession required"}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":"awaiting_approval"}`))
		}))
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

		_, err := waitCommand(ac, testPathID(t, "cmd-1"), EventDetails{Status: "awaiting_approval"}, 250*time.Millisecond, 100*time.Millisecond, nil)

		require.Error(t, err)
		assert.True(t, utils.IsWorkSessionRefusal(err), "err: %v", err)
	})
}

func TestWaitCommandFailsOnARunWithNoStatusAfterTheApprovalDeadline(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var lateReads int
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case time.Since(start) < 250*time.Millisecond:
				_, _ = w.Write([]byte(`{"status":"awaiting_approval"}`))
			case lateReads == 0:
				lateReads++
				_, _ = w.Write([]byte(`{"status":"running"}`))
			default:
				_, _ = w.Write([]byte(`{}`))
			}
		}))
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

		details, err := waitCommand(ac, testPathID(t, "cmd-1"), EventDetails{Status: "awaiting_approval"}, 250*time.Millisecond, 100*time.Millisecond, nil)

		require.ErrorIs(t, err, ErrNoCommandStatus)
		assert.Equal(t, "running", details.Status)
	})
}
