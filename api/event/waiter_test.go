package event

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testWaitTimeout  = 3 * time.Second
	testShortTimeout = 100 * time.Millisecond
)

// holdOpen keeps the connection alive so the waiter stays in its select loop.
func holdOpen(conn *websocket.Conn, _ int32) {
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
	}
}

func newTestWaiter(t *testing.T, ts *testutil.PipeServer, opts WaitOptions) *Waiter {
	t.Helper()
	ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
	w := NewWaiter(ac, "work_session", "ws-uuid", opts)
	return w
}

func TestWaiter_CatchUpRunsOnlyAfterTheSubscriptionStands(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var subscribes atomic.Int32
		var catchUpSawSubscribes atomic.Int32

		ts, _, _ := newWatcherTestServer(t, alwaysCreated, alwaysUpgrade, func(n int32) int {
			subscribes.Store(n)
			return http.StatusCreated
		}, holdOpen)

		w := newTestWaiter(t, ts, WaitOptions{
			CatchUp: func(context.Context) (string, error) {
				catchUpSawSubscribes.Store(subscribes.Load())
				return "pending", nil
			},
			OK:      []string{"approved"},
			Fail:    []string{"rejected"},
			Timeout: testShortTimeout,
		})

		_, outcome, err := w.Wait()

		require.NoError(t, err)
		assert.Equal(t, OutcomeTimeout, outcome, "pending must not end the wait")
		// If catch-up ran before subscribing, an event published in between would be lost.
		assert.GreaterOrEqual(t, catchUpSawSubscribes.Load(), int32(1), "catch-up must run after the subscription stands")
	})
}

func TestWaiter_CatchUpDecidesWithoutAnEvent(t *testing.T) {
	t.Parallel()
	ts, _, _ := newWatcherTestServer(t, alwaysCreated, alwaysUpgrade, alwaysCreated, holdOpen)

	w := newTestWaiter(t, ts, WaitOptions{
		CatchUp: func(context.Context) (string, error) { return "approved", nil },
		OK:      []string{"approved"},
		Fail:    []string{"rejected"},
		Timeout: testWaitTimeout,
	})

	frame, outcome, err := w.Wait()

	require.NoError(t, err)
	assert.Equal(t, OutcomeMatched, outcome)

	var got map[string]any
	require.NoError(t, json.Unmarshal(frame, &got))
	assert.Equal(t, "work_session", got["event_type"])
	payload, ok := got["payload"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "approved", payload["sub_type"])
	// A server frame never carries source; it is how a consumer tells the two apart.
	assert.Equal(t, "catch_up", payload["source"])
}

func TestWaiter_ClassifiesFrameSubTypes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		subType string
		want    Outcome
	}{
		{name: "ok sub type", subType: "approved", want: OutcomeMatched},
		{name: "fail sub type", subType: "rejected", want: OutcomeFailed},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			frame := fmt.Sprintf(`{"event_type":"work_session","payload":{"sub_type":%q}}`, tt.subType)

			ts, _, _ := newWatcherTestServer(t, alwaysCreated, alwaysUpgrade, alwaysCreated, func(conn *websocket.Conn, _ int32) {
				_ = conn.WriteMessage(websocket.TextMessage, []byte(frame))
				holdOpen(conn, 0)
			})

			w := newTestWaiter(t, ts, WaitOptions{
				OK:      []string{"approved"},
				Fail:    []string{"rejected"},
				Timeout: testWaitTimeout,
			})

			got, outcome, err := w.Wait()

			require.NoError(t, err)
			assert.Equal(t, tt.want, outcome)
			assert.JSONEq(t, frame, string(got), "the frame must reach the caller verbatim")
		})
	}
}

