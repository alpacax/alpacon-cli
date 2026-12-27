package exec

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/alpacax/alpacon-cli/api/event"
	ftpapi "github.com/alpacax/alpacon-cli/api/ftp"
	"github.com/alpacax/alpacon-cli/api/mfa"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/cmd/worksession"
	"github.com/alpacax/alpacon-cli/utils"
)

// FileContentMaxBytes is the server's ceiling on a verified file's content:
// 64 KB, counted in UTF-8 bytes. Checked locally so an oversized script is
// refused before it travels.
const FileContentMaxBytes = 65536

// DefaultInterpreter runs a verified file when --interpreter names none.
const DefaultInterpreter = "/bin/bash"

// The refused body may be perl -e or another interpreter's, and --file runs the script with
// DefaultInterpreter unless --interpreter names another.
const interpreterNote = "--interpreter ABSOLUTE_PATH for a script " + DefaultInterpreter + " does not run"

const (
	reuseDaysMin = 1
	reuseDaysMax = 366
)

// fileExecRefusals maps the server's file-lane error codes to guidance. The codes mirror the server
// by hand, so fileExecRefusal answers only for codes listed here and leaves the rest to the generic
// error path. A clientBug entry names a field this CLI never sends on the file lane, so reaching
// one means the request builder regressed.
var fileExecRefusals = []struct {
	code, message, hint string
	// needsServer says message and hint are Sprintf formats taking the server
	// name; the rest are printed as they are.
	needsServer bool
	clientBug   bool
}{
	{
		code:        "file_exec_unsupported_agent",
		message:     "the agent on '%s' does not support verified file execution; it needs Alpamon 2.8.3 or newer on a supported platform",
		hint:        "if the server runs Alpamon older than 2.8.3, update it to 2.8.3 or newer.\nOn a platform without verified file execution, such as Windows, updating does not help.\nEither way, run the script as an ordinary command with an interpreter the server has, for example:\n  alpacon exec %s -- /bin/bash /path/to/script.sh\n",
		needsServer: true,
	},
	{
		code:        "file_exec_assessor_disabled",
		message:     "AI review is turned off in this deployment, so '%s' cannot run a verified file",
		hint:        "run the script as an ordinary command instead:\n  alpacon exec %s -- /bin/bash /path/to/script.sh\n",
		needsServer: true,
	},
	{
		code:    "file_exec_invalid_path",
		message: "the server refused the file path or the interpreter: both must be absolute paths starting with /",
	},
	{
		code:    "file_exec_content_too_large",
		message: fmt.Sprintf("the server refused the file: a verified file is limited to %d bytes (64 KB)", FileContentMaxBytes),
		hint:    "split the script, or move the bulk of it into a file the script reads at run time.\n",
	},
	{
		code:    "file_exec_empty_content",
		message: "the server refused the file: it is empty, and a verified file needs content to hash",
	},
	{
		code:    "file_exec_line_too_long",
		message: "the interpreter, the path and the arguments together exceed the server's command line limit",
		hint:    "shorten the arguments, or read them from a file inside the script.\n",
	},
	{
		code:    "file_exec_env_not_allowed",
		message: "the server refused the request: you can't pass environment variables with a verified file",
		hint:    "set the variables inside the script, where they are reviewed and hashed with it.\n",
	},
	{
		code:    "file_exec_invalid_reuse_days",
		message: fmt.Sprintf("the server refused the reuse proposal: a reuse duration must be %d to %d days", reuseDaysMin, reuseDaysMax),
		hint:    "propose a duration in that range, or omit --reuse-days to propose none; the approver may then still grant reuse up to the workspace ceiling (1 to 366 days, default 90).\n",
	},
	{
		code:    "file_exec_reuse_exceeds_max",
		message: "the server refused the reuse proposal: the proposed duration exceeds this workspace's limit for file execution grants",
		hint:    "resubmit with a shorter --reuse-days, or omit it; the approver may then still grant reuse up to the workspace ceiling (1 to 366 days, default 90).\n",
	},
	{
		code:      "file_exec_line_not_allowed",
		message:   "the server refused the request: it carried a command line alongside the file",
		clientBug: true,
	},
	{
		code:      "file_exec_data_not_allowed",
		message:   "the server refused the request: it carried a data field alongside the file",
		clientBug: true,
	},
}

