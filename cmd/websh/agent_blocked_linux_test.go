package websh

import (
	"encoding/json"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alpacax/alpacon-cli/api/websh"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/cmd/worksession"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// ttyStdin points os.Stdin at a terminal and returns the end that types into it.
func ttyStdin(t *testing.T) (keyboard *os.File) {
	t.Helper()
	keyboard, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	require.NoError(t, err)
	fd := int(keyboard.Fd())
	require.NoError(t, unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0))
	number, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	require.NoError(t, err)
	tty, err := os.OpenFile("/dev/pts/"+strconv.Itoa(number), os.O_RDWR|unix.O_NOCTTY, 0)
	require.NoError(t, err)
	original := os.Stdin
	os.Stdin = tty
	t.Cleanup(func() {
		os.Stdin = original
		_ = keyboard.Close()
		_ = tty.Close()
	})
	return keyboard
}

func ttyState(t *testing.T) *unix.Termios {
	t.Helper()
	state, err := unix.IoctlGetTermios(int(os.Stdin.Fd()), unix.TCGETS)
	require.NoError(t, err)
	return state
}

// Serial: the terminal and the session seams are process state.
func TestWebsh_ABlockOfTheSudoListenerEndsTheTerminal(t *testing.T) {
	for name, tt := range map[string]struct{ refuse string }{
		"at the sudo check":        {refuse: "/api/sudo/grants/grant-1/verify/"},
		"at the listener's set-up": {refuse: "/api/events/sessions/"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			keyboard := ttyStdin(t)
			typed := make(chan struct{})
			upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			mux := http.NewServeMux()
			mux.HandleFunc("/terminal/", func(w http.ResponseWriter, r *http.Request) {
				ws, err := upgrader.Upgrade(w, r, nil)
				if !assert.NoError(t, err) {
					return
				}
				defer func() { _ = ws.Close() }()
				for first := true; ; first = false {
					if _, _, err := ws.ReadMessage(); err != nil {
						return
					}
					if first {
						close(typed)
					}
				}
			})
			mux.HandleFunc("/events/", func(w http.ResponseWriter, r *http.Request) {
				ws, err := upgrader.Upgrade(w, r, nil)
				if !assert.NoError(t, err) {
					return
				}
				defer func() { _ = ws.Close() }()
				select {
				case <-typed: // the terminal is up and in raw mode
				case <-r.Context().Done():
					return
				}
				_ = ws.WriteMessage(websocket.TextMessage, []byte(`{"payload":{"type":"auth","query":"mfa_request","sudo_grant_id":"grant-1"}}`))
				_, _, _ = ws.ReadMessage()
			})
			mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case tt.refuse:
					<-typed
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(testutil.AgentBlockedBody))
				case "/api/events/sessions/":
					_ = json.NewEncoder(w).Encode(map[string]string{"id": "events", "channel_id": "channel", "websocket_url": "ws://" + r.Host + "/events/"})
				default:
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(`{"id":"sub"}`))
				}
			})
			ts := testutil.NewWebSocketServer(t, mux)
			oldSelect, oldCreate := selectWorkSession, createWebshSession
			t.Cleanup(func() { selectWorkSession, createWebshSession = oldSelect, oldCreate })
			selectWorkSession = func(*utils.IOStreams, *client.AlpaconClient, string, worksession.Need) (*worksession.Selection, error) {
				return worksession.Fixed(""), nil
			}
			createWebshSession = func(*client.AlpaconClient, string, string, string, bool, bool, string) (websh.SessionResponse, error) {
				return websh.SessionResponse{ID: "sess-1", WebsocketURL: "ws" + strings.TrimPrefix(ts.URL, "http") + "/terminal/"}, nil
			}
			before := ttyState(t)
			_, err := keyboard.WriteString("x")
			require.NoError(t, err)

			type result struct {
				stderr string
				code   int
			}
			done := make(chan result, 1)
			_, direct := testutil.CaptureOutput(t, func() {
				go func() {
					stderr, code := executeWebsh(func() (*client.AlpaconClient, error) {
						return &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}, nil
					}, "my-server")
					done <- result{stderr, code}
				}()
				select {
				case got := <-done:
					done <- got
				case <-time.After(20 * time.Second):
					t.Error("the terminal outlived the block")
					_ = keyboard.Close() // ends the session
				}
			})
			got := <-done

			assert.Equal(t, utils.ExitCodeGeneralError, got.code)
			assert.Contains(t, got.stderr, "Websh session ended: ")
			assert.Equal(t, 1, strings.Count(direct+got.stderr, testutil.AgentBlockedHint), "stderr: %q %q", direct, got.stderr)
			assert.Equal(t, before, ttyState(t))
		})
	}
}
