package edit

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/alpacax/alpacon-cli/api/event"
	ftpapi "github.com/alpacax/alpacon-cli/api/ftp"
	"github.com/alpacax/alpacon-cli/api/mfa"
	"github.com/alpacax/alpacon-cli/api/server"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/cmd/worksession"
	"github.com/alpacax/alpacon-cli/config"
	"github.com/alpacax/alpacon-cli/pkg/localsignal"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

// clientFactory builds the API client a command talks to.
type clientFactory = func() (*client.AlpaconClient, error)

const maxEditPromptSize int64 = 10 * 1024 * 1024

const uploadCommand = "cp" // the alpacon command that uploads the edited copy

var (
	selectWorkSession = worksession.Select
	lookupEditServer  = server.GetServerByName
	downloadEditFile  = ftpapi.DownloadFileToPath
	uploadEditFile    = ftpapi.UploadLocalFileAs
	localEditorRunner = runLocalEditor
)

// guiEditors are editors that, without a wait flag, spawn a window and return
// immediately—so edit would hash an unchanged file and skip the upload.
var guiEditors = map[string]bool{
	"code":          true,
	"code-insiders": true,
	"codium":        true,
	"vscodium":      true,
	"cursor":        true,
	"windsurf":      true,
	"subl":          true,
	"sublime_text":  true,
	"atom":          true,
	"mate":          true,
	"zed":           true,
}

func NewEditCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "edit [USER@]SERVER:PATH",
		Short: "Edit a remote file with your local editor",
		Long: `Download a single remote file, open it in your local editor, and upload
changes back to the original path when the editor exits.

The command uses the same WebFTP transport and permission behavior as 'alpacon cp'.
If ALPACON_EXEC_TIMEOUT is zero or negative, edit exits 2 before downloading
the file. If the CLI cannot parse the duration, it warns and uses 30m when
waiting for the download command.
Use -u/--username and -g/--groupname the same way you would with 'alpacon cp'.
Interactive browser login requires an active WorkSession with the webftp scope.
Exit code 3 indicates a WorkSession gate denial; run with --output json to
parse a machine-readable diagnostic on stderr.

The file is downloaded in full before editing; files larger than 10 MB prompt
for confirmation (skipped with --force) before opening in the editor.

This edits existing remote files only—the file is downloaded first, so it
cannot create a new one. The --editor value is tokenized without a shell (the
file path is appended as the last argument), so shell syntax such as pipes,
redirections, or '&&' will not work.`,
		Example: `  alpacon edit my-server:/etc/nginx/nginx.conf
  alpacon edit my-server:/etc/nginx/nginx.conf --editor "code --wait"
  alpacon edit my-server:/var/log/large.txt --force`,
		Args: cobra.ExactArgs(1),
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			editorFlag, _ := cmd.Flags().GetString("editor")
			usernameFlag, _ := cmd.Flags().GetString("username")
			groupname, _ := cmd.Flags().GetString("groupname")
			force, _ := cmd.Flags().GetBool("force")
			flagWorkSession, _ := cmd.Flags().GetString("work-session")

			target, err := parseEditTarget(args[0], usernameFlag)
			if err != nil {
				return utils.NewUsageExitError("%s", err)
			}
			if err := event.ValidateExecTimeout(); err != nil {
				return utils.NewUsageExitError("%s", err)
			}
			editorFlag = explicitEditor(editorFlag)
			if editorFlag == "" {
				if err := ios.AgentInputError("--editor or ALPACON_EDITOR"); err != nil {
					return err
				}
			}

			authMethod := config.ResolveAuthMethod()

			alpaconClient, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}
			srv, err := lookupEditServer(alpaconClient, target.Server)
			if err != nil {
				err = utils.HandleCommonErrors(utils.MarkSubmission(err), target.Server, mfa.ErrorCallbacks(alpaconClient, func() error {
					var retryErr error
					srv, retryErr = lookupEditServer(alpaconClient, target.Server)
					return utils.MarkSubmission(retryErr)
				}))
			}
			if exitErr, ok := errors.AsType[*utils.ExitError](err); ok {
				return exitErr
			}
			if err != nil {
				return utils.NewExitError("Failed to edit '%s:%s': %s", target.Server, target.RemotePath, err)
			}
			target.Windows = srv.Windows()
			sel, err := selectWorkSession(ios, alpaconClient, flagWorkSession, worksession.Need{Operation: worksession.Transfer, Server: target.Server, Account: target.Username, Command: "edit"})
			if err != nil {
				return utils.NewExitError("%s", err)
			}

			deps := realEditDeps(alpaconClient, groupname, sel)
			if ios.AgentMode() {
				deps.confirmLarge = func(int64) bool { return false }
			}
			result, err := runEdit(ios, editOptions{
				Target: target,
				Editor: editorFlag,
				Force:  force,
			}, deps)
			if err != nil {
				printPreservedTempPath(ios, result)
				if exitErr, ok := errors.AsType[*utils.ExitError](err); ok {
					return exitErr.KeepCreatedSteps(err)
				}
				if exitErr := utils.WorkSessionExitError(err, utils.OperationWebFTP, target.Server, authMethod, sel.ID()); exitErr != nil {
					return exitErr
				}
				var rejected *event.CommandRejectedError
				if errors.As(err, &rejected) {
					return utils.NewEnvelopeExitErrorWithCode(rejected.ExitCode(), "edit", err, "Failed to edit '%s:%s': %s", target.Server, target.RemotePath, rejected)
				}
				if refusedForWantOfForce(err, !ios.AgentMode() && utils.IsInteractiveShell()) {
					err = utils.MarkUsageError(err)
				}
				return utils.NewExitError("Failed to edit '%s:%s': %s", target.Server, target.RemotePath, err)
			}

			if !result.Changed {
				ios.Info("No changes")
				return nil
			}
			ios.Success("Uploaded changes to %s:%s", target.Server, target.RemotePath)
			return nil
		}),
	}
	cmd.Flags().String("editor", "", "Editor command to run (default: ALPACON_EDITOR, VISUAL, EDITOR, then vi)")
	cmd.Flags().Bool("force", false, "Edit files larger than 10 MB without prompting")
	cmd.Flags().StringP("username", "u", "", "Specify username")
	cmd.Flags().StringP("groupname", "g", "", "Specify groupname")
	cmd.Flags().String("work-session", "", "Attach this edit to a work-session (overrides 'work-session use')")
	return cmd
}