var (
	uploadContentAs     = ftpapi.UploadContentAs
	downloadFileContent = ftpapi.DownloadFileContent
)

// FileExecArgs is the file lane as given on the command line: --file, --file-from, --interpreter,
// --reuse-days, --upload, --overwrite, --from-server, --install-to and the arguments after --. From and
// Interpreter stay empty when their flag was not given, so a re-run hint repeats only what the
// user typed.
type FileExecArgs struct {
	// Path is the script's location on the target server, and by default the
	// local file the content is read from.
	Path string
	// From, when set, is the local file the content is read from instead.
	From string
	// Interpreter runs the file on the target; DefaultInterpreter when empty.
	Interpreter string
	// Args are passed to the script as given, one argv entry each.
	Args []string
	// ReuseDays is the proposed reuse duration in days; 0 means none was given.
	ReuseDays int
	// Upload writes the content to Path on the server before the submission,
	// so the file need not be there already.
	Upload bool
	// Overwrite lets Upload replace a file already at Path; without it the
	// agent refuses an existing file.
	Overwrite bool
	// FromServer reads the content from Path on the server instead of a local
	// file, for a script that exists only there.
	FromServer bool
	// Install, when set, writes the file at Path to a target instead of running it.
	Install *InstallArgs
}

// loadFileExecution reads the script's bytes and builds the submission, or
// returns the message to refuse with. The bytes are sent exactly as read—no
// trimming, no newline normalization—because the agent hashes the file on the
// target's disk and one changed byte fails the run closed. The content travels
// as JSON text, so it has to be valid UTF-8: encoding/json would replace an
// invalid sequence with U+FFFD and the digest would never match.
func loadFileExecution(spec FileExecArgs) (event.FileExecution, string) {
	content, msg := readFileContent(spec)
	if msg != "" {
		return event.FileExecution{}, msg
	}
	return newFileExecution(spec, content), ""
}

func newFileExecution(spec FileExecArgs, content string) event.FileExecution {
	if spec.Install != nil {
		return event.FileExecution{Path: spec.Path, Content: content, InstallLine: spec.Install.line(spec.Path, content)}
	}
	interpreter := spec.Interpreter
	if interpreter == "" {
		interpreter = DefaultInterpreter
	}
	// Args may be nil here; SubmitFileCommand sends it as the empty list the
	// server defaults to.
	return event.FileExecution{
		Path:        spec.Path,
		Interpreter: interpreter,
		Args:        spec.Args,
		Content:     content,
		ReuseDays:   spec.ReuseDays,
	}
}

// errExistingSource says that an install met a file at the --file path. It may be the same file,
// from an earlier run, and if not, the SHA-256 in the command stops the install.
var errExistingSource = errors.New("a file is already at the --file path")

