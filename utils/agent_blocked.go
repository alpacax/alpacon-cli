package utils

import "net/http"

const (
	// AgentBlocked and WorkspaceAgentsBlocked ride a 403: a person blocked this AI agent, or every
	// AI agent in the workspace. Nothing the client sends clears either one.
	AgentBlocked           = "agent_blocked"
	WorkspaceAgentsBlocked = "workspace_agents_blocked"
)

// IsAgentBlocked reports whether err is the server's refusal of a blocked AI agent. A loop that
// gets one ends with it: it never sends again, reconnects or reports another outcome.
func IsAgentBlocked(err error) bool {
	if HTTPStatusCode(err) != http.StatusForbidden {
		return false
	}
	switch StructuredErrorCode(err) {
	case AgentBlocked, WorkspaceAgentsBlocked:
		return true
	}
	return false
}
