package websh

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/alpacax/alpacon-cli/api"
	"github.com/alpacax/alpacon-cli/api/server"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/gorilla/websocket"
	"golang.org/x/term"
)

const (
	sessionsBaseURL     = "/api/websh/sessions/"
	userChannelsBaseURL = "/api/websh/user-channels/"

	ctrlC              = 0x03
	writeFlushInterval = 5 * time.Millisecond
	pendingReadTime    = 20 * time.Millisecond // a read that returns sooner found its input already waiting

	// sessionEndCloseCode treats 4000 as normal; the server never ends sessions with 1000.
	sessionEndCloseCode = 4000

	// 1012 and 1006 leave the session running, so re-dial; cap repeated drops.
	maxReconnectAttempts   = 5
	reconnectBaseDelay     = 1 * time.Second
	reconnectMaxDelay      = 15 * time.Second
	reconnectBackoffFactor = 2
	stableConnectionAge    = 15 * time.Second
)

var (
	// TerminalSize reports the local terminal's size, in rows and columns. A var so
	// a test can pin a size where there is no terminal to read one from.
	TerminalSize = func() (rows, cols int, err error) {
		cols, rows, err = term.GetSize(int(os.Stdin.Fd()))
		return rows, cols, err
	}

	// ErrReconnectFailed ends a session whose connection dropped and could not be
	// re-established within the attempt budget.
	ErrReconnectFailed = errors.New("could not reconnect to the session")

	// ErrSessionGone ends a session the server refused a new channel on: it was
	// closed while the connection was down, so retrying only asks again.
	ErrSessionGone = errors.New("the session is no longer open")

	// closeReasonMessages maps the proxy's close reason tokens; an empty message stays
	// silent, since shell_exited means the user ended the shell and closed says nothing.
	closeReasonMessages = map[string]string{
		"user_request":           "the session was closed",
		"force_close":            "closed by an administrator",
		"idle_timeout":           "after inactivity",
		"idle_detached":          "after inactivity; the shell keeps running on the server until the work session ends",
		"agent_disconnected":     "Alpamon on the server disconnected",
		"server_shutdown":        "the service restarted",
		"work_session_expired":   "the work session expired",
		"work_session_completed": "the work session was completed",
		"work_session_revoked":   "an administrator revoked your work session",
		"user_deactivated":       "your account was deactivated",
		"shell_exited":           "",
		"closed":                 "",
	}
)

// GetSessionList returns the newest tail connectable sessions. The endpoint sorts
// -added_at, so the newest ones arrive first and the walk stops as soon as tail is reached.
func GetSessionList(ac *client.AlpaconClient, tail int) ([]SessionListItem, error) {
	params := map[string]string{
		"is_connectable": "true",
	}

	sessions, err := api.FetchPagesUpTo[SessionDetailResponse](ac, sessionsBaseURL, params, tail)
	if err != nil {
		return nil, err
	}

	list := make([]SessionListItem, 0, len(sessions))
	for _, s := range sessions {
		closedAt := utils.NewTimestamp(time.Time{}, "-")
		if s.ClosedAt != nil {
			closedAt = utils.ParseTimestamp(*s.ClosedAt)
		}
		list = append(list, SessionListItem{
			ID:       s.ID,
			Server:   s.Server.Name,
			User:     s.User.Name,
			Username: s.Username,
			RemoteIP: s.RemoteIP,
			AddedAt:  utils.ParseTimestamp(s.AddedAt),
			ClosedAt: closedAt,
		})
	}

	return list, nil
}

func GetSessionDetail(ac *client.AlpaconClient, sessionID string) ([]byte, error) {
	pathID, err := api.RequireID(sessionID, "Websh session")
	if err != nil {
		return nil, err
	}
	return ac.SendGetRequest(api.IDURL(sessionsBaseURL, pathID, "", nil))
}

func GetSessionRecords(ac *client.AlpaconClient, sessionID, query string, limit int) ([]SessionRecord, error) {
	pathID, err := api.RequireID(sessionID, "Websh session")
	if err != nil {
		return nil, err
	}
	if query == "" {
		return api.FetchCursorPages[SessionRecord](ac, api.IDURL(sessionsBaseURL, pathID, "records", nil), map[string]string{}, limit)
	}
	return api.FetchCursorPages[SessionRecord](ac, api.IDURL(sessionsBaseURL, pathID, "search", nil), map[string]string{"q": query}, limit)
}

