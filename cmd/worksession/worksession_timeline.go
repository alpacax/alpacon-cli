package worksession

import (
	"fmt"
	"io"
	"strings"
	"sync"
	"text/tabwriter"
	"unicode/utf8"

	wsapi "github.com/alpacax/alpacon-cli/api/worksession"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

// recordingJSON is one Websh terminal, numbered as `recording --index` counts them.
type recordingJSON struct {
	Index             int             `json:"index"`
	WebshSessionID    string          `json:"websh_session_id"`
	Time              utils.Timestamp `json:"time"`
	Server            string          `json:"server"`
	RecordChunksTotal *int            `json:"record_chunks_total"`
	Status            string          `json:"status"`
}

func newWorkSessionTimelineCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	var noRecords bool

	cmd := &cobra.Command{
		Use:     "timeline SESSION_ID",
		Aliases: []string{"tl"},
		Short:   "Show the activity timeline for a work session",
		Long: `Show the activity timeline for a work session.

For an open session that started before the plan's viewing period, the timeline reports the cutoff.

Recordings are not embedded in the timeline. The recordings section lists each
Websh terminal with the number of recording chunks it has ("unknown" when the
server cannot count them) and the command that shows one:
alpacon work-session recording SESSION_ID --index N. --no-records leaves the
section out.`,
		Args: cobra.ExactArgs(1),
		Example: `  alpacon work-session timeline 550e8400-e29b-41d4-a716-446655440000
  alpacon work-session timeline 550e8400-e29b-41d4-a716-446655440000 --no-records
  alpacon work-session tl 550e8400-e29b-41d4-a716-446655440000 --output json
  alpacon work-session recording 550e8400-e29b-41d4-a716-446655440000 --index 2`,
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			ac, err := newClient()
			if err != nil {
				return utils.NewEnvelopeExitError(opTimeline, err, "Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			id := args[0]

			var (
				items        []wsapi.TimelineItem
				historyStart *string
				session      *wsapi.WorkSession
				timelineErr  error
				sessionErr   error
				wg           sync.WaitGroup
			)
			wg.Go(func() {
				items, historyStart, timelineErr = wsapi.GetWorkSessionTimeline(ac, id)
			})
			wg.Go(func() {
				session, sessionErr = wsapi.GetWorkSession(ac, id) // best-effort: server names degrade to IDs on failure
			})
			wg.Wait()

			if timelineErr != nil {
				return utils.NewEnvelopeExitError(opTimeline, timelineErr, "Failed to retrieve work session timeline: %s.", timelineErr)
			}

			if utils.IsAgentBlocked(sessionErr) {
				ios.Warning("Could not resolve server names; showing IDs instead: %s", sessionErr)
			}

			serverMap := map[string]string{}
			if session != nil {
				for _, s := range session.Servers {
					serverMap[s.ID] = s.Name
				}
			}

			rows := make([]wsapi.TimelineAttributes, 0, len(items))
			var terminals []wsapi.TimelineItem
			for i := range items {
				// A server too old to know include_records sends the recordings
				// anyway; they are not timeline rows.
				if items[i].Type == "websh_record" {
					continue
				}
				if !noRecords && wsapi.IsTerminal(&items[i]) {
					terminals = append(terminals, items[i])
				}
				rows = append(rows, projectTimelineAttributes(&items[i], serverMap))
			}

			if ios.IsJSON() {
				return outputTimelineJSON(ios, rows, terminals, id, serverMap, historyStart)
			}

			noteTimelineHistoryStart(ios, historyStart)
			out, flush := ios.PagedOutput()
			printTimelineTableTo(out, rows)
			if len(terminals) > 0 {
				printRecordingsSectionTo(out, terminals, id, serverMap)
			}
			return flush()
		}),
	}
	cmd.Flags().BoolVar(&noRecords, "no-records", false,
		"Hide the recordings section (an empty recordings list in JSON)")
	return cmd
}

func recordingStatus(total *int) string {
	switch {
	case total == nil || *total < 0:
		return "unknown"
	case *total == 0:
		return "no recording"
	case *total == 1:
		return "1 chunk"
	default:
		return fmt.Sprintf("%d chunks", *total)
	}
}

func recordingCommand(sessionID string, index int) string {
	return fmt.Sprintf("alpacon work-session recording %s --index %d", sessionID, index)
}

