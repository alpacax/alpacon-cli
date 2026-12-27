package exec

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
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

var (
	privateKeyBegin = regexp.MustCompile(`^-----BEGIN ((?:[A-Z0-9][A-Z0-9-]* )*PRIVATE KEY)-----$`)
	pemHeader       = regexp.MustCompile(`^[A-Za-z0-9-]+: [ -~]+$`)
	pemBody         = regexp.MustCompile(`^[A-Za-z0-9+/]+={0,2}$`)
)

// isPrivateKeyFile recognizes a single PEM block, including optional headers before the base64.
func isPrivateKeyFile(content string) bool {
	lines := strings.Split(strings.ReplaceAll(strings.TrimSpace(content), "\r\n", "\n"), "\n")
	begin := privateKeyBegin.FindStringSubmatch(lines[0])
	if len(lines) < 3 || begin == nil || lines[len(lines)-1] != "-----END "+begin[1]+"-----" {
		return false
	}
	body := lines[1 : len(lines)-1]
	if split := slices.Index(body, ""); split >= 0 {
		if split == 0 || split == len(body)-1 {
			return false
		}
		for _, header := range body[:split] {
			if !pemHeader.MatchString(header) {
				return false
			}
		}
		body = body[split+1:]
	}
	encoded := strings.Join(body, "")
	return !slices.Contains(body, "") && len(encoded)%4 == 0 && pemBody.MatchString(encoded)
}

// withKeyFileAdvice explains what to do when the server cannot hide a credential in an install.
func withKeyFileAdvice(err error, upload *fileUpload, parsed RemoteExecArgs, file event.FileExecution) error {
	rejected, ok := errors.AsType[*event.CommandRejectedError](err)
	if !ok || !parsed.installs() || rejected.DenialCode.Value != event.DenialCodeCredentialUnmaskable {
		return err
	}
	source := parsed.File.Path
	prefix := ""
	switch {
	case upload.existing != "":
		prefix = fmt.Sprintf("the file already at %s was left as it is. ", source)
	case len(upload.created) > 0:
		prefix = fmt.Sprintf("the uploaded copy is still at %s on the server. ", source)
	}
	if !isPrivateKeyFile(file.Content) {
		return &uploadError{error: err, advice: prefix + "Take the secret out of the file. Keep it in a separate file and refer to it."}
	}
	server := argvQuote(displayServer(parsed.Server))
	flags := strings.Join(append(runAsFlags(parsed), ""), " ")
	advice := fmt.Sprintf("Install the key with `%s %s%s -- %s`.", ExecInvocation, flags, server, file.InstallLine)
	local := parsed.File.From
	if local == "" {
		local = source
	}
	if upload.existing == "" && len(upload.created) == 0 && !parsed.File.FromServer && canReadAgain(local) {
		copyFile := fmt.Sprintf("alpacon cp --no-overwrite %s%s %s:%s", flags, argvQuote(utils.SanitizeTerminalText(local)), server, source)
		advice += fmt.Sprintf(" If it is not at %s yet, first copy it with `%s`, in a session with the command, webftp and sudo scopes.", source, copyFile)
	}
	return &uploadError{error: err, advice: prefix + advice + " The approver then sees only the command and the file's SHA-256, not its content. Once the key is installed, delete your uploaded copy."}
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