func CloseSession(ac *client.AlpaconClient, sessionID string) error {
	pathID, err := api.RequireID(sessionID, "Websh session")
	if err != nil {
		return err
	}
	_, err = ac.SendPostRequest(api.IDURL(sessionsBaseURL, pathID, "close", nil), nil)
	return err
}

func ForceCloseSession(ac *client.AlpaconClient, sessionID string) error {
	pathID, err := api.RequireID(sessionID, "Websh session")
	if err != nil {
		return err
	}
	_, err = ac.SendPostRequest(api.IDURL(sessionsBaseURL, pathID, "force-close", nil), nil)
	return err
}

// ConnectToSession opens a read-only channel on someone else's session, which is
// what watching one is.
func ConnectToSession(ac *client.AlpaconClient, sessionID string) (SessionResponse, error) {
	return createUserChannel(context.Background(), ac, &ConnectRequest{
		Session:  sessionID,
		IsMaster: false,
		ReadOnly: true,
	})
}

// ReconnectToSession opens a new interactive channel on a session the caller is
// already running, so a client whose connection dropped can reattach. The
// session's PTY channel is untouched by a user channel closing, so the shell and
// everything running in it survive the gap.
func ReconnectToSession(ctx context.Context, ac *client.AlpaconClient, sessionID string) (SessionResponse, error) {
	return createUserChannel(ctx, ac, &ConnectRequest{
		Session:  sessionID,
		IsMaster: true,
		ReadOnly: false,
	})
}

// SendTerminalSize tells the server the terminal's current size. The server
// resizes the remote PTY on every update, so this also redraws a shell that spent
// a reconnect talking to nobody, even when the size itself has not changed.
func SendTerminalSize(ctx context.Context, ac *client.AlpaconClient, sessionID string) error {
	pathID, err := api.RequireResponseID(sessionID, "Websh session")
	if err != nil {
		return err
	}
	rows, cols, err := TerminalSize()
	if err != nil {
		return err
	}

	// An interactive terminal waits for this before it can stop, and a lost resize costs nothing.
	_, err = ac.SendPatchRequestWithContext(
		client.EndOnAgentBlock(ctx),
		api.IDURL(sessionsBaseURL, pathID, "", nil),
		&SessionSizeRequest{Rows: rows, Cols: cols},
	)
	return err
}

func createUserChannel(ctx context.Context, ac *client.AlpaconClient, req *ConnectRequest) (SessionResponse, error) {
	// A terminal waits for this before it can stop, and a channel nobody connects to does nothing.
	responseBody, err := ac.SendPostRequestWithContext(client.EndOnAgentBlock(ctx), userChannelsBaseURL, req)
	if err != nil {
		return SessionResponse{}, err
	}
	var response SessionResponse
	if err = json.Unmarshal(responseBody, &response); err != nil {
		return SessionResponse{}, err
	}
	return response, nil
}

func InviteToSession(ac *client.AlpaconClient, sessionID string, emails []string, readOnly bool) error {
	pathID, err := api.RequireID(sessionID, "Websh session")
	if err != nil {
		return err
	}
	req := &InviteRequest{
		Emails:   emails,
		ReadOnly: readOnly,
	}
	_, err = ac.SendPostRequest(api.IDURL(sessionsBaseURL, pathID, "invite", nil), req)
	return err
}

func JoinWebshSession(ac *client.AlpaconClient, sharedURL, password string) (SessionResponse, error) {
	parsedURL, err := url.Parse(sharedURL)
	if err != nil {
		return SessionResponse{}, err
	}

	channelID := parsedURL.Query().Get("channel")
	if channelID == "" {
		return SessionResponse{}, errors.New("invalid URL format")
	}
	pathID, err := api.RequireID(channelID, "Websh channel")
	if err != nil {
		return SessionResponse{}, err
	}
	joinRequest := &JoinRequest{
		Password: password,
	}

	responseBody, err := ac.SendPostRequest(api.IDURL(userChannelsBaseURL, pathID, "join", nil), joinRequest)
	if err != nil {
		return SessionResponse{}, err
	}
	var response SessionResponse
	err = json.Unmarshal(responseBody, &response)
	if err != nil {
		return SessionResponse{}, err
	}

	return response, nil
}

