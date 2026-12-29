package utils

import (
	"fmt"
	"io"
	"net/http"

	"github.com/alpacax/alpacon-cli/pkg/localsignal"
)

// PendingWrite carries review instructions without retaining the response or its secrets.
type PendingWrite struct {
	requestID   string
	review      NextAction
	scopeChange bool
}

// ParsePendingWrite recognizes a write awaiting approval even if its review details are missing.
func ParsePendingWrite(source SignalOriginSource, status int, body []byte) *PendingWrite {
	if status != http.StatusAccepted {
		return nil
	}
	fields, ok := DecodeErrorObject(body)
	if !ok || fields["status"] != PendingApprovalStatus {
		return nil
	}
	id, _ := fields["approval_request_id"].(string)
	if !IsUUID(id) {
		id = ""
	}
	link, _ := fields["review_url"].(string)
	origin := source.LocalSignalOrigin()
	review := NextAction{
		Description: "Review the request under Approvals in the Alpacon web console.",
		URL:         localsignal.ConsoleLink(link, origin.WorkspaceURL, origin.BaseDomain),
	}
	_, requested := fields["requested_scopes"]
	_, added := fields["added_scopes"]
	return &PendingWrite{requestID: id, review: review, scopeChange: requested || added}
}

func (p *PendingWrite) Error() string {
	if p.scopeChange {
		return "Part of this change is waiting for approval."
	}
	return "The change waiting for approval has not been applied yet. Other fields may already be saved."
}

// WriteNotice leaves stdout available for the original response to a raw API call.
func (p *PendingWrite) WriteNotice(w io.Writer, message string) error {
	if p.requestID != "" {
		message += " Request ID: " + p.requestID + "."
	}
	_, err := fmt.Fprintln(w, message, p.review.PlainText())
	return err
}

// PendingAssignment reports the held part of a group or server edit.
func (s *IOStreams) PendingAssignment(p *PendingWrite) error {
	return s.PendingWriteExit(p, "The server assignments are waiting for approval and have not been applied yet. Other fields may already be saved.", nil)
}

// PendingWriteExit preserves a newly issued registration token in the pending JSON result.
func (s *IOStreams) PendingWriteExit(p *PendingWrite, message string, resource any) error {
	exit := NewSilentExitError(ExitCodePendingApproval)
	if !s.IsJSON() {
		return WithOutputError(exit, p.WriteNotice(s.ErrOut, message))
	}
	envelope := struct {
		pendingApprovalJSON
		Applied  bool `json:"applied"`
		Resource any  `json:"resource,omitempty"`
	}{
		pendingApprovalJSON: pendingApprovalJSON{
			Status:      PendingApprovalStatus,
			ExitCode:    ExitCodePendingApproval,
			Message:     message,
			RequestID:   p.requestID,
			Context:     pendingApprovalCtx{RequestID: p.requestID},
			NextActions: []NextAction{p.review},
		},
		Resource: resource,
	}
	s.PrintOpenStatus(envelope, envelope.Status, message)
	return exit
}
