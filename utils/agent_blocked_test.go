package utils

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

type blockStub struct {
	status int
	code   string
}

func (e blockStub) Error() string       { return "refused" }
func (e blockStub) ErrorCode() string   { return e.code }
func (e blockStub) ErrorSource() string { return "" }
func (e blockStub) HTTPStatusCode() int { return e.status }

func TestIsAgentBlocked(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil"},
		{name: "no response", err: errors.New("agent_blocked")},
		{name: "this agent", err: blockStub{403, "agent_blocked"}, want: true},
		{name: "every agent", err: blockStub{403, "workspace_agents_blocked"}, want: true},
		{name: "wrapped", err: fmt.Errorf("polling failed: %w", blockStub{403, "agent_blocked"}), want: true},
		{name: "another status", err: blockStub{409, "agent_blocked"}},
		{name: "another code", err: blockStub{403, "rbac_permission_required"}},
		{name: "no code", err: blockStub{status: 403}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, IsAgentBlocked(tt.err))
		})
	}
}

func TestABlockMetWhileStartingMFAIsNotAnMFAFailure(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		cause   error
		blocked bool
	}{
		"blocked": {cause: blockStub{403, AgentBlocked}, blocked: true},
		"another": {cause: blockStub{403, "rbac_permission_required"}},
	} {
		err := HandleCommonErrors(MarkSubmission(blockStub{403, AuthMFARequired}), "web", ErrorHandlerCallbacks{
			OnMFARequired: func(string) error { return tt.cause },
		})

		assert.Equal(t, tt.blocked, IsAgentBlocked(err), name)
		assert.Equal(t, !tt.blocked, strings.Contains(err.Error(), "MFA authentication failed"), "%s: %s", name, err)
	}
}