// BuildSessionRequest assembles the JSON body for a Websh session create call.
func BuildSessionRequest(serverID, username, groupname string, rows, cols int, workSessionID string) *SessionRequest {
	return &SessionRequest{
		Server:      serverID,
		Username:    username,
		Groupname:   groupname,
		Rows:        rows,
		Cols:        cols,
		WorkSession: workSessionID,
	}
}

// CreateWebshSession creates a Websh session on the server and, with share, asks
// for its share link.
func CreateWebshSession(ac *client.AlpaconClient, serverName, username, groupname string, share, readOnly bool, workSessionID string) (SessionResponse, error) {
	serverID, err := server.GetServerIDByName(ac, serverName)
	if err != nil {
		return SessionResponse{}, utils.MarkSubmission(err)
	}

	rows, cols, err := TerminalSize()
	if err != nil {
		return SessionResponse{}, err
	}

	sessionRequest := BuildSessionRequest(serverID, username, groupname, rows, cols, workSessionID)

	responseBody, err := ac.SendPostRequest(sessionsBaseURL, sessionRequest)
	if err != nil {
		return SessionResponse{}, utils.MarkSubmission(err)
	}
	// The session exists from here on; a failure after it is returned untagged,
	// so it never creates another.
	return shareCreatedSession(ac, responseBody, share, readOnly)
}

// shareCreatedSession reads the session the server created and, with share,
// asks for its share link.
func shareCreatedSession(ac *client.AlpaconClient, responseBody []byte, share, readOnly bool) (SessionResponse, error) {
	var response SessionResponse
	err := json.Unmarshal(responseBody, &response)
	if err != nil {
		return SessionResponse{}, err
	}
	pathID, err := api.RequireResponseID(response.ID, "Websh session")
	if err != nil {
		return SessionResponse{}, fmt.Errorf("the server created the Websh session, but its ID is unusable (%w)", err)
	}
	response.ID = pathID.String()

	if share {
		shareRequest := &ShareRequest{
			ReadOnly: readOnly,
		}
		var shareResponse ShareResponse
		responseBody, err = ac.SendPostRequest(api.IDURL(sessionsBaseURL, pathID, "share", nil), shareRequest)
		if err != nil {
			return SessionResponse{}, err
		}
		err = json.Unmarshal(responseBody, &shareResponse)
		if err != nil {
			return SessionResponse{}, err
		}
		sharingInfo(shareResponse)
	}

	return response, nil
}

func newWebsocketClient(header http.Header) *WebsocketClient {
	return &WebsocketClient{
		header:       header,
		done:         make(chan struct{}),
		idleWarnings: make(map[time.Time]struct{}),
	}
}

func (wsClient *WebsocketClient) dial(ctx context.Context, websocketURL string) error {
	reconnected := wsClient.conn != nil
	dialURL := websocketURL
	if wsClient.reconnect != nil {
		query := map[string]string{"replay_epoch": wsClient.replay.epoch}
		if wsClient.replay.epoch != "" || !wsClient.replay.outputWritten {
			query["replay"] = "1"
		}
		if reconnected && wsClient.replay.epoch != "" {
			query["replay_from"] = strconv.FormatUint(wsClient.replay.offset, 10)
		}
		dialURL = utils.SetQuery(websocketURL, query, "replay", "replay_from")
	}
	ctx, cancel := wsClient.ac.UntilAgentBlocked(ctx)
	defer cancel()
	// The dialer stops watching ctx once it is connected, so closing the connection is what ends a stalled handshake.
	release := func() bool { return true }
	dialer := websocket.Dialer{
		Proxy:            websocket.DefaultDialer.Proxy,
		HandshakeTimeout: websocket.DefaultDialer.HandshakeTimeout,
		NetDialContext: func(dialCtx context.Context, network, addr string) (net.Conn, error) {
			conn, err := new(net.Dialer).DialContext(dialCtx, network, addr)
			if err == nil {
				release = context.AfterFunc(ctx, func() { _ = conn.Close() })
			}
			return conn, err
		},
	}
	conn, resp, err := dialer.DialContext(ctx, dialURL, wsClient.header)
	release()
	if err != nil {
		return utils.WebsocketDialError("websocket connection failed", err, resp)
	}
	wsClient.conn = newConnection(conn)
	wsClient.conn.blocked = wsClient.ac.AgentBlocked()
	wsClient.conn.replay = &wsClient.replay
	wsClient.conn.idleWarnings = wsClient.idleWarnings
	if wsClient.reconnect != nil {
		wsClient.conn.reconnected = reconnected
		wsClient.conn.notice = wsClient.reconnect.notice
	}

	return nil
}

