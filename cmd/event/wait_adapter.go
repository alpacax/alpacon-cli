package event

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	eventapi "github.com/alpacax/alpacon-cli/api/event"
	wsapi "github.com/alpacax/alpacon-cli/api/worksession"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/utils"
)

const (
	eventTypeWorkSession = "work_session"

	// The one place the event channel's vocabulary and the REST projection disagree:
	// the channel publishes activated where the resource reports active.
	workSessionActiveStatus   = "active"
	workSessionActivatedEvent = "activated"
)

// waitAdapters maps each event type that event wait knows to its adapter. ok is copied by
// hand from the status changes the server publishes; fail is the list the REST commands read.
var waitAdapters = map[eventapi.EventType]waitAdapter{
	eventTypeWorkSession: {
		ok:      []string{"approved", workSessionActivatedEvent},
		fail:    wsapi.EndedStatuses(),
		catchUp: workSessionCatchUp,
		check:   utils.NextAction{Description: "run alpacon work-session describe with the --target ID to see the session's current state: it may already be active or ended, and a paused session needs an authorized person to use Resume on it in the Alpacon web console before it can be used again. describe shows only the current state, not the changes the session went through to reach it"},
		again:   utils.NextAction{Description: "if alpacon work-session describe shows the session has not ended, run the same command again, or raise --timeout, to wait for the next matching change. Events are not replayed: the new run sees a change made before it subscribes only through its current-state read, which finds the state the session is in, never a resume"},
	},
}

// waitAdapter is the per-type knowledge event wait needs. Types with no entry are
// driven entirely by --until, which is why an unknown type still works.
type waitAdapter struct {
	ok      []string
	fail    []string
	catchUp func(ac *client.AlpaconClient, targetID string) eventapi.CatchUpFunc
	check   utils.NextAction // how to read the target's current state; zero when the type has no reader
	again   utils.NextAction // when a rerun can still see a matching change
}

var waitAgainUnchecked = utils.NextAction{Description: "an event published before the next run starts is not delivered to it, so check its source for one first; then run the same command again to wait for later events, or raise --timeout"}

// openWaitActions is the exit-4 advice. It never rests on what this run saw, since an event
// published before a rerun subscribes reaches neither run.
func openWaitActions(eventType eventapi.EventType, targetID string) []utils.NextAction {
	if adapter := waitAdapters[eventType]; targetID != "" && adapter.check.Description != "" {
		return []utils.NextAction{adapter.check, adapter.again}
	}
	return []utils.NextAction{waitAgainUnchecked}
}

// workSessionStatusSubType translates a REST status into the event channel's vocabulary
// so one set of conditions covers both paths.
func workSessionStatusSubType(status string) string {
	if status == workSessionActiveStatus {
		return workSessionActivatedEvent
	}
	return status
}

func workSessionCatchUp(ac *client.AlpaconClient, targetID string) eventapi.CatchUpFunc {
	return func(ctx context.Context) (string, error) {
		session, err := wsapi.GetWorkSessionWithContext(ctx, ac, targetID)
		if err != nil {
			return "", err
		}
		if !sameUUID(session.ID, targetID) {
			return "", fmt.Errorf("%w: work session %q instead of %q", eventapi.ErrWrongTarget, session.ID, targetID)
		}
		return workSessionStatusSubType(session.Status), nil
	}
}

// sameUUID compares two UUIDs by value, since the server answers in canonical form whichever
// spelling it was sent; a value that is not a UUID compares as written.
func sameUUID(a, b string) bool {
	av, aok := uuidHex(a)
	bv, bok := uuidHex(b)
	if !aok || !bok {
		return a == b
	}
	return av == bv
}

// uuidHex returns s's 32 hex digits in lowercase, reading the spellings the server parses:
// any case, with or without hyphens, braces or a urn:uuid: prefix.
func uuidHex(s string) (string, bool) {
	s = strings.ToLower(s)
	s = strings.TrimPrefix(s, "urn:")
	s = strings.TrimPrefix(s, "uuid:")
	s = strings.ReplaceAll(strings.Trim(s, "{}"), "-", "")
	if len(s) != 32 || strings.Trim(s, "0123456789abcdef") != "" {
		return "", false
	}
	return s, true
}

func resolveWaitOptions(eventType eventapi.EventType, until []string, failFast bool, timeout time.Duration) (eventapi.WaitOptions, error) {
	adapter, registered := waitAdapters[eventType]
	if failFast && len(adapter.fail) == 0 {
		return eventapi.WaitOptions{}, fmt.Errorf("--fail-fast needs a type with built-in failure sub types, and %s has none", eventType)
	}

	opts := eventapi.WaitOptions{Timeout: timeout}
	switch {
	case len(until) > 0:
		opts.OK = until
		if failFast {
			opts.Fail = slices.DeleteFunc(slices.Clone(adapter.fail), func(status string) bool { return slices.Contains(until, status) })
		}
	case registered:
		opts.OK, opts.Fail = adapter.ok, adapter.fail
	default:
		return eventapi.WaitOptions{}, fmt.Errorf("--until is required for %s: this CLI has no built-in end condition for it", eventType)
	}

	return opts, nil
}

// attachCatchUp gives opts the type's catch-up read, whatever --until says, since the
// subscribe/publish race does not depend on which sub types the caller waits for.
func attachCatchUp(ac *client.AlpaconClient, eventType eventapi.EventType, targetID string, opts eventapi.WaitOptions) eventapi.WaitOptions {
	if adapter, registered := waitAdapters[eventType]; registered && adapter.catchUp != nil && targetID != "" {
		opts.CatchUp = adapter.catchUp(ac, targetID)
	}
	return opts
}
