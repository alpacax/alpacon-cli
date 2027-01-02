package ftp

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"slices"
	"strings"

	"github.com/alpacax/alpacon-cli/api/event"
	"github.com/alpacax/alpacon-cli/api/ftp"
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

var (
	selectWorkSession  = worksession.Select
	prepareUploadFiles = ftp.PrepareUploadFiles
	uploadCopyObject   = uploadObject
	downloadCopyObject = downloadObject
)

func NewCpCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cp SOURCE... DESTINATION",
		Short: "Copy files between local and remote locations",
		Long: `Copy files between your local machine and a remote server.
Supports SSH-like user@host:path syntax for specifying the username inline with the remote path.
Remote paths use the format [USER@]SERVER:/path.
All inline users must name the same user; -u overrides them all.

To run a local script on a server, use 'alpacon exec --upload --file' instead of
copying it first: it uploads the script and runs it as a file the reviewer can read.

Use --work-session to attach this transfer to a specific work-session. This
overrides the workspace's active work-session set via 'alpacon work-session use'.

A download runs a command on the server and waits for it. If
ALPACON_EXEC_TIMEOUT is zero or negative, it exits 2 before the download. If the
CLI cannot parse the duration, it warns and uses the default of 30m. If it isn't
set, a download whose command is still running keeps waiting past 30m. An upload
doesn't use this setting.

A file or folder archive over 5 GiB uploads in parts, if the server supports it.
Ctrl+C cancels the unfinished upload on the server; press it again to quit at once.
Once the server has accepted the upload, Ctrl+C only ends the CLI.

With --output json, stdout carries each transfer's file_id and status. A pending
transfer includes a next action to check its status. It causes exit 1 unless
another error determines the exit code.

Exit code 3 indicates a WorkSession gate denial; run with --output json to
parse a machine-readable diagnostic on stderr.
Browser login and personal API tokens require an active, approved WorkSession
for REST file-transfer creation. Service tokens use endpoint-specific authorization.
This is client guidance; personal-token enforcement depends on the server version.`,
		Example: `  # Upload files to a remote server
  alpacon cp /local/file1.txt /local/file2.txt my-server:/remote/path/

  # Upload or download a directory
  alpacon cp -r /local/directory my-server:/remote/path/
  alpacon cp -r my-server:/remote/directory /local/path/

  # Download a file from a remote server
  alpacon cp my-server:/remote/file.txt /local/path/

  # Specify username with SSH-like syntax
  alpacon cp /local/file.txt admin@my-server:/remote/path/
  alpacon cp -r admin@my-server:/var/log/ /local/logs/

  # Specify username with flag
  alpacon cp -u admin /local/file.txt my-server:/remote/path/

  # Specify groupname
  alpacon cp -g developers /local/file.txt my-server:/remote/path/

  # Upload without overwriting existing files
  alpacon cp --no-overwrite /local/file.txt my-server:/remote/path/

  # Attach the transfer to a work-session
  alpacon cp /local/file.txt my-server:/remote/path/ --work-session 550e8400-e29b-41d4-a716-446655440000`,
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			username, _ := cmd.Flags().GetString("username")
			groupname, _ := cmd.Flags().GetString("groupname")
			recursive, _ := cmd.Flags().GetBool("recursive")
			noOverwrite, _ := cmd.Flags().GetBool("no-overwrite")
			flagWorkSession, _ := cmd.Flags().GetString("work-session")
			allowOverwrite := !noOverwrite

			if len(args) < 2 {
				return utils.NewUsageExitError("You must specify at least two arguments.\n\n" +
					"Usage examples:\n" +
					"  • Upload file to server:\n" +
					"    alpacon cp /local/file.txt server:/remote/path/\n" +
					"  • Download file from server:\n" +
					"    alpacon cp server:/remote/file.txt /local/path/\n" +
					"  • Upload folder (recursive):\n" +
					"    alpacon cp -r /local/folder server:/remote/path/\n\n" +
					"Note: Remote paths must include server name (e.g., myserver:/path/)")
			}

			plan, err := planCopy(args, username)
			if err != nil {
				return utils.NewUsageExitError("%v", err)
			}
			username = plan.username
			sources, dest := plan.sources, plan.dest

			if err := plan.validate(); err != nil {
				return utils.NewUsageExitError("%s", err.Error())
			}
			// Only a download waits for a command.
			if !plan.isUpload() {
				if err := event.ValidateExecTimeout(); err != nil {
					return utils.NewUsageExitError("%s", err)
				}
			}

			var files *ftp.PreparedUpload
			if plan.isUpload() && !recursive {
				files, err = prepareUploadFiles(sources)
				if err != nil {
					return utils.NewEnvelopeExitError(utils.OperationWebFTP, err, "%s", err)
				}
				defer files.Close()
			}

			authMethod := config.ResolveAuthMethod()

			alpaconClient, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s.\n\n"+
					"Try these solutions:\n"+
					"  • Re-login with 'alpacon login'\n"+
					"  • Check your internet connection\n"+
					"  • Verify the API endpoint is accessible", err)
			}

			sel, err := selectWorkSession(ios, alpaconClient, flagWorkSession, worksession.Need{Operation: worksession.Transfer, Account: username})
			if err != nil {
				return utils.NewExitError("%s", err)
			}

			if !plan.isUpload() && !plan.isDownload() {
				return utils.NewUsageExitError("Invalid combination of source and destination paths.\n\n" +
					"Valid operations:\n" +
					"  • Upload (local → remote): alpacon cp /local/file server:/remote/path/\n" +
					"  • Download (remote → local): alpacon cp server:/remote/file /local/path/\n\n" +
					"Note: Remote paths must be in format 'servername:/path' (e.g., myserver:/tmp/file.txt)")
			}

			var results []ftp.TransferResult
			upload := plan.isUpload()
			shown := func(path string, remote bool) string {
				if !remote {
					return path
				}
				return utils.WithAccount(path, ranAs(results, username))
			}
			wrappedSrc := func() string {
				shownSources := make([]string, len(sources))
				for i, src := range sources {
					shownSources[i] = shown(src, !upload)
				}
				return fmt.Sprintf("[%s]", strings.Join(shownSources, ", "))
			}
			direction, verb := "download", "Downloaded"
			if upload {
				direction, verb = "upload", "Uploaded"
			}
			transfer := func() (string, []ftp.TransferResult, error) {
				copyObject := func() (string, []ftp.TransferResult, error) {
					return downloadCopyObject(alpaconClient, sources, dest, username, groupname, recursive, sel.ID())
				}
				if upload {
					copyObject = func() (string, []ftp.TransferResult, error) {
						return uploadCopyObject(alpaconClient, sources, dest, username, groupname, files, recursive, allowOverwrite, sel.ID())
					}
				}
				serverName, copied, err := copyObject()
				return serverName, withAccounts(copied, upload, username), err
			}
			serverName, results, err := transfer()
			if err != nil {
				if exitErr, ok := errors.AsType[*utils.ExitError](err); ok {
					return reportCopy(ios, direction, results, exitErr)
				}
				err = utils.HandleCommonErrors(err, serverName, sel.Offer(mfa.ErrorCallbacks(alpaconClient, func() error {
					var err error
					_, results, err = transfer()
					return err
				})))
			}
			if err != nil {
				if exitErr, ok := errors.AsType[*utils.ExitError](err); ok {
					return reportCopy(ios, direction, results, exitErr)
				}
				err = utils.WithSignalFields(err, localsignal.Fields{Server: serverName, Account: username, Session: sel.ID()}, alpaconClient)
				utils.SignalRefusal(err)
				if exitErr := sel.WorkSessionExitError(err, utils.OperationWebFTP, serverName, authMethod); exitErr != nil {
					return reportCopy(ios, direction, results, exitErr)
				}
				if upload {
					return reportCopy(ios, direction, results, utils.NewExitError("%s to '%s': %s", failureLead(direction, results), shown(dest, upload), err))
				}
				if exitErr := reportDownloadRejection(err, wrappedSrc()); exitErr != nil {
					return reportCopy(ios, direction, results, exitErr)
				}
				return reportCopy(ios, direction, results, utils.NewExitError("%s from '%s': %s", failureLead(direction, results), wrappedSrc(), err))
			}
			if err := reportCopy(ios, direction, results, nil); err != nil {
				return err
			}
			ios.Success("%s %s to %s", verb, wrappedSrc(), shown(dest, upload))
			return nil
		}),
	}
	var username, groupname string
	cmd.Flags().BoolP("recursive", "r", false, "Recursively copy directories")
	cmd.Flags().BoolP("no-overwrite", "n", false, "Do not overwrite existing files on the server")
	cmd.Flags().StringVarP(&username, "username", "u", "", "Specify username")
	cmd.Flags().StringVarP(&groupname, "groupname", "g", "", "Specify groupname")
	cmd.Flags().String("work-session", "", "Attach this transfer to a work-session (overrides 'work-session use')")
	return cmd
}