// uploadFile writes file.Content to its --file path as the run-as account and group, so what lands is
// what the reviewer sees; a failure returns its exit, since an unwritten script must not be submitted.
func uploadFile(ios *utils.IOStreams, stderr io.Writer, ac *client.AlpaconClient, parsed RemoteExecArgs, file event.FileExecution, selection *worksession.Selection, authMethod string) (utils.CreatedStep, error) {
	var created utils.CreatedStep
	upload := func() (err error) {
		created, err = uploadContentAs(ac, parsed.Server, file.Path, []byte(file.Content),
			parsed.Username, parsed.Groupname, selection.ID(), parsed.File.Overwrite)
		return err
	}
	err := upload()
	if err != nil {
		err = utils.HandleCommonErrors(err, parsed.Server, selection.Offer(mfa.ErrorCallbacks(ac, upload)))
	}
	if err == nil {
		return created, nil
	}
	// The agent answers "PATH already exists." for an existing file.
	exists := !parsed.File.Overwrite && strings.Contains(err.Error(), "already exists")
	switch {
	case ftpapi.MayHaveLanded(err):
		err = &uploadError{error: err, advice: fmt.Sprintf(uploadUnclear, file.Path)}
	case exists && parsed.installs():
		return utils.CreatedStep{}, errExistingSource
	}
	if exitErr, ok := errors.AsType[*utils.ExitError](err); ok {
		exitErr = exitErr.KeepCreatedSteps(err)
		exitErr.AppendFollowUps(uploadAdvice(err))
		return utils.CreatedStep{}, exitErr
	}
	signalArgs := parsed
	signalArgs.WorkSessionID = selection.ID()
	err = utils.WithSignalFields(err, commandSignalFields(err, signalArgs), ac)
	utils.SignalRefusal(err)
	if wsErr := workSessionFailure(err, utils.OperationWebFTP, parsed, authMethod, selection.ID()); wsErr != nil {
		if exitErr, ok := errors.AsType[*utils.ExitError](wsErr); ok {
			exitErr.AppendFollowUps(uploadAdvice(err))
		}
		return utils.CreatedStep{}, wsErr
	}
	var hint string
	if exists {
		hint = denialHintLine(ios, "pass --overwrite to replace the file on the server, or use --from-server instead of --upload (and drop --file-from) to submit the copy already there.\n")
	}
	// codedRefusal writes raw and appends its own period; drop the one the
	// agent's message ends with.
	msg := strings.TrimSuffix(utils.SanitizeTerminalText(fmt.Sprintf("failed to upload the file to '%s:%s': %s", parsed.Server, file.Path, err)), ".")
	return utils.CreatedStep{}, codedRefusal(ios, stderr, utils.OperationWebFTP, err, msg, hint)
}

// downloadFile reads the script from its --file path on the server as the run-as account and
// group, and builds the submission from those bytes. It returns the failure's exit, since a script
// that could not be read must not be submitted.
func downloadFile(ios *utils.IOStreams, stderr io.Writer, ac *client.AlpaconClient, parsed RemoteExecArgs, selection *worksession.Selection, authMethod string) (event.FileExecution, error) {
	label := parsed.Server + ":" + parsed.File.Path
	content, msg, err := fetchServerScript(ac, parsed, label, selection)
	if err != nil {
		if exitErr, ok := errors.AsType[*utils.ExitError](err); ok {
			return event.FileExecution{}, exitErr.KeepCreatedSteps(err)
		}
		signalArgs := parsed
		signalArgs.WorkSessionID = selection.ID()
		err = utils.WithSignalFields(err, commandSignalFields(err, signalArgs), ac)
		utils.SignalRefusal(err)
		if wsErr := workSessionFailure(err, utils.OperationWebFTP, parsed, authMethod, selection.ID()); wsErr != nil {
			return event.FileExecution{}, wsErr
		}
		var rejected *event.CommandRejectedError
		if errors.As(err, &rejected) {
			return event.FileExecution{}, commandRejectionFailure(ios, stderr, err, rejected)
		}
		// codedRefusal writes raw and appends its own period; drop one the
		// agent's message ends with.
		msg = strings.TrimSuffix(utils.SanitizeTerminalText(fmt.Sprintf("cannot read the file from '%s' on the server: %s", label, err)), ".")
		return event.FileExecution{}, codedRefusal(ios, stderr, utils.OperationWebFTP, err, msg, "")
	}
	if msg != "" {
		return event.FileExecution{}, utils.NewExitError("%s", msg)
	}
	return newFileExecution(*parsed.File, content), nil
}