type editTarget struct {
	Server     string
	RemotePath string
	Username   string
	Windows    bool
}

type editOptions struct {
	Target editTarget
	Editor string
	Force  bool
}

type editResult struct {
	TempPath string
	Changed  bool
}

type editDeps struct {
	download     func(target editTarget, localPath string) (ftpapi.DownloadedFile, error)
	upload       func(target editTarget, localPath string) error
	runEditor    func(editor, filePath string) error
	confirmLarge func(size int64) bool
	removeAll    func(path string) error
	tempRoot     string
}

func realEditDeps(ac *client.AlpaconClient, groupname string, sel *worksession.Selection) editDeps {
	return editDeps{
		download: func(target editTarget, localPath string) (ftpapi.DownloadedFile, error) {
			downloaded, err := downloadEditFile(ac, target.Server, target.RemotePath, localPath, target.Username, groupname, sel.ID())
			if err != nil {
				err = utils.HandleCommonErrors(err, target.Server, sel.Offer(mfa.ErrorCallbacks(ac, func() error {
					var retryErr error
					downloaded, retryErr = downloadEditFile(ac, target.Server, target.RemotePath, localPath, target.Username, groupname, sel.ID())
					return retryErr
				})))
			}
			if _, recoveryFailed := errors.AsType[*utils.ExitError](err); !recoveryFailed { // MFA or WorkSession recovery failed; not a refusal of this request.
				err = utils.WithSignalFields(err, localsignal.Fields{Server: target.Server, Account: target.Username, Session: sel.ID()}, ac)
				utils.SignalRefusal(err)
			}
			return downloaded, err
		},
		upload: func(target editTarget, localPath string) error {
			sel.ResumeWithCommand(uploadResumeStep(target, groupname, localPath), uploadCommand)
			err := uploadEditFile(ac, localPath, target.Server, target.RemotePath, target.Username, groupname, sel.ID())
			if err != nil {
				err = utils.HandleCommonErrors(err, target.Server, sel.Offer(mfa.ErrorCallbacks(ac, func() error {
					return uploadEditFile(ac, localPath, target.Server, target.RemotePath, target.Username, groupname, sel.ID())
				})))
			}
			if _, recoveryFailed := errors.AsType[*utils.ExitError](err); !recoveryFailed { // MFA or WorkSession recovery failed; not a refusal of this request.
				err = utils.WithSignalFields(err, localsignal.Fields{Server: target.Server, Account: target.Username, Session: sel.ID()}, ac)
				utils.SignalRefusal(err)
			}
			return err
		},
		runEditor:    localEditorRunner,
		confirmLarge: confirmLargeEdit,
	}
}

