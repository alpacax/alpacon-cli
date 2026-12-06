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
		// A pause is listed as resumed, the frame that ends a wait on a paused session.
		after: map[string][]string{
			"approved":                append([]string{workSessionActivatedEvent}, wsapi.EndedStatuses()...),
			workSessionActivatedEvent: append([]string{"resumed"}, wsapi.EndedStatuses()...),
		},
		readAs: map[string]string{"resumed": workSessionActivatedEvent},
		advice: map[string]utils.NextAction{
			"paused": {Description: "the session was paused when last seen: an authorized person must use Resume on it in the Alpacon web console before it can be used"},
		},
	},
}

// waitAdapter is the per-type knowledge event wait needs. Types with no entry are
// driven entirely by --until, which is why an unknown type still works.
type waitAdapter struct {
	ok      []string
	fail    []string
	catchUp func(ac *client.AlpaconClient, targetID string) eventapi.CatchUpFunc
	// after lists the sub types the state can move on to from a success sub type; each must
	// still end the wait, or a catch-up read made after the move hides the event asked for.
	after map[string][]string
	// readAs maps a transition sub type to the one current state shows once it has happened.
	readAs map[string]string
	advice map[string]utils.NextAction
}

// openWaitActions advises on the target's last state only with a target, since without one the
// sub type may be any resource's.
func openWaitActions(eventType eventapi.EventType, targetID, lastSubType string, recovered bool) []utils.NextAction {
	again := waitAgainAction(recovered)
	if advice, ok := waitAdapters[eventType].advice[lastSubType]; ok && targetID != "" {
		return []utils.NextAction{advice, again}
	}
	return []utils.NextAction{again}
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

// catchUpRecovers reports whether a rerun's catch-up read would still show every success sub type
// in opts, so an exit-4 rerun loses nothing published before it starts.
func catchUpRecovers(eventType eventapi.EventType, opts eventapi.WaitOptions) bool {
	adapter, registered := waitAdapters[eventType]
	if !registered || opts.CatchUp == nil {
		return false
	}
	decides := func(subType string) bool {
		return slices.Contains(opts.OK, subType) || slices.Contains(opts.Fail, subType)
	}
	return !slices.ContainsFunc(opts.OK, func(subType string) bool {
		if shown, transition := adapter.readAs[subType]; transition {
			if !slices.Contains(opts.OK, shown) {
				return true
			}
			subType = shown
		}
		if !slices.Contains(adapter.ok, subType) && !slices.Contains(adapter.fail, subType) {
			return true
		}
		return slices.ContainsFunc(adapter.after[subType], func(next string) bool { return !decides(next) })
	})
}
