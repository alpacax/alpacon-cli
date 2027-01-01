package worksession

import (
	"errors"
	"fmt"
	"strings"

	wsapi "github.com/alpacax/alpacon-cli/api/worksession"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

type ChangeInfoFlags struct {
	kind, reference, recovery string
}

func (f *ChangeInfoFlags) Bind(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.kind, "kind", "", "Kind of work for the approver: read, change (including deployments), or emergency-change")
	cmd.Flags().StringVar(&f.reference, "reference", "", "Ticket or incident ID (one line, up to 128 characters)")
	cmd.Flags().StringVar(&f.recovery, "recovery", "", "What you will do if something goes wrong (up to 500 characters, required for an agent's planned change)")
}

// Request keeps explicitly empty text so an update can clear it.
func (f ChangeInfoFlags) Request(changed func(string) bool) (wsapi.ChangeInfoInput, error) {
	var info wsapi.ChangeInfoInput
	if changed("kind") {
		info.Kind = strings.TrimSpace(f.kind)
		switch info.Kind {
		case "read", "change":
		case "emergency-change":
			info.Kind = "emergency_change"
		default:
			return info, fmt.Errorf("invalid --kind %q: use read, change or emergency-change", f.kind)
		}
	}
	if changed("reference") {
		info.Reference = new(strings.TrimSpace(f.reference))
	}
	if changed("recovery") {
		info.Recovery = new(strings.TrimSpace(f.recovery))
	}
	return info, nil
}

func WarnDroppedChangeInfo(ios *utils.IOStreams, sent wsapi.ChangeInfoInput, session *wsapi.WorkSession) {
	if sent != (wsapi.ChangeInfoInput{}) && session.ChangeInfo == nil {
		ios.Warning("This server doesn't store change information yet, so the approver didn't see the kind, ticket or recovery plan.")
	}
}

// AdviseChangeKind follows a successful or pending result.
func AdviseChangeKind(ios *utils.IOStreams, result error) {
	if result != nil {
		exit, ok := errors.AsType[*utils.ExitError](result)
		if !ok || exit.Code != utils.ExitCodePendingApproval {
			return
		}
	}
	_, _ = fmt.Fprintln(ios.ErrOut, `Tell the approver what this session does: add --kind read, or --kind change --recovery "what you will do if it goes wrong".`)
}

func ChangeInfoExitError(operation string, err error) error {
	if utils.KeepsOwnWording(err) {
		return nil
	}
	var message string
	switch utils.StructuredErrorCode(err) {
	case "work_session_recovery_required":
		message = "A change needs a recovery plan. Add --recovery with what you will do if it goes wrong: undo it, or restore the service another way. No approver was asked."
	case "work_session_change_info_locked":
		message = "The approved session's change information can't be edited. Open a new session for different work."
	default:
		return nil
	}
	return utils.NewEnvelopeExitError(operation, err, "%s", utils.Reword(err, message))
}
