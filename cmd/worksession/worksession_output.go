package worksession

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/alpacax/alpacon-cli/api/types"
	wsapi "github.com/alpacax/alpacon-cli/api/worksession"
	"github.com/alpacax/alpacon-cli/utils"
)

type workSessionMutationOutput struct {
	PendingApproval   bool               `json:"pending_approval,omitempty"`
	OK                bool               `json:"ok"`
	Operation         string             `json:"operation"`
	Message           string             `json:"message"`
	WorkSessionID     string             `json:"work_session_id,omitempty"`
	Status            string             `json:"status,omitempty"`
	ExpiresAt         string             `json:"expires_at,omitempty"`
	ApprovalRequestID string             `json:"approval_request_id,omitempty"`
	ApprovalRestarted *bool              `json:"approval_restarted,omitempty"`
	PendingRequestID  string             `json:"pending_request_id,omitempty"`
	ActiveWorksession *string            `json:"active_worksession"`
	WorkSession       *wsapi.WorkSession `json:"work_session,omitempty"`
}

func newWorkSessionMutationOutput(operation, message string, session *wsapi.WorkSession, activeWorksession *string) workSessionMutationOutput {
	output := workSessionMutationOutput{
		OK:                true,
		Operation:         operation,
		Message:           message,
		ActiveWorksession: activeWorksession,
		WorkSession:       session,
	}
	if session != nil {
		output.WorkSessionID = session.ID
		output.Status = session.Status
		output.ApprovalRequestID = session.ApprovalRequestID
		output.ExpiresAt = formatMutationExpiresAt(session.ExpiresAt)
	}
	return output
}

func newWorkSessionExtendOutput(id, expiresAt string) workSessionMutationOutput {
	return workSessionMutationOutput{
		OK:            true,
		Operation:     opExtend,
		Message:       fmt.Sprintf("Work session %s extended to %s.", id, expiresAt),
		WorkSessionID: id,
		ExpiresAt:     expiresAt,
	}
}

// extendPendingMessage describes an extension request the server queued (202) and returns the
// human message with the request id, the requested expiry, and the request's own deadline split
// out. A nil req gets a generic message. req.ExpiresAt is the request's deadline, not the
// session's, so the message says the session's current expiry is unchanged.
func extendPendingMessage(id string, req *wsapi.PendingExtensionRequest) (message, requestID, requestedExpiresAt, deadline string) {
	if req == nil {
		return fmt.Sprintf("Work session %s: the extension is pending approval.", id), "", "", ""
	}
	requestedExpiresAt = formatMutationExpiresAt(req.RequestedExpiresAt)
	deadline = formatMutationExpiresAt(req.ExpiresAt)
	message = fmt.Sprintf(
		"Work session %s: extension to %s is pending approval (request %s). If no one decides, the request expires at %s and the session's current expiry is unchanged.",
		id, requestedExpiresAt, req.ID, deadline,
	)
	return message, req.ID, requestedExpiresAt, deadline
}

func newWorkSessionCancelOutput(id string) workSessionMutationOutput {
	return workSessionMutationOutput{
		OK:            true,
		Operation:     opCancel,
		Message:       fmt.Sprintf("Work session %s cancelled.", id),
		WorkSessionID: id,
		Status:        wsapi.StatusCancelled,
	}
}

func formatMutationExpiresAt(expiresAt time.Time) string {
	if expiresAt.IsZero() {
		return ""
	}
	return expiresAt.UTC().Format(time.RFC3339)
}

// The success lines below echo values the API stores unchecked, the description
// most of all, and CliSuccess writes them straight to the terminal.
func createSuccessMessage(session *wsapi.WorkSession) string {
	status := utils.SanitizeTerminalText(session.Status)
	if text := admissionText(session.AdmissionState); text != "" {
		status += ", " + text
	}
	if session.ApprovalRequestID != "" {
		return fmt.Sprintf("Work session created: %s (status: %s, approval request: %s)",
			utils.SanitizeTerminalText(session.ID),
			status,
			utils.SanitizeTerminalText(session.ApprovalRequestID))
	}
	return fmt.Sprintf("Work session created: %s (status: %s)",
		utils.SanitizeTerminalText(session.ID), status)
}

func updateSuccessMessage(session *wsapi.WorkSession) string {
	return fmt.Sprintf("Work session %s updated (status: %s).",
		utils.SanitizeTerminalText(session.ID), utils.SanitizeTerminalText(session.Status))
}

func newWorkSessionUpdateOutput(session *wsapi.WorkSession, status int, req wsapi.WorkSessionUpdateRequest, sudo bool) workSessionMutationOutput {
	output := newWorkSessionMutationOutput(opUpdate, updateSuccessMessage(session), session, nil)
	output.ApprovalRestarted = session.ApprovalRestarted
	if status != http.StatusAccepted {
		return output
	}
	output.PendingApproval = true
	title := req.Title != ""
	description := req.Description != ""
	scopes := req.Scopes
	servers := len(req.Servers) > 0
	if pending := session.PendingModificationRequest; pending != nil {
		var fields map[string]json.RawMessage
		if json.Unmarshal(pending.Changes, &fields) == nil && len(fields) > 0 {
			scopes = nil
			if raw, ok := fields["scopes"]; ok {
				if err := json.Unmarshal(raw, &scopes); err != nil {
					scopes = req.Scopes
				}
			}
			_, title = fields["title"]
			_, description = fields["description"]
			_, servers = fields["servers"]
			_, sudo = fields["sudo_policies"]
		}
	}
	var changes []string
	if title {
		changes = append(changes, "title")
	}
	if description {
		changes = append(changes, "description")
	}
	if len(scopes) > 0 {
		changes = append(changes, "requested scopes ("+joinOrNone(scopes)+")")
	}
	if servers {
		changes = append(changes, "target servers")
	}
	if sudo {
		changes = append(changes, "sudo policies")
	}
	change := "update"
	if len(changes) > 0 {
		change = strings.Join(changes, ", ")
	}
	request := ""
	if pending := session.PendingModificationRequest; pending != nil && pending.ID != "" {
		output.PendingRequestID = pending.ID
		request = " (request " + utils.SanitizeTerminalText(pending.ID) + ")"
	}
	output.Message = fmt.Sprintf("Work session %s: %s pending approval%s. Current scopes: %s.", utils.SanitizeTerminalText(session.ID), change, request, joinOrNone(session.Scopes))
	return output
}

