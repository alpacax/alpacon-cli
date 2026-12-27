package exec

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/alpacax/alpacon-cli/api/event"
	"github.com/alpacax/alpacon-cli/utils"
)

const (
	uploadedRerun  = "re-run this command %s, since " + fileOnServer
	uploadedFile   = "if you run this command again, run it %s: " + fileOnServer
	fileOnServer   = "the file is already on the server"
	uploadUnclear  = "the file may be at %s on the server; if it holds a secret, check whether that copy is yours before you replace or delete it"
	uploadedSecret = "the uploaded copy is still at %s on the server: once the secret is out of the file, pass --overwrite to replace that copy, or delete it"
	existingFile   = "the file already at %s was left as it is. If it holds other content, check whose file it is before you pass --overwrite, or choose another --file path"
)

// fileUpload is what --upload did before the submission.
type fileUpload struct {
	created  []utils.CreatedStep
	path     string // of the file --upload wrote
	installs bool
	existing string // the --file path when an install left the file already there as it was
	// again says how to run the command again now that the file is written, or is empty when the same
	// command does it. That never replaces the file: somebody may have changed it since, and a local
	// input such as stdin may be empty by then.
	again string
}

// written records a finished upload and returns the --file arguments of a re-run.
func (u *fileUpload) written(step utils.CreatedStep, file FileExecArgs) *FileExecArgs {
	u.created, u.path, u.installs = append(u.created, step), file.Path, file.Install != nil
	overwrite := file.Overwrite
	file.Overwrite = false
	from := file.From
	if from == "" {
		from = file.Path
	}
	switch {
	case !canReadAgain(from):
		u.again = "with --from-server, and without --upload, --overwrite and --file-from"
		file.Upload, file.From, file.FromServer = false, "", true
	case !u.installs:
		u.again = "without --upload and --overwrite"
		file.Upload = false
	case overwrite:
		u.again = "without --overwrite"
	}
	return &file
}

// canReadAgain reports whether path is a regular file. /dev/stdin counts as none even when the
// shell redirected a regular file to it.
func canReadAgain(path string) bool {
	abs, err := filepath.Abs(path)
	if err != nil || strings.HasPrefix(abs, "/dev/") || strings.HasPrefix(abs, "/proc/") {
		return false
	}
	info, err := os.Stat(abs)
	return err == nil && info.Mode().IsRegular()
}

// uploadError marks a failure since the transfer began with what a re-run has to know about the
// file. applies, when set, says for which failures.
type uploadError struct {
	error
	advice   string
	applies  func(error) bool
	existing bool // the install used a file that was already there
}

func (e *uploadError) Unwrap() error { return e.error }

// mark records the upload on a submission or run failure before any report prints it, and words a
// fresh-MFA rerun so it does not replace the file.
func (u *fileUpload) mark(err error) error {
	switch {
	case err == nil:
		return nil
	case u.existing != "":
		return &uploadError{error: err, advice: fmt.Sprintf(existingFile, u.existing), applies: contentMayDiffer, existing: true}
	case len(u.created) == 0:
		return err
	}
	err = utils.WithCreatedSteps(err, u.created...)
	if refusedForSecret(err) {
		return &uploadError{error: err, advice: fmt.Sprintf(uploadedSecret, u.path)} // the same content is refused again
	}
	if u.again == "" {
		return err
	}
	applies := rerunUnsaid
	if !u.installs {
		applies = func(err error) bool { return !isCommandFailure(err) && rerunUnsaid(err) } // not once the script ran
	}
	return &uploadError{error: utils.WithRerun(err, u.rerun()), advice: fmt.Sprintf(uploadedFile, u.again), applies: applies}
}

func (u *fileUpload) rerun() string { return fmt.Sprintf(uploadedRerun, u.again) }

