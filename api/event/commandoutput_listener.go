package event

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/utils"
)

const (
	commandOutputChunkBuffer = 256

	// commandOutputConnectTimeout bounds the dial and doubles as the callers'
	// WaitConnected budget, so a slow dial can't outlive the wait.
	commandOutputConnectTimeout = 5 * time.Second
)

// ChunkEvent is a single command_output chunk emitted by the listener.
type ChunkEvent struct {
	Seq     int
	Content string
}

// CommandOutputListener subscribes to a single command's chunk stream over the
// event WebSocket, exposing chunks on Chunks() and the command's fin on
// Finished().
//
// Lifecycle: NewCommandOutputListener -> Start -> subscribeTo -> (consume Chunks) -> Stop.
// Stop is idempotent and safe to call from any goroutine. Event channel tokens are
// single-use, so every dial provisions its own session and re-subscribes.
type CommandOutputListener struct {
	*wsListener
	ac         *client.AlpaconClient
	cmdMu      sync.Mutex // guards commandID, serverID
	commandID  string
	serverID   string
	stateMu    sync.Mutex // guards channelID, subscribed, err
	channelID  string
	subscribed bool
	err        error
	chunks     chan ChunkEvent
	finished   chan struct{}
	// finAtRisk closes once the fin may never arrive: the connection dropped after
	// the command was targeted, or the fin subscription did not go in.
	finAtRisk     chan struct{}
	finAtRiskOnce sync.Once
}

// commandOutputEnvelope is the WS message format emitted by the server. One
// struct for both payloads: command_output names the command in command_id,
// command_fin in id.
type commandOutputEnvelope struct {
	EventType EventType `json:"event_type"`
	Payload   struct {
		CommandID string `json:"command_id"`
		Seq       int    `json:"seq"`
		Content   string `json:"content"`
		ID        string `json:"id"`
	} `json:"payload"`
}

// NewCommandOutputListener constructs a listener without connecting. ac may be nil only
// for a test that never calls Start. Targets are set later by subscribeTo, because the
// command is submitted only once the WebSocket is connected.
func NewCommandOutputListener(ac *client.AlpaconClient) *CommandOutputListener {
	l := &CommandOutputListener{
		ac:        ac,
		chunks:    make(chan ChunkEvent, commandOutputChunkBuffer),
		finished:  make(chan struct{}, 1),
		finAtRisk: make(chan struct{}),
	}
	l.wsListener = newProvisionedWSListener(ac, l.provisionSession, commandOutputConnectTimeout)
	l.handleFrame = l.handleMessage
	l.onConnected = l.subscribe
	l.onDisconnected = l.handleDisconnect
	return l
}

// Err returns why the listener could not connect, so a caller that only sees
// WaitConnected time out can still report the server's own reason.
func (l *CommandOutputListener) Err() error {
	l.stateMu.Lock()
	defer l.stateMu.Unlock()
	return l.err
}

func (l *CommandOutputListener) provisionSession() (*EventSessionResponse, error) {
	session, err := CreateEventSession(l.ctx, l.ac)
	if err != nil {
		if l.stopping() {
			return nil, err
		}
		l.stateMu.Lock()
		l.err = err
		// Before the first subscribe a fatal 4xx gives up, since the caller falls back to polling
		// anyway. Once streaming, every status is retried so the run keeps its live output, except
		// the refusal of a blocked AI agent.
		fatal := utils.IsAgentBlocked(err) || (!l.subscribed && isFatalRequestError(err))
		l.stateMu.Unlock()

		if fatal {
			l.Stop()
		}
		return nil, err
	}

	l.stateMu.Lock()
	l.channelID = session.ChannelID
	l.err = nil
	l.stateMu.Unlock()

	return session, nil
}

// subscribeTo issues the first subscription; every later connect re-issues it through onConnected.
func (l *CommandOutputListener) subscribeTo(commandID, serverID string) error {
	l.setTargets(commandID, serverID)
	return l.subscribe()
}