func resolveTimestamp(ts *string) utils.Timestamp {
	if ts == nil {
		return utils.Timestamp{}
	}
	return utils.ParseLocalTimestamp(*ts)
}

func noteTimelineHistoryStart(ios *utils.IOStreams, historyStart *string) {
	if historyStart != nil {
		ios.Info("Entries before %s are older than this plan's viewing period and aren't listed.",
			utils.SanitizeTerminalText(resolveTimestamp(historyStart).String()))
	}
}

func resolveServer(serverID *string, serverMap map[string]string) string {
	if serverID == nil {
		return ""
	}
	if name, ok := serverMap[*serverID]; ok {
		return name
	}
	return *serverID
}

// The rows bypass utils.PrintTable, so the sanitizing pass every other table
// gets has to happen here. Server and user names are set by whoever registered
// them, and a control sequence in a column erases the audit line it sits on.
func printTimelineTableTo(w io.Writer, rows []wsapi.TimelineAttributes) {
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	_, _ = fmt.Fprintln(tw, "TIME\tTYPE\tSERVER\tUSER\tDETAILS")
	for _, row := range rows {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n",
			utils.SanitizeTerminalText(row.Time.String()),
			utils.SanitizeTerminalText(row.Type),
			utils.SanitizeTerminalText(row.Server),
			utils.SanitizeTerminalText(row.User),
			utils.SanitizeTerminalText(row.Details.String()))
	}
	_ = tw.Flush()
}

// printRecordingsSectionTo numbers the terminals as --index takes them, and gives no hint to a
// terminal known to have no recording.
func printRecordingsSectionTo(w io.Writer, terminals []wsapi.TimelineItem, sessionID string, serverMap map[string]string) {
	label := "terminals"
	if len(terminals) == 1 {
		label = "terminal"
	}
	_, _ = fmt.Fprintf(w, "\n─── Recordings (%d %s) %s\n", len(terminals), label, strings.Repeat("─", 40))
	for i := range terminals {
		term := &terminals[i]
		_, _ = fmt.Fprintf(w, "[%d]  %s  %s  %s\n", i+1,
			utils.SanitizeTerminalText(resolveTimestamp(term.Timestamp).String()),
			utils.SanitizeTerminalText(resolveServer(term.ServerID, serverMap)),
			recordingStatus(term.RecordChunksTotal))
		if total := term.RecordChunksTotal; total == nil || *total != 0 {
			_, _ = fmt.Fprintf(w, "     %s\n", utils.SanitizeTerminalText(recordingCommand(sessionID, i+1)))
		}
	}
}

func outputTimelineJSON(ios *utils.IOStreams, rows []wsapi.TimelineAttributes, terminals []wsapi.TimelineItem, sessionID string, serverMap map[string]string, historyStart *string) error {
	recEntries := make([]recordingJSON, len(terminals))
	for i := range terminals {
		term := &terminals[i]
		recEntries[i] = recordingJSON{
			Index:             i + 1,
			WebshSessionID:    term.ID,
			Time:              resolveTimestamp(term.Timestamp),
			Server:            resolveServer(term.ServerID, serverMap),
			RecordChunksTotal: term.RecordChunksTotal,
			Status:            recordingStatus(term.RecordChunksTotal),
		}
	}
	out := map[string]any{
		"timeline":      rows,
		"recordings":    recEntries,
		"history_start": resolveTimestamp(historyStart),
	}
	// Not a plain Marshal: the shared writer escapes the format and C1 runes that
	// encoding/json leaves alone, and this output is read in a terminal too.
	if err := utils.PrintJSONValue(ios.Out, out); err != nil {
		return utils.NewEnvelopeExitError(opTimeline, err, "Failed to serialize timeline: %s.", err)
	}
	return nil
}

func projectTimelineAttributes(item *wsapi.TimelineItem, serverMap map[string]string) wsapi.TimelineAttributes {
	return wsapi.TimelineAttributes{
		ID:                item.ID,
		Time:              resolveTimestamp(item.Timestamp),
		Type:              formatType(item.Type),
		Server:            resolveServer(item.ServerID, serverMap),
		User:              item.Username,
		Details:           formatDetails(item),
		CommandRejection:  item.CommandRejection,
		SudoRefusalReason: item.SudoRefusalReason,
		Sudo:              timelineSudo(item),
	}
}