func newConnection(ws *websocket.Conn) *connection {
	return &connection{ws: ws, ended: make(chan struct{}), replay: &replayState{}, zone: time.Local}
}

// finish keeps the first ending. err is written before ended closes, so anyone
// who saw ended can read it.
func (c *connection) finish(err error) {
	c.endOnce.Do(func() {
		c.err = err
		close(c.ended)
	})
}

// close ends the connection and waits for its pumps, so a reconnect never starts
// with a goroutine still reading or writing the socket it replaced.
func (c *connection) close() {
	_ = c.ws.Close()
	c.pumps.Wait()
}

func (c *connection) startReader() {
	c.pumps.Go(func() {
		c.readFromServer()
	})
}

// startWriter forwards user input for as long as the connection lasts. The input
// channel outlives the connection: one stdin reader feeds every connection of the
// session, since a goroutine parked in a terminal read cannot be released.
func (c *connection) startWriter(inputChan <-chan typedInput) {
	c.pumps.Go(func() {
		c.writeToServer(inputChan)
	})
}

func (wsClient *WebsocketClient) closeConn() {
	if wsClient.conn != nil {
		wsClient.conn.close()
	}
}

// finish keeps the first outcome. err is written before done closes, so anyone who
// saw done can read it. A deliberate close ends the session rather than failing it;
// every other close code stays an error. A blocked AI agent outranks whatever else ended the session.
func (wsClient *WebsocketClient) finish(err error) {
	wsClient.finishOnce.Do(func() {
		err = wsClient.ac.AgentBlockOr(err)
		if endsSession(err) {
			printCloseReason(err)
			err = nil
		}
		wsClient.err = err
		close(wsClient.done)
	})
}

func printCloseReason(err error) {
	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) && closeErr.Code == sessionEndCloseCode {
		reason, _ := utils.SanitizeTerminalLine(closeErr.Text)
		reason = strings.TrimSpace(reason)
		message := "you were disconnected from this session"
		if reason != "" {
			var known bool
			message, known = closeReasonMessages[reason]
			if !known {
				message = strings.ReplaceAll(reason, "_", " ")
			}
		}
		if message == "" {
			return
		}
		prefix := "session closed: "
		switch reason {
		case "idle_timeout":
			prefix = "session closed "
		case "idle_detached":
			prefix = "session disconnected "
		}
		_, _ = fmt.Fprintf(utils.TrackedStderr(), "\r\n%s%s\r\n", prefix, message)
	}
}

// endsSession treats 4000 as final without reconnecting, even when idle detach leaves the shell running.
func endsSession(err error) bool {
	if err == nil {
		return true
	}
	return websocket.IsCloseError(err, sessionEndCloseCode, websocket.CloseNormalClosure, websocket.CloseGoingAway)
}

// reconnectDelay returns the wait before the attempt after the given number of
// failed ones: the base doubled once per failure, capped.
func reconnectDelay(failures int, base time.Duration) time.Duration {
	delay := min(base, reconnectMaxDelay)
	for range failures {
		delay *= reconnectBackoffFactor
		if delay >= reconnectMaxDelay {
			return reconnectMaxDelay
		}
	}
	return delay
}

