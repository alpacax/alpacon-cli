package event

import (
	"encoding/json"
	"net/http"
	"sync/atomic"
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

func TestWaitCommandIgnoresTheHoldTimeoutForACommandAlreadyRunning(t *testing.T) {
	t.Parallel()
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

func TestWaitCommandKeepsWaitingWhenVerificationTurnsIntoAnApprovalHold(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		known string
		reads []string
	}{
		{name: "verifying_first", known: "verifying", reads: []string{"awaiting_approval", "awaiting_approval", "completed"}},
		{name: "verifying_during_the_hold", known: "awaiting_approval", reads: []string{"verifying", "awaiting_approval", "completed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var count atomic.Int64
				ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					status := tc.reads[min(int(count.Add(1)), len(tc.reads))-1]
					_ = json.NewEncoder(w).Encode(EventDetails{Status: status})
				}))
				ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

				details, err := waitCommand(ac, testPathID(t, "cmd-1"), EventDetails{Status: tc.known}, time.Minute, 100*time.Millisecond, nil)

				require.NoError(t, err)
				assert.Equal(t, "completed", details.Status)
			})
		})
	}
}

func TestWaitCommandFailsOnAnApprovalDeadlineReadWithNoStatus(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if time.Since(start) < 250*time.Millisecond {
				_, _ = w.Write([]byte(`{"status":"awaiting_approval"}`))
				return
			}
			_, _ = w.Write([]byte(`{}`))
		}))
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

		details, err := waitCommand(ac, testPathID(t, "cmd-1"), EventDetails{Status: "awaiting_approval"}, 250*time.Millisecond, 100*time.Millisecond, nil)

		require.ErrorIs(t, err, ErrNoCommandStatus)
		assert.Equal(t, "awaiting_approval", details.Status)
	})
}

func TestWaitCommandReadsTheHoldAgainWhenTheDeadlineEndsDuringVerification(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			status := "verifying"
			if time.Since(start) >= 250*time.Millisecond {
				status = "awaiting_approval"
			}
			_ = json.NewEncoder(w).Encode(EventDetails{Status: status})
		}))
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

		details, err := waitCommand(ac, testPathID(t, "cmd-1"), EventDetails{Status: "awaiting_approval"}, 250*time.Millisecond, 100*time.Millisecond, nil)

		var timeout *ClientTimeoutError
		require.ErrorAs(t, err, &timeout)
		assert.Equal(t, "awaiting_approval", details.Status)
	})
}

func TestWaitCommandFailsOnAnApprovalDeadlineReadThatIsRefused(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if time.Since(start) < 250*time.Millisecond {
				_, _ = w.Write([]byte(`{"status":"awaiting_approval"}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"detail":"Not found."}`))
		}))
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

		_, err := waitCommand(ac, testPathID(t, "cmd-1"), EventDetails{Status: "awaiting_approval"}, 250*time.Millisecond, 100*time.Millisecond, nil)

		require.Error(t, err)
		var timeout *ClientTimeoutError
		assert.NotErrorAs(t, err, &timeout)
		assert.Equal(t, http.StatusNotFound, utils.HTTPStatusCode(err))
	})
}

func TestWaitCommandKeepsTheApprovalDeadlineWhenTheFinalReadIsStillVerifying(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(EventDetails{Status: "verifying"})
		}))
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}

		details, err := waitCommand(ac, testPathID(t, "cmd-1"), EventDetails{Status: "verifying"}, 250*time.Millisecond, 100*time.Millisecond, nil)

		var timeout *ClientTimeoutError
		require.ErrorAs(t, err, &timeout)
		assert.Equal(t, "verifying", details.Status)
		assert.Less(t, time.Since(start), 2*time.Second)
	})
}

func TestWaitCommandDoesNotStartASecondRunWaitAfterTheRunDeadline(t *testing.T) {
	t.Setenv("ALPACON_EXEC_TIMEOUT", "1s")
	synctest.Test(t, func(t *testing.T) {
		var reads, deliveredAt, lateHandoffs atomic.Int64
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case reads.Add(1) == 1:
				deliveredAt.Store(time.Now().UnixNano())
				_, _ = w.Write([]byte(`{"status":"delivered"}`))
			case time.Since(time.Unix(0, deliveredAt.Load())) < time.Second, lateHandoffs.Add(1) == 1:
				_, _ = w.Write([]byte(`{"status":"error","verification_status":"approved"}`)) // rolled back, through the run deadline's read
			default: // the delivery retried after the run deadline
				_, _ = w.Write([]byte(`{"status":"running"}`))
			}
		}))
		ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
		start := time.Now()

		details, err := waitCommand(ac, testPathID(t, "cmd-1"), EventDetails{Status: "awaiting_approval"}, time.Minute, 100*time.Millisecond, nil)

		require.ErrorAs(t, err, new(*ClientTimeoutError))
		assert.Equal(t, "error", details.Status)
		assert.Less(t, time.Since(start), 2*time.Second, "one ALPACON_EXEC_TIMEOUT bounds the run")
	})
}