// timelineSudo carries a sudo item's flow into JSON output; nil for other
// items and for a server that sends none of it.
func timelineSudo(item *wsapi.TimelineItem) *wsapi.TimelineSudo {
	if item.Type != "sudo_grant" {
		return nil
	}
	sudo := wsapi.TimelineSudo{
		GrantID:       item.SudoGrantID,
		EntryKind:     item.EntryKind,
		EntryOutcome:  item.EntryOutcome,
		Decision:      item.Decision,
		DecidedAt:     item.DecidedAt,
		RequestEntry:  item.RequestEntry,
		RefusalReason: item.RefusalReason,
		RequiresMFA:   item.RequiresMFA,
	}
	if sudo == (wsapi.TimelineSudo{}) {
		return nil
	}
	// Every grant has a status, so an older server's row stays without a flow.
	sudo.GrantStatus = item.Status
	return &sudo
}

func formatTimestamp(ts string) string {
	return utils.FormatTimestamp(ts)
}

func formatType(t string) string {
	switch t {
	case "websh_session":
		return "websh"
	case "tunnel_session":
		return "tunnel"
	case "ftp_session":
		return "ftp"
	case "file_upload":
		return "upload"
	case "file_download":
		return "download"
	case "sudo_grant":
		return "sudo grant"
	default:
		return t
	}
}

// formatDetails cuts only the command text in a table; JSON gets it whole.
func formatDetails(item *wsapi.TimelineItem) utils.TruncatedText {
	switch item.Type {
	case "command":
		status := "unknown"
		if item.IsRejected() {
			status = item.Label()
		} else if item.Denied {
			status = "denied"
		} else if item.SudoRefusalReason.Value != "" {
			// The command was allowed to run but the host refused a sudo inside it,
			// so its exit status alone would read as an ordinary failure.
			status = "sudo denied: " + utils.SanitizeTerminalText(item.SudoRefusalReason.Value)
		} else if item.Success != nil {
			if *item.Success {
				status = "ok"
			} else {
				status = "failed"
			}
		}
		return truncatedAfter(fmt.Sprintf("[%s] ", status), utils.SanitizeTerminalText(item.Line), 60)

	case "websh_session":
		state := sessionState(item.ClosedAt)
		if item.ClientType != "" {
			return whole(fmt.Sprintf("%s (client: %s)", state, item.ClientType))
		}
		return whole(state)

	case "tunnel_session":
		state := sessionState(item.ClosedAt)
		if item.TargetPort != nil {
			return whole(fmt.Sprintf("port %d %s", *item.TargetPort, state))
		}
		return whole(state)

	case "ftp_session":
		return whole(sessionState(item.ClosedAt))

	case "file_upload":
		return whole(fmt.Sprintf("↑ %s (%s)", utils.SanitizeTerminalText(item.Name), formatSize(item.Size)))

	case "file_download":
		return whole(fmt.Sprintf("↓ %s (%s)", utils.SanitizeTerminalText(item.Name), formatSize(item.Size)))

	case "sudo_grant":
		state := sudoEntryState(item)
		detail := fmt.Sprintf("%s: %s", item.GrantType, state)
		if item.RequestEntry != nil {
			// A later sudo names its request; what became of it is told once,
			// on the row of the sudo that filed it.
			if link := sudoRequestLink(item); link != "" {
				detail += ", " + link
			}
		} else if state == "not allowed" {
			detail += sudoRequestOutcome(item)
		} else if decision := requestDecision(item); state == "allowed" && decision != "" {
			// A filing that ran says when it was decided; what the grant met after is not its own.
			detail += ", " + decision
		}
		if item.Command != nil && *item.Command != "" {
			return truncatedAfter(detail+" — ", utils.SanitizeTerminalText(*item.Command), 40)
		}
		return whole(detail)

	default:
		return whole("")
	}
}

// sudoEntryState says what became of this sudo: a sudo held for an approval,
// and a wait a refusal or an expiry ended, read not allowed. Without an outcome
// it falls back to the grant's status, which every sudo of the grant shares.
func sudoEntryState(item *wsapi.TimelineItem) string {
	// An older server sends no outcome; its row reads the kept approval.
	if item.EntryOutcome == "" && approvalEnding(item) == "kept for the next run" {
		return "kept for the next run"
	}
	switch item.EntryOutcome {
	case "allowed":
		return "allowed"
	case "not_allowed", "held_for_approval":
		// A held attempt was refused immediately. Its request can still be approved later.
		return "not allowed"
	case "waiting":
		switch item.Status {
		case "pending_approval", "pending_mfa":
			// The grant names what the sudo waits for.
		case "rejected", "expired":
			// A session end or an expiry ends the wait without settling it.
			return "not allowed"
		default:
			// An approval can land before this sudo's wait settles; it is still waiting.
			return "waiting"
		}
	}
	return item.Status
}