// OpenReadOnlyTerminal opens a read-only terminal view for watching another user's session.
// Input is not forwarded to the server. Terminal echo is suppressed via raw mode.
// Ends cleanly on the remote close, on Ctrl+C, or on a signal.
func OpenReadOnlyTerminal(ac *client.AlpaconClient, sessionResponse SessionResponse) error {
	wsClient := newWebsocketClient(ac.SetWebsocketHeaderWithCapabilities(client.CapabilityIdleWarning))
	if err := wsClient.dial(context.Background(), sessionResponse.WebsocketURL); err != nil {
		return err
	}
	defer wsClient.closeConn()

	sigChan, stopSignals := notifySignals()
	defer stopSignals()

	restore, err := enterRawMode()
	if err != nil {
		return err
	}
	defer restore()

	conn := wsClient.conn
	go wsClient.watchInterrupt(sigChan)
	go wsClient.readCtrlC()
	conn.startReader()

	// A watcher does not reconnect: it holds no session of its own, and the one
	// it is watching may well have been what ended.
	select {
	case <-wsClient.done:
	case <-conn.ended:
		wsClient.finish(conn.err)
	}
	return wsClient.err
}

// watchInterrupt ends the session on a signal, and leaves once anything else has ended it.
func (wsClient *WebsocketClient) watchInterrupt(sigChan <-chan os.Signal) {
	select {
	case <-sigChan:
		wsClient.finish(nil)
	case <-wsClient.done:
	}
}

// readCtrlC ends the session on Ctrl+C—raw mode suppresses SIGINT, so it only
// ever arrives as a byte. Once anything else has ended the session it stops
// consuming stdin, though not before the read it is already parked in returns.
func (wsClient *WebsocketClient) readCtrlC() {
	buf := make([]byte, 1)
	for {
		n, err := os.Stdin.Read(buf)
		if err != nil || (n > 0 && buf[0] == ctrlC) {
			wsClient.finish(nil)
			return
		}
		select {
		case <-wsClient.done:
			return
		default:
		}
	}
}

// OpenNewTerminal opens an interactive terminal on the session.
// Input is forwarded to the server. Terminal echo is suppressed via raw mode.
// Ends cleanly on the remote close, on Ctrl+D, or on a signal. A connection that
// drops for any other reason is re-dialed onto a new channel of the same session.
func OpenNewTerminal(ac *client.AlpaconClient, sessionResponse SessionResponse) error {
	return openInteractiveTerminal(ac, sessionResponse, newReconnector(ac, sessionResponse.ID))
}

// OpenSharedTerminal opens the interactive terminal of a session joined through a
// shared link. It does not reconnect: only the session's owner may open a new
// channel on it, the invite channel is single-use, and the join response names no
// session to ask about. A drop ends the terminal, and the link can be joined again.
func OpenSharedTerminal(ac *client.AlpaconClient, sessionResponse SessionResponse) error {
	return openInteractiveTerminal(ac, sessionResponse, nil)
}

func openInteractiveTerminal(ac *client.AlpaconClient, sessionResponse SessionResponse, reconnect *reconnector) error {
	var header http.Header
	if reconnect != nil {
		header = ac.SetWebsocketHeaderWithCapabilities(client.CapabilityWebsocketReconnect, client.CapabilityIdleWarning, client.CapabilityRefusalFrame)
	} else {
		header = ac.SetWebsocketHeaderWithCapabilities(client.CapabilityIdleWarning, client.CapabilityRefusalFrame)
	}

	wsClient := newWebsocketClient(header)
	wsClient.ac = ac
	wsClient.reconnect = reconnect

	if err := wsClient.dial(context.Background(), sessionResponse.WebsocketURL); err != nil {
		return ac.AgentBlockOr(err)
	}
	defer wsClient.closeConn()

	return wsClient.runWsClient()
}

func newReconnector(ac *client.AlpaconClient, sessionID string) *reconnector {
	return &reconnector{
		provision: func(ctx context.Context) (string, error) {
			session, err := ReconnectToSession(ctx, ac, sessionID)
			if err != nil {
				return "", err
			}
			return session.WebsocketURL, nil
		},
		resendSize:  func(ctx context.Context) error { return SendTerminalSize(ctx, ac, sessionID) },
		notice:      utils.TrackedStderr(),
		baseDelay:   reconnectBaseDelay,
		stableAge:   stableConnectionAge,
		maxAttempts: maxReconnectAttempts,
	}
}

