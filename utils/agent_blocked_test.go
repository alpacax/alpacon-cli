package utils

import (
	"errors"
	"fmt"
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
