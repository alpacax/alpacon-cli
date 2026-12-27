package event

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// blockAfterDrop serves one event connection, drops it once drop closes, and answers every later
// request with a 403 body. later counts those requests.
func blockAfterDrop(t *testing.T, body string, drop <-chan struct{}) (ac *client.AlpaconClient, later *atomic.Int32) {
	t.Helper()
	var dropped atomic.Bool
	later = new(atomic.Int32)
	upgrader := websocket.Upgrader{}
	mux := http.NewServeMux()
	ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !dropped.Load() {
			mux.ServeHTTP(w, r)
			return
		}
		if r.Method == http.MethodDelete { // the closed session's own cleanup
			w.WriteHeader(http.StatusNoContent)
			return
		}
		later.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(body))
	}))
	mux.HandleFunc("POST "+eventSessionsURL, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(EventSessionResponse{ID: "session", WebsocketURL: ts.WebsocketURL("/ws/"), ChannelID: "channel"})
	})
	mux.HandleFunc("DELETE "+eventSessionsURL+"{id}/", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc(eventSubscriptionsURL, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"sub"}`))
	})
	mux.HandleFunc("POST "+sudoGrantsURL+"{id}/verify/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(sudoMFARefusal))
	})
	mux.HandleFunc("/api/servers/servers/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"server-id"}]}`))
	})
	mux.HandleFunc("/api/auth0/mfa/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"mfa_url":"https://example.com/mfa"}`))
	})
	mux.HandleFunc("/ws/", func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		<-drop
		dropped.Store(true)
		_ = conn.Close()
	})
	return pipeSudoClient(ts), later
}

const longEnoughForManyReconnects = 5 * time.Minute

func TestWatcher_ABlockedAgentEndsTheReconnectLoop(t *testing.T) {
	t.Parallel()
	for _, body := range []string{testutil.AgentBlockedBody, testutil.WorkspaceAgentsBlockedBody} {
		synctest.Test(t, func(t *testing.T) {
			drop := make(chan struct{})
			ac, later := blockAfterDrop(t, body, drop)
			w := NewWatcher(ac, "work_session", "ws-uuid")
			w.Start()
			defer w.Close()
			require.True(t, w.WaitConnected(3*time.Second))
			close(drop)

			select {
			case <-w.Done():
			case <-time.After(longEnoughForManyReconnects):
				t.Fatal("the watcher kept reconnecting")
			}

			assert.True(t, utils.IsAgentBlocked(w.Err()), "%v", w.Err())
			assert.Empty(t, w.ReconnectFailed(), "the refusal is the outcome, not an outage notice")
			assert.Equal(t, int32(1), later.Load())
		})
	}
}

func TestWatcher_AnotherRefusalKeepsReconnecting(t *testing.T) {
	t.Parallel()
	for name, body := range testutil.OtherForbiddenBodies {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				drop := make(chan struct{})
				ac, later := blockAfterDrop(t, body, drop)
				w := NewWatcher(ac, "work_session", "ws-uuid")
				w.Start()
				defer w.Close()
				require.True(t, w.WaitConnected(3*time.Second))
				close(drop)

				time.Sleep(longEnoughForManyReconnects)

				require.NoError(t, w.Err())
				assert.Len(t, w.ReconnectFailed(), 1)
				assert.Greater(t, later.Load(), int32(1))
			})
		})
	}
}

func TestWaiter_ABlockedAgentEndsTheWait(t *testing.T) {
	t.Parallel()
	refusal := func(ac *client.AlpaconClient) error {
		_, err := ac.SendGetRequest("/api/work-sessions/sessions/")
		return err
	}
	tests := []struct {
		name    string
		catchUp bool
	}{{name: "while reconnecting"}, {name: "on the state read", catchUp: true}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				drop := make(chan struct{})
				opts := WaitOptions{OK: []string{"approved"}, Timeout: time.Hour}
				ac, later := blockAfterDrop(t, testutil.AgentBlockedBody, drop)
				if tt.catchUp {
					blocked := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(*http.Request) (int, string) {
						return http.StatusForbidden, testutil.AgentBlockedBody
					})}
					opts.CatchUp = func(context.Context) (string, error) { return "", refusal(blocked) }
					defer close(drop)
				} else {
					close(drop)
				}

				started := time.Now()
				_, outcome, err := NewWaiter(ac, "work_session", "ws-uuid", opts).Wait()

				assert.Equal(t, OutcomeError, outcome)
				assert.True(t, utils.IsAgentBlocked(err), "%v", err)
				assert.Less(t, time.Since(started), time.Minute)
				assert.LessOrEqual(t, later.Load(), int32(1))
			})
		})
	}
}