// runWsClient runs the session. Raw mode and the stdin reader are entered once and
// span every connection the session goes through: leaving raw mode between
// attempts would echo back whatever was typed into the gap, and re-entering it
// would repaint over the shell the reconnect is trying to restore.
func (wsClient *WebsocketClient) runWsClient() error {
	sigChan, stopSignals := notifySignals()
	defer stopSignals()

	restore, err := enterRawMode()
	if err != nil {
		return err
	}
	defer restore()

	inputChan := make(chan typedInput, 1)

	go wsClient.watchInterrupt(sigChan)
	go wsClient.readUserInput(inputChan)

	wsClient.serveConnections(inputChan)

	return wsClient.err
}

// serveConnections runs the current connection until it ends, then either records
// the session's outcome or replaces the connection. It returns once the session
// has an outcome, which is always recorded by the time it does.
func (wsClient *WebsocketClient) serveConnections(inputChan <-chan typedInput) {
	for {
		conn := wsClient.conn
		started := time.Now() // not the dial: a slow resize in between would age a connection already dropped
		conn.startReader()
		conn.startWriter(inputChan)

		select {
		case <-wsClient.done:
			return
		case <-wsClient.ac.AgentBlocked():
			wsClient.finish(wsClient.ac.AgentBlock())
			return
		case <-conn.ended:
		}

		// A connection ending and the session ending can land together—the remote
		// closing while the user types Ctrl+D. The session's own outcome wins.
		select {
		case <-wsClient.done:
			return
		default:
		}

		conn.close()

		if wsClient.reconnect == nil || endsSession(conn.err) || errors.Is(conn.err, utils.ErrOutput) {
			wsClient.finish(conn.err)
			return
		}
		// Reset only after a connection that held, or a proxy that drops each one never exhausts the budget.
		if time.Since(started) >= wsClient.reconnect.stableAge {
			wsClient.redials = 0
		}
		if !wsClient.redial(inputChan) {
			return
		}
	}
}

// redial moves a dropped session to a new connection and reports whether it did; on false the outcome is recorded.
func (wsClient *WebsocketClient) redial(inputChan <-chan typedInput) bool {
	stopDiscarding := sync.OnceFunc(discardInput(inputChan))
	defer stopDiscarding()
	r := wsClient.reconnect
	// The terminal is still in raw mode, where a bare newline leaves the cursor
	// where it stood, so the notice carries its own carriage returns.
	_, _ = fmt.Fprint(r.notice, "\r\nConnection lost, reconnecting...\r\n")

	// A request the server never answers must not outlive the session: the terminal is in raw mode until this returns.
	ctx, cancel := context.WithCancel(context.Background())
	var watching sync.WaitGroup
	watching.Go(func() {
		select {
		case <-wsClient.done:
			cancel()
		case <-ctx.Done():
		}
	})
	defer func() {
		cancel()
		watching.Wait()
	}()

	for wsClient.redials < r.maxAttempts {
		if !wsClient.wait(reconnectDelay(wsClient.redials, r.baseDelay)) {
			return false // the session ended while waiting
		}
		wsClient.redials++

		websocketURL, err := r.provision(ctx)
		if err != nil {
			// A 4xx is the server refusing rather than failing: the session was
			// closed while the link was down, and asking again only asks again.
			if utils.IsFatalClientError(utils.HTTPStatusCode(err)) {
				wsClient.finish(ErrSessionGone)
				return false
			}
			continue
		}
		if err := wsClient.dial(ctx, websocketURL); err != nil {
			continue
		}
		stopDiscarding() // connected again, so from here on input waits for the writer
		wsClient.conn.generation = wsClient.generation.Add(1)
		// Before the pumps, so the redraw the resize provokes lands on a socket already
		// being read. A refused size is not worth ending a working session over; serveConnections
		// ends it if the refusal says the AI agent is blocked.
		if r.resendSize != nil {
			_ = r.resendSize(ctx)
		}
		return true
	}

	wsClient.finish(ErrReconnectFailed)
	return false
}