// reportDownloadRejection preserves a refused transfer command's exit code and envelope.
func reportDownloadRejection(err error, source string) error {
	var rejected *event.CommandRejectedError
	if errors.As(err, &rejected) {
		return utils.NewEnvelopeExitErrorWithCode(rejected.ExitCode(), "download", err, "Failed to download from '%s': %s", source, rejected)
	}
	return nil
}

func isRemotePath(path string) bool {
	return utils.IsRemoteTarget(path)
}

// normalizeArgs resolves the username, then strips the inline user prefixes in
// place: the -u flag wins and inline users are ignored; without it the inline
// users must agree, and two different ones are an error. Resolution finishes
// before the first rewrite, so a rejected argument list is left untouched.
func normalizeArgs(args []string, username string) (string, error) {
	if username == "" {
		for _, arg := range args {
			_, user := stripUserPrefix(arg)
			if user == "" {
				continue
			}
			if username == "" {
				username = user
			} else if username != user {
				return "", fmt.Errorf("all arguments must use the same user (got %q and %q); use -u USER to apply one user to every path", username, user)
			}
		}
	}
	for i, arg := range args {
		args[i], _ = stripUserPrefix(arg)
	}
	return username, nil
}

// stripUserPrefix rewrites user@host:path as host:path, handing back the user. A local
// name holding an @ stays as is; "alice@myserver:" stays remote, so validate reports the path.
func stripUserPrefix(arg string) (rewritten, user string) {
	if !utils.IsRemoteTarget(arg) {
		return arg, ""
	}
	sshTarget := utils.ParseSSHTarget(arg)
	return sshTarget.Host + ":" + sshTarget.Path, sshTarget.User
}