// refusalReason is the server's refusal code for the sudo; "" when it gave none.
func refusalReason(item *wsapi.TimelineItem) string {
	if item.RefusalReason == nil {
		return ""
	}
	return *item.RefusalReason
}

// approvedRefusals lists codes that do not establish that a check
// blocked the request after approval.
var approvedRefusals = map[string]bool{
	"sudo_approval_required":  true,
	"sudo_approval_rejected":  true,
	"work_session_terminated": true,
	"approval_expired":        true,
	"approval_cancelled":      true,
}

// approvalEnding says what became of an approval after it was given: kept
// because the terminal waiting on it had closed, or blocked by a check before
// it ran. Several sudos can wait on one grant in turn, and the response does
// not say which was waiting then, so this belongs to the request, not to a sudo.
func approvalEnding(item *wsapi.TimelineItem) string {
	if item.GrantType != "approval" {
		return ""
	}
	reason := refusalReason(item)
	switch {
	case item.Status == "authorized" && reason == "sudo_session_missing":
		return "kept for the next run"
	case item.Status == "rejected" && reason != "" && !approvedRefusals[reason]:
		return "then blocked (" + utils.SanitizeTerminalText(reason) + ")"
	case item.Status == "expired" && item.Decision != nil && *item.Decision == "approved":
		// The response does not say why; only that the approval can no longer be used.
		return "expired after approval"
	}
	return ""
}

// sudoRequestOutcome tells, on the row of a sudo that filed the request and
// did not run, what became of the request: its decision and when, then what
// became of an approval after, or else the server's refusal code. Several
// sudos can wait on one request in turn, and the response does not say whose
// wait the code ended, so it is told here once.
func sudoRequestOutcome(item *wsapi.TimelineItem) string {
	text := ""
	if decision := requestDecision(item); decision != "" {
		text += ", " + decision
	}
	if ending := approvalEnding(item); ending != "" {
		return text + ", " + ending
	}
	if reason := refusalReason(item); reason != "" {
		text += " (" + utils.SanitizeTerminalText(reason) + ")"
	}
	return text
}

// requestDecision is the request's decision and when it was made; "" when the
// server sent none.
func requestDecision(item *wsapi.TimelineItem) string {
	if item.Decision == nil || *item.Decision == "" {
		return ""
	}
	// A session end settles a request nobody decided, as the web console reads it.
	if refusalReason(item) == "work_session_terminated" && *item.Decision != "approved" && *item.Decision != "rejected" {
		return ""
	}
	text := "request " + utils.SanitizeTerminalText(*item.Decision)
	if item.DecidedAt != nil && *item.DecidedAt != "" {
		text += " at " + formatTimestamp(*item.DecidedAt)
	}
	return text
}

// sudoRequestLink names the request a later sudo rode on; "" for the sudo
// that filed it and for an older server.
func sudoRequestLink(item *wsapi.TimelineItem) string {
	if item.RequestEntry == nil || item.EntryKind == nil {
		return ""
	}
	var verb string
	switch *item.EntryKind {
	case "adopted":
		verb = "took over the request"
	case "redeemed":
		// A retry can end without using the approval, even if the approval itself expires.
		verb = "used the approval"
		if item.EntryOutcome != "allowed" {
			verb = "retried with the approval"
		}
	case "repeated":
		verb = "repeated the request"
	default:
		return ""
	}
	if item.RequestEntry.EnteredAt == nil {
		return verb + " from another work session"
	}
	return verb + " of " + formatTimestamp(*item.RequestEntry.EnteredAt)
}

func truncatedAfter(prefix, text string, width int) utils.TruncatedText {
	return utils.Truncate(prefix+text, utf8.RuneCountInString(prefix)+width)
}

func whole(s string) utils.TruncatedText {
	return utils.Truncate(s, utf8.RuneCountInString(s))
}

func sessionState(closedAt *string) string {
	if closedAt != nil {
		return "closed"
	}
	return "opened"
}

func formatSize(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}
	div, exp := int64(unit), 0
	for n := bytes / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(bytes)/float64(div), "KMGTPE"[exp])
}