func activeWorkSessionSetMessage(successPrefix, id, desc string) string {
	suffix := ""
	// Stripped first: a description of nothing but control bytes would print as
	// empty parentheses.
	if stripped := utils.SanitizeTerminalText(desc); stripped != "" {
		suffix = fmt.Sprintf(" (%s)", stripped)
	}
	return fmt.Sprintf("%sActive work-session set to %s%s.",
		utils.SanitizeTerminalText(successPrefix), utils.SanitizeTerminalText(id), suffix)
}

func printWorkSessionMutationJSON(ios *utils.IOStreams, output workSessionMutationOutput) error {
	if err := utils.PrintJSONValue(ios.Out, output); err != nil {
		if errors.Is(err, utils.ErrOutput) {
			return workSessionOutputError(err, output)
		}
		return utils.NewEnvelopeExitError(output.Operation, err, "Failed to marshal work-session result: %s", err)
	}
	return nil
}

func workSessionOutputError(err error, output workSessionMutationOutput) error {
	id := output.WorkSessionID
	result := utils.Failure{Operation: output.Operation, WorkSessionID: id, Message: strings.TrimSuffix(output.Message, ".")}
	switch output.Operation {
	case opCreate:
		result.Message = "Work session " + id + " was created"
		if output.ActiveWorksession != nil {
			result.Message += " and set as active"
		}
		result.Created = []utils.CreatedStep{{Step: "work_session", ID: id}}
		result.NextActions = []utils.NextAction{statusReadAction(id)}
	case opUse:
		result.Message = "Work session " + id + " was set as active"
	case opUpdate:
		if output.PendingApproval {
			result.Message = "The update to work session " + id + " was submitted for approval"
		} else {
			result.Message = "Work session " + id + " was updated"
		}
	}
	return utils.MutationOutputError(err, result)
}

func formatAdjustments(adj *wsapi.Adjustments) string {
	if adj == nil {
		return ""
	}
	var lines []string
	if adj.Scopes != nil {
		lines = append(lines, fmt.Sprintf("  scopes:  %s → %s",
			joinOrNone(adj.Scopes.Old), joinOrNone(adj.Scopes.New)))
	}
	if adj.Servers != nil {
		lines = append(lines, fmt.Sprintf("  servers: %s → %s",
			joinServerNames(adj.Servers.Old, adj.Servers.OldHidden), joinServerNames(adj.Servers.New, adj.Servers.NewHidden)))
	}
	return strings.Join(lines, "\n")
}

// The approver writes this text freely and the server stores it unchecked, so a
// control sequence here rewrites the requester's terminal.
func formatRecommendations(recs []wsapi.Recommendation) string {
	if len(recs) == 0 {
		return ""
	}
	lines := make([]string, len(recs))
	for i, r := range recs {
		// Fall back after stripping: a severity made only of control bytes is
		// empty by the time it reaches the format string.
		sev := utils.SanitizeTerminalText(r.Severity)
		if sev == "" {
			sev = "info"
		}
		lines[i] = fmt.Sprintf("  [%s] %s", strings.ToUpper(sev), utils.SanitizeTerminalText(r.Text))
	}
	return strings.Join(lines, "\n")
}

// PrintSessionAdvisories shows the session's risk rating once admission is decided, and what the
// approver changed or recommended, such as a scope dropped from the request. Text mode only—JSON
// callers return before reaching this.
func PrintSessionAdvisories(ios *utils.IOStreams, session *wsapi.WorkSession) {
	if rating := session.RiskRating(); rating != "" {
		ios.Info("Risk rating: %s", utils.SanitizeTerminalText(rating))
	}
	if block := formatAdjustments(session.Adjustments); block != "" {
		ios.Warning("Approver adjusted your request:\n%s", block)
	}
	if block := formatRecommendations(session.Recommendations); block != "" {
		ios.Info("Recommendations from approver:\n%s", block)
	}
}

func joinOrNone(items []string) string {
	if len(items) == 0 {
		return "none"
	}
	sanitized := make([]string, len(items))
	for i, item := range items {
		sanitized[i] = utils.SanitizeTerminalText(item)
	}
	return strings.Join(sanitized, ", ")
}

// joinServerNames says "none" only when the server counted no server it left unnamed, since an
// approver's side can name nothing the caller reaches and still hold servers.
func joinServerNames(servers []types.ServerSummary, hidden *int) string {
	if len(servers) == 0 && utils.HiddenCount(hidden) == 0 {
		return "none"
	}
	names := make([]string, len(servers))
	for i, s := range servers {
		names[i] = utils.SanitizeTerminalText(s.Name)
	}
	return utils.JoinReached(names, hidden, "server")
}