// fetchServerScript reads the --file path from the server into memory, at
// most FileContentMaxBytes+1 bytes of it, and checks it as readFileContent
// checks a local script. err is a failed download; msg is a copy the file lane
// cannot take.
func fetchServerScript(ac *client.AlpaconClient, parsed RemoteExecArgs, label string, selection *worksession.Selection) (content, msg string, err error) {
	var data []byte
	download := func() (err error) {
		data, err = downloadFileContent(ac, parsed.Server, parsed.File.Path,
			parsed.Username, parsed.Groupname, selection.ID(), FileContentMaxBytes+1)
		return err
	}
	if err = download(); err != nil {
		err = utils.HandleCommonErrors(err, parsed.Server, selection.Offer(mfa.ErrorCallbacks(ac, download)))
	}
	if err != nil {
		return "", "", err
	}
	content, msg = parsed.File.readContent(bytes.NewReader(data), label)
	return content, msg, nil
}

// readFileContent reads at most FileContentMaxBytes+1 bytes of the local file,
// so one far over the ceiling is refused without being read whole. A local path
// taken from --file makes --file-from the fix worth naming when the read fails.
func readFileContent(spec FileExecArgs) (string, string) {
	path := spec.From
	if path == "" {
		path = spec.Path
	}
	f, err := os.Open(path)
	if err != nil {
		msg := fmt.Sprintf("cannot read the file from '%s': %s", path, describeOpenError(err))
		if spec.From == "" {
			msg += "; the content is read from the same path locally, pass --file-from LOCAL_PATH to read it from elsewhere"
		}
		return "", msg
	}
	defer func() { _ = f.Close() }()
	return spec.readContent(f, path)
}

func (a FileExecArgs) readContent(r io.Reader, label string) (string, string) {
	if a.Install != nil {
		return readInstallContent(r, label, a)
	}
	return readScriptContent(r, label)
}

// readScriptContent reads at most FileContentMaxBytes+1 bytes from r and checks
// them against what the file lane accepts. label names the script in the
// message.
func readScriptContent(r io.Reader, label string) (string, string) {
	data, err := io.ReadAll(io.LimitReader(r, FileContentMaxBytes+1))
	if err != nil {
		return "", fmt.Sprintf("cannot read the file from '%s': %s", label, describeOpenError(err))
	}
	switch {
	case len(data) == 0:
		return "", fmt.Sprintf("'%s' is empty; a verified file needs content to hash", label)
	case len(data) > FileContentMaxBytes:
		return "", fmt.Sprintf("'%s' exceeds %d bytes (64 KB), the limit for a verified file", label, FileContentMaxBytes)
	case !utf8.Valid(data):
		return "", fmt.Sprintf("'%s' is not valid UTF-8; the content is sent as JSON text, which would alter the bytes the agent hashes", label)
	}
	return string(data), ""
}

// argvQuote quotes one value for a pasteable hint, single-quoting anything outside a conservative
// POSIX-safe set. File-lane values were argv, never a shell line; shellQuote, which leaves
// metacharacters for the remote shell, would let `a;b` or `$(...)` run locally when pasted.
func argvQuote(s string) string {
	if s == "" {
		return "''"
	}
	for _, r := range s {
		if !isArgvSafe(r) {
			return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
		}
	}
	return s
}

func isArgvSafe(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return true
	}
	return strings.ContainsRune("_./:=@%+,-", r)
}

// describeOpenError strips the "open <path>:" prefix os.Open puts on its error,
// since the message already names the path once.
func describeOpenError(err error) string {
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err.Error()
	}
	return err.Error()
}

// fileExecRefusal renders a file-lane refusal as a message without a trailing newline and an
// optional hint with one, as the credential and sudo hints are. serverName fills the placeholders.
// It answers false for any other error.
func fileExecRefusal(ios *utils.IOStreams, err error, serverName string) (message, hint string, ok bool) {
	if err == nil {
		return "", "", false
	}
	code, _ := utils.ParseErrorResponse(err)
	if code == "" {
		return "", "", false
	}
	for _, r := range fileExecRefusals {
		if r.code != code {
			continue
		}
		message, hint = r.message, r.hint
		if r.needsServer {
			server := utils.SanitizeTerminalText(serverName) // codedRefusal writes raw
			message = fmt.Sprintf(message, server)
			if hint != "" {
				hint = fmt.Sprintf(hint, server)
			}
		}
		switch {
		case r.clientBug:
			hint = denialHintLine(ios, fmt.Sprintf(
				"this is a bug in alpacon-cli, not in your request (%s). Please report it at https://github.com/alpacax/alpacon-cli/issues\n", code))
		case hint != "":
			hint = denialHintLine(ios, hint)
		}
		return message, hint, true
	}
	return "", "", false
}

