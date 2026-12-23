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
	uploadedSameFile    = "if you run this command again, leave out --upload and --overwrite: the file is already on the server"
	uploadedNewContent  = "the uploaded copy is still on the server: replace it with --upload --overwrite if you change the file, or delete it if nothing uses it"
	uploadedAnotherPath = "the uploaded copy is still on the server: leave out --upload and --overwrite if --file stays the same, or delete that copy if you choose another path"
	uploadedSameInstall = uploadedSameFile + ". If the command refused SOURCE, upload it again with --upload --overwrite instead"
	uploadUnclear       = "the file may already be on the server: check there before you run this command again, and if it holds a secret, replace it with --upload --overwrite or delete it"
)

// uploadedAdvice holds the advice for a refusal that the same file at the same path does not
// clear. An empty one means the refusal's own message gives it.
var uploadedAdvice = map[string]string{
	utils.CommandInlineCredential:    "", // fileExecUploadedCopyNotice
	"install_file_content_too_large": uploadedNewContent,
	"install_file_content_not_text":  uploadedNewContent,
	"file_exec_content_too_large":    uploadedNewContent,
	"file_exec_empty_content":        uploadedNewContent,
	"install_file_request_invalid":   uploadedAnotherPath,
	"file_exec_invalid_path":         uploadedAnotherPath,
}

// afterUploadError marks a failure that came after --upload wrote the file, to run or to install.
type afterUploadError struct {
	error
	install bool
}

func (e *afterUploadError) Unwrap() error { return e.error }

// unclearUploadError marks an upload that failed without saying whether the file reached the server.
type unclearUploadError struct{ error }

func (e *unclearUploadError) Unwrap() error { return e.error }

func isAfterUpload(err error) bool {
	_, ok := errors.AsType[*afterUploadError](err)
	return ok
}

// uploadAdvice says what a re-run does about the file --upload wrote or may have written, for every
// report of a failure since the transfer began. It returns nil when nothing was uploaded, or when
// the failure already says it or gives no reason to submit the same file again.
func uploadAdvice(err error) []utils.NextAction {
	if _, ok := errors.AsType[*unclearUploadError](err); ok {
		return []utils.NextAction{{Description: uploadUnclear}}
	}
	after, ok := errors.AsType[*afterUploadError](err)
	if !ok || errors.Is(err, errLateSudoApproval) {
		return nil
	}
	if link, ok := errors.AsType[*sudoPresenceLink](err); ok && link.url == "" {
		return nil
	}
	if remoteErr, ok := errors.AsType[*event.RemoteCommandError](err); ok && !isSudoDenial(remoteErr.Output) {
		if after.install {
			return []utils.NextAction{{Description: uploadedSameInstall}}
		}
		return nil // the script ran and failed
	}
	if slices.ContainsFunc(utils.RefusalNextActions(err), func(a utils.NextAction) bool {
		return strings.Contains(a.Description, uploadedRerun)
	}) {
		return nil
	}
	code, _ := utils.ParseErrorResponse(err)
	advice, ok := uploadedAdvice[code]
	switch {
	case !ok:
		advice = uploadedSameFile
	case advice == "":
		return nil
	}
	return []utils.NextAction{{Description: advice}}
}

func printUploadAdvice(w io.Writer, err error) {
	for _, action := range uploadAdvice(err) {
		_, _ = fmt.Fprintf(w, "Next: %s\n", action.PlainText())
	}
}
