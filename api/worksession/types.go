package worksession

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/alpacax/alpacon-cli/api/event"
	"github.com/alpacax/alpacon-cli/api/types"
	"github.com/alpacax/alpacon-cli/utils"
)

const (
	StatusPending  = "pending"
	StatusApproved = "approved"
	StatusActive   = "active"
	// StatusPaused holds an active session until a person resumes or ends it.
	StatusPaused    = "paused"
	StatusCompleted = "completed"
	StatusExpired   = "expired"
	StatusRevoked   = "revoked"
	StatusRejected  = "rejected"
	StatusCancelled = "cancelled"
)

type WorkSession struct {
	ConsoleURL    string                `json:"console_url,omitempty"`
	ID            string                `json:"id"`
	Title         string                `json:"title"`
	Description   string                `json:"description"`
	ChangeInfo    json.RawMessage       `json:"change_info,omitempty"`
	Status        string                `json:"status"`
	RequesterType string                `json:"requester_type"`
	Scopes        []string              `json:"scopes"`
	Servers       []types.ServerSummary `json:"servers"`
	// ServersHidden and ClustersHidden count the targets left out of Servers and Clusters because
	// the caller does not reach them; nil from a server older than Alpacon Server 2.48.0.
	ServersHidden *int `json:"servers_hidden,omitempty"`
	// Clusters is the one cluster a kube work session targets; a session
	// targets either servers or a cluster, never both.
	Clusters []types.ClusterSummary `json:"clusters"`
	// ClustersHidden counts the clusters left out of Clusters, as ServersHidden does for servers.
	ClustersHidden       *int               `json:"clusters_hidden,omitempty"`
	CreatedBy            *types.UserSummary `json:"created_by"`
	AssignedUser         *types.UserSummary `json:"assigned_user"`
	ApprovalRequestID    string             `json:"approval_request_id"`
	ApprovalRestarted    *bool              `json:"approval_restarted,omitempty"`
	StartsAt             *time.Time         `json:"starts_at"`
	ExpiresAt            time.Time          `json:"expires_at"`
	StartedAt            *time.Time         `json:"started_at"`
	CompletedAt          *time.Time         `json:"completed_at"`
	AddedAt              time.Time          `json:"added_at"`
	UpdatedAt            time.Time          `json:"updated_at"`
	SudoPolicies         []SudoPolicyInline `json:"sudo_policies"`
	ProposedSudoPolicies []SudoPolicyInline `json:"proposed_sudo_policies,omitempty"`
	Adjustments          *Adjustments       `json:"adjustments"`
	Recommendations      []Recommendation   `json:"recommendations"`

	// PendingExtensionRequest is the open extension request, nil when there is none. 'extend'
	// answers 202 with it set when the workspace's approval policy holds the request, and later
	// reads keep it set until the request is approved, rejected, cancelled, or lapses.
	PendingExtensionRequest *PendingExtensionRequest `json:"pending_extension_request"`

	// PendingModificationRequest is the open change request on the session, nil when there is none.
	PendingModificationRequest *PendingModificationRequest `json:"pending_modification_request"`

	// AccountFlag is set when a target server binds the session's account to another person.
	// A server older than 2.44.0 sends no key, so a nil flag is left out rather than invented.
	AccountFlag *AccountFlag `json:"account_flag,omitempty"`

	// TargetAccountUsername is the account the session declares; empty when it declares none.
	TargetAccountUsername string `json:"target_account_username,omitempty"`

	// AdmissionState says who let the session in, that a rule rejected it, or what it waits for, in one
	// of the Admission values. It is empty for a session a person rejected, whose status says so.
	// UnmarshalJSON derives it; the server sends no such key.
	AdmissionState string `json:"admission_state,omitempty"`

	// RiskBandPending is true while a pending session's approvers wait for its AI risk rating; nil
	// from a server that does not send it.
	RiskBandPending *bool `json:"risk_band_pending,omitempty"`

	// RejectionGate and NextStep are set when a rule rejected the session.
	RejectionGate string    `json:"rejection_gate,omitempty"`
	NextStep      *NextStep `json:"next_step,omitempty"`

	// AISuggestion holds the rating, nil until admission is decided; see RiskRating.
	AISuggestion *AISuggestion `json:"ai_suggestion,omitempty"`
}

