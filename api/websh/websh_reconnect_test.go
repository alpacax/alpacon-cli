package websh

import (
	"context"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The terminal stays in raw mode until redial returns, so a request the server never answers
// must end with the session. Serial: the terminal size lookup is package state.
func TestRedial_EndsAnUnansweredRequestWithTheSession(t *testing.T) {
	pinTerminalSize(t, 40, 120)
	for name, stalled := range map[string]string{
		"new channel":   userChannelsBaseURL,
		"handshake":     "/ws/",
		"terminal size": sessionsBaseURL + "sess-1/",
	} {
		t.Run(name, func(t *testing.T) {
			reached, release := make(chan struct{}, 1), make(chan struct{})
			upgrader := websocket.Upgrader{}
			ts := testutil.NewWebSocketServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == stalled {
					reached <- struct{}{}
					<-release
					return
				}
				if r.URL.Path == userChannelsBaseURL {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"id":"channel-2","websocket_url":"ws://` + r.Host + `/ws/"}`))
					return
				}
				if ws, err := upgrader.Upgrade(w, r, nil); assert.NoError(t, err) {
					_, _, _ = ws.ReadMessage()
					_ = ws.Close()
				}
			}))
			t.Cleanup(func() { close(release) })
			wsClient := newTestReconnectClient(ts.URL)
			t.Cleanup(wsClient.closeConn)
			go func() {
				select {
				case <-reached:
				case <-time.After(teardownWait):
					t.Errorf("the client never sent the request to %s", stalled)
				}
				wsClient.finish(nil) // what a SIGTERM does
			}()

			awaitReturn(t, "redial outlived the session", func() { wsClient.redial(nil) })

			assertReported(t, wsClient)
			assert.NoError(t, wsClient.err)
		})
	}
}

func TestServeConnections_StopsOnAProxyThatDropsEveryConnection(t *testing.T) {
	t.Parallel()
	upgrader := websocket.Upgrader{}
	var dials atomic.Int32
	ts := testutil.NewWebSocketServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dials.Add(1)
		if ws, err := upgrader.Upgrade(w, r, nil); assert.NoError(t, err) {
			_ = ws.Close() // upgraded, then dropped without a close frame
		}
	}))
	url := "ws" + strings.TrimPrefix(ts.URL, "http")
	wsClient := newWebsocketClient(nil)
	wsClient.reconnect = &reconnector{
		provision: func(context.Context) (string, error) { return url, nil },
		notice:    io.Discard, baseDelay: time.Millisecond, stableAge: stableConnectionAge, maxAttempts: 3,
	}
	require.NoError(t, wsClient.dial(context.Background(), url))
	t.Cleanup(wsClient.closeConn)
	t.Cleanup(func() { wsClient.finish(nil) })

	awaitReturn(t, "the terminal kept reconnecting", func() { wsClient.serveConnections(make(chan string)) })

	require.ErrorIs(t, wsClient.err, ErrReconnectFailed)
	assert.Equal(t, int32(4), dials.Load(), "the first dial and three tries")
}

func TestServeConnections_AConnectionThatHeldRestoresTheBudget(t *testing.T) {
	t.Parallel()
	const stableAge = 50 * time.Millisecond
	upgrader := websocket.Upgrader{}
	var dials atomic.Int32
	ts := testutil.NewWebSocketServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dials.Add(1)
		if ws, err := upgrader.Upgrade(w, r, nil); assert.NoError(t, err) {
			_, _, _ = ws.ReadMessage() // sent once the client is serving, so the hold starts after its clock
			time.Sleep(2 * stableAge)
			_ = ws.Close()
		}
	}))
	url := "ws" + strings.TrimPrefix(ts.URL, "http")
	wsClient := newWebsocketClient(nil)
	wsClient.reconnect = &reconnector{
		provision: func(context.Context) (string, error) { return url, nil },
		notice:    io.Discard, baseDelay: time.Millisecond, stableAge: stableAge, maxAttempts: 1,
	}
	wsClient.reconnect.resendSize = func(context.Context) error {
		wsClient.finish(nil) // reconnected, which is all this test asks
		return nil
	}
	require.NoError(t, wsClient.dial(context.Background(), url))
	t.Cleanup(func() { wsClient.closeConn() })
	wsClient.redials = 1
	input := make(chan string, 1)
	input <- "x"

	awaitReturn(t, "the session did not reconnect", func() { wsClient.serveConnections(input) })

	require.NoError(t, wsClient.err)
	assert.Equal(t, int32(2), dials.Load())
}

func TestServeConnections_ASlowResizeDoesNotRestoreTheBudget(t *testing.T) {
	t.Parallel()
	upgrader := websocket.Upgrader{}
	var dials atomic.Int32
	ts := testutil.NewWebSocketServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dials.Add(1)
		if ws, err := upgrader.Upgrade(w, r, nil); assert.NoError(t, err) {
			_ = ws.Close()
		}
	}))
	url := "ws" + strings.TrimPrefix(ts.URL, "http")
	const stableAge = 500 * time.Millisecond
	wsClient := newWebsocketClient(nil)
	wsClient.reconnect = &reconnector{
		provision:  func(context.Context) (string, error) { return url, nil },
		resendSize: func(context.Context) error { time.Sleep(stableAge); return nil },
		notice:     io.Discard, baseDelay: time.Millisecond, stableAge: stableAge, maxAttempts: 1,
	}
	require.NoError(t, wsClient.dial(context.Background(), url))
	t.Cleanup(wsClient.closeConn)
	t.Cleanup(func() { wsClient.finish(nil) })

	awaitReturn(t, "the terminal kept reconnecting", func() { wsClient.serveConnections(make(chan string)) })

	require.ErrorIs(t, wsClient.err, ErrReconnectFailed)
	assert.Equal(t, int32(2), dials.Load(), "the first dial and one try")
}

func TestServeConnections_DropsWhatIsTypedWhileDisconnected(t *testing.T) {
	t.Parallel()
	upgrader := websocket.Upgrader{}
	received := make(chan string, receivedBufferSize)
	var dials atomic.Int32
	ts := testutil.NewWebSocketServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if !assert.NoError(t, err) {
			return
		}
		defer func() { _ = ws.Close() }()
		if dials.Add(1) == 1 {
			return
		}
		for {
			_, message, err := ws.ReadMessage()
			if err != nil {
				return
			}
			received <- string(message)
		}
	}))
	url := "ws" + strings.TrimPrefix(ts.URL, "http")
	input := make(chan string, 1) // the capacity runWsClient gives it
	reconnected := make(chan struct{})
	wsClient := newWebsocketClient(nil)
	wsClient.reconnect = &reconnector{
		provision: func(context.Context) (string, error) {
			for _, typed := range []string{"r", "m", "\r"} {
				select {
				case input <- typed:
				case <-time.After(teardownWait):
					t.Errorf("nothing read %q while disconnected", typed)
				}
			}
			return url, nil
		},
		resendSize: func(context.Context) error {
			select {
			case input <- "\r": // left over when the discarding stopped
			default: // one already is
			}
			close(reconnected)
			return nil
		},
		notice: io.Discard, baseDelay: time.Millisecond, maxAttempts: 1,
	}
	require.NoError(t, wsClient.dial(context.Background(), url))
	served := make(chan struct{})
	go func() {
		defer close(served)
		wsClient.serveConnections(input)
	}()
	t.Cleanup(func() {
		wsClient.finish(nil)
		<-served
		wsClient.closeConn()
	})
	select {
	case <-reconnected:
	case <-time.After(teardownWait):
		require.Fail(t, "the session did not reconnect")
	}

	time.Sleep(3 * inputSettleTime)
	input <- "x"

	select {
	case got := <-received:
		assert.Equal(t, "x", got)
	case <-time.After(teardownWait):
		require.Fail(t, "input typed after the reconnect never arrived")
	}
}

func TestWriteToServer_DropsInputAfterAReconnectUntilItPauses(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		upgrader := websocket.Upgrader{}
		received := make(chan string, receivedBufferSize)
		ts := testutil.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ws, err := upgrader.Upgrade(w, r, nil)
			if !assert.NoError(t, err) {
				return
			}
			defer func() { _ = ws.Close() }()
			for {
				_, message, err := ws.ReadMessage()
				if err != nil {
					return
				}
				received <- string(message)
			}
		}))
		dialer := websocket.Dialer{NetDialContext: ts.DialContext}
		ws, _, err := dialer.Dial(ts.WebsocketURL("/"), nil)
		require.NoError(t, err)
		conn := newConnection(ws)
		conn.reconnected = true
		input := make(chan string)
		conn.startWriter(input)

		for _, typed := range []string{"r", "m", "\r"} { // each inside the pause, the last well past the first
			time.Sleep(inputSettleTime - time.Millisecond)
			input <- typed
		}
		time.Sleep(inputSettleTime + time.Millisecond)
		input <- "x"
		time.Sleep(2 * writeFlushInterval)
		synctest.Wait()

		conn.finish(nil)
		conn.close()
		require.Len(t, received, 1)
		assert.Equal(t, "x", <-received)
	})
}

// Serial: it replaces os.Stdin.
func TestReconnectedTerminalDropsAPasteStillWaitingOnStdin(t *testing.T) {
	pipeWrite := pipeStdin(t)
	ws, received := dialTestServer(t)
	conn := newConnection(ws)
	conn.reconnected = true
	wsClient := newWebsocketClient(nil)
	t.Cleanup(func() {
		wsClient.finish(nil)
		conn.finish(nil)
		conn.close()
	})
	pasted := make(chan error, 1)
	go func() {
		_, err := pipeWrite.WriteString(strings.Repeat("a", 5000) + "\r") // more than one read holds
		pasted <- err
	}()
	input := make(chan string, 1)
	go wsClient.readUserInput(input)
	conn.startWriter(input)
	require.NoError(t, <-pasted)

	time.Sleep(3 * inputSettleTime)
	_, err := pipeWrite.WriteString("x")
	require.NoError(t, err)

	select {
	case got := <-received:
		assert.Equal(t, "x", got)
	case <-time.After(teardownWait):
		require.Fail(t, "input typed after the pause never arrived")
	}
}

// Serial: it replaces os.Stdout.
func TestServeConnections_EndsWhenTheOutputIsClosed(t *testing.T) {
	upgrader := websocket.Upgrader{}
	var dials atomic.Int32
	ts := testutil.NewWebSocketServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dials.Add(1)
		ws, err := upgrader.Upgrade(w, r, nil)
		if !assert.NoError(t, err) {
			return
		}
		defer func() { _ = ws.Close() }()
		assert.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte("output")))
		_, _, _ = ws.ReadMessage()
	}))
	url := "ws" + strings.TrimPrefix(ts.URL, "http")
	wsClient := newWebsocketClient(nil)
	wsClient.reconnect = &reconnector{
		provision: func(context.Context) (string, error) { return url, nil },
		notice:    io.Discard, baseDelay: time.Millisecond, maxAttempts: 1,
	}
	require.NoError(t, wsClient.dial(context.Background(), url))
	t.Cleanup(wsClient.closeConn)
	t.Cleanup(func() { wsClient.finish(nil) })
	read, write, err := os.Pipe()
	require.NoError(t, err)
	require.NoError(t, read.Close())
	stdout := os.Stdout
	os.Stdout = write
	t.Cleanup(func() {
		os.Stdout = stdout
		_ = write.Close()
	})

	awaitReturn(t, "the session outlived its output", func() { wsClient.serveConnections(make(chan string)) })

	require.NoError(t, wsClient.err)
	assert.Equal(t, int32(1), dials.Load(), "a new connection has the same closed output")
}