// uploadResumeStep names the edited copy, a destination cp reads as the edit's server and path, and the
// account and group to upload as. The account goes inline only when cp reads it back unquoted.
func uploadResumeStep(target editTarget, groupname, localPath string) string {
	dest := target.Server + ":" + target.RemotePath
	account := ""
	if target.Username != "" {
		quoted, ok := worksession.ShellWord(target.Username)
		switch {
		case ok && quoted == target.Username && cpReadsTarget(target.Username+"@"+dest, target):
			dest = target.Username + "@" + dest
		case ok:
			account = " and -u " + quoted
		default:
			account = " and the -u account the edit used"
		}
	}
	keep := ""
	if !cpReadsTarget(dest, target) {
		dest = "USER@" + dest
		if account != "" {
			keep = ", leaving USER@ as written," // -u replaces only the account; dropping or filling in USER@ changes the target cp reads
		}
	}
	shownPath, _ := utils.SanitizeTerminalLine(localPath)
	shownDest, _ := utils.SanitizeTerminalLine(dest)
	group := ""
	if quoted, ok := worksession.ShellWord(groupname); ok {
		group = " and -g " + quoted
	} else if groupname != "" {
		group = " and the -g group the edit used"
	}
	return fmt.Sprintf("upload the edited copy at %s to %s with 'alpacon %s'%s%s%s instead of editing again", shownPath, shownDest, uploadCommand, account, group, keep)
}

// cpReadsTarget reports whether cp reads dest as the target's server and path.
func cpReadsTarget(dest string, target editTarget) bool {
	parsed := utils.ParseSSHTarget(dest)
	return utils.IsRemoteTarget(dest) && parsed.Host == target.Server && parsed.Path == target.RemotePath
}

func parseEditTarget(arg, usernameFlag string) (editTarget, error) {
	// Not utils.IsRemoteTarget: the argument is always remote, so "h:/etc/x" is not a drive path.
	if !strings.Contains(arg, ":") {
		return editTarget{}, fmt.Errorf("remote path must be in format [USER@]SERVER:PATH")
	}
	sshTarget := utils.ParseSSHTarget(arg)
	if sshTarget.Host == "" || sshTarget.Path == "" {
		return editTarget{}, fmt.Errorf("remote path must include both server and path")
	}
	username := usernameFlag
	if username == "" {
		username = sshTarget.User
	}
	return editTarget{Server: sshTarget.Host, RemotePath: sshTarget.Path, Username: username}, nil
}

func explicitEditor(flagValue string) string {
	if strings.TrimSpace(flagValue) != "" {
		return strings.TrimSpace(flagValue)
	}
	return strings.TrimSpace(os.Getenv("ALPACON_EDITOR"))
}

func resolveEditor(flagValue string) string {
	if editor := explicitEditor(flagValue); editor != "" {
		return editor
	}
	if visual := strings.TrimSpace(os.Getenv("VISUAL")); visual != "" {
		return visual
	}
	if editor := strings.TrimSpace(os.Getenv("EDITOR")); editor != "" {
		return editor
	}
	return "vi"
}

