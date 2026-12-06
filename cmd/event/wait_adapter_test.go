package event

import (
	"testing"
	"time"

	eventapi "github.com/alpacax/alpacon-cli/api/event"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWorkSessionStatusSubType(t *testing.T) {
	t.Parallel()
	// The event channel and the REST projection agree everywhere except active.
	// Reusing the REST status verbatim would silently never match an approval.
	tests := []struct {
		status string
		want   string
	}{
		{status: "active", want: "activated"},
		{status: "pending", want: "pending"},
		{status: "approved", want: "approved"},
		{status: "rejected", want: "rejected"},
		{status: "expired", want: "expired"},
		{status: "revoked", want: "revoked"},
		{status: "cancelled", want: "cancelled"},
		{status: "completed", want: "completed"},
	}

	for _, tt := range tests {
		t.Run(tt.status, func(t *testing.T) {
			assert.Equal(t, tt.want, workSessionStatusSubType(tt.status))
		})
	}
}

func TestResolveWaitOptions_RegisteredTypeGetsItsDefaults(t *testing.T) {
	t.Parallel()
	opts, err := resolveWaitOptions("work_session", nil, false, time.Minute)

	require.NoError(t, err)
	assert.Equal(t, []string{"approved", "activated"}, opts.OK)
	assert.ElementsMatch(t, []string{"rejected", "expired", "revoked", "cancelled", "completed"}, opts.Fail)
	assert.Equal(t, time.Minute, opts.Timeout)
}

func TestAttachCatchUp_OnlyARegisteredTypeWithATarget(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		eventType eventapi.EventType
		target    string
		want      bool
	}{
		{"registered type with a target", "work_session", "ws-uuid", true},
		{"no target leaves nothing to read", "work_session", "", false},
		{"unregistered type has no read", "notification", "ws-uuid", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			opts := attachCatchUp(nil, tt.eventType, tt.target, eventapi.WaitOptions{})

			assert.Equal(t, tt.want, opts.CatchUp != nil)
		})
	}
}

func TestResolveWaitOptions_FailFastKeepsTheFailureSetBesideUntil(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		until    []string
		failFast bool
		wantFail []string
	}{
		{"until alone keeps no failure status", []string{"activated"}, false, nil},
		{"fail-fast keeps every failure status", []string{"activated"}, true, []string{"completed", "expired", "revoked", "rejected", "cancelled"}},
		{"a failure status named in until becomes a success", []string{"activated", "completed"}, true, []string{"expired", "revoked", "rejected", "cancelled"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			opts, err := resolveWaitOptions("work_session", tt.until, tt.failFast, time.Minute)

			require.NoError(t, err)
			assert.Equal(t, tt.until, opts.OK)
			assert.ElementsMatch(t, tt.wantFail, opts.Fail)
		})
	}
}

func TestResolveWaitOptions_UnregisteredTypeNeedsUntil(t *testing.T) {
	t.Parallel()
	opts, err := resolveWaitOptions("notification", []string{"created"}, false, time.Minute)

	require.NoError(t, err)
	assert.Equal(t, []string{"created"}, opts.OK)

	_, err = resolveWaitOptions("notification", nil, false, time.Minute)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "--until is required")
}

func TestResolveWaitOptions_OptionsAreEventAPITyped(t *testing.T) {
	t.Parallel()
	// Guards the seam: cmd owns the domain knowledge, api/event stays type-ignorant.
	var opts eventapi.WaitOptions
	opts, err := resolveWaitOptions("work_session", nil, false, time.Minute)
	require.NoError(t, err)
	assert.NotEmpty(t, opts.OK)
}

func TestResolveWaitOptions_FailFastNeedsABuiltInFailureSet(t *testing.T) {
	t.Parallel()

	_, err := resolveWaitOptions("notification", []string{"created"}, true, time.Minute)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "--fail-fast needs a type with built-in failure sub types")
}

func TestCatchUpRecovers_OnlySubTypesTheCurrentStateCanShow(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		target   string
		until    []string
		failFast bool
		want     bool
	}{
		{"create's suggested wait reads every state it can move to", "ws-uuid", []string{"activated", "resumed"}, true, true},
		{"a failure status is read back as itself", "ws-uuid", []string{"completed"}, false, true},
		{"activated alone is hidden by a pause after activation", "ws-uuid", []string{"activated"}, true, false},
		{"activated without fail-fast is hidden by a session that ends", "ws-uuid", []string{"activated", "resumed"}, false, false},
		{"resumed alone is read back as activated", "ws-uuid", []string{"resumed"}, true, false},
		{"approved alone is lost once the session starts", "ws-uuid", []string{"approved"}, true, false},
		{"no target leaves nothing to read", "", []string{"activated", "resumed"}, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			opts, err := resolveWaitOptions("work_session", tt.until, tt.failFast, time.Minute)
			require.NoError(t, err)
			opts = attachCatchUp(nil, "work_session", tt.target, opts)

			got := catchUpRecovers("work_session", opts)

			assert.Equal(t, tt.want, got)
		})
	}
}

func TestOpenWaitActionsAdvisesOnTheLastStateOnlyForATarget(t *testing.T) {
	t.Parallel()
	again := waitAgainAction(true)
	resume := waitAdapters["work_session"].advice["paused"]
	tests := []struct {
		name     string
		target   string
		lastSeen string
		want     []utils.NextAction
	}{
		{"paused target", "550e8400-e29b-41d4-a716-446655440000", "paused", []utils.NextAction{resume, again}},
		{"paused with no target", "", "paused", []utils.NextAction{again}},
		{"pending target", "550e8400-e29b-41d4-a716-446655440000", "pending", []utils.NextAction{again}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, openWaitActions("work_session", tt.target, tt.lastSeen, true))
		})
	}
}