const fileExecInlineCredentialMessage = "server rejected this file—it contains a credential"

// fileExecInlineCredentialHint replaces credentialInlineHint on the file lane.
// --env is refused alongside --file, and an ordinary command line would run the
// script unreviewed, so it names neither.
const fileExecInlineCredentialHint = "take the secret out of the file, so it is not stored with the content the reviewer reads. A script can read it from another file or the environment on the host at run time.\n"

// fileExecUploadedCopyNotice ends the message when --upload wrote the script, so server guidance never replaces it.
const fileExecUploadedCopyNotice = ". The uploaded copy with the secret is still on the server: replace it with --upload --overwrite or delete it"

func fileExecInlineCredentialRefusal(ios *utils.IOStreams, err error) (message, hint string, ok bool) {
	if !isCommandInlineCredentialError(err) {
		return "", "", false
	}
	return fileExecInlineCredentialMessage, denialHintLine(ios, fileExecInlineCredentialHint), true
}

// fileExecFailure reports a file-lane refusal and returns exit 1, or nil
// when err is something else. Under --output json the envelope carries the
// server's code; table mode prints the message and the hint. It runs before
// commandResultFailure, which knows no server name and would print the raw code.
func fileExecFailure(ios *utils.IOStreams, stderr io.Writer, err error, serverName string) error {
	message, hint, ok := fileExecRefusal(ios, err, serverName)
	if !ok {
		return nil
	}
	return codedRefusal(ios, stderr, "command", err, message, hint)
}

// fileExecInlineCredentialFailure reports command_inline_credential with the
// file lane's hint and returns exit 1, or nil when err is something else.
// Call it only on the file lane: the shell lane shares the code and answers it
// in commandResultFailure with --env.
func fileExecInlineCredentialFailure(ios *utils.IOStreams, stderr io.Writer, err error, uploaded bool) error {
	message, hint, ok := fileExecInlineCredentialRefusal(ios, err)
	if !ok {
		return nil
	}
	remedy := utils.NextAction{Description: strings.TrimSuffix(fileExecInlineCredentialHint, "\n")}
	if uploaded {
		message += fileExecUploadedCopyNotice
	}
	return codedRefusalWithExit(ios, stderr, utils.ExitCodeGeneralError, "command", err, message, hint, inlineCredentialActions(err, remedy))
}

// useFileExecutionRefusal renders a use_file_execution rejection as a message and the file-lane
// commands that replace it. The script was on the command line, so the commands carry placeholder
// paths. --file reads the local copy unless --file-from or --from-server says otherwise: the first
// command writes a local copy to the server and runs it in one step, the second runs a copy already
// there. Both repeat the refused run's account flags, since the file lane must run on the same
// server as the same account, and quote the server with argvQuote so a pasted command keeps it one
// argument. withEnv adds a warning that the script must read the --env values on the host.
// accountNote, when set, follows the message; exec logs passes one to mark the account flags as
// placeholders.
func useFileExecutionRefusal(commandID, server string, accountFlags []string, withEnv bool, accountNote string) (message string, actions []utils.NextAction) {
	server = displayServer(server)
	message = fmt.Sprintf("the server refused command %s on '%s': its command line contains a script body, which runs only as a verified file (%s)",
		utils.SanitizeTerminalText(commandID), server, event.RejectionCauseUseFileExecution)
	if withEnv {
		message += ". --env doesn't work with verified file execution, so the script must read the values on the host"
	}
	if accountNote != "" {
		message += ". " + accountNote
	}
	prefix := strings.Join(append([]string{string(ExecInvocation)}, accountFlags...), " ")
	actions = []utils.NextAction{
		uploadScriptAction(accountFlags, server),
		{
			Command:     prefix + " --file /path/to/script.sh --from-server " + argvQuote(server),
			Description: "when a copy is already saved at that path on the server, run it there, adding " + interpreterNote,
		},
	}
	return message, actions
}