// PendingModificationRequest is a change to the session waiting on approval. Changes stays raw
// so every key the server sends, changes.servers_hidden among them, reaches the JSON output.
type PendingModificationRequest struct {
	ID        string          `json:"id"`
	Changes   json.RawMessage `json:"changes"`
	AddedAt   time.Time       `json:"added_at"`
	CanCancel bool            `json:"can_cancel"`
}

// AccountFlag says the account the session runs as belongs to another person on some servers.
// Servers holds bare server IDs, only those the caller reaches; ServersHidden counts the rest.
type AccountFlag struct {
	Code          string   `json:"code"`
	Servers       []string `json:"servers"`
	ServersHidden *int     `json:"servers_hidden,omitempty"`
}

// PendingExtensionRequest is the open request 'extend' filed instead of applying at once.
// ExpiresAt is the request's own deadline, never later than the session's expiry when it was
// filed; WorkSession.ExpiresAt keeps its prior value until the request is decided.
type PendingExtensionRequest struct {
	ID                 string    `json:"id"`
	RequestedExpiresAt time.Time `json:"requested_expires_at"`
	ExpiresAt          time.Time `json:"expires_at"`
	Reason             string    `json:"reason"`
	AddedAt            time.Time `json:"added_at"`
}

// Adjustments is the approver's diff; each dimension is set only when changed, nil when unchanged.
type Adjustments struct {
	Scopes  *ScopeDiff  `json:"scopes,omitempty"`
	Servers *ServerDiff `json:"servers,omitempty"`
}

// ScopeDiff holds the requested (old) and granted (new) scope lists.
type ScopeDiff struct {
	Old []string `json:"old"`
	New []string `json:"new"`
}

// ServerDiff holds the requested (old) and granted (new) server lists. OldHidden and NewHidden
// count the servers each side leaves out because the caller does not reach them.
type ServerDiff struct {
	Old       []types.ServerSummary `json:"old"`
	New       []types.ServerSummary `json:"new"`
	OldHidden *int                  `json:"old_hidden,omitempty"`
	NewHidden *int                  `json:"new_hidden,omitempty"`
}

// Recommendation is an admin-confirmed note attached at approval time.
type Recommendation struct {
	ID            string `json:"id"`
	Text          string `json:"text"`
	Severity      string `json:"severity"`
	Source        string `json:"source"`
	AutoCheckable bool   `json:"auto_checkable"`
}

// WorkSessionAttributes is a work session's list row; the Servers and Clusters table text adds
// the hidden count, which JSON carries in ServersHidden and ClustersHidden instead.
type WorkSessionAttributes struct {
	// Active is "*" on the workspace's active session and empty otherwise;
	// cmd/worksession.MarkActive sets it.
	Active         string              `json:"-"                         table:"Active"`
	ID             string              `json:"id"                        table:"ID"`
	Status         string              `json:"status"                    table:"Status"`
	Scopes         string              `json:"scopes"                    table:"Scopes"`
	Servers        utils.AnnotatedText `json:"servers"                   table:"Servers"`
	Clusters       utils.AnnotatedText `json:"clusters"                  table:"Clusters"`
	ExpiresAt      utils.Timestamp     `json:"expires_at"                table:"Expires At"`
	Description    utils.TruncatedText `json:"description"               table:"Description"`
	ServersHidden  *int                `json:"servers_hidden,omitempty"  table:"-"`
	ClustersHidden *int                `json:"clusters_hidden,omitempty" table:"-"`
	AdmissionState string              `json:"admission_state,omitempty" table:"-"`
}

// ChangeInfoInput distinguishes omitted fields from text cleared on update.
type ChangeInfoInput struct {
	Kind      string  `json:"kind,omitempty"`
	Reference *string `json:"reference,omitempty"`
	Recovery  *string `json:"recovery,omitempty"`
}

// WorkSessionCreateRequest targets either Servers or Clusters, never both.
// The lifetime is either ExpiresAt, an absolute RFC3339 time, or Duration,
// which the server counts from activation so an approval wait does not
// shorten it.
type WorkSessionCreateRequest struct {
	ChangeInfo    ChangeInfoInput    `json:"change_info,omitzero"`
	Description   string             `json:"description"`
	RequesterType string             `json:"requester_type"`
	Scopes        []string           `json:"scopes"`
	Servers       []string           `json:"servers,omitempty"`
	Clusters      []string           `json:"clusters,omitempty"`
	ExpiresAt     string             `json:"expires_at,omitempty"`
	Duration      string             `json:"duration,omitempty"`
	SudoPolicies  []SudoPolicyInline `json:"sudo_policies,omitempty"`
	// TargetAccountUsername is the account the work runs as on the servers.
	// Left out, the server decides the account itself.
	TargetAccountUsername string `json:"target_account_username,omitempty"`
}