// copyPlan is one cp invocation after its arguments were classified and stripped of user prefixes.
type copyPlan struct {
	sources  []string
	dest     string
	username string
	remote   []bool // one flag per source, then the destination
}

// planCopy classifies every argument before normalizeArgs strips the user prefixes:
// "alice@h:\x" is remote, but the stripped "h:\x" would read as a drive path.
func planCopy(args []string, username string) (copyPlan, error) {
	remote := classifyPaths(args)
	username, err := normalizeArgs(args, username)
	if err != nil {
		return copyPlan{}, err
	}
	last := len(args) - 1
	plan := copyPlan{sources: args[:last], dest: args[last], username: username, remote: remote}
	if plan.isDownload() { // the download request drops these quotes, so every later reader must too
		for i, src := range plan.sources {
			if server, path, err := utils.SplitPath(src); err == nil {
				plan.sources[i] = server + ":" + strings.Trim(path, `"`)
			}
		}
	}
	return plan, nil
}

// ranAs returns the account the server reports running results as, else requested.
func ranAs(results []ftp.TransferResult, requested string) string {
	for _, r := range results {
		if account := r.Account(); account != "" {
			return account
		}
	}
	return requested
}

// withAccounts names the account in each remote path of results that needs it: the account the
// server reports, else account.
func withAccounts(results []ftp.TransferResult, upload bool, account string) []ftp.TransferResult {
	for i, r := range results {
		ran := cmp.Or(r.Account(), account)
		if upload {
			results[i].Destination = utils.WithAccount(r.Destination, ran)
		} else {
			results[i].Source = utils.WithAccount(r.Source, ran)
		}
	}
	return results
}

func classifyPaths(args []string) []bool {
	remote := make([]bool, len(args))
	for i, arg := range args {
		remote[i] = isRemotePath(arg)
	}
	return remote
}