// keep is mark for a failure that may already be an ExitError, whose envelope then names the upload.
func (u *fileUpload) keep(err error) error {
	if len(u.created) == 0 && u.existing == "" {
		return err
	}
	marked := u.mark(err)
	if exitErr, ok := errors.AsType[*utils.ExitError](err); ok {
		exitErr = exitErr.KeepCreatedSteps(marked)
		exitErr.AppendFollowUps(uploadAdvice(marked)) // a failure already printed, or with its own layout, carries it itself
		return exitErr
	}
	return marked
}

// withKeyFileAdvice replaces the advice on a refusal no approval overrides, of an install whose
// content holds a credential. Taking the secret out of a file that is itself a key leaves nothing, so
// that file goes through as an ordinary command, without its content.
func withKeyFileAdvice(err error, upload *fileUpload, parsed RemoteExecArgs, line string) error {
	rejected, ok := errors.AsType[*event.CommandRejectedError](err)
	if !ok || !parsed.installs() || rejected.DenialCode.Value != event.DenialCodeCredentialUnmaskable {
		return err
	}
	source, server := parsed.File.Path, argvQuote(displayServer(parsed.Server))
	flags := strings.Join(append(runAsFlags(parsed), ""), " ")
	advice := fmt.Sprintf("the file is itself a key, install it with `%s %s%s -- %s`", ExecInvocation, flags, server, line)
	local := parsed.File.From
	if local == "" {
		local = source
	}
	switch {
	case upload.existing != "":
		advice = fmt.Sprintf(existingFile, source) + ". If " + advice
	case len(upload.created) > 0:
		advice = fmt.Sprintf(uploadedSecret, source) + ". If " + advice
	case !parsed.File.FromServer && canReadAgain(local):
		copyFile := fmt.Sprintf("alpacon cp --no-overwrite %s%s %s:%s", flags, argvQuote(utils.SanitizeTerminalText(local)), server, source)
		advice = fmt.Sprintf("if %s. If it is not at %s yet, first copy it with `%s`, in a session with the command, webftp and sudo scopes", advice, source, copyFile)
	default:
		advice = "if " + advice
	}
	return &uploadError{error: err, advice: advice + ". The approver then sees only the command and the file's SHA-256, not its content"}
}

func isCommandFailure(err error) bool {
	remoteErr, ok := errors.AsType[*event.RemoteCommandError](err)
	return ok && !isSudoDenial(remoteErr.Output)
}

func contentMayDiffer(err error) bool {
	return isCommandFailure(err) || isCommandInlineCredentialError(err) || refusedForSecret(err)
}

// refusedForSecret reports whether the server rejected the command for a secret on its line or in its file.
func refusedForSecret(err error) bool {
	rejected, ok := errors.AsType[*event.CommandRejectedError](err)
	return ok && (rejected.DenialCode.Value == event.DenialCodeCredentialUnmaskable || rejected.DenialCode.Value == event.DenialCodeSecretExposed)
}

// rerunUnsaid leaves out the failures whose own message says what a re-run does.
func rerunUnsaid(err error) bool {
	if isCommandInlineCredentialError(err) || errors.Is(err, errLateSudoApproval) {
		return false
	}
	if link, ok := errors.AsType[*sudoPresenceLink](err); ok && link.url == "" {
		return false
	}
	return !slices.ContainsFunc(utils.RefusalNextActions(err), func(a utils.NextAction) bool {
		return strings.Contains(a.Description, fileOnServer)
	})
}

// uploadAdvice is what err's uploadError says, for the report of the failure, or nil.
func uploadAdvice(err error) []utils.NextAction {
	upload, ok := errors.AsType[*uploadError](err)
	if !ok || reportsAgentBlock(err) || upload.applies != nil && !upload.applies(err) {
		return nil
	}
	return []utils.NextAction{{Description: upload.advice}}
}

func printUploadAdvice(w io.Writer, err error) {
	for _, action := range uploadAdvice(err) {
		_, _ = fmt.Fprintf(w, "Next: %s\n", action.PlainText())
	}
}
