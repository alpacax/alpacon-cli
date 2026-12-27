package event

import (
	"errors"
	"fmt"
	"net/url"
	"sync"
	"time"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/utils"
)

const (
	watchHandshakeTimeout = 10 * time.Second
	watchFrameBuffer      = 256

	// Bounded so a compromised server cannot grow the CLI's memory without limit.
	watchFrameLimit = 1024 * 1024
)

// Watcher streams raw event frames for one event type. Event channel tokens are
// single-use, so every dial attempt provisions its own session and re-subscribes once
// connected. When WaitConnected returns false, or Done closes later, Err holds the reason if it was fatal.
type Watcher struct {
	*wsListener
	ac              *client.AlpaconClient
	eventType       EventType
	targetID        string
	frames          chan []byte
	reconnected     chan struct{}
	reconnectFailed chan error

	stateMu    sync.Mutex // guards channelID, subscribed, warned, err
	channelID  string
	subscribed bool
	warned     bool
	err        error
}

func NewWatcher(ac *client.AlpaconClient, eventType EventType, targetID string) *Watcher {
	w := &Watcher{
		ac:              ac,
		eventType:       eventType,
		targetID:        targetID,
		frames:          make(chan []byte, watchFrameBuffer),
		reconnected:     make(chan struct{}, 1),
		reconnectFailed: make(chan error, 1),
	}
	w.wsListener = newProvisionedWSListener(ac, w.provisionSession, watchHandshakeTimeout)
	w.readLimit = watchFrameLimit
	w.handleFrame = w.handleMessage
	w.onConnected = w.subscribe
	w.onDialFailed = w.announceOutage
	return w
}

// Only after a first success: before that, a retryable attempt is worth another try
// inside WaitConnected's window rather than ending the command.
func (w *Watcher) announceOutage(cause error) {
	w.stateMu.Lock()
	subscribed := w.subscribed
	w.stateMu.Unlock()

	if subscribed {
		_ = w.fail(cause)
	}
}

func (w *Watcher) Frames() <-chan []byte { return w.frames }

// Reconnected fires on each re-subscribe. Events published while disconnected are
// lost for good: the event channel has no history to replay.
func (w *Watcher) Reconnected() <-chan struct{} { return w.reconnected }

// ReconnectFailed reports the first failure of each outage, so a stream whose
// reconnects keep failing is distinguishable from a quiet one.
func (w *Watcher) ReconnectFailed() <-chan error { return w.reconnectFailed }

// Done closes once the Watcher stops.
func (w *Watcher) Done() <-chan struct{} { return w.done }

// Close stops the Watcher and waits for its listener to end, its own requests and dial included. A
// best-effort close of a session whose dial failed may still be in flight, bounded by eventSessionCloseTimeout.
// Call it only after Start, and never from a callback the listener runs.
func (w *Watcher) Close() {
	w.Stop()
	<-w.stopped
}

// Err returns the error that stopped the Watcher: one before it ever subscribed, or a blocked AI agent.
func (w *Watcher) Err() error {
	w.stateMu.Lock()
	defer w.stateMu.Unlock()
	return w.err
}

// The session request carries neither --type nor --target, so only a fatal 4xx proves
// retrying pointless. Anything else gets the retry window a dial failure already gets.
func (w *Watcher) sessionCreateFailed(cause error) error {
	if isFatalRequestError(cause) {
		return w.fail(cause)
	}

	w.announceOutage(cause)
	return cause
}

func (w *Watcher) provisionSession() (*EventSessionResponse, error) {
	session, err := CreateEventSession(w.ctx, w.ac)
	if err != nil {
		return nil, w.sessionCreateFailed(err)
	}

	// Rejected here because the dialer's own *url.Error quotes the whole URL, and this
	// URL carries a live channel token. Only the inner reason is safe to keep.
	if _, err := url.Parse(session.WebsocketURL); err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		cause := fmt.Errorf("server returned a malformed event channel URL: %w", err)
		w.closeRejectedSession(session.ID, cause)
		return nil, w.fail(cause)
	}

	w.stateMu.Lock()
	w.channelID = session.ChannelID
	w.stateMu.Unlock()

	return session, nil
}

// closeRejectedSession waits on the close only when the rejection stops the Watcher:
// the command then exits through os.Exit, which would drop a background close unsent.
func (w *Watcher) closeRejectedSession(id string, cause error) {
	w.stateMu.Lock()
	stops := w.failureStopsLocked()
	if stops {
		w.err = cause // before the close, which can outlast WaitConnected's window
	}
	w.stateMu.Unlock()

	if !stops {
		w.closeUnopenedSession(id)
		return
	}
	if id != "" {
		closeSession(w.ac, id, eventSessionCloseTimeout)
	}
}

func (w *Watcher) subscribe() error {
	w.stateMu.Lock()
	channelID := w.channelID
	first := !w.subscribed
	w.stateMu.Unlock()

	if err := SubscribeEvent(w.ctx, w.ac, channelID, w.eventType, w.targetID); err != nil {
		return w.fail(err)
	}

	w.stateMu.Lock()
	w.subscribed = true
	w.warned = false
	// An unread notice describes an outage that is over: leaving it queued would
	// misreport a healthy stream and crowd out the next outage's notice.
	select {
	case <-w.reconnectFailed:
	default:
	}
	w.stateMu.Unlock()

	if !first {
		select {
		case w.reconnected <- struct{}{}:
		default:
		}
	}

	return nil
}

// failureStopsLocked reports whether a failure now stops the Watcher. The caller holds stateMu.
func (w *Watcher) failureStopsLocked() bool { return !w.subscribed }

// A failure before any successful subscribe is fatal, so a bad target or an expired
// login surfaces the server's own message rather than a generic connect timeout.
// Later failures are ordinary reconnect material, except the refusal of a blocked AI agent.
func (w *Watcher) fail(cause error) error {
	if w.stopping() {
		return cause
	}
	w.stateMu.Lock()
	fatal := w.failureStopsLocked() || utils.IsAgentBlocked(cause)
	if fatal {
		w.err = cause
	}
	announce := !fatal && !w.warned
	w.stateMu.Unlock()

	if fatal {
		w.Stop()
		return cause
	}

	if announce {
		// Never park the dial loop on an undrained notice; warned is set only on a
		// delivered one, so a dropped notice is re-announced next attempt.
		select {
		case w.reconnectFailed <- cause:
			w.stateMu.Lock()
			w.warned = true
			w.stateMu.Unlock()
		default:
		}
	}

	return cause
}

func (w *Watcher) handleMessage(raw []byte) {
	// Copied because raw is handed to another goroutine through frames.
	frame := make([]byte, len(raw))
	copy(frame, raw)

	select {
	case w.frames <- frame:
	case <-w.done:
	}
}
