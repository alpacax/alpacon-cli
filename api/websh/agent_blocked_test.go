package websh

import (
	"context"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRedial_KeepsTheRefusalOfABlockedAgent(t *testing.T) {
	t.Parallel()
	redialAgainst := func(t *testing.T, body string) error {
		t.Helper()
		var attempts atomic.Int32
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			attempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(ts.Close)
		wsClient := newTestReconnectClient(ts.URL)

		assert.False(t, wsClient.redial(nil))
		assertReported(t, wsClient)
		assert.Equal(t, int32(1), attempts.Load())
		return wsClient.err
	}

	for body, hint := range map[string]string{
		testutil.AgentBlockedBody:           testutil.AgentBlockedHint,
		testutil.WorkspaceAgentsBlockedBody: testutil.WorkspaceAgentsBlockedHint,
	} {
		err := redialAgainst(t, body)
		assert.True(t, utils.IsAgentBlocked(err), "%v", err)
		assert.Equal(t, hint, utils.RefusalHint(err))
	}
	for name, body := range testutil.OtherForbiddenBodies {
		require.ErrorIs(t, redialAgainst(t, body), ErrSessionGone, name)
	}
}

// startRefusedSession serves a session whose terminal size requests are refused with body, and runs it with a
// connected terminal. received gets what the terminal sends, resized each size request, input feeds its
// keyboard and ended closes once the session is over.
func startRefusedSession(t *testing.T, body string) (wsClient *WebsocketClient, input chan<- typedInput, received <-chan string, resized <-chan struct{}, drop chan<- struct{}, ended <-chan struct{}) {
	t.Helper()
	got, sizes, dropped := make(chan string, receivedBufferSize), make(chan struct{}, 1), make(chan struct{}, 1)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	mux := http.NewServeMux()
	mux.HandleFunc("/ws/", func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if !assert.NoError(t, err) {
			return
		}
		defer func() { _ = ws.Close() }()
		gone := make(chan struct{})
		defer close(gone)
		go func() {
			select {
			case <-dropped:
				_ = ws.Close()
			case <-gone:
			}
		}()
		for {
			_, message, err := ws.ReadMessage()
			if err != nil {
				return
			}
			got <- string(message)
		}
	})
	mux.HandleFunc(userChannelsBaseURL, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"channel-2","websocket_url":"ws://` + r.Host + `/ws/"}`))
	})
	mux.HandleFunc(sessionsBaseURL+"sess-1/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(body))
		sizes <- struct{}{}
	})
	ts := testutil.NewWebSocketServer(t, mux)

	wsClient = newTestReconnectClient(ts.URL)
	require.NoError(t, wsClient.dial(context.Background(), "ws"+strings.TrimPrefix(ts.URL, "http")+"/ws/"))
	keys, served := make(chan typedInput), make(chan struct{})
	go func() {
		defer close(served)
		wsClient.serveConnections(keys)
	}()
	t.Cleanup(func() {
		wsClient.finish(nil)
		<-served
		wsClient.closeConn()
	})
	return wsClient, keys, got, sizes, dropped, served
}

// Serial: the terminal size lookup is package state.
func TestServeConnections_ABlockEndsTheTerminal(t *testing.T) {
	pinTerminalSize(t, 40, 120)
	bodies := map[string]string{"blocked": testutil.AgentBlockedBody, "workspace blocked": testutil.WorkspaceAgentsBlockedBody}
	maps.Copy(bodies, testutil.OtherForbiddenBodies)
	for name, body := range bodies {
		for request, refused := range map[string]func(wsClient *WebsocketClient, drop chan<- struct{}){
			"resize after a reconnect": func(_ *WebsocketClient, drop chan<- struct{}) { drop <- struct{}{} },
			"another request": func(wsClient *WebsocketClient, _ chan<- struct{}) {
				_ = SendTerminalSize(context.Background(), wsClient.ac, "sess-1")
			},
		} {
			t.Run(name+"/"+request, func(t *testing.T) {
				wsClient, input, received, resized, drop, ended := startRefusedSession(t, body)
				await := func(want string) {
					t.Helper()
					select {
					case got := <-received:
						assert.Equal(t, want, got)
					case <-time.After(teardownWait):
						require.Fail(t, "the input never arrived", want)
					}
				}
				typed := func(text string) typedInput {
					return typedInput{text: text, generation: wsClient.generation.Load()}
				}
				input <- typed("a")
				await("a")

				refused(wsClient, drop)
				select {
				case <-resized:
				case <-time.After(teardownWait):
					require.Fail(t, "the size was never sent")
				}

				if !strings.Contains(name, "blocked") {
					input <- typed("b")
					await("b")
					return
				}
				select {
				case input <- typed("b"): // the writer may take it, and must not send it
				case <-ended:
				}
				select {
				case <-ended:
				case <-time.After(teardownWait):
					require.Fail(t, "the terminal outlived the block")
				}
				assertReported(t, wsClient)
				assert.True(t, utils.IsAgentBlocked(wsClient.err), "%v", wsClient.err)
				wsClient.closeConn()
				assert.Empty(t, received)
			})
		}
	}
}

func TestWriteToServer_SendsNothingOnceTheAgentIsBlocked(t *testing.T) {
	t.Parallel()
	ws, received := dialTestServer(t)
	conn := newConnection(ws)
	blocked := make(chan struct{})
	close(blocked)
	conn.blocked = blocked
	input := make(chan typedInput, 1)
	input <- typedInput{text: "rm -rf build\n"}

	awaitReturn(t, "writeToServer kept waiting for input", func() { conn.writeToServer(input) })

	conn.close()
	assert.Empty(t, received)
}

// Another request, such as the sudo listener's, meets the block while a step of the reconnect is unanswered.
// Serial: the terminal size lookup is package state.
func TestServeConnections_ABlockEndsAStalledReconnect(t *testing.T) {
	pinTerminalSize(t, 40, 120)
	for _, stalled := range []string{"channel", "dial", "resize"} {
		t.Run(stalled, func(t *testing.T) {
			held, dropped, release := make(chan struct{}, 1), make(chan struct{}), make(chan struct{})
			holds := func(step string, r *http.Request) bool {
				if step != stalled {
					return false
				}
				_, _ = io.Copy(io.Discard, r.Body)
				held <- struct{}{}
				select {
				case <-release:
				case <-r.Context().Done():
				}
				return true
			}
			answer := func(w http.ResponseWriter, status int, body string) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_, _ = w.Write([]byte(body))
			}
			upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			mux := http.NewServeMux()
			mux.HandleFunc("/first/", func(w http.ResponseWriter, r *http.Request) {
				if ws, err := upgrader.Upgrade(w, r, nil); assert.NoError(t, err) {
					<-dropped
					_ = ws.Close()
				}
			})
			mux.HandleFunc("/second/", func(w http.ResponseWriter, r *http.Request) {
				if holds("dial", r) {
					return
				}
				if ws, err := upgrader.Upgrade(w, r, nil); assert.NoError(t, err) {
					_, _, _ = ws.ReadMessage()
					_ = ws.Close()
				}
			})
			mux.HandleFunc(userChannelsBaseURL, func(w http.ResponseWriter, r *http.Request) {
				if !holds("channel", r) {
					answer(w, http.StatusOK, `{"id":"channel-2","websocket_url":"ws://`+r.Host+`/second/"}`)
				}
			})
			mux.HandleFunc(sessionsBaseURL+"sess-1/", func(w http.ResponseWriter, r *http.Request) {
				if !holds("resize", r) {
					answer(w, http.StatusOK, `{}`)
				}
			})
			mux.HandleFunc("/refused/", func(w http.ResponseWriter, _ *http.Request) {
				answer(w, http.StatusForbidden, testutil.AgentBlockedBody)
			})
			ts := testutil.NewWebSocketServer(t, mux)
			t.Cleanup(func() { close(release) })

			wsClient := newTestReconnectClient(ts.URL)
			require.NoError(t, wsClient.dial(context.Background(), "ws"+strings.TrimPrefix(ts.URL, "http")+"/first/"))
			ended := make(chan struct{})
			go func() {
				defer close(ended)
				wsClient.serveConnections(make(chan typedInput))
			}()
			close(dropped)
			select {
			case <-held:
			case <-time.After(teardownWait):
				require.Fail(t, "the reconnect never reached the step")
			}

			_, err := wsClient.ac.SendGetRequest("/refused/")
			require.True(t, utils.IsAgentBlocked(err), "%v", err)

			select {
			case <-ended:
			case <-time.After(teardownWait):
				require.Fail(t, "the terminal waited for the stalled step")
			}
			assertReported(t, wsClient)
			assert.True(t, utils.IsAgentBlocked(wsClient.err), "%v", wsClient.err)
			wsClient.closeConn()
		})
	}
}