// SudoPolicyInline is a sudo policy bound to a work session, read from a WorkSession and sent on
// create and update. Commands are the allowed patterns, wildcards permitted. SessionAuthorized lets
// matching sudo run in the approved session without an MFA prompt, the only way a non-interactive
// caller can sudo. There is no Users field: the server binds the policy to the session assignee.
//
// ID is set only on read and on update. An update's sudo_policies is the full desired set: send
// existing policies back with their ID and new ones without, since a policy left out is deleted.
type SudoPolicyInline struct {
	ID                string    `json:"id,omitempty"`
	Commands          []string  `json:"commands"`
	Reason            string    `json:"reason,omitempty"`
	SessionAuthorized bool      `json:"session_authorized"`
	BroadPatterns     *[]string `json:"broad_patterns,omitempty"` // Read-only classification from the server.
}

// MarshalJSON sends both names so older servers receive the same policy.
func (p SudoPolicyInline) MarshalJSON() ([]byte, error) {
	type alias SudoPolicyInline
	return json.Marshal(struct {
		alias
		AllowBypassMFA bool `json:"allow_bypass_mfa"`
	}{alias: alias(p), AllowBypassMFA: p.SessionAuthorized})
}

func (p *SudoPolicyInline) UnmarshalJSON(data []byte) error {
	type alias SudoPolicyInline
	wire := struct {
		*alias
		AllowBypassMFA    json.RawMessage `json:"allow_bypass_mfa"`
		SessionAuthorized json.RawMessage `json:"session_authorized"`
	}{alias: (*alias)(p)}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	// Presence, rather than truth, decides which name wins.
	if wire.SessionAuthorized != nil {
		return json.Unmarshal(wire.SessionAuthorized, &p.SessionAuthorized)
	}
	if wire.AllowBypassMFA != nil {
		return json.Unmarshal(wire.AllowBypassMFA, &p.SessionAuthorized)
	}
	return nil
}

// sudoPoliciesForRequest drops response-only data without modifying the caller's policies.
func sudoPoliciesForRequest(policies []SudoPolicyInline) []SudoPolicyInline {
	policies = slices.Clone(policies)
	for i := range policies {
		policies[i].BroadPatterns = nil
	}
	return policies
}

// WorkSessionUpdateRequest is a partial update: omitempty leaves unset fields untouched.
// SudoPolicies replaces the whole set, so existing policies must be sent back or they are deleted;
// an empty slice is omitted, so this request cannot clear policies.
type WorkSessionUpdateRequest struct {
	ChangeInfo   ChangeInfoInput    `json:"change_info,omitzero"`
	Title        string             `json:"title,omitempty"`
	Description  string             `json:"description,omitempty"`
	Scopes       []string           `json:"scopes,omitempty"`
	Servers      []string           `json:"servers,omitempty"`
	StartsAt     string             `json:"starts_at,omitempty"`
	ExpiresAt    string             `json:"expires_at,omitempty"`
	SudoPolicies []SudoPolicyInline `json:"sudo_policies,omitempty"`
}

// WorkSessionExtendRequest is the payload for the extend action. The server requires Reason
// (work_session_extension_reason_required otherwise); it is omitted when empty so a caller without
// --reason gets that refusal rather than an empty string sent.
type WorkSessionExtendRequest struct {
	ExpiresAt string `json:"expires_at"`
	Reason    string `json:"reason,omitempty"`
}

