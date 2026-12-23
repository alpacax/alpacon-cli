package event

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/gorilla/websocket"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
)

// blockingEventServer accepts one subscription, then drops the channel and refuses every later request.
func blockingEventServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var blocked atomic.Bool
	var refused atomic.Int32
	mux := http.NewServeMux()
	ts := testutil.NewWebSocketServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if blocked.Load() && r.Method != http.MethodDelete {
			refused.Add(1)
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(testutil.AgentBlockedBody))
			return
		}
		mux.ServeHTTP(w, r)
	}))
	subscribed := make(chan struct{})
	mux.HandleFunc("POST /api/events/sessions/", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"id": "session", "websocket_url": "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/", "channel_id": "channel"})
	})
	mux.HandleFunc("DELETE /", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("POST /api/events/subscriptions/", func(w http.ResponseWriter, _ *http.Request) {
		blocked.Store(true)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"sub"}`))
		close(subscribed)
	})
	upgrader := websocket.Upgrader{}
	mux.HandleFunc("GET /ws/", func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		<-subscribed
		_ = conn.Close()
	})
	return ts, &refused
}

func TestWatchAndWait_ABlockAfterTheSubscriptionEndsTheCommand(t *testing.T) {
	t.Parallel()
	for name, args := range map[string][]string{
		"watch": {"watch", "--type", "notification"},
		"wait":  {"wait", "--type", "notification", "--until", "created", "--timeout", "1m"},
	} {
		for _, format := range []string{utils.OutputFormatTable, utils.OutputFormatJSON} {
			t.Run(name+"/"+format, func(t *testing.T) {
				t.Parallel()
				ts, refused := blockingEventServer(t)

				stdout, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command {
					_ = ios.SetOutputFormat(format)
					return NewEventCmd(cmdtest.ClientFactory(ts), ios)
				}, args...)

				assert.Equal(t, utils.ExitCodeGeneralError, code)
				assert.Empty(t, stdout)
				want := testutil.AgentBlockedHint
				if format == utils.OutputFormatJSON {
					want = `"hint":"` + want + `"`
				}
				assert.Equal(t, 1, strings.Count(stderr, want), "stderr: %s", stderr)
				assert.NotContains(t, stderr, "still reconnecting")
				assert.Equal(t, int32(1), refused.Load())
			})
		}
	}
}
