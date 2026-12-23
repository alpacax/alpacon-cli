package exec

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/alpacax/alpacon-cli/utils"
)

const (
	installAccountDefault = "root"
	// installAccountIDMax leaves out 4294967295, which means "no change" to chown.
	installAccountIDMax = 1<<32 - 2
	// commandLineMaxLength is the server's ceiling on a command line, in characters.
	commandLineMaxLength = 2048

	installUnsupportedAgent = "install_file_unsupported_agent"
	// installExistingFileHint takes the place of that refusal's hint when the file was there before
	// the run: nothing has compared its content with the local file.
	installExistingFileHint = "update it with 'alpacon agent upgrade SERVER'. The file at the --file path was there before this run, so check its content first if you install it any other way"

	installTooLargeHint = "'sudo install' takes a larger file already on the server, but the approver does not see its content"
)

// installFlags are the flags that make --file install the file instead of running it.
var installFlags = []string{"--install-to", "--mode", "--owner", "--group"}

// The server reads the install line with one strict pattern, so a value outside these would be
// refused after the upload.
var (
	installPathPattern    = regexp.MustCompile(`^/[A-Za-z0-9._/@+-]+$`)
	installModePattern    = regexp.MustCompile(`^0?[0-7]{3}$`)
	installAccountPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,31}$`)
	installNumberPattern  = regexp.MustCompile(`^[0-9]+$`)
)

// installRefusals maps the server's install codes to guidance, as fileExecRefusals does.
var installRefusals = []struct {
	code, message, hint string
}{
	{
		code:    "install_file_request_invalid",
		message: "the server refused the install command",
		hint:    "a path that looks like a credential is refused, because the approver could not read it; choose another path for --file or --install-to",
	},
	{
		code:    "install_file_content_mismatch",
		message: "the server refused the file: its content does not match the SHA-256 in the command",
		hint:    "run the command again; if it repeats, this is a bug in alpacon-cli, so report it at https://github.com/alpacax/alpacon-cli/issues",
	},
	{
		code:    "install_file_content_too_large",
		message: fmt.Sprintf("the server refused the file: --install-to takes at most %d bytes (64 KB)", FileContentMaxBytes),
		hint:    installTooLargeHint,
	},
	{
		code:    "install_file_content_not_text",
		message: "the server refused the file: it is not plain text, so an approver cannot read it",
		hint:    "with the file on the server, run 'sudo /usr/bin/alpamon install-file' as an ordinary command; the approver then sees only the file's SHA-256",
	},
	{
		code:    installUnsupportedAgent,
		message: "the agent on the server does not support --install-to",
		hint:    "update it with 'alpacon agent upgrade SERVER'. Until then 'sudo install' works, but the approver does not see the file's content",
	},
}

// InstallArgs is where --install-to writes the file, and the mode, owner and group it gets.
type InstallArgs struct {
	Target, Mode, Owner, Group string
}

// newInstallArgs builds the install from the installFlags given, or nil when none was, and
// refuses what the server's strict line cannot carry.
func newInstallArgs(given map[string]string, file FileExecArgs) (*InstallArgs, string) {
	if given["--install-to"] == "" {
		for _, name := range installFlags {
			if given[name] != "" {
				return nil, name + " requires --install-to"
			}
		}
		return nil, ""
	}
	install := &InstallArgs{Target: given["--install-to"], Mode: given["--mode"], Owner: given["--owner"], Group: given["--group"]}
	if install.Owner == "" {
		install.Owner = installAccountDefault
	}
	if install.Group == "" {
		install.Group = installAccountDefault
	}
	switch {
	case file.Path == "":
		return nil, "--install-to requires --file, the file's path on the server"
	case file.Interpreter != "" || file.ReuseDays > 0 || len(file.Args) > 0:
		return nil, "--install-to cannot be combined with --interpreter, --reuse-days or arguments after --; it writes the file instead of running it"
	case install.Mode == "":
		return nil, "--install-to requires --mode, such as --mode 644"
	case !installModePattern.MatchString(install.Mode):
		return nil, "--mode must be three octal digits, such as 644: " + install.Mode
	}
	for _, account := range []struct{ flag, name string }{{"--owner", install.Owner}, {"--group", install.Group}} {
		if !isInstallAccount(account.name) {
			return nil, account.flag + " must be a plain account name or number: " + account.name
		}
	}
	for _, p := range []struct{ flag, path string }{{"--file", file.Path}, {"--install-to", install.Target}} {
		if !isInstallPath(p.path) {
			return nil, fmt.Sprintf("with --install-to, %s must be an absolute path of letters, digits and . _ / @ + -, without '.', '..' or empty parts, and not under /dev, /proc or /sys: %s", p.flag, p.path)
		}
	}
	if install.Target == file.Path {
		return nil, "--install-to and --file must be different paths; the command copies one to the other"
	}
	if len(install.line(file.Path, "")) > commandLineMaxLength {
		return nil, fmt.Sprintf("--file and --install-to are too long together; the command is limited to %d characters", commandLineMaxLength)
	}
	return install, ""
}

// line is the command that writes content from source to the target only while source holds content.
// The server accepts exactly this form.
func (a InstallArgs) line(source, content string) string {
	digest := sha256.Sum256([]byte(content))
	return fmt.Sprintf("sudo /usr/bin/alpamon install-file --sha256 %s --mode %s --owner %s --group %s %s %s",
		hex.EncodeToString(digest[:]), a.Mode, a.Owner, a.Group, source, a.Target)
}

// flags repeats the install in a re-run hint. Every value has already passed newInstallArgs, so
// none needs quoting.
func (a InstallArgs) flags() []string {
	flags := []string{"--install-to " + a.Target, "--mode " + a.Mode}
	if a.Owner != installAccountDefault {
		flags = append(flags, "--owner "+a.Owner)
	}
	if a.Group != installAccountDefault {
		flags = append(flags, "--group "+a.Group)
	}
	return flags
}

func isInstallAccount(name string) bool {
	if installNumberPattern.MatchString(name) {
		id, err := strconv.ParseUint(name, 10, 64)
		return err == nil && id <= installAccountIDMax
	}
	return installAccountPattern.MatchString(name)
}

func isInstallPath(p string) bool {
	if !installPathPattern.MatchString(p) || path.Clean(p) != p {
		return false
	}
	first, _, _ := strings.Cut(p[1:], "/")
	return first != "dev" && first != "proc" && first != "sys"
}

// readInstallContent is readScriptContent for --install-to: an empty file is allowed, and content
// an approver cannot read as text is refused.
func readInstallContent(r io.Reader, label string, spec FileExecArgs) (string, string) {
	data, err := io.ReadAll(io.LimitReader(r, FileContentMaxBytes+1))
	if err != nil {
		return "", fmt.Sprintf("cannot read the file from '%s': %s", label, describeOpenError(err))
	}
	content := string(data)
	switch {
	case len(data) > FileContentMaxBytes:
		return "", fmt.Sprintf("'%s' exceeds %d bytes (64 KB), the ceiling for --install-to; %s", label, FileContentMaxBytes, installTooLargeHint)
	case !utf8.Valid(data) || strings.ContainsFunc(content, isNotText):
		return "", fmt.Sprintf("'%s' is not plain text, so an approver cannot read it; once the file is at %s on the server, run this as an ordinary command, and the approver sees only its SHA-256: %s",
			label, spec.Path, spec.Install.line(spec.Path, content))
	}
	return content, ""
}

func isNotText(r rune) bool {
	return unicode.IsControl(r) && r != '\t' && r != '\n' && r != '\r'
}

func (a RemoteExecArgs) installs() bool { return a.File != nil && a.File.Install != nil }

// workSessionFailure is utils.WorkSessionExitError, naming every scope the next --install-to run
// needs: the refusal names only the one its own request lacked.
func workSessionFailure(err error, operation string, parsed RemoteExecArgs, authMethod, activeWS string) error {
	var then utils.NextAction
	if parsed.installs() {
		scopes := "command and sudo"
		if parsed.File.FromServer || parsed.File.Upload {
			scopes = "command, webftp and sudo"
		}
		then.Description = "use a session with the " + scopes + " scopes, which --install-to needs"
	}
	return utils.WorkSessionExitErrorThen(err, operation, parsed.Server, authMethod, activeWS, then)
}

// installTransferError marks the failure of an install that moved its file over WebFTP. A re-run
// does so again, so the session keeps needing webftp.
type installTransferError struct{ error }

func (e *installTransferError) Unwrap() error { return e.error }

// withInstallScopes adds webftp to the scope list of the sudo guidance when err's re-run needs it.
func withInstallScopes(err error, guidance string) string {
	if _, ok := errors.AsType[*installTransferError](err); !ok {
		return guidance
	}
	return strings.Replace(guidance, "--scope command,sudo", "--scope command,webftp,sudo", 1)
}

// installFailure reports a refusal of an --install-to submission and returns exit 1, or nil when
// err is something else.
func installFailure(ios *utils.IOStreams, stderr io.Writer, err error, file *FileExecArgs) error {
	code, _ := utils.ParseErrorResponse(err)
	for _, r := range installRefusals {
		if r.code == code {
			upload, ok := errors.AsType[*uploadError](err)
			existing := ok && upload.existing || file != nil && !file.Upload && !file.FromServer
			if existing && code == installUnsupportedAgent {
				r.hint = installExistingFileHint
			}
			return codedRefusalWithExit(ios, stderr, utils.ExitCodeGeneralError, "command", err, r.message,
				denialHintLine(ios, r.hint+".\n"), inlineCredentialActions(err, utils.NextAction{Description: r.hint + "."}))
		}
	}
	return nil
}
