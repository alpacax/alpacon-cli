package testutil

// The two refusals of a blocked AI agent, and the hint each one carries.
const (
	AgentBlockedHint           = "This AI agent has been blocked in this workspace. Stop and tell the person you are working for. Retrying will not succeed."
	WorkspaceAgentsBlockedHint = "AI agent access to this workspace is blocked. Stop and tell the person you are working for. Retrying will not succeed."

	AgentBlockedBody           = `{"code":"agent_blocked","gate":"block","missing":"unblock","decision":"denied","reason_class":"blocked","next_step":{"kind":"stop"},"hint":"` + AgentBlockedHint + `"}`
	WorkspaceAgentsBlockedBody = `{"code":"workspace_agents_blocked","gate":"block","missing":"unblock","decision":"denied","reason_class":"blocked","next_step":{"kind":"stop"},"hint":"` + WorkspaceAgentsBlockedHint + `"}`
)

// OtherForbiddenBodies are 403 bodies that say nothing about a block.
var OtherForbiddenBodies = map[string]string{
	"detail only": `{"detail":"You do not have permission to perform this action."}`,
	"role gate":   `{"code":"rbac_permission_required","gate":"role","missing":"role","hint":"Ask a workspace admin for the role."}`,
	"issued stop": `{"code":"permission_denied","decision":"denied","reason_class":"permission","next_step":{"kind":"stop"},"hint":"Ask a workspace admin."}`,
}