func (p copyPlan) isUpload() bool {
	return !slices.Contains(p.remote[:len(p.sources)], true) && p.remote[len(p.sources)]
}

func (p copyPlan) isDownload() bool {
	return p.remote[0] && !p.remote[len(p.sources)]
}

func (p copyPlan) validate() error {
	hasLocal := false
	hasRemote := false

	for i := range p.sources {
		if p.remote[i] {
			hasRemote = true
		} else {
			hasLocal = true
		}
	}

	if hasLocal && hasRemote {
		return fmt.Errorf("cannot mix local and remote source paths in a single operation.\n\n" +
			"Examples of valid operations:\n" +
			"  • Upload multiple local files: alpacon cp file1.txt file2.txt server:/remote/\n" +
			"  • Download single remote file: alpacon cp server:/remote/file.txt /local/\n" +
			"  • Cannot mix: alpacon cp file1.txt server:/file2.txt /dest/  ❌")
	}

	allPaths := make([]string, 0, len(p.sources)+1)
	allPaths = append(allPaths, p.sources...)
	allPaths = append(allPaths, p.dest)
	for i, path := range allPaths {
		if p.remote[i] {
			// SplitPath accepts an empty remote path; cp requires one. Its error
			// text is replaced by the guidance message below.
			if _, remotePath, err := utils.SplitPath(path); err != nil || remotePath == "" {
				return fmt.Errorf("invalid remote path format: '%s'\n\n"+
					"Remote paths must include both server name and path:\n"+
					"  • Correct: myserver:/path/to/file\n"+
					"  • Incorrect: :myfile (missing server name)\n"+
					"  • Incorrect: myserver: (missing path)", path)
			}
		}
	}

	return nil
}

// namesItsOwnFix reports whether err already says what to do next, which cp's own wording of a
// transfer failure would drop.
func namesItsOwnFix(err error) bool {
	return utils.HasRefusalOutcome(err) || utils.IsUsageError(err) ||
		utils.StructuredErrorCode(err) == utils.AuthMFARequired || utils.CarriesNextAction(err) ||
		utils.KeepsOwnWording(err) // a batch hides its items' codes, not their hints
}

// uploadObject returns the destination server name so the caller can report
// errors against it without parsing dest a second time.
func uploadObject(client *client.AlpaconClient, src []string, dest, username, groupname string, files *ftp.PreparedUpload, recursive, allowOverwrite bool, workSessionID string) (_ string, _ []ftp.TransferResult, err error) {
	serverName, remotePath, err := utils.SplitPath(dest)
	if err != nil {
		return "", nil, err
	}

	var results []ftp.TransferResult
	if recursive {
		results, err = ftp.UploadFolder(client, src, dest, username, groupname, allowOverwrite, workSessionID)
	} else {
		results, err = files.Upload(client, dest, username, groupname, allowOverwrite, workSessionID)
	}
	transferErr := err
	defer func() { err = keepTransferSteps(err, transferErr) }()
	opts := copyOptions{user: ranAs(results, username), group: groupname, session: workSessionID, recursive: recursive, noOverwrite: !allowOverwrite}
	if err != nil {
		if exitErr, ok := errors.AsType[*utils.ExitError](err); ok {
			return serverName, results, exitErr // the MFA failure's text is not an upload failure to classify
		}
		if namesItsOwnFix(err) {
			return serverName, results, err
		}
		if unconfirmedOnly(results) { // the advice below is for a failed copy
			return serverName, results, err
		}
		errStr := err.Error()
		if errors.Is(err, fs.ErrNotExist) { // only a local source; the server's error is text
			return serverName, results, utils.NewExitError("Source file(s) not found: %s\n\n"+
				"Please check:\n"+
				"  • File paths are correct and files exist\n"+
				"  • You have read permissions for the source files\n"+
				"  • %s",
				strings.Join(src, ", "), copyAdvice("For folders, use -r flag", "For folders, copy again with -r", copyOptions{user: username, group: groupname, session: workSessionID, recursive: true, noOverwrite: !allowOverwrite}, true, []string{"/local/folder"}, dest))
		} else if permissionAdviceFits(err, results) {
			failed, retryDest := failedSources(results, src), dest
			if len(failed) < len(src) && !strings.HasSuffix(dest, "/") {
				retryDest = dest + "/" // retrying one source must preserve the bulk destination directory
			}
			var asRoot string
			if !inAccountHome(dest) {
				asRoot = "  • " + copyAdvice("Upload as root", "Upload again with -u root", opts.as("root"), true, failed, retryDest) + "\n"
			}
			return serverName, results, utils.NewExitError("Permission denied uploading to '%s' on server '%s'.\n\n"+
				"Try these solutions:\n%s"+
				"  • %s\n"+
				"  • Check destination directory permissions\n"+
				"  • Ensure destination directory exists",
				remotePath, serverName, asRoot,
				copyAdvice("Upload to a writable location", "Upload to a writable location such as /tmp/", opts, true, failed, serverName+":/tmp/"))
		} else if strings.Contains(errStr, "server not found") || strings.Contains(errStr, "unknown host") {
			return serverName, results, utils.NewExitError("Server '%s' not found.\n\n"+
				"Please check:\n"+
				"  • Server name is spelled correctly\n"+
				"  • Server is registered: alpacon server ls\n"+
				"  • You have access to this server", serverName)
		}
		return serverName, results, err
	}
	return serverName, results, nil
}