// displayServer returns server sanitized for a raw write, or SERVER when it is empty.
func displayServer(server string) string {
	server = utils.SanitizeTerminalText(server)
	if server == "" {
		return "SERVER"
	}
	return server
}

// uploadScriptAction is the action that writes a local script to the server and runs it in one
// step, with accountFlags in front of --upload.
func uploadScriptAction(accountFlags []string, server string) utils.NextAction {
	prefix := strings.Join(append([]string{string(ExecInvocation)}, accountFlags...), " ")
	return utils.NextAction{
		Command:     prefix + " --upload --file /path/to/script.sh --file-from ./script.sh " + argvQuote(displayServer(server)),
		Description: "save the script to a local file, then write it to the server and run it in one step, adding --overwrite to replace a file already at that path and " + interpreterNote,
	}
}

// runAsFlags returns a run's -u, -g and --work-session flags for a hint to repeat, sanitized for a
// raw write and quoted with argvQuote so a pasted command keeps each value one argument.
func runAsFlags(parsed RemoteExecArgs) []string {
	quote := func(s string) string { return argvQuote(utils.SanitizeTerminalText(s)) }
	var flags []string
	if parsed.Username != "" {
		flags = append(flags, "-u "+quote(parsed.Username))
	}
	if parsed.Groupname != "" {
		flags = append(flags, "-g "+quote(parsed.Groupname))
	}
	if parsed.WorkSessionID != "" {
		flags = append(flags, "--work-session "+quote(parsed.WorkSessionID))
	}
	return flags
}

// useFileExecutionFailure reports a use_file_execution refusal with the
// file lane guidance and returns exit 6, or nil when err is something else.
// It runs ahead of commandResultFailure, which knows neither the server nor the
// account flags the guidance repeats.
func useFileExecutionFailure(ios *utils.IOStreams, stderr io.Writer, err error, parsed RemoteExecArgs) error {
	var rejected *event.CommandRejectedError
	if !errors.As(err, &rejected) || !rejected.WantsFileExecution() {
		return nil
	}
	return reportUseFileExecution(ios, stderr, err, rejected, parsed.Server, runAsFlags(parsed), len(parsed.Env) > 0, "", true)
}

// reportUseFileExecution prints the use_file_execution refusal and returns exit 6, the
// code every settled-without-a-grant command exits with: running the same line
// again is refused the same way. Under --output json the envelope carries the
// code as error_code and the replacement commands as next_actions.
// err is what the pause signal reads, so a caller can mark a pause it already announced.
func reportUseFileExecution(ios *utils.IOStreams, stderr io.Writer, err error, rejected *event.CommandRejectedError, server string, accountFlags []string, withEnv bool, accountNote string, runnable bool) error {
	message, actions := useFileExecutionRefusal(rejected.CommandID, server, accountFlags, withEnv, accountNote)
	if !runnable { // an agent runs Command as written, and the flags hold a value it cannot run
		for i, action := range actions {
			actions[i] = utils.NextAction{Description: action.Description + ": `" + action.Command + "`"}
		}
	}
	var hint strings.Builder
	for i, action := range actions {
		line := action.Description + "\n"
		if action.Command != "" {
			line = action.Description + ":\n  " + action.Command + "\n"
		}
		switch i {
		case 0:
			line = denialHintLine(ios, line)
		case 1:
			line = "or, " + line
		}
		hint.WriteString(line)
	}
	return codedRefusalWithExit(ios, stderr, utils.ExitCodeNotApproved, "command", err, message, hint.String(), actions)
}
