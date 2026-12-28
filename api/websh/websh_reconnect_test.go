package websh

import (
	"context"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The terminal stays in raw mode until redial returns, so a request the server never answers
// must end with the session.
func TestRedial_EndsAnUnansweredRequestWithTheSession(t *testing.T) {
	t.Parallel()
	hang := func(reached chan<- struct{}) func(context.Context) error {
		return func(ctx context.Context) error {
			close(reached)
			<-ctx.Done()
			return ctx.Err()
		}
	}
	upgrader := websocket.Upgrader{}
	ts := testutil.NewWebSocketServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ws, err := upgrader.Upgrade(w, r, nil); assert.NoError(t, err) {
			_, _, _ = ws.ReadMessage()
			_ = ws.Close()
		}
	}))
	url := "ws" + strings.TrimPrefix(ts.URL, "http")

	tests := []struct {
		name  string
		setup func(r *reconnector, reached chan<- struct{})
	}{
		{name: "new channel", setup: func(r *reconnector, reached chan<- struct{}) {
			wait := hang(reached)
			r.provision = func(ctx context.Context) (string, error) { return "", wait(ctx) }
		}},
		{name: "terminal size", setup: func(r *reconnector, reached chan<- struct{}) {
			r.provision = func(context.Context) (string, error) { return url, nil }
			r.resendSize = hang(reached)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			reached := make(chan struct{})
			wsClient := newWebsocketClient(nil)
			t.Cleanup(wsClient.closeConn)
			wsClient.reconnect = &reconnector{notice: io.Discard, baseDelay: time.Millisecond, maxAttempts: 1}
			tt.setup(wsClient.reconnect, reached)
			go func() {
				<-reached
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
		notice:    io.Discard, baseDelay: time.Millisecond, maxAttempts: 3,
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
	upgrader := websocket.Upgrader{}
	var dials atomic.Int32
	ts := testutil.NewWebSocketServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dials.Add(1)
		if ws, err := upgrader.Upgrade(w, r, nil); assert.NoError(t, err) {
			_, _, _ = ws.ReadMessage()
			_ = ws.Close()
		}
	}))
	url := "ws" + strings.TrimPrefix(ts.URL, "http")
	wsClient := newWebsocketClient(nil)
	wsClient.reconnect = &reconnector{
		provision: func(context.Context) (string, error) { return url, nil },
		notice:    io.Discard, baseDelay: time.Millisecond, maxAttempts: 1,
	}
	wsClient.reconnect.resendSize = func(context.Context) error {
		wsClient.finish(nil) // reconnected, which is all this test asks
		return nil
	}
	require.NoError(t, wsClient.dial(context.Background(), url))
	t.Cleanup(func() { wsClient.closeConn() })
	wsClient.redials = 1
	wsClient.conn.opened = time.Now().Add(-stableConnectionAge)
	wsClient.conn.finish(io.ErrUnexpectedEOF)

	awaitReturn(t, "the session did not reconnect", func() { wsClient.serveConnections(make(chan string)) })

	require.NoError(t, wsClient.err)
	assert.Equal(t, int32(2), dials.Load())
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
	wsClient := newWebsocketClient(nil)
	wsClient.reconnect = &reconnector{
		provision: func(context.Context) (string, error) {
			for _, typed := range []string{"r", "m", "\r"} {
				input <- typed
			}
			return url, nil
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
	require.Eventually(t, func() bool { return dials.Load() == 2 }, teardownWait, time.Millisecond)

	time.Sleep(20 * writeFlushInterval) // past redial, which returns right after the dial
	input <- "x"

	select {
	case got := <-received:
		assert.Equal(t, "x", got)
	case <-time.After(teardownWait):
		require.Fail(t, "input typed after the reconnect never arrived")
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
