package event

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/utils"
)

const (
	// waitConnectTimeout covers one provision + dial (watchHandshakeTimeout) plus the
	// subscribe round trip that follows it.
	waitConnectTimeout = 15 * time.Second

	// catchUpSource marks a frame the CLI built from a REST read. A server frame never
	// carries it, so a consumer can tell the two apart.
	catchUpSource = "catch_up"

	// catchUpRetryTick paces a catch-up read that failed with an error that may clear; the
	// gap widens through utils.NextPollBackoff, and the wait's own deadline ends it.
	catchUpRetryTick = time.Second
)

const (
	OutcomeError Outcome = iota
	OutcomeMatched
	OutcomeFailed
	OutcomeTimeout
	OutcomeCanceled
)

// Outcome is how a Wait ended. OutcomeError is the zero value: it is only returned
// alongside a non-nil error, so a caller that forgets to check err still sees it.
type Outcome int

// CatchUpFunc reads the target's current state over REST and returns it in the event
// channel's sub_type vocabulary. It closes the window between subscribing and the
// server's next publish, which is otherwise unrecoverable: the channel has no history.
// ctx is cancelled when the wait ends, so a read still in flight stops with it.
type CatchUpFunc func(ctx context.Context) (subType string, err error)

// ErrWrongTarget is what a CatchUpFunc returns when the read answered for another resource; it ends the wait.
var ErrWrongTarget = errors.New("the catch-up read answered for another resource")

// WaitOptions carries everything type-specific about a wait. Keeping it injected is why
// this package needs no knowledge of any event type.
type WaitOptions struct {
	// CatchUp may be nil for a type with no REST projection.
	CatchUp CatchUpFunc
	OK      []string
	Fail    []string
	Timeout time.Duration
}

// Waiter blocks until one event decides the wait, then returns it. Reconnects and
// session reprovisioning are inherited from Watcher.
type Waiter struct {
	*Watcher
	opts          WaitOptions
	catchUpFailed chan error
	catchUps      sync.WaitGroup     // reads startCatchUp began; Wait joins them before returning
	stopCatchUp   context.CancelFunc // ends the previous catch-up's retries; touched only by Wait
	caughtUp      bool               // the current catch-up has read the state; touched only by Wait
	lastSubType   string             // the latest sub type a frame or a read showed; touched only by Wait
	framed        bool               // a frame arrived since the current catch-up began; touched only by Wait
}

// waitFrame reads only the field that decides a wait; the frame reaches the caller
// verbatim, so nothing else is modelled here.
type waitFrame struct {
	Payload struct {
		SubType string `json:"sub_type"`
	} `json:"payload"`
}

// synthesizedFrame is not the full server payload—fields a real frame carries
// (category, data, ts, seq) are absent here.
type synthesizedFrame struct {
	EventType string                  `json:"event_type"`
	Payload   synthesizedFramePayload `json:"payload"`
}

type synthesizedFramePayload struct {
	SubType string `json:"sub_type"`
	Source  string `json:"source"`
}

// NewWaiter constructs a Waiter without connecting. Call Wait.
func NewWaiter(ac *client.AlpaconClient, eventType EventType, targetID string, opts WaitOptions) *Waiter {
	return &Waiter{
		Watcher:       NewWatcher(ac, eventType, targetID),
		opts:          opts,
		catchUpFailed: make(chan error, 1),
	}
}

// CaughtUp reports whether the catch-up since the last (re)connect read the current state.
// Call it once Wait has returned.
func (w *Waiter) CaughtUp() bool { return w.caughtUp }

// LastSubType is the latest sub type seen since the last (re)connect, from a frame or a catch-up
// read that no frame has overtaken; "" if none. Call it once Wait has returned.
func (w *Waiter) LastSubType() string { return w.lastSubType }

// CatchUpFailed reports a catch-up that could not be read. Buffered at one: a caller
// that misses a notice loses nothing a later one does not also carry.
func (w *Waiter) CatchUpFailed() <-chan error { return w.catchUpFailed }

// Wait blocks until an event matches, the timeout elapses, or Stop is called. The
// returned frame is the server's bytes verbatim, except on a catch-up hit where it is
// synthesized. A non-nil error means the wait could not run; Outcome is meaningless then.
//
// Wait returns only once the listener and any catch-up read have stopped (see Close).
func (w *Waiter) Wait() ([]byte, Outcome, error) {
	w.Start()
	defer func() {
		w.Close()
		w.catchUps.Wait()
	}()

	if !w.WaitConnected(waitConnectTimeout) {
		// A rejected subscription is not retried, so its message is the useful one.
		if err := w.Err(); err != nil {
			return nil, OutcomeError, err
		}
		if w.isStopped() {
			return nil, OutcomeCanceled, nil
		}
		return nil, OutcomeError, fmt.Errorf("timed out connecting to the event channel after %s", waitConnectTimeout)
	}

	timer := time.NewTimer(w.opts.Timeout)
	defer timer.Stop()

	// Only now: a catch-up before the subscription stands would leave a window in which
	// a publish reaches nobody.
	catchUp := w.startCatchUp()

	for {
		select {
		case <-w.done:
			return w.undecided(OutcomeCanceled)
		case <-timer.C:
			return w.undecided(OutcomeTimeout)
		case <-w.Reconnected():
			catchUp = w.startCatchUp()
		case read := <-catchUp:
			if frame, outcome, err, decided := w.takeCatchUp(read, &catchUp); decided {
				return frame, outcome, err
			}
		case raw := <-w.Frames():
			subType := subTypeOf(raw)
			if subType != "" {
				w.lastSubType, w.framed = subType, true
			}
			if outcome, decided := w.classify(subType); decided {
				return raw, outcome, nil
			}
		}
	}
}