// discardInput drops what the user types while no connection can show it, until the returned stop is called.
func discardInput(inputChan <-chan typedInput) (stop func()) {
	quit := make(chan struct{})
	var discarding sync.WaitGroup
	discarding.Go(func() {
		for {
			select {
			case <-inputChan:
			case <-quit:
				return
			}
		}
	})
	return func() {
		close(quit)
		discarding.Wait()
	}
}

// wait blocks for delay, and reports whether the session outlasted it.
func (wsClient *WebsocketClient) wait(delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-wsClient.done:
		return false
	case <-wsClient.ac.AgentBlocked():
		return true // the next request returns the refusal
	case <-timer.C:
		return true
	}
}

// notifySignals returns the signal channel and the stop for the caller to defer.
// Defer the stop before the raw-mode restore so LIFO runs it after: a signal
// arriving mid-teardown lands in the buffered channel instead of killing the
// process with the terminal still in raw mode.
func notifySignals() (chan os.Signal, func()) {
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	// Never read: subscribing alone makes a write to a closed stdout fail instead of killing the process in raw mode.
	pipeChan := make(chan os.Signal, 1)
	signal.Notify(pipeChan, syscall.SIGPIPE)

	return sigChan, func() {
		signal.Stop(sigChan)
		signal.Stop(pipeChan)
	}
}

// enterRawMode returns the restore for the caller to defer.
func enterRawMode() (func(), error) {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return nil, errors.New("stdin is not a terminal")
	}
	oldState, err := term.MakeRaw(int(os.Stdin.Fd()))
	if err != nil {
		return nil, fmt.Errorf("failed to enter raw mode: %w", err)
	}

	return func() { _ = term.Restore(int(os.Stdin.Fd()), oldState) }, nil
}

func (c *connection) readFromServer() {
	// refused holds back the paused notice for a run of refused keystrokes,
	// until output arrives in between.
	originSeen, legacy, warned, refused := false, false, false, false
	for {
		kind, message, err := c.ws.ReadMessage()
		if err != nil {
			c.finish(err)
			return
		}
		switch kind {
		case websocket.TextMessage:
			var origin struct {
				Type      string          `json:"type"`
				Epoch     string          `json:"epoch"`
				Offset    uint64          `json:"offset"`
				Truncated bool            `json:"truncated"`
				ClosesAt  json.RawMessage `json:"closes_at"`
			}
			if json.Unmarshal(message, &origin) != nil {
				continue
			}
			if origin.Type == "refusal" {
				if refused {
					continue
				}
				body, ok := utils.PausedRefusalNotice(message)
				if !ok {
					continue
				}
				refused = true
				notice := c.notice
				if notice == nil {
					notice = utils.TrackedStderr()
				}
				_, _ = fmt.Fprintf(notice, "[%s]\r\n", body)
				continue
			}
			if origin.Type == "idle_warning" {
				var closesAt time.Time
				now := time.Now()
				if err := json.Unmarshal(origin.ClosesAt, &closesAt); err != nil || !closesAt.After(now) {
					continue
				}
				for deadline := range c.idleWarnings {
					if !deadline.After(now) {
						delete(c.idleWarnings, deadline)
					}
				}
				closesAt = closesAt.UTC()
				if _, seen := c.idleWarnings[closesAt]; seen {
					continue
				}
				if c.idleWarnings == nil {
					c.idleWarnings = make(map[time.Time]struct{})
				}
				c.idleWarnings[closesAt] = struct{}{}
				notice := c.notice
				if notice == nil {
					notice = utils.TrackedStderr()
				}
				_, _ = fmt.Fprintf(notice, "[Idle: this session disconnects at %s without input.]\r\n", closesAt.In(c.zone).Format("15:04:05"))
				continue
			}
			if legacy || origin.Type != "replay_origin" || origin.Epoch == "" {
				continue
			}
			originSeen = true
			c.replay.epoch = origin.Epoch
			c.replay.offset = origin.Offset
			if origin.Truncated && c.reconnected && !warned {
				_, _ = fmt.Fprint(c.notice, "[Some output from the time you were disconnected is unavailable. Showing what remains.]\r\n")
				warned = true
			}
		case websocket.BinaryMessage:
			if len(message) > 0 {
				refused = false
			}
			if originSeen {
				c.replay.offset += uint64(len(message))
			} else {
				// A proxy without origins cannot accept an offset from a prior connection.
				legacy = true
				c.replay.epoch = ""
				c.replay.offset = 0
			}
			n, err := os.Stdout.Write(message)
			c.replay.outputWritten = c.replay.outputWritten || n > 0
			if err != nil {
				if errors.Is(err, syscall.EPIPE) {
					c.finish(nil)
				} else {
					c.finish(fmt.Errorf("%w: %w", utils.ErrOutput, err))
				}
				return
			}
		}
	}
}