// guiEditorWaitWarning returns a warning when the resolved editor is a known GUI editor invoked
// without a wait flag: it returns before the user saves, so edit would see no change and skip the
// upload.
func guiEditorWaitWarning(editor string) string {
	parts, err := splitEditorCommand(editor)
	if err != nil || len(parts) == 0 {
		return ""
	}
	name := strings.ToLower(filepath.Base(parts[0]))
	name = strings.TrimSuffix(name, ".exe")
	if !guiEditors[name] {
		return ""
	}
	for _, arg := range parts[1:] {
		if arg == "-w" || arg == "--wait" {
			return ""
		}
	}
	return fmt.Sprintf("'%s' looks like a GUI editor launched without a wait flag; it may return before you save, so changes would not be uploaded. Add a wait flag, e.g. --editor \"%s --wait\"", name, name)
}

func runEdit(ios *utils.IOStreams, opts editOptions, deps editDeps) (editResult, error) {
	deps = normalizeEditDeps(deps)
	tempPath, err := editTempPath(deps.tempRoot, opts.Target)
	result := editResult{TempPath: tempPath}
	if err != nil {
		return result, err
	}

	downloaded, err := deps.download(opts.Target, tempPath)
	if err != nil {
		cleanupEditTemp(ios, tempPath, deps.removeAll)
		return result, err
	}
	if downloaded.Path != "" {
		result.TempPath = downloaded.Path
	}

	// Owner-only, since edit handles sensitive remote files. The 0700 parents already gate access,
	// which also covers an editor that saves through a rename and resets the mode.
	if err := os.Chmod(result.TempPath, 0600); err != nil {
		cleanupEditTemp(ios, result.TempPath, deps.removeAll)
		return result, fmt.Errorf("failed to secure temp file: %w", err)
	}

	// The size is only known once downloaded, so this guards opening an oversized file in the
	// editor, not bandwidth.
	if downloaded.Size > maxEditPromptSize && !opts.Force && !deps.confirmLarge(downloaded.Size) {
		cleanupEditTemp(ios, result.TempPath, deps.removeAll)
		return result, errLargeFile
	}

	before, err := hashFile(result.TempPath)
	if err != nil {
		cleanupEditTemp(ios, result.TempPath, deps.removeAll)
		return result, err
	}

	editor := resolveEditor(opts.Editor)
	if warning := guiEditorWaitWarning(editor); warning != "" {
		ios.Warning("%s", warning)
	}
	editorErr := deps.runEditor(editor, result.TempPath)

	after, err := hashFile(result.TempPath)
	if err != nil {
		if editorErr != nil {
			return result, fmt.Errorf("editor failed: %w", editorErr)
		}
		return result, err
	}
	result.Changed = before != after

	if editorErr != nil {
		// Keep the temp only if the user changed it; otherwise it is just a copy of the remote
		// file.
		if !result.Changed {
			cleanupEditTemp(ios, result.TempPath, deps.removeAll)
		}
		return result, fmt.Errorf("editor failed: %w", editorErr)
	}

	if !result.Changed {
		cleanupEditTemp(ios, result.TempPath, deps.removeAll)
		return result, nil
	}

	if err := deps.upload(opts.Target, result.TempPath); err != nil {
		return result, err
	}

	cleanupEditTemp(ios, result.TempPath, deps.removeAll)
	return result, nil
}

func cleanupEditTemp(ios *utils.IOStreams, filePath string, removeAll func(string) error) {
	if filePath == "" {
		return
	}
	sessionDir := filepath.Dir(filePath)
	if err := removeAll(sessionDir); err != nil {
		// Surface failures: the temp may hold a copy of a sensitive remote file.
		ios.Warning("Failed to remove temp directory %s: %s", sessionDir, err)
		return
	}
	// Prune the now-empty per-file (<hash>) and per-server parents.
	// os.Remove only succeeds on empty directories, so concurrent sessions are left intact.
	hashDir := filepath.Dir(sessionDir)
	serverDir := filepath.Dir(hashDir)
	_ = os.Remove(hashDir)
	_ = os.Remove(serverDir)
}

func normalizeEditDeps(deps editDeps) editDeps {
	if deps.runEditor == nil {
		deps.runEditor = runLocalEditor
	}
	if deps.confirmLarge == nil {
		deps.confirmLarge = func(int64) bool { return true }
	}
	if deps.removeAll == nil {
		deps.removeAll = os.RemoveAll
	}
	return deps
}