// remoteDirHint names the directory holding remotePath by the server's path rules; a failed
// lookup falls back to Linux rules, since the hint is only advice.
func remoteDirHint(ac *client.AlpaconClient, serverName, remotePath string) string {
	srv, err := server.GetServerByName(ac, serverName)
	if utils.IsAgentBlocked(err) {
		utils.CliWarning("Could not look up server %s: %s", serverName, err)
	}
	return utils.RemotePathDir(remotePath, err == nil && srv.Windows())
}

// downloadObject returns the source server name so the caller can report errors
// against it without parsing sources a second time.
func downloadObject(client *client.AlpaconClient, sources []string, dest, username, groupname string, recursive bool, workSessionID string) (_ string, _ []ftp.TransferResult, err error) {
	serverName, remotePath, err := utils.SplitPath(sources[0])
	if err != nil {
		return "", nil, err
	}

	results, err := ftp.DownloadFile(client, sources, dest, username, groupname, recursive, workSessionID)
	transferErr := err
	defer func() { err = keepTransferSteps(err, transferErr) }()
	account := ranAs(results, username)
	opts := copyOptions{user: account, group: groupname, session: workSessionID, recursive: recursive}
	var rejected *event.CommandRejectedError
	if errors.As(err, &rejected) {
		return serverName, results, err // server rejection text can resemble a local file error
	}
	if err != nil {
		if exitErr, ok := errors.AsType[*utils.ExitError](err); ok {
			return serverName, results, exitErr // the MFA failure's text is not a download failure to classify
		}
		if namesItsOwnFix(err) {
			return serverName, results, err
		}
		if unconfirmedOnly(results) { // the advice below is for a failed copy
			return serverName, results, err
		}
		errStr := err.Error()
		if strings.Contains(errStr, "no such file or directory") || strings.Contains(errStr, "file not found") {
			return serverName, results, utils.NewExitError("Source file not found: '%s' on server '%s'.\n\n"+
				"Please check:\n"+
				"  • File path is correct: %s\n"+
				"  • %s\n"+
				"  • You have read permissions for the file\n"+
				"  • %s",
				remotePath, serverName, remotePath, execCheck("File exists", opts, serverName, remoteDirHint(client, serverName, remotePath)),
				copyAdvice("For folders, use -r flag", "For folders, use -r flag", copyOptions{user: account, group: groupname, session: workSessionID, recursive: true}, false, sources, dest))
		} else if permissionAdviceFits(err, results) {
			var asOther string
			if !slices.ContainsFunc(sources, inAccountHome) {
				asOther = "  • " + copyAdvice("Download as root", "Download again with -u root", opts.as("root"), false, sources, dest) + "\n" +
					"  • " + copyAdvice("Download as file owner", "Download again with -u OWNER", opts.as("OWNER"), false, sources, dest) + "\n"
			}
			return serverName, results, utils.NewExitError("Permission denied downloading '%s' from server '%s'.\n\n"+
				"Try these solutions:\n%s"+
				"  • %s",
				remotePath, serverName, asOther, execCheck("Check file permissions", opts, serverName, remotePath))
		} else if strings.Contains(errStr, "server not found") || strings.Contains(errStr, "unknown host") {
			return serverName, results, utils.NewExitError("Server '%s' not found.\n\n"+
				"Please check:\n"+
				"  • Server name is spelled correctly\n"+
				"  • Server is registered: alpacon server ls\n"+
				"  • You have access to this server", serverName)
		} else if len(sources) == 1 && strings.HasPrefix(errStr, "download failed with client error: ") && utils.HTTPStatusCode(err) == http.StatusNotFound {
			// The storage holds no file for the transfer: its 404 cannot tell a missing path from
			// one the account could not read or run as. A bulk archive names no single path.
			entry := "file"
			if recursive {
				entry = "folder"
			}
			return serverName, results, utils.NewEnvelopeExitError("download", err, "'%s' was not found on server '%s', or the transfer's account could not read it.\n\n"+
				"Please check:\n"+
				"  • The path is correct and the %s exists\n"+
				"  • %s",
				remotePath, serverName, entry, transferAccountCheck(account, groupname, entry))
		} else if strings.Contains(errStr, "download failed") && utils.RefusalHint(err) == "" {
			return serverName, results, utils.NewExitError("Download failed from server '%s': %s\n\n"+
				"This might be due to:\n"+
				"  • Network connectivity issues\n"+
				"  • Server timeout (file too large)\n"+
				"  • Insufficient local disk space\n"+
				"  • Server-side file access issues",
				serverName, err)
		}
		return serverName, results, err
	}
	return serverName, results, nil
}