// TimelineItem represents a single event in a work session's activity timeline.
// All event types share this struct; type-specific fields are zero-valued for other types.
type TimelineItem struct {
	Type      string  `json:"type"`
	Timestamp *string `json:"timestamp"`
	ID        string  `json:"id"`
	ServerID  *string `json:"server_id"`

	// shared across session-like types (websh_session, tunnel_session, ftp_session)
	Username   string  `json:"username"`
	Groupname  string  `json:"groupname"`
	ClosedAt   *string `json:"closed_at"`
	ClientType string  `json:"client_type"`

	// command
	Shell              string  `json:"shell"`
	Line               string  `json:"line"`
	Success            *bool   `json:"success"`
	Denied             bool    `json:"denied"`
	ElapsedTime        float64 `json:"elapsed_time"`
	VerificationStatus string  `json:"verification_status"`
	event.CommandRejection
	// The error code of the command's latest refused sudo, such as
	// work_session_scope_not_allowed; null when none was refused. Sent stays
	// false for a server that does not send the key.
	SudoRefusalReason types.SentString `json:"sudo_refusal_reason,omitzero"`

	// tunnel_session
	IsTunnel   bool `json:"is_tunnel"`
	TargetPort *int `json:"target_port"`

	// file_upload / file_download
	Name string `json:"name"`
	Size int64  `json:"size"`

	// sudo_grant: Status is shared by the grant's entries.
	// EntryOutcome describes this entry and can be absent on older servers.
	GrantType    string  `json:"grant_type"`
	Status       string  `json:"status"`
	EntryOutcome string  `json:"entry_outcome"`
	Command      *string `json:"command"`
	OneTime      bool    `json:"one_time"`
	// The rest tell how this sudo's request went. Each is nil when the server
	// does not send it.
	SudoGrantID  *string        `json:"sudo_grant_id"`
	EntryKind    *string        `json:"entry_kind"`
	Decision     *string        `json:"decision"`
	DecidedAt    *string        `json:"decided_at"`
	RequestEntry *SudoEntryLink `json:"request_entry"`
	// RefusalReason is the grant's refusal code, "" when it has none.
	RefusalReason *string `json:"refusal_reason"`
	RequiresMFA   *bool   `json:"requires_mfa"`

	// websh_session: record_chunks_total is nil both when the server sends null
	// (it could not count) and when it sends no key (it predates the count), so
	// neither reads as "no recording".
	RecordChunksTotal *int `json:"record_chunks_total"`
}

// IsRejected says a command item was refused before it ran; every rejection,
// the agent's signature refusal included, leaves verification_status rejected.
func (t TimelineItem) IsRejected() bool {
	return event.IsRejectedStatus(t.VerificationStatus)
}

// SudoEntryLink names the sudo that filed the request a later sudo rode on.
// EnteredAt is nil when that sudo belongs to another work session.
type SudoEntryLink struct {
	EntryID   *string `json:"entry_id"`
	EntryKind string  `json:"entry_kind"`
	EnteredAt *string `json:"entered_at"`
}

// TimelineSudo is a sudo item's flow as the server sent it, for JSON output.
type TimelineSudo struct {
	GrantID       *string        `json:"sudo_grant_id,omitempty"`
	EntryKind     *string        `json:"entry_kind,omitempty"`
	EntryOutcome  string         `json:"entry_outcome,omitempty"`
	Decision      *string        `json:"decision,omitempty"`
	DecidedAt     *string        `json:"decided_at,omitempty"`
	RequestEntry  *SudoEntryLink `json:"request_entry,omitempty"`
	RefusalReason *string        `json:"refusal_reason,omitempty"`
	RequiresMFA   *bool          `json:"requires_mfa,omitempty"`
	// GrantStatus is the grant's status, shared by every sudo on it.
	GrantStatus string `json:"grant_status,omitempty"`
}

type TimelineAttributes struct {
	ID                     string              `json:"id"        table:"-"`
	Time                   utils.Timestamp     `json:"timestamp" table:"Time"`
	Type                   string              `json:"type"      table:"Type"`
	Server                 string              `json:"server"    table:"Server"`
	User                   string              `json:"user"      table:"User"`
	Details                utils.TruncatedText `json:"details"   table:"Details"`
	event.CommandRejection `table:"-"`
	SudoRefusalReason      types.SentString `json:"sudo_refusal_reason,omitzero" table:"-"`
	Sudo                   *TimelineSudo    `json:"sudo,omitempty" table:"-"`
}

// RecordChunk is one entry of the per-session recording route's cursor envelope.
type RecordChunk struct {
	AddedAt string `json:"added_at"`
	Record  string `json:"record"`
}

func EndedStatuses() []string {
	return types.EndedWorkSessionStatuses()
}

func IsEndedStatus(status string) bool {
	return types.IsEndedWorkSessionStatus(status)
}