func editTempPath(root string, target editTarget) (string, error) {
	base, err := utils.RemoteFileName(target.RemotePath, target.Windows)
	if err != nil {
		return "", err
	}
	if wire := utils.WindowsWirePath(target.RemotePath); target.Windows && !utils.WindowsPathFromRoot(wire) && !strings.HasPrefix(wire, "~/") { // the server expands ~/ to the home
		return "", utils.MarkUsageError(fmt.Errorf("remote path on a Windows server must start at a drive's root, such as C:\\, or at the home directory (~\\): %s", target.RemotePath))
	}
	if root == "" {
		root = defaultEditRoot()
	}
	sum := sha256.Sum256([]byte(target.Server + ":" + target.RemotePath))
	parent := filepath.Join(root, sanitizePathPart(target.Server), hex.EncodeToString(sum[:])[:16])
	if err := os.MkdirAll(parent, 0700); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(parent, "session-")
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, base), nil
}

func defaultEditRoot() string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".alpacon", "edit")
	}
	return filepath.Join(os.TempDir(), "alpacon-edit")
}

func sanitizePathPart(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' {
			return r
		}
		return '_'
	}, s)
}

func hashFile(filePath string) ([32]byte, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return [32]byte{}, err
	}
	defer func() { _ = f.Close() }()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return [32]byte{}, err
	}
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return sum, nil
}

func runLocalEditor(editor, filePath string) error {
	parts, err := splitEditorCommand(editor)
	if err != nil {
		return err
	}
	cmd := exec.Command(parts[0], append(parts[1:], filePath)...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = utils.StderrForChild()
	return cmd.Run()
}

func splitEditorCommand(command string) ([]string, error) {
	command = strings.TrimSpace(command)
	if command == "" {
		return nil, fmt.Errorf("editor command is empty")
	}

	var parts []string
	var current strings.Builder
	var quote rune
	escaped := false
	argStarted := false
	for _, r := range command {
		switch {
		case escaped:
			if r != '\\' && r != '\'' && r != '"' && r != ' ' && r != '\t' && r != '\n' {
				current.WriteRune('\\')
			}
			current.WriteRune(r)
			escaped = false
			argStarted = true
		case r == '\\':
			escaped = true
			argStarted = true
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				current.WriteRune(r)
				argStarted = true
			}
		case r == '\'' || r == '"':
			quote = r
			argStarted = true
		case r == ' ' || r == '\t' || r == '\n':
			if argStarted {
				parts = append(parts, current.String())
				current.Reset()
				argStarted = false
			}
		default:
			current.WriteRune(r)
			argStarted = true
		}
	}
	if escaped {
		current.WriteRune('\\')
	}
	if quote != 0 {
		return nil, fmt.Errorf("editor command has unmatched quote")
	}
	if argStarted {
		parts = append(parts, current.String())
	}
	if len(parts) == 0 {
		return nil, fmt.Errorf("editor command is empty")
	}
	return parts, nil
}

var errLargeFile = errors.New("remote file is larger than 10 MB; rerun with --force to edit it")

// refusedForWantOfForce reports a large-file refusal that --force would have lifted, with no prompt to answer it.
func refusedForWantOfForce(err error, interactive bool) bool {
	return !interactive && errors.Is(err, errLargeFile)
}

func confirmLargeEdit(size int64) bool {
	if !utils.IsInteractiveShell() {
		return false
	}
	return utils.PromptForBool(fmt.Sprintf("Remote file is %s. Edit anyway?", formatBytes(size)))
}

// formatBytes renders a size in MB; its only caller guards on size > 10 MB.
func formatBytes(size int64) string {
	const mb = 1024 * 1024
	return fmt.Sprintf("%.1f MB", float64(size)/float64(mb))
}

func printPreservedTempPath(ios *utils.IOStreams, result editResult) {
	// Only claim preservation when the user actually changed the file; an
	// unchanged temp is either already cleaned up or just a copy of the remote.
	if !result.Changed || result.TempPath == "" {
		return
	}
	if _, err := os.Stat(result.TempPath); err == nil {
		ios.Warning("Edited file preserved at %s", result.TempPath)
	}
}