// undecided ends the wait with no event. A queued reconnect clears what was seen, since it
// came from the connection before.
func (w *Waiter) undecided(outcome Outcome) ([]byte, Outcome, error) {
	select {
	case <-w.Reconnected():
		w.caughtUp, w.lastSubType = false, ""
	default:
	}
	return nil, outcome, nil
}

// takeCatchUp decides the wait on a read that shows a deciding state, which happened whenever it was
// read. Anything else yields to a queued reconnect, since it predates it, and a fresh read starts.
func (w *Waiter) takeCatchUp(read catchUpRead, catchUp *<-chan catchUpRead) ([]byte, Outcome, error, bool) {
	if read.err == nil {
		if outcome, decided := w.classify(read.subType); decided {
			w.noteRead(read.subType)
			return w.synthesize(read.subType), outcome, nil, true
		}
	}
	select {
	case <-w.Reconnected():
		*catchUp = w.startCatchUp()
		return nil, OutcomeError, nil, false
	default:
	}
	if read.err != nil {
		return nil, OutcomeError, read.err, true
	}
	w.caughtUp = read.subType != "" // a 200 with no status read nothing
	w.noteRead(read.subType)
	return nil, OutcomeError, nil, false
}

// noteRead records a catch-up read as the last state unless a frame since it began is newer.
func (w *Waiter) noteRead(subType string) {
	if subType != "" && !w.framed {
		w.lastSubType = subType
	}
}

func (w *Waiter) isStopped() bool {
	select {
	case <-w.done:
		return true
	default:
		return false
	}
}

// startCatchUp runs the read off the wait loop, since the REST call has no deadline of its own, and
// ends the previous one's; nil when there is nothing to read, which blocks forever in a select.
func (w *Waiter) startCatchUp() <-chan catchUpRead {
	w.caughtUp, w.lastSubType, w.framed = false, "", false // what was seen before a reconnect may be gone
	if w.opts.CatchUp == nil {
		return nil
	}
	if w.stopCatchUp != nil {
		w.stopCatchUp()
	}
	ctx, cancel := context.WithCancel(w.ctx)
	w.stopCatchUp = cancel

	result := make(chan catchUpRead, 1) // replaced on reconnect, so a stale read is dropped
	w.catchUps.Go(func() {
		for attempt := 0; ; attempt++ {
			subType, err := w.opts.CatchUp(ctx)
			if err == nil || errors.Is(err, ErrWrongTarget) {
				result <- catchUpRead{subType: subType, err: err}
				return
			}
			if ctx.Err() != nil {
				return
			}
			// Retried until the wait ends: a healthy channel never reconnects, so nothing else
			// would read the state again.
			retry := utils.IsTransientRequestError(err)
			if attempt == 0 || !retry { // once per run of failures, so a retried read does not repeat the notice
				w.notifyCatchUpFailed(err, !retry)
			}
			if !retry {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(utils.NextPollBackoff(catchUpRetryTick, attempt, utils.RetryAfter(err))):
			}
		}
	})
	return result
}

// notifyCatchUpFailed posts err without blocking; final replaces a notice not yet taken,
// so a read that stops retrying is not hidden behind the failure it followed.
func (w *Waiter) notifyCatchUpFailed(err error, final bool) {
	select {
	case w.catchUpFailed <- err:
		return
	default:
	}
	if !final {
		return
	}
	select {
	case <-w.catchUpFailed:
	default:
	}
	select {
	case w.catchUpFailed <- err:
	default:
	}
}

type catchUpRead struct {
	subType string
	err     error
}

func (w *Waiter) classify(subType string) (Outcome, bool) {
	switch {
	case subType == "":
		return OutcomeError, false
	case slices.Contains(w.opts.OK, subType):
		return OutcomeMatched, true
	case slices.Contains(w.opts.Fail, subType):
		return OutcomeFailed, true
	default:
		return OutcomeError, false
	}
}

func (w *Waiter) synthesize(subType string) []byte {
	frame, err := json.Marshal(synthesizedFrame{
		EventType: string(w.eventType),
		Payload:   synthesizedFramePayload{SubType: subType, Source: catchUpSource},
	})
	if err != nil {
		return nil
	}
	return frame
}

// subTypeOf returns "" for a frame that cannot be read, which classify treats as
// undecided—a malformed frame must not end a wait.
func subTypeOf(raw []byte) string {
	var frame waitFrame
	if err := json.Unmarshal(raw, &frame); err != nil {
		return ""
	}
	return frame.Payload.SubType
}