// readUserInput cannot be released mid-read: a goroutine parked in ReadRune stays
// there until the next keystroke. So one reader serves the whole session; one left
// from a dropped connection would race the next for the user's keystrokes.
func (wsClient *WebsocketClient) readUserInput(inputChan chan<- typedInput) {
	reader := bufio.NewReader(os.Stdin)
	var generation uint64
	for {
		buffered, asked := reader.Buffered() > 0, time.Now()
		char, _, err := reader.ReadRune()
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = nil // the user closing stdin ends the session rather than failing it
			}
			wsClient.finish(err)
			return
		}
		// Input that was already waiting may be the rest of a paste made before a reconnect. Dropping a
		// key typed just after one is safer than running half a command, so it keeps the older connection.
		if !buffered && time.Since(asked) >= pendingReadTime {
			generation = wsClient.generation.Load()
		}
		// After teardown writeToServer is gone, so an unguarded send would park here.
		select {
		case inputChan <- typedInput{text: string(char), generation: generation}:
		case <-wsClient.done:
			return
		}
	}
}

func (c *connection) writeToServer(inputChan <-chan typedInput) {
	// A ticker rather than time.After, which restarts on every arriving rune and
	// so defers the flush for as long as input keeps coming.
	ticker := time.NewTicker(writeFlushInterval)
	defer ticker.Stop()

	var inputBuffer []rune
	for {
		select {
		case <-c.ended:
			// Buffered input goes with the connection: replaying it would submit lines to a
			// shell the user could no longer see.
			return
		case input := <-inputChan:
			if input.generation != c.generation {
				continue // typed before this connection, for a screen the user could no longer see
			}
			inputBuffer = append(inputBuffer, []rune(input.text)...)
		case <-ticker.C:
			select {
			case <-c.blocked:
				return
			default:
			}
			if len(inputBuffer) > 0 {
				err := c.ws.WriteMessage(websocket.BinaryMessage, []byte(string(inputBuffer)))
				if err != nil {
					c.finish(err)
					return
				}
				inputBuffer = []rune{}
			}
		}
	}
}

func sharingInfo(response ShareResponse) {
	displayPassword := response.Password
	hideCredentials := os.Getenv("ALPACON_HIDE_CREDENTIALS") == "true"
	if hideCredentials {
		displayPassword = "********"
	}

	fmt.Fprintf(utils.TrackedStderr(), "\nSession shared. The invitee must enter the password to access the terminal.\n\n")
	fmt.Fprintf(utils.TrackedStderr(), "To join, run:\n")
	fmt.Fprintf(utils.TrackedStderr(), "  alpacon websh join --url=\"%s\" --password=\"%s\"\n\n", response.SharedURL, displayPassword)
	fmt.Fprintf(utils.TrackedStderr(), "Or open the URL in a browser.\n\n")
	fmt.Fprintf(utils.TrackedStderr(), "Share URL:   %s\n", response.SharedURL)
	fmt.Fprintf(utils.TrackedStderr(), "Password:    %s\n", displayPassword)
	fmt.Fprintf(utils.TrackedStderr(), "Read Only:   %v\n", response.ReadOnly)
	fmt.Fprintf(utils.TrackedStderr(), "Expiration:  %s\n", utils.TimeUtils(response.Expiration))

	if hideCredentials {
		fmt.Fprintf(utils.TrackedStderr(), "\nNote: Credentials are hidden. Set ALPACON_HIDE_CREDENTIALS=false to display.\n")
	}
}
