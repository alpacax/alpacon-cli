package exec

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/alpacax/alpacon-cli/api/event"
	"github.com/alpacax/alpacon-cli/utils"
)

const (
	uploadedRerun = "re-run this command without --upload and --overwrite, since the file is already on the server"
	uploadedFile  = "if you run this command again, leave out --upload and --overwrite: the file is already on the server"
	uploadUnclear = "the file may be at %s on the server; if it holds a secret, check whether that copy is yours before you replace or delete it"
	existingFile  = "the file already at %s was left as it is. If it holds other content, check whose file it is before you pass --overwrite, or choose another --file path"
)

// fileUpload is what --upload did before the submission.
type fileUpload struct {
	created  []utils.CreatedStep
	installs bool   // the same command works again, with --upload
	existing string // the --file path when an install left the file already there as it was
}

// uploadError marks a failure since the transfer began with what a re-run has to know about the
// file. applies, when set, says for which failures.
type uploadError struct {
	error
	advice  string
	applies func(error) bool
}

func (e *uploadError) Unwrap() error { return e.error }

// mark records the upload on a submission or run failure before any report prints it, and words a
// fresh-MFA rerun so it does not upload a script again.
func (u *fileUpload) mark(err error) error {
	switch {
	case err == nil:
		return nil
	case u.existing != "":
		return &uploadError{err, fmt.Sprintf(existingFile, u.existing), contentMayDiffer}
	case len(u.created) == 0:
		return err
	}
	err = utils.WithCreatedSteps(err, u.created...)
	if u.installs {
		return err
	}
	return &uploadError{utils.WithRerun(err, uploadedRerun), uploadedFile, scriptDidNotRun}
}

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

func isCommandFailure(err error) bool {
	remoteErr, ok := errors.AsType[*event.RemoteCommandError](err)
	return ok && !isSudoDenial(remoteErr.Output)
}

func contentMayDiffer(err error) bool {
	return isCommandFailure(err) || isCommandInlineCredentialError(err)
}

// scriptDidNotRun leaves out the failures whose own message says what a re-run does.
func scriptDidNotRun(err error) bool {
	if isCommandFailure(err) || isCommandInlineCredentialError(err) || errors.Is(err, errLateSudoApproval) {
		return false
	}
	if link, ok := errors.AsType[*sudoPresenceLink](err); ok && link.url == "" {
		return false
	}
	return !slices.ContainsFunc(utils.RefusalNextActions(err), func(a utils.NextAction) bool {
		return strings.Contains(a.Description, uploadedRerun)
	})
}

// uploadAdvice is what err's uploadError says, for the report of the failure, or nil.
func uploadAdvice(err error) []utils.NextAction {
	upload, ok := errors.AsType[*uploadError](err)
	if !ok || upload.applies != nil && !upload.applies(err) {
		return nil
	}
	return []utils.NextAction{{Description: upload.advice}}
}

func printUploadAdvice(w io.Writer, err error) {
	for _, action := range uploadAdvice(err) {
		_, _ = fmt.Fprintf(w, "Next: %s\n", action.PlainText())
	}
}