// Serial: the notice goes to the process's stderr.
func TestSudoListener_ABlockedAgentEndsTheReconnectLoop(t *testing.T) {
	var later *atomic.Int32
	_, stderr := testutil.CaptureOutput(t, func() {
		synctest.Test(t, func(t *testing.T) {
			drop := make(chan struct{})
			var ac *client.AlpaconClient
			ac, later = blockAfterDrop(t, testutil.AgentBlockedBody, drop)
			sl := startOutageListener(t, ac)
			require.True(t, sl.WaitConnected(3*time.Second))
			close(drop)

			select {
			case <-sl.stopped:
			case <-time.After(longEnoughForManyReconnects):
				t.Fatal("the listener kept reconnecting")
			}
			assert.True(t, utils.IsAgentBlocked(sl.Err()), "%v", sl.Err())
		})
	})

	assert.Equal(t, int32(1), later.Load())
	assert.Empty(t, stderr, "the terminal the listener serves reports the refusal")
}

// Serial: the notice goes to the process's stderr.
func TestSudoListener_AnotherRefusalKeepsReconnecting(t *testing.T) {
	for name, body := range testutil.OtherForbiddenBodies {
		t.Run(name, func(t *testing.T) {
			var later *atomic.Int32
			_, stderr := testutil.CaptureOutput(t, func() {
				synctest.Test(t, func(t *testing.T) {
					drop := make(chan struct{})
					var ac *client.AlpaconClient
					ac, later = blockAfterDrop(t, body, drop)
					sl := startOutageListener(t, ac)
					require.True(t, sl.WaitConnected(3*time.Second))
					close(drop)
					time.Sleep(longEnoughForManyReconnects)
				})
			})

			assert.Greater(t, later.Load(), int32(1))
			assert.Equal(t, 1, strings.Count(stderr, sudoOutageWarning))
		})
	}
}

// Serial: the notice goes to the process's stderr.
func TestSudoListener_ABlockedVerificationStopsTheListener(t *testing.T) {
	for name, tt := range map[string]struct {
		body    string
		stopped bool
	}{
		"blocked": {body: testutil.AgentBlockedBody, stopped: true},
		"refused": {body: testutil.OtherForbiddenBodies["role gate"]},
	} {
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			sl := NewSudoListener(&client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(*http.Request) (int, string) {
				requests.Add(1)
				return http.StatusForbidden, tt.body
			})}, "my-server", "session-1")
			defer sl.Stop()
			var event sudoMFAEvent
			event.Payload.SudoGrantID = "grant-1"

			_, stderr := testutil.CaptureOutput(t, func() { sl.handleSudoMFA(event) })

			assert.Equal(t, int32(1), requests.Load())
			select {
			case <-sl.done:
				assert.True(t, tt.stopped, "another refusal must leave the listener running")
			default:
				assert.False(t, tt.stopped, "the listener kept running")
			}
			assert.Equal(t, tt.stopped, stderr == "", "stderr: %q", stderr)
		})
	}
}

// Serial: the notices go to the process's stderr.
func TestSudoListener_ABlockOnTheReconnectEndsTheMFAWaitSilently(t *testing.T) {
	t.Setenv("ALPACON_NO_BROWSER", "1")
	_, stderr := testutil.CaptureOutput(t, func() {
		synctest.Test(t, func(t *testing.T) {
			drop := make(chan struct{})
			ac, _ := blockAfterDrop(t, testutil.WorkspaceAgentsBlockedBody, drop)
			ac.WorkspaceName = "my-workspace"
			sl := startOutageListener(t, ac)
			sl.pollInterval = time.Hour // so that only the reconnect meets the block
			sl.pollTimeout = 2 * time.Hour
			require.True(t, sl.WaitConnected(3*time.Second))
			waited := make(chan struct{})
			go func() {
				defer close(waited)
				sl.handleSudoMFA(grantEvent())
			}()
			synctest.Wait()

			close(drop)
			<-waited

			assert.True(t, utils.IsAgentBlocked(sl.Err()), "%v", sl.Err())
		})
	})

	assert.Contains(t, stderr, "https://example.com/mfa", "the wait never started")
	assert.NotContains(t, stderr, "re-run")
	assert.NotContains(t, stderr, "timed out")
}

func TestCommandOutputListener_ABlockedAgentEndsTheReconnectLoop(t *testing.T) {
	t.Parallel()
	for name, body := range testutil.OtherForbiddenBodies {
		t.Run("not on "+name, func(t *testing.T) {
			t.Parallel()
			assert.Greater(t, commandOutputReconnects(t, body, false), int32(1))
		})
	}
	assert.Equal(t, int32(1), commandOutputReconnects(t, testutil.AgentBlockedBody, true))
	assert.Equal(t, int32(1), commandOutputReconnects(t, testutil.WorkspaceAgentsBlockedBody, true))
}

func commandOutputReconnects(t *testing.T, body string, ends bool) (requests int32) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		drop := make(chan struct{})
		ac, later := blockAfterDrop(t, body, drop)
		l := NewCommandOutputListener(ac)
		l.Start()
		defer l.Stop()
		require.True(t, l.WaitConnected(3*time.Second))
		require.NoError(t, l.subscribeTo("cmd-1", "srv-1"))
		close(drop)

		time.Sleep(longEnoughForManyReconnects)

		select {
		case <-l.done:
			assert.True(t, ends, "the listener stopped")
			assert.True(t, utils.IsAgentBlocked(l.Err()), "%v", l.Err())
		default:
			assert.False(t, ends, "the listener kept reconnecting")
		}
		requests = later.Load()
	})
	return requests
}