func (l *CommandOutputListener) subscribe() error {
	// A fatal session failure can stop the listener between WaitConnected and subscribeTo,
	// and a subscription on its channel would succeed with nothing reading it. Checking again
	// after subscribing narrows that window but does not close it.
	if err := l.halted(); err != nil {
		return err
	}

	l.cmdMu.Lock()
	commandID, serverID := l.commandID, l.serverID
	l.cmdMu.Unlock()

	// The command is submitted only after the WS is up, so the first connect has
	// nothing to subscribe to yet.
	if commandID == "" {
		return nil
	}

	l.stateMu.Lock()
	channelID := l.channelID
	l.stateMu.Unlock()

	if err := SubscribeEvent(l.ctx, l.ac, channelID, EventTypeCommandOutput, commandID); err != nil {
		if utils.IsAgentBlocked(err) {
			l.Stop()
		}
		return err
	}

	// Chunks carry no end marker, so without this the exit waits for the poll to
	// notice. Best effort: on failure that poll stays the only terminal signal.
	if serverID == "" || SubscribeEvent(l.ctx, l.ac, channelID, EventTypeCommandFin, serverID) != nil {
		l.markFinAtRisk()
	}

	if err := l.halted(); err != nil {
		return err
	}

	l.stateMu.Lock()
	l.subscribed = true
	l.stateMu.Unlock()

	return nil
}

// halted reports why the listener stopped, or nil while it is live. It wraps the reason
// provisionSession recorded, so the caller's fallback warning names the server's refusal.
func (l *CommandOutputListener) halted() error {
	select {
	case <-l.done:
	default:
		return nil
	}

	if cause := l.Err(); cause != nil {
		return fmt.Errorf("event listener stopped while subscribing: %w", cause)
	}
	return errors.New("event listener stopped while subscribing")
}

// Chunks returns a receive-only channel of parsed chunk events.
func (l *CommandOutputListener) Chunks() <-chan ChunkEvent { return l.chunks }

// Finished fires when the command reaches a terminal state, which the chunks
// never say: they carry no end marker.
func (l *CommandOutputListener) Finished() <-chan struct{} { return l.finished }

// FinAtRisk closes once Finished may never fire for the targeted command.
func (l *CommandOutputListener) FinAtRisk() <-chan struct{} { return l.finAtRisk }

// handleMessage parses one WS frame and routes it: a chunk onto chunks, a fin onto
// finished. Non-matching frames (other event types, another command's id, parse
// failure) are silently dropped.
func (l *CommandOutputListener) handleMessage(raw []byte) {
	var env commandOutputEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return
	}
	l.cmdMu.Lock()
	cid := l.commandID
	l.cmdMu.Unlock()

	switch env.EventType {
	case EventTypeCommandOutput:
		if env.Payload.CommandID != cid {
			return
		}
		select {
		case l.chunks <- ChunkEvent{Seq: env.Payload.Seq, Content: env.Payload.Content}:
		case <-l.done:
		}
	case EventTypeCommandFin:
		// Subscribed per server, so every other command on it lands here too.
		if env.Payload.ID != cid {
			return
		}
		select {
		case l.finished <- struct{}{}:
		default:
		}
	}
}

// handleDisconnect marks the fin at risk once a command is targeted; a drop before
// that loses nothing, since the next connect subscribes afresh.
func (l *CommandOutputListener) handleDisconnect() {
	l.cmdMu.Lock()
	targeted := l.commandID != ""
	l.cmdMu.Unlock()
	if targeted {
		l.markFinAtRisk()
	}
}

func (l *CommandOutputListener) markFinAtRisk() {
	l.finAtRiskOnce.Do(func() { close(l.finAtRisk) })
}

func (l *CommandOutputListener) setTargets(commandID, serverID string) {
	l.cmdMu.Lock()
	l.commandID = commandID
	l.serverID = serverID
	l.cmdMu.Unlock()
}