func TestWaiter_IgnoresAnUnrelatedSubType(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ts, _, _ := newWatcherTestServer(t, alwaysCreated, alwaysUpgrade, alwaysCreated, func(conn *websocket.Conn, _ int32) {
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"event_type":"work_session","payload":{"sub_type":"extended"}}`))
			holdOpen(conn, 0)
		})

		w := newTestWaiter(t, ts, WaitOptions{
			OK:      []string{"approved"},
			Fail:    []string{"rejected"},
			Timeout: testShortTimeout,
		})

		_, outcome, err := w.Wait()

		require.NoError(t, err)
		assert.Equal(t, OutcomeTimeout, outcome, "a sub type in neither set must not end the wait")
	})
}

func TestWaiter_UnparseableFrameDoesNotEndTheWait(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ts, _, _ := newWatcherTestServer(t, alwaysCreated, alwaysUpgrade, alwaysCreated, func(conn *websocket.Conn, _ int32) {
			_ = conn.WriteMessage(websocket.TextMessage, []byte("not json at all"))
			holdOpen(conn, 0)
		})

		w := newTestWaiter(t, ts, WaitOptions{OK: []string{"approved"}, Timeout: testShortTimeout})

		_, outcome, err := w.Wait()

		require.NoError(t, err)
		assert.Equal(t, OutcomeTimeout, outcome)
	})
}

func TestWaiter_StopCancelsTheWait(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ts, _, _ := newWatcherTestServer(t, alwaysCreated, alwaysUpgrade, alwaysCreated, holdOpen)

		w := newTestWaiter(t, ts, WaitOptions{OK: []string{"approved"}, Timeout: time.Minute})

		connected := make(chan bool, 1)
		go func() {
			connected <- w.WaitConnected(testWaitTimeout)
			w.Stop()
		}()

		_, outcome, err := w.Wait()

		require.True(t, <-connected)
		require.NoError(t, err)
		assert.Equal(t, OutcomeCanceled, outcome)
	})
}

func TestWaiter_CatchUpErrorIsReportedButDoesNotEndTheWait(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ts, _, _ := newWatcherTestServer(t, alwaysCreated, alwaysUpgrade, alwaysCreated, holdOpen)

		w := newTestWaiter(t, ts, WaitOptions{
			CatchUp: func(context.Context) (string, error) { return "", errors.New("rest is down") },
			OK:      []string{"approved"},
			Timeout: testShortTimeout,
		})

		_, outcome, err := w.Wait()

		require.NoError(t, err)
		// The subscription already stands; a failed catch-up is not worth throwing it away.
		assert.Equal(t, OutcomeTimeout, outcome)

		select {
		case reported := <-w.CatchUpFailed():
			assert.Contains(t, reported.Error(), "rest is down")
		case <-time.After(testWaitTimeout):
			t.Fatal("a catch-up failure must be reported to the caller")
		}
	})
}

func TestWaiter_RejectedSubscriptionSurfacesTheServerMessage(t *testing.T) {
	t.Parallel()
	ts, _, _ := newWatcherTestServer(t, alwaysCreated, alwaysUpgrade, alwaysRejected, holdOpen)

	w := newTestWaiter(t, ts, WaitOptions{OK: []string{"approved"}, Timeout: testWaitTimeout})

	_, outcome, err := w.Wait()

	require.Error(t, err)
	assert.Equal(t, OutcomeError, outcome)
	assert.Contains(t, err.Error(), "failed to subscribe to work_session events")
}

func TestWaiter_ReconnectRerunsCatchUp(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var catchUps atomic.Int32

		ts, _, _ := newWatcherTestServer(t, alwaysCreated, alwaysUpgrade, alwaysCreated, func(conn *websocket.Conn, n int32) {
			if n == 1 {
				// Drop the first connection: the token is single-use, so the watcher
				// provisions a new session and re-subscribes.
				_ = conn.Close()
				return
			}
			holdOpen(conn, n)
		})

		w := newTestWaiter(t, ts, WaitOptions{
			CatchUp: func(context.Context) (string, error) {
				if catchUps.Add(1) == 1 {
					return "pending", nil
				}
				return "approved", nil
			},
			OK:      []string{"approved"},
			Timeout: testWaitTimeout,
		})

		_, outcome, err := w.Wait()

		require.NoError(t, err)
		// Events published during the outage are gone; re-running catch-up is the only recovery.
		assert.Equal(t, OutcomeMatched, outcome, "a reconnect must re-run catch-up")
		assert.Equal(t, int32(2), catchUps.Load())
	})
}

func TestWaiter_ReplacedCatchUpCannotEndTheWaitWithAWrongTarget(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var catchUps atomic.Int32
		replacementStarted := make(chan struct{})
		staleReturned := make(chan struct{})

		ts, _, _ := newWatcherTestServer(t, alwaysCreated, alwaysUpgrade, alwaysCreated, func(conn *websocket.Conn, n int32) {
			if n == 1 {
				_ = conn.Close()
				return
			}
			holdOpen(conn, n)
		})

		w := newTestWaiter(t, ts, WaitOptions{
			CatchUp: func(context.Context) (string, error) {
				if catchUps.Add(1) == 1 {
					// A response already read, whose ID check finishes after the reconnect replaced it.
					<-replacementStarted
					defer close(staleReturned)
					return "", ErrWrongTarget
				}
				close(replacementStarted)
				<-staleReturned
				time.Sleep(time.Second)
				return "approved", nil
			},
			OK:      []string{"approved"},
			Timeout: time.Minute,
		})

		_, outcome, err := w.Wait()

		require.NoError(t, err)
		assert.Equal(t, OutcomeMatched, outcome)
	})
}

func TestWaiter_QueuedReconnectSupersedesACatchUpResultReadyAtTheSameTime(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		read catchUpRead
	}{
		{"wrong target", catchUpRead{err: ErrWrongTarget}},
		{"undecided sub type", catchUpRead{subType: "pending"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var reads atomic.Int32
			w := NewWaiter(&client.AlpaconClient{}, "work_session", "ws-uuid", WaitOptions{
				CatchUp: func(context.Context) (string, error) { reads.Add(1); return "approved", nil },
				OK:      []string{"approved"},
				Fail:    []string{"rejected"},
			})
			w.reconnected <- struct{}{} // queued beside the old read's result, as the wait loop's select can find them
			var catchUp <-chan catchUpRead

			_, _, err, decided := w.takeCatchUp(tt.read, &catchUp)

			assert.False(t, decided, "a read made before the reconnect must not decide the wait")
			require.NoError(t, err)
			assert.False(t, w.CaughtUp())
			require.NotNil(t, catchUp)
			assert.Equal(t, catchUpRead{subType: "approved"}, <-catchUp)
			assert.Equal(t, int32(1), reads.Load())
		})
	}
}

func TestWaiter_DecidingCatchUpResultIsKeptDespiteAQueuedReconnect(t *testing.T) {
	t.Parallel()
	w := NewWaiter(&client.AlpaconClient{}, "work_session", "ws-uuid", WaitOptions{OK: []string{"approved"}, Fail: []string{"rejected"}})
	w.reconnected <- struct{}{} // the session may have moved on since, and the frame for this state is gone
	var catchUp <-chan catchUpRead

	_, outcome, err, decided := w.takeCatchUp(catchUpRead{subType: "rejected"}, &catchUp)

	assert.True(t, decided)
	require.NoError(t, err)
	assert.Equal(t, OutcomeFailed, outcome)
	assert.Nil(t, catchUp)
}

func TestWaiter_CatchUpResultDecidesWhenNoReconnectIsQueued(t *testing.T) {
	t.Parallel()
	w := NewWaiter(&client.AlpaconClient{}, "work_session", "ws-uuid", WaitOptions{OK: []string{"approved"}})
	var catchUp <-chan catchUpRead

	_, outcome, err, decided := w.takeCatchUp(catchUpRead{err: ErrWrongTarget}, &catchUp)

	assert.True(t, decided)
	assert.Equal(t, OutcomeError, outcome)
	require.ErrorIs(t, err, ErrWrongTarget)
	assert.Nil(t, catchUp, "no fresh read without a reconnect")
}

func TestWaiter_WaitReturnsOnlyOnceACatchUpStillInFlightHasStopped(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ts, _, _ := newWatcherTestServer(t, alwaysCreated, alwaysUpgrade, alwaysCreated, holdOpen)
		var finished atomic.Bool
		w := newTestWaiter(t, ts, WaitOptions{
			CatchUp: func(ctx context.Context) (string, error) {
				defer finished.Store(true)
				<-ctx.Done()            // a REST read the server never answers
				time.Sleep(time.Second) // and takes a moment to unwind once cancelled
				return "", ctx.Err()
			},
			OK:      []string{"approved"},
			Timeout: testShortTimeout,
		})

		_, outcome, err := w.Wait()

		require.NoError(t, err)
		assert.Equal(t, OutcomeTimeout, outcome)
		assert.True(t, finished.Load(), "the catch-up read must have stopped before Wait returns")
	})
}

func TestWaiter_StopDuringTheFirstSubscriptionCancelsTheWait(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		subscribing, release := make(chan struct{}), make(chan struct{})
		defer close(release) // a failed require must not leave the handler blocked in the bubble
		mux := http.NewServeMux()
		ts := testutil.NewPipeServer(t, mux)
		mux.HandleFunc("POST "+eventSessionsURL, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(EventSessionResponse{ID: "session", WebsocketURL: ts.WebsocketURL("/ws/"), ChannelID: "channel"})
		})
		mux.HandleFunc(eventSubscriptionsURL, func(http.ResponseWriter, *http.Request) {
			close(subscribing)
			<-release
		})
		upgrader := websocket.Upgrader{}
		mux.HandleFunc("/ws/", func(w http.ResponseWriter, r *http.Request) {
			if conn, err := upgrader.Upgrade(w, r, nil); err == nil {
				holdOpen(conn, 0)
			}
		})
		w := newTestWaiter(t, ts, WaitOptions{OK: []string{"approved"}, Timeout: testWaitTimeout})
		go func() { <-subscribing; w.Stop() }() // Ctrl+C while the first subscription is in flight

		_, outcome, err := w.Wait()

		require.NoError(t, err)
		assert.Equal(t, OutcomeCanceled, outcome)
		// Wait has joined the listener, so a cancelled subscription recorded as a refusal would show
		// here; whether Wait itself read it first is down to scheduling.
		require.NoError(t, w.Err())
	})
}

type statusError int

func (e statusError) Error() string       { return fmt.Sprintf("status %d", int(e)) }
func (e statusError) HTTPStatusCode() int { return int(e) }

func TestWaiter_CatchUpRetriesAFailureThatMayClearWithoutAReconnect(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
	}{
		{"service unavailable", statusError(http.StatusServiceUnavailable)},
		{"throttled", statusError(http.StatusTooManyRequests)},
		{"no response", errors.New("connection reset by peer")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var reads atomic.Int32
				ts, _, _ := newWatcherTestServer(t, alwaysCreated, alwaysUpgrade, alwaysCreated, holdOpen)
				w := newTestWaiter(t, ts, WaitOptions{
					CatchUp: func(context.Context) (string, error) {
						if reads.Add(1) < 3 {
							return "", tt.err
						}
						return "approved", nil
					},
					OK:      []string{"approved"},
					Timeout: time.Minute,
				})
				var notices atomic.Int32
				stop := make(chan struct{})
				go func() { // drains as the command's reporter does, so every notice sent is counted
					for {
						select {
						case <-w.CatchUpFailed():
							notices.Add(1)
						case <-stop:
							return
						}
					}
				}()

				_, outcome, err := w.Wait()
				synctest.Wait()
				close(stop)

				require.NoError(t, err)
				// The channel never drops, so a reconnect cannot be what reads the state again.
				assert.Equal(t, OutcomeMatched, outcome)
				assert.Equal(t, int32(3), reads.Load())
				assert.Equal(t, int32(1), notices.Load(), "a run of failures is reported once")
			})
		})
	}
}

func TestWaiter_CatchUpDoesNotRetryARefusal(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var reads atomic.Int32
		ts, _, _ := newWatcherTestServer(t, alwaysCreated, alwaysUpgrade, alwaysCreated, holdOpen)
		w := newTestWaiter(t, ts, WaitOptions{
			CatchUp: func(context.Context) (string, error) {
				reads.Add(1)
				return "", statusError(http.StatusNotFound)
			},
			OK:      []string{"approved"},
			Timeout: time.Minute,
		})

		_, outcome, err := w.Wait()

		require.NoError(t, err)
		assert.Equal(t, OutcomeTimeout, outcome)
		assert.Equal(t, int32(1), reads.Load())
		require.Len(t, w.CatchUpFailed(), 1)
		assert.Equal(t, statusError(http.StatusNotFound), <-w.CatchUpFailed())
	})
}

func TestWaiter_CaughtUpReportsWhetherTheCurrentCatchUpReadTheState(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		read func(n int32) (string, error)
		drop bool
		want bool
	}{
		{"read an undecided state", func(int32) (string, error) { return "pending", nil }, false, true},
		{"never read", func(int32) (string, error) { return "", statusError(http.StatusForbidden) }, false, false},
		{"a 200 with no status", func(int32) (string, error) { return "", nil }, false, false},
		{"read before a reconnect, not after", func(n int32) (string, error) {
			if n == 1 {
				return "pending", nil
			}
			return "", statusError(http.StatusForbidden)
		}, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var reads atomic.Int32
				ts, _, _ := newWatcherTestServer(t, alwaysCreated, alwaysUpgrade, alwaysCreated, func(conn *websocket.Conn, n int32) {
					if tt.drop && n == 1 {
						time.Sleep(time.Second) // let the first read land before the reconnect
						_ = conn.Close()
						return
					}
					holdOpen(conn, n)
				})
				w := newTestWaiter(t, ts, WaitOptions{
					CatchUp: func(context.Context) (string, error) { return tt.read(reads.Add(1)) },
					OK:      []string{"approved"},
					Timeout: time.Minute,
				})

				_, outcome, err := w.Wait()

				require.NoError(t, err)
				assert.Equal(t, OutcomeTimeout, outcome)
				assert.Equal(t, tt.want, w.CaughtUp())
				if tt.drop {
					assert.Equal(t, int32(2), reads.Load(), "the reconnect must have read again")
				}
			})
		})
	}
}

func TestWaiter_ARefusalAfterTransientFailuresReplacesTheNoticeNotYetTaken(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var reads atomic.Int32
		ts, _, _ := newWatcherTestServer(t, alwaysCreated, alwaysUpgrade, alwaysCreated, holdOpen)
		w := newTestWaiter(t, ts, WaitOptions{
			CatchUp: func(context.Context) (string, error) {
				if reads.Add(1) == 1 {
					return "", statusError(http.StatusServiceUnavailable)
				}
				return "", statusError(http.StatusForbidden)
			},
			OK:      []string{"approved"},
			Timeout: time.Minute,
		})

		_, outcome, err := w.Wait()

		require.NoError(t, err)
		assert.Equal(t, OutcomeTimeout, outcome)
		// Nobody took the 503 notice; the 403 that ended the reads is what the caller must see.
		require.Len(t, w.CatchUpFailed(), 1)
		assert.Equal(t, statusError(http.StatusForbidden), <-w.CatchUpFailed())
	})
}

func TestWaiter_UndecidedEndForgetsAReadFromBeforeAQueuedReconnect(t *testing.T) {
	t.Parallel()
	w := NewWaiter(&client.AlpaconClient{}, "work_session", "ws-uuid", WaitOptions{})
	w.caughtUp, w.lastSubType = true, "paused"
	w.reconnected <- struct{}{} // ready beside the timer, as the wait loop's select can find them

	_, outcome, err := w.undecided(OutcomeTimeout)

	require.NoError(t, err)
	assert.Equal(t, OutcomeTimeout, outcome)
	assert.False(t, w.CaughtUp())
	assert.Empty(t, w.LastSubType())
}

func TestWaiter_ReadOvertakenByAFrameDoesNotBecomeTheLastState(t *testing.T) {
	t.Parallel()
	w := NewWaiter(&client.AlpaconClient{}, "work_session", "ws-uuid", WaitOptions{OK: []string{"completed"}})
	w.lastSubType, w.framed = "resumed", true // the frame landed while the read was in flight
	var catchUp <-chan catchUpRead

	_, _, err, decided := w.takeCatchUp(catchUpRead{subType: "paused"}, &catchUp)

	require.NoError(t, err)
	assert.False(t, decided)
	assert.Equal(t, "resumed", w.LastSubType())
}

func TestWaiter_ReconnectForgetsTheStateSeenBefore(t *testing.T) {
	t.Parallel()
	w := NewWaiter(&client.AlpaconClient{}, "work_session", "ws-uuid", WaitOptions{})
	w.lastSubType, w.framed = "paused", true

	w.startCatchUp()

	assert.Empty(t, w.LastSubType())
	assert.False(t, w.framed)
}

func TestWaiter_StopDuringACatchUpBackoffReturnsAtOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ts, _, _ := newWatcherTestServer(t, alwaysCreated, alwaysUpgrade, alwaysCreated, holdOpen)
		w := newTestWaiter(t, ts, WaitOptions{
			CatchUp: func(context.Context) (string, error) { return "", statusError(http.StatusServiceUnavailable) },
			OK:      []string{"approved"},
			Timeout: time.Hour,
		})
		go func() {
			time.Sleep(1500 * time.Millisecond) // inside the second gap, which runs to the 3s mark
			w.Stop()
		}()
		start := time.Now()

		_, outcome, err := w.Wait()

		require.NoError(t, err)
		assert.Equal(t, OutcomeCanceled, outcome)
		assert.Less(t, time.Since(start), 2*time.Second, "Stop must cut the backoff short, not wait it out")
	})
}

func TestWaiter_ReconnectEndsThePreviousCatchUpsRetries(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		seen := map[context.Context]int{}
		var order []int
		ts, _, _ := newWatcherTestServer(t, alwaysCreated, alwaysUpgrade, alwaysCreated, func(conn *websocket.Conn, n int32) {
			if n == 1 {
				time.Sleep(1500 * time.Millisecond)
				_ = conn.Close()
				return
			}
			holdOpen(conn, n)
		})
		w := newTestWaiter(t, ts, WaitOptions{
			CatchUp: func(ctx context.Context) (string, error) {
				mu.Lock()
				id, ok := seen[ctx]
				if !ok {
					id = len(seen)
					seen[ctx] = id
				}
				order = append(order, id)
				mu.Unlock()
				return "", statusError(http.StatusServiceUnavailable)
			},
			OK:      []string{"approved"},
			Timeout: 20 * time.Second,
		})

		_, outcome, err := w.Wait()

		require.NoError(t, err)
		assert.Equal(t, OutcomeTimeout, outcome)
		mu.Lock()
		defer mu.Unlock()
		require.Len(t, seen, 2, "the reconnect must have started a second catch-up: %v", order)
		second := slices.Index(order, 1)
		assert.NotContains(t, order[second:], 0, "the first catch-up kept retrying after the reconnect: %v", order)
	})
}

func TestWaiter_LastSubTypeIsTheLatestStateSeen(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		frame string
		read  string
		want  string
	}{
		{"from a read", "", "paused", "paused"},
		{"a frame after the read", `{"event_type":"work_session","payload":{"sub_type":"paused"}}`, "pending", "paused"},
		{"nothing seen", "", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ts, _, _ := newWatcherTestServer(t, alwaysCreated, alwaysUpgrade, alwaysCreated, func(conn *websocket.Conn, n int32) {
					if tt.frame != "" {
						time.Sleep(time.Second) // after the read has landed
						_ = conn.WriteMessage(websocket.TextMessage, []byte(tt.frame))
					}
					holdOpen(conn, n)
				})
				w := newTestWaiter(t, ts, WaitOptions{
					CatchUp: func(context.Context) (string, error) { return tt.read, nil },
					OK:      []string{"approved"},
					Timeout: time.Minute,
				})

				_, outcome, err := w.Wait()

				require.NoError(t, err)
				assert.Equal(t, OutcomeTimeout, outcome)
				assert.Equal(t, tt.want, w.LastSubType())
			})
		})
	}
}
