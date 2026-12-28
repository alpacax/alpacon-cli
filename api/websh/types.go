package websh

import (
	"context"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alpacax/alpacon-cli/api/types"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/gorilla/websocket"
)

type WebsocketClient struct {
	header http.Header
	// ac sends the session's requests, the sudo listener's included. nil on a client that sends none.
	ac *client.AlpaconClient
	// conn is the connection currently serving the session, replaced by each
	// reconnect. Only the goroutine running the session touches it.
	conn       *connection
	done       chan struct{} // closed once the first outcome is recorded
	err        error
	finishOnce sync.Once
	redials    int           // tries since a connection last held
	generation atomic.Uint64 // the current connection's, for the stdin reader, which must not touch conn
	// reconnect carries a dropped session to a new connection. nil on a client
	// that ends the session on the first drop, which is every non-interactive one.
	reconnect *reconnector
	// The reader owns replay state until its pumps stop before the next dial.
	replay replayState
	// The reader keeps warning deadlines across connections, like replay state.
	idleWarnings map[time.Time]struct{}
}

type replayState struct {
	epoch         string
	offset        uint64
	outputWritten bool
}

// connection is one WebSocket connection of a session. A session outlives its
// connections—a dropped link is re-dialed onto a new user channel—so each one
// records its own ending and the session decides what that ending means.
type connection struct {
	ws           *websocket.Conn
	generation   uint64          // the writer sends only the input read under it
	blocked      <-chan struct{} // closed once the AI agent is blocked, after which no input is sent
	ended        chan struct{}   // closed once the first ending is recorded
	err          error
	endOnce      sync.Once
	pumps        sync.WaitGroup
	replay       *replayState
	reconnected  bool
	notice       io.Writer
	idleWarnings map[time.Time]struct{}
	zone         *time.Location // where idle-warning deadlines are shown
}

// reconnector is what an interactive session needs to survive a dropped
// connection: a new user channel to dial, and the terminal size to re-send on it.
type reconnector struct {
	// provision issues a new user channel on the same session and returns its
	// WebSocket URL.
	provision func(ctx context.Context) (string, error)
	// resendSize re-sends the terminal size, which is what makes the remote shell
	// redraw at the right width once the new connection is up.
	resendSize func(ctx context.Context) error
	// notice is where the reconnect line is printed, utils.TrackedStderr() in production.
	notice io.Writer
	// baseDelay is the first backoff step, lowered by tests so a reconnect
	// assertion does not have to sit through the production delay.
	baseDelay time.Duration
	// stableAge is how long a connection must last to restore the attempts.
	stableAge   time.Duration
	maxAttempts int
}

// typedInput carries the connection it was read under, since a paste can outlast a reconnect in
// the channel and in the reader's buffer.
type typedInput struct {
	text       string
	generation uint64
}

type SessionRequest struct {
	Rows        int    `json:"rows"`
	Cols        int    `json:"cols"`
	Server      string `json:"server"` // server id
	Username    string `json:"username"`
	Groupname   string `json:"groupname"`
	WorkSession string `json:"work_session,omitempty"`
}

// SessionSizeRequest updates a session's terminal size. The server resizes the
// remote PTY on every update, so re-sending an unchanged size is what makes the
// shell redraw after a reconnect.
type SessionSizeRequest struct {
	Rows int `json:"rows"`
	Cols int `json:"cols"`
}

type SessionResponse struct {
	ID           string              `json:"id"`
	Rows         int                 `json:"rows"`
	Cols         int                 `json:"cols"`
	Server       types.ServerSummary `json:"server"`
	User         types.UserSummary   `json:"user"`
	Username     string              `json:"username"`
	Groupname    string              `json:"groupname"`
	UserAgent    string              `json:"user_agent"`
	RemoteIP     string              `json:"remote_ip"`
	WebsocketURL string              `json:"websocket_url"`
}

type ShareResponse struct {
	SharedURL  string    `json:"shared_url"`
	Password   string    `json:"password"`
	ReadOnly   bool      `json:"read_only"`
	Expiration time.Time `json:"expiration"`
}

type ShareRequest struct {
	ReadOnly bool `json:"read_only"`
}

type JoinRequest struct {
	Password string `json:"password"`
}

type SessionListItem struct {
	ID       string          `json:"id"        table:"ID"`
	Server   string          `json:"server"    table:"Server"`
	User     string          `json:"user"      table:"User"`
	Username string          `json:"username"  table:"Username"`
	RemoteIP string          `json:"remote_ip" table:"Remote IP"`
	AddedAt  utils.Timestamp `json:"added_at"  table:"Added At"`
	ClosedAt utils.Timestamp `json:"closed_at" table:"Closed At"`
}

type SessionDetailResponse struct {
	ID         string              `json:"id"`
	Rows       int                 `json:"rows"`
	Cols       int                 `json:"cols"`
	Server     types.ServerSummary `json:"server"`
	User       types.UserSummary   `json:"user"`
	Username   string              `json:"username"`
	Groupname  string              `json:"groupname"`
	UserAgent  string              `json:"user_agent"`
	RemoteIP   string              `json:"remote_ip"`
	IsTunnel   bool                `json:"is_tunnel"`
	ClientType string              `json:"client_type"`
	AddedAt    string              `json:"added_at"`
	UpdatedAt  string              `json:"updated_at"`
	ClosedAt   *string             `json:"closed_at"`
	Success    bool                `json:"success"`
}

type InviteRequest struct {
	Emails   []string `json:"emails"`
	ReadOnly bool     `json:"read_only"`
}

type ConnectRequest struct {
	Session  string `json:"session"`
	IsMaster bool   `json:"is_master"`
	ReadOnly bool   `json:"read_only"`
}

type SessionRecord struct {
	AddedAt string `json:"added_at" table:"Added At"`
	Record  string `json:"record"   table:"Record"`
}
