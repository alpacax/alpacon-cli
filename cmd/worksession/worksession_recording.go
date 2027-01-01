package worksession

import (
	"fmt"
	"io"
	"strings"

	wsapi "github.com/alpacax/alpacon-cli/api/worksession"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newWorkSessionRecordingCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	var terminalIndex int

	cmd := &cobra.Command{
		Use:     "recording SESSION_ID",
		Aliases: []string{"rec"},
		Short:   "Show a Websh session recording",
		Long: `Show the recording of one Websh terminal in a work session.

--index counts the session's terminals in timeline order, starting at 1. Only the
chosen terminal's recording is downloaded. Tunnels are not terminals and are not counted.
The [N] beside each terminal in 'alpacon work-session timeline' is its --index.

When the plan's viewing period cuts off earlier history, successful runs show
the local cutoff on stderr in both table and JSON modes.`,
		Args: cobra.ExactArgs(1),
		Example: `  alpacon work-session recording 550e8400-e29b-41d4-a716-446655440000
  alpacon work-session recording 550e8400-e29b-41d4-a716-446655440000 --index 2
  alpacon work-session rec 550e8400-e29b-41d4-a716-446655440000`,
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			ac, err := newClient()
			if err != nil {
				return utils.NewEnvelopeExitError(opRecording, err, "Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			sessionID := args[0]

			// Only the terminal list is read whole; the recording itself comes from the
			// per-session records route, so one recording costs one session's bytes.
			terminals, historyStart, err := wsapi.ListTerminalSessionIDs(ac, sessionID)
			if err != nil {
				return utils.NewEnvelopeExitError(opRecording, err, "Failed to retrieve work session timeline: %s.", err)
			}
			if !ios.IsJSON() {
				noteRecordingHistoryStart(ios, historyStart)
			}

			// No terminals is a not-found state (no error_code); a bad --index is a usage_error.
			if len(terminals) == 0 {
				return utils.NewEnvelopeExitError(opRecording, nil, "No recordings found for session %s.", sessionID)
			}

			if terminalIndex < 1 || terminalIndex > len(terminals) {
				return utils.NewUsageEnvelopeExitError(opRecording, "Terminal index %d out of range (session has %d terminal(s)).", terminalIndex, len(terminals))
			}

			record, addedAt, found, err := wsapi.GetTerminalRecording(ac, sessionID, terminals[terminalIndex-1])
			if err != nil {
				return utils.NewEnvelopeExitError(opRecording, err, "Failed to retrieve recording: %s.", err)
			}
			if !found {
				return utils.NewEnvelopeExitError(opRecording, nil, "Terminal %d of %d in session %s has no recording; try another --index.", terminalIndex, len(terminals), sessionID)
			}

			// Keep JSON failures to one stderr envelope.
			if ios.IsJSON() {
				noteRecordingHistoryStart(ios, historyStart)
			}
			printRecordingHeader(ios.Out, addedAt, terminalIndex, len(terminals))
			printRecordingContent(ios.Out, record)
			return nil
		}),
	}
	cmd.Flags().IntVar(&terminalIndex, "index", 1, "Terminal to display (1-based, in timeline order)")
	return cmd
}

func noteRecordingHistoryStart(ios *utils.IOStreams, historyStart *string) {
	if historyStart != nil {
		ios.Info("This plan's viewing period starts at %s. Earlier terminals aren't listed and earlier recording output isn't shown.",
			utils.SanitizeTerminalText(resolveTimestamp(historyStart).String()))
	}
}

func printRecordingHeader(w io.Writer, addedAt string, idx, total int) {
	header := fmt.Sprintf("Terminal %d/%d", idx, total)
	// formatTimestamp hands back the server's string whenever it fails to parse, so
	// this line is a sink for whatever was stored.
	if ts := utils.SanitizeTerminalText(formatTimestamp(addedAt)); ts != "" {
		header += " — " + ts
	}
	_, _ = fmt.Fprintln(w, header)
	_, _ = fmt.Fprintln(w)
}

func printRecordingContent(w io.Writer, raw string) {
	// No full control pass: this path shows the recording as it was, so \r and line endings
	// survive. ansiEscapeRE ends an ESC-led form at \x40-\x7e, so "ESC ( 0" and "ESC 7" get past
	// it; a leftover ESC is one that failed to match, so it goes and its tail shows as text. SO and
	// SI switch the charset without an ESC; xterm in UTF-8 mode ignores them, the Linux console and
	// VTE do not.
	content := strings.Map(func(r rune) rune {
		if r == 0x1b || r == 0x0e || r == 0x0f || utils.IsC1OrDEL(r) {
			return -1
		}
		return r
	}, utils.StripFormatAndANSI(raw))
	_, _ = fmt.Fprint(w, content)
	if len(content) > 0 && content[len(content)-1] != '\n' {
		_, _ = fmt.Fprintln(w)
	}
}