func transferAccountCheck(username, groupname, entry string) string {
	account := accountWords(username, groupname)
	if account == "" {
		return fmt.Sprintf("Your account can read the %s, or name one that can with -u and -g", entry)
	}
	return fmt.Sprintf("The account the transfer ran as (%s) exists on the server and can read the %s", account, entry)
}

func accountWords(username, groupname string) string {
	account := make([]string, 0, 2)
	if username != "" {
		account = append(account, fmt.Sprintf("user '%s'", username))
	}
	if groupname != "" {
		account = append(account, fmt.Sprintf("group '%s'", groupname))
	}
	return strings.Join(account, ", ")
}

// execCheck renders label with an alpacon exec listing path as the copy's account but not its session,
// which need not allow commands, or says it in words when no spelling every shell reads alike exists.
func execCheck(label string, opts copyOptions, server, path string) string {
	words, ok := copyOptions{user: opts.user, group: opts.group}.words()
	target, targetOK := utils.ShellWord(server)
	if ok && targetOK && remoteShellWord(path) {
		return fmt.Sprintf("%s: alpacon exec %s 'ls -la %s'", label, strings.Join(append(words, target), " "), path)
	}
	words = []string{fmt.Sprintf("%s: run ls -la on %q on server '%s'", label, path, server)}
	if account := accountWords(opts.user, opts.group); account != "" {
		words = append(words, "as "+account)
	}
	return strings.Join(words, " ")
}

// remoteShellWord reports whether path reaches the remote shell as one word that only names a
// path, inside the single quotes that hold the whole remote command.
func remoteShellWord(path string) bool {
	return path != "" && path[0] != '-' && strings.Trim(path, utils.BareShellChars+"/~:") == "" // a POSIX shell drops a backslash
}

// permissionAdviceFits reports whether the run-as-root retry fits: no transfer was created, or
// every failed one hit a permission error. A mix of causes keeps each file's own error.
func permissionAdviceFits(err error, results []ftp.TransferResult) bool {
	if !wantsPermissionAdvice(err) || errors.Is(err, fs.ErrPermission) { // a local file the remote account cannot fix
		return false
	}
	if len(results) == 0 {
		return true
	}
	failed := false
	for _, r := range results {
		if r.Status != ftp.TransferFailed {
			continue
		}
		if !isPermissionError(r.Reason()) {
			return false
		}
		failed = true
	}
	return failed
}