func TestRunCommandFallback_ABlockedAgentSubmitsNothing(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(*http.Request) (int, string) {
		requests.Add(1)
		return http.StatusForbidden, testutil.AgentBlockedBody
	})}
	_, cause := ac.SendGetRequest("/api/servers/servers/")

	err := runCommandFallback(&client.AlpaconClient{}, func() (CommandResponse, error) {
		t.Error("a blocked agent's command was submitted")
		return CommandResponse{}, nil
	}, io.Discard, time.Millisecond, cause)

	assert.True(t, utils.IsAgentBlocked(err), "%v", err)
	assert.Equal(t, int32(1), requests.Load())
}

func TestRunCommandFallbackFromID_ARefusalEndsThePoll(t *testing.T) {
	t.Parallel()
	bodies := map[string]string{"blocked": testutil.AgentBlockedBody}
	maps.Copy(bodies, testutil.OtherForbiddenBodies)
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var requests atomic.Int32
			ac := &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(*http.Request) (int, string) {
				requests.Add(1)
				return http.StatusForbidden, body
			})}

			err := runCommandFallbackFromID(ac, testPathID(t, "550e8400-e29b-41d4-a716-446655440000"), io.Discard, time.Minute, time.Millisecond, nil, nil)

			var poll *CommandPollError
			require.ErrorAs(t, err, &poll)
			assert.Equal(t, name == "blocked", utils.IsAgentBlocked(err))
			assert.Equal(t, int32(1), requests.Load())
		})
	}
}

func TestBlockTermination(t *testing.T) {
	t.Parallel()
	const sentence = "Command terminated because this AI agent was blocked. Stop and tell the person you are working for; do not retry."
	assert.Equal(t, sentence, BlockTermination("terminated", "agent_blocked"))
	assert.Empty(t, BlockTermination("terminated", ""))
	assert.Empty(t, BlockTermination("terminated", "work_session_revoked"))
	assert.Empty(t, BlockTermination("agent_timeout", "agent_blocked"))
}

// A gap fill and the first read of stored chunks both run while the command does. The poll's next
// status read is a tick away, so only the refused chunk read can end the run at once.
func TestStreamSubscribed_ABlockOnAChunkReadEndsTheRunAtOnce(t *testing.T) {
	t.Parallel()
	bodies := map[string]string{"blocked": testutil.AgentBlockedBody, "workspace blocked": testutil.WorkspaceAgentsBlockedBody}
	maps.Copy(bodies, testutil.OtherForbiddenBodies)
	for name, body := range bodies {
		for read, refuses := range map[string]func(url.Values) bool{
			"gap fill":      func(q url.Values) bool { return q.Has("seq__lte") },
			"stored chunks": func(q url.Values) bool { return !q.Has("seq__lte") },
		} {
			t.Run(name+"/"+read, func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					ac := newStreamingServers(t, streamingServerConfig{
						cmdID:         "cmd-uuid",
						serverID:      "srv-uuid",
						wsChunks:      []ChunkEvent{{Seq: 0, Content: "s0\n"}, {Seq: 3, Content: "s3\n"}},
						chunkRefusal:  body,
						refusesChunks: refuses,
						runningFor:    time.Minute,
						terminal:      EventDetails{Status: "completed", Success: new(true)},
					})

					start := time.Now()
					err := awaitStream(t, startStream(t, ac, "cmd-uuid", "srv-uuid", io.Discard, false))

					if !strings.Contains(name, "blocked") {
						require.NoError(t, err)
						assert.GreaterOrEqual(t, time.Since(start), time.Minute, "another refusal leaves the run to its end")
						return
					}
					assert.True(t, utils.IsAgentBlocked(err), "%v", err)
					var failure *CommandPollError
					require.ErrorAs(t, err, &failure)
					assert.Equal(t, "cmd-uuid", failure.CommandID)
					assert.Less(t, time.Since(start), streamPollTick)
				})
			})
		}
	}
}

// The fin's read of the exit state stalls, and the poll's next read is refused.
func TestStreamSubscribed_ABlockEndsAStalledExitRead(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var refused time.Time
		ac := newStreamingServers(t, streamingServerConfig{
			cmdID:      "cmd-uuid",
			serverID:   "srv-uuid",
			wsFinFor:   "cmd-uuid",
			runningFor: streamPollTick / 2,
			answersDetail: func(n int, w http.ResponseWriter, r *http.Request) bool {
				switch n {
				case 1: // the poll's first read
					return false
				case 2:
					<-r.Context().Done()
				default:
					refused = time.Now()
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(testutil.AgentBlockedBody))
				}
				return true
			},
		})

		err := awaitStream(t, startStream(t, ac, "cmd-uuid", "srv-uuid", io.Discard, false))

		assert.True(t, utils.IsAgentBlocked(err), "%v", err)
		var failure *CommandPollError
		require.ErrorAs(t, err, &failure)
		assert.Equal(t, "cmd-uuid", failure.CommandID)
		assert.Zero(t, time.Since(refused), "the run outlived the refusal")
	})
}