// unconfirmedOnly reports whether some transfer is pending and none is known to have failed, so
// an error beside them says the outcome is unknown, not that the copy failed.
func unconfirmedOnly(results []ftp.TransferResult) bool {
	has := func(status string) bool {
		return slices.ContainsFunc(results, func(r ftp.TransferResult) bool { return r.Status == status })
	}
	return has(ftp.TransferPending) && !has(ftp.TransferFailed)
}

func failureLead(direction string, results []ftp.TransferResult) string {
	if unconfirmedOnly(results) {
		return "Could not confirm the " + direction
	}
	return "Failed to " + direction
}

// copyOptions are the options a suggested cp command repeats, so it runs as the failed copy did.
type copyOptions struct {
	user, group, session   string
	recursive, noOverwrite bool
	switched               bool // user replaced the account the session was used with
}

// as runs the copy as user instead; the group belonged to the original account, so it is dropped.
func (o copyOptions) as(user string) copyOptions {
	if user == o.user {
		return o
	}
	o.user, o.group, o.switched = user, "", o.session != ""
	return o
}

func (o copyOptions) words() ([]string, bool) {
	var words []string
	for _, flag := range []struct{ name, value string }{{"-u", o.user}, {"-g", o.group}} {
		if flag.value == "" {
			continue
		}
		word, ok := utils.ShellWord(flag.value)
		if !ok {
			return nil, false
		}
		words = append(words, flag.name, word)
	}
	if o.recursive {
		words = append(words, "-r")
	}
	if o.noOverwrite {
		words = append(words, "--no-overwrite")
	}
	if o.session != "" {
		word, ok := utils.ShellWord(o.session)
		if !ok {
			return nil, false
		}
		words = append(words, "--work-session", word)
	}
	return words, true
}

// copyAdvice renders label with a cp command whose options and paths are one shell word each and whose
// remote paths read as remote on every OS, or returns fallback when no such command exists.
func copyAdvice(label, fallback string, opts copyOptions, upload bool, sources []string, dest string) string {
	if opts.switched { // an agent session runs only as the account it approves; a user session runs as any
		note := " (with an agent WorkSession, " + opts.user + " must be the account it approves)"
		label, fallback = label+note, fallback+note
	}
	words, ok := opts.words()
	if !ok {
		return fallback
	}
	paths := append(slices.Clone(sources), dest)
	for i, path := range paths {
		if upload == (i == len(paths)-1) && !utils.IsRemoteTargetOnEveryOS(path) {
			if opts.user == "" || strings.ContainsAny(opts.user, "@:") { // a prefix splits at its first @, a server at its first :
				return fallback
			}
			path = opts.user + "@" + path // without it, a one-letter server reads as a drive on Windows
		}
		word, ok := utils.ShellWord(path)
		if !ok {
			return fallback
		}
		words = append(words, word)
	}
	return label + ": alpacon cp " + strings.Join(words, " ")
}

// inAccountHome reports whether remote names a path the server resolves in the account's home,
// so running the copy as another account would reach another directory.
func inAccountHome(remote string) bool {
	_, path, err := utils.SplitPath(remote)
	return err == nil && utils.HomeRelative(path)
}

func failedSources(results []ftp.TransferResult, src []string) []string {
	var failed []string
	for _, r := range results {
		if r.Status == ftp.TransferFailed && r.Source != "" {
			failed = append(failed, r.Source)
		}
	}
	if len(failed) == 0 {
		return src
	}
	return failed
}

// keepTransferSteps keeps the transfers transferErr names as created on the ExitError that
// reports it in other words, so the envelope still lists them.
func keepTransferSteps(failure, transferErr error) error {
	if exitErr, ok := failure.(*utils.ExitError); ok {
		return exitErr.KeepCreatedSteps(transferErr)
	}
	return failure
}

// wantsPermissionAdvice reports whether err is a permission error the run-as-root advice fits:
// a file permission on the server, or a refusal with no server hint. A hinted refusal, such as a
// token's file access rules, gets the hint instead.
func wantsPermissionAdvice(err error) bool {
	if utils.KeepsOwnWording(err) {
		return false
	}
	return isPermissionError(err.Error())
}

func isPermissionError(text string) bool {
	return strings.Contains(text, "permission denied") || strings.Contains(text, "access denied")
}
