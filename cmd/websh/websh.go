package websh

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/alpacax/alpacon-cli/api/event"
	"github.com/alpacax/alpacon-cli/api/mfa"
	"github.com/alpacax/alpacon-cli/api/websh"
	"github.com/alpacax/alpacon-cli/client"
	execCmd "github.com/alpacax/alpacon-cli/cmd/exec"
	"github.com/alpacax/alpacon-cli/cmd/worksession"
	"github.com/alpacax/alpacon-cli/config"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

// errHelpRequested signals that -h/--help was seen during parsing.
var errHelpRequested = errors.New("help requested")
var errOutputMissingValue = errors.New("--output requires a value (table|json)")

var selectWorkSession = worksession.Select
var createWebshSession = websh.CreateWebshSession

type WebshArgs struct {
	Username      string
	Groupname     string
	ServerName    string
	CommandArgs   []string
	Share         bool
	ReadOnly      bool
	WorkSessionID string
	OutputFormat  string
	OutputGiven   bool
	Env           map[string]string
}

// ParseWebshArgs parses raw CLI args for `alpacon websh` (DisableFlagParsing mode), returning
// errHelpRequested when -h/--help is seen before the server name.
// Every word after the server name, a websh flag included, is the remote command.
//
// NOTE: every named flag must be matched before the unknown-flag case, and in helpOutputFormat too.
func ParseWebshArgs(ios *utils.IOStreams, args []string) (WebshArgs, error) {
	res := WebshArgs{Env: map[string]string{}}
	var envArgs []string
	for i := 0; i < len(args); i++ {
		switch {
		case res.ServerName != "":
			res.CommandArgs = append(res.CommandArgs, args[i:]...)
			i = len(args)
		case args[i] == "-s" || args[i] == "--share":
			res.Share = true
		case args[i] == "-h" || args[i] == "--help":
			later, given, missing := helpOutputFormat(args[i+1:])
			if given {
				res.OutputFormat, res.OutputGiven = later, true
			}
			if missing {
				return res, errOutputMissingValue
			}
			return res, errHelpRequested
		case isFlag(args[i], "-u", "--username"):
			res.Username, i = extractValue(args, i)
			if res.Username == "" {
				return res, errors.New("--username requires a value")
			}
		case isFlag(args[i], "-g", "--groupname"):
			res.Groupname, i = extractValue(args, i)
			if res.Groupname == "" {
				return res, errors.New("--groupname requires a value")
			}
		case args[i] == "--env" || strings.HasPrefix(args[i], "--env="):
			envArgs = append(envArgs, args[i]) // read once the line is known not to ask for help
		case isFlag(args[i], "--read-only"):
			if strings.Contains(args[i], "=") {
				parts := strings.SplitN(args[i], "=", 2)
				normalized := strings.TrimSpace(strings.ToLower(parts[1]))
				switch normalized {
				case "", "true":
					res.ReadOnly = true
				case "false":
					res.ReadOnly = false
				default:
					return res, errors.New("the --read-only value must be either 'true' or 'false'")
				}
			} else {
				// Without "=", take the next word only if it is "true" or "false"; otherwise true.
				if i+1 < len(args) {
					next := strings.TrimSpace(strings.ToLower(args[i+1]))
					if next == "true" || next == "false" {
						res.ReadOnly = next == "true"
						i++
					} else {
						res.ReadOnly = true
					}
				} else {
					res.ReadOnly = true
				}
			}
		case args[i] == "--work-session" || strings.HasPrefix(args[i], "--work-session="):
			ws, newI := extractValue(args, i)
			if ws == "" {
				return res, errors.New("--work-session requires a value")
			}
			res.WorkSessionID = ws
			i = newI
		case args[i] == "--output" || strings.HasPrefix(args[i], "--output="):
			val, newI := extractValue(args, i)
			if newI == i && args[i] == "--output" {
				return res, errOutputMissingValue
			}
			res.OutputFormat, res.OutputGiven = val, true
			i = newI
		case strings.HasPrefix(args[i], "-"):
			return res, fmt.Errorf("unknown flag: %s", args[i])
		default:
			res.ServerName = args[i]
		}
	}
	for _, arg := range envArgs {
		if ios == nil {
			break
		}
		if errMsg := execCmd.ParseEnvArg(ios, arg, res.Env); errMsg != "" {
			return res, errors.New(errMsg)
		}
	}
	return res, nil
}

// OutputIn reads the local output flag without expanding environment arguments.
func OutputIn(args []string) (format string, given, missing bool) {
	parsed, err := ParseWebshArgs(nil, args)
	return parsed.OutputFormat, parsed.OutputGiven, errors.Is(err, errOutputMissingValue)
}

// helpOutputFormat reads the last --output value and reports a missing value before the server name.
func helpOutputFormat(args []string) (format string, given, missing bool) {
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--":
			return format, given, false
		case isFlag(args[i], "--output"):
			value, newI := extractValue(args, i)
			if newI == i && args[i] == "--output" {
				return format, given, true
			}
			format, given, i = value, true, newI
		case isFlag(args[i], "-u", "--username", "-g", "--groupname", "--work-session"):
			_, i = extractValue(args, i)
		case args[i] == "--read-only":
			if i+1 < len(args) {
				if next := strings.TrimSpace(strings.ToLower(args[i+1])); next == "true" || next == "false" {
					i++
				}
			}
		case isFlag(args[i], "--read-only", "--env"):
		case args[i] == "-s" || args[i] == "--share" || args[i] == "-h" || args[i] == "--help":
		case !strings.HasPrefix(args[i], "-"):
			return format, given, false
		}
	}
	return format, given, false
}

// buildRemoteExecArgs assembles the shared-runner args for websh command mode.
// username and serverName come in separately because runWebsh resolves user@host
// after parsing. InvokedAs is pinned to WebshInvocation so a refusal hint
// renders websh syntax.
func buildRemoteExecArgs(parsed WebshArgs, username, serverName string) execCmd.RemoteExecArgs {
	return execCmd.RemoteExecArgs{
		Username:      username,
		Groupname:     parsed.Groupname,
		WorkSessionID: parsed.WorkSessionID,
		OutputFormat:  parsed.OutputFormat,
		InvokedAs:     execCmd.WebshInvocation,
		Server:        serverName,
		Command:       execCmd.ShellJoin(parsed.CommandArgs),
		Env:           parsed.Env,
	}
}

// clientFactory builds the API client a command talks to.
type clientFactory = func() (*client.AlpaconClient, error)

func NewWebshCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "websh [flags] [USER@]SERVER [COMMAND...]", // [flags] stays first: words after SERVER go to the remote command
		Short: "Open a Websh terminal or run a command",
		Long: `Open a Websh terminal for interacting with a server or execute a command directly on the server.
Supports SSH-like user@host syntax for specifying the username inline.
For executing commands, it is highly recommended to wrap the entire command string in quotes
to ensure it is interpreted correctly on the remote server.

Shell metacharacters (;, |, &, $) pass through unquoted to the remote shell.
To send a literal metacharacter, wrap the argument in quotes:
  alpacon websh server 'echo hello;world'

Executing a command (SERVER followed by COMMAND) runs through the same executor
as 'alpacon exec'—identical output, exit codes, and sudo-approval handling.
ALPACON_EXEC_TIMEOUT sets how long the CLI waits for the command to be delivered
and, once it is, for its result (default 30m). A command that keeps running does
not extend the timeout. Use a positive duration such as 45m. Zero or a negative
duration exits 2 before submission. If the CLI cannot parse the
duration, it warns and uses 30m. If the wait ends while the command is still
running, the CLI exits 10. Follow it with 'alpacon exec logs --wait JOB_ID'.
With --output json, the last line of stderr contains error_code
command_still_running and the follow-up command in next_actions. A remote
command that exits 10 itself reports remote_command_failed.
Command execution does not accept exec-only flags such as --detach, --wait, or --wait-approval.

Exit code 3 indicates a WorkSession gate denial; run with --output json to
parse a machine-readable diagnostic on stderr.
Exit code 4 indicates the command is pending human approval. A held command runs
after approval and, if the Work Session is paused, after it resumes, and never
runs in a WorkSession that has ended: check it with 'alpacon exec logs JOB_ID'
instead of running it again, which would submit it a second time. A sudo command
denied pending approval does not run automatically once approved: approve it in
the Alpacon console (web), then re-run. To block until it is approved, run it with
'alpacon exec --wait' the first time.
Exit code 7 indicates the verification gate held the command and is asking what
it is for. websh command mode has no --purpose, so it cannot state one up front:
answer with 'alpacon exec purpose JOB_ID "..."', or submit through
'alpacon exec --purpose' when the command is expected to be held.
Exit code 11 indicates the server held the command, unsubmitted, because the
previous step of the work session's execution plan has not finished. websh
reads that command for up to 60 seconds, reports whether it finished, never
ran or is still unfinished, and exits 11 in each case; it stops early when
that command is waiting for its purpose or for approval. It never sends the
held command again. A remote command that exits 11 itself reports
remote_command_failed.
When websh runs a command, the server rejects it before it runs if its command
line contains a credential—a -p/--password flag, a KEY=VALUE secret such as
PGPASSWORD=..., or a user:pass@host connection string—with exit code 1. Pass
the secret with --env="KEY" instead; --output json emits an error envelope on
stderr with error_code command_inline_credential.
A command with a script body on its command line—a heredoc, a multi-line -c or -e
body, or a decoded payload piped into a shell—can be refused when the
workspace approval policy blocks script bodies, with exit code 6 and the code
use_file_execution. Save the script to a file and run it with
'alpacon exec --file', as the printed commands show; --output json lists them
in next_actions.
'websh SERVER COMMAND' requires an active, approved WorkSession for browser login
and personal API tokens. Service tokens use endpoint-specific authorization.
This is client guidance; personal-token enforcement depends on the server version.
Tokens cannot open an interactive terminal or watch, join, or invite to a session—those
need 'alpacon login' without -t (on a machine without a browser, open the printed URL on another device).`,
		Example: `  # Open a websh terminal
  alpacon websh my-server

  # Open as root using SSH-like syntax
  alpacon websh root@my-server

  # Open with specific user and group
  alpacon websh admin@my-server
  alpacon websh -u admin -g developers my-server

  # Execute a command on a server
  alpacon websh my-server "ls -la /var/log"
  alpacon websh root@my-server "systemctl status nginx"

  # Pass a secret via the shell env; the value stays off the alpacon command line.
  # Read it in rather than typing it inline, so it stays out of shell history too.
  # psql reads PGPASSWORD directly from the env.
  printf 'PGPASSWORD: ' && read -rs PGPASSWORD && export PGPASSWORD
  alpacon websh --env="PGPASSWORD" my-server 'psql -h localhost -U app -c "SELECT 1"'

  # Share terminal session
  alpacon websh --share my-server
  alpacon websh --share --read-only=true my-server

  # Join an existing shared session
  alpacon websh join "https://myws.us1.alpacon.io/websh/join?channel=550e8400-e29b-41d4-a716-446655440000&region=us1" -p my-session-pass

  # Session management
  alpacon websh ls                                                # List active sessions
  alpacon websh describe 550e8400-e29b-41d4-a716-446655440000     # Show session details
  alpacon websh watch 550e8400-e29b-41d4-a716-446655440000        # Watch a session (read-only, staff/superuser only)
  alpacon websh invite 550e8400-e29b-41d4-a716-446655440000 --email user@example.com
  alpacon websh close 550e8400-e29b-41d4-a716-446655440000        # Close a session
  alpacon websh force-close 550e8400-e29b-41d4-a716-446655440000  # Force close (Superuser only)

Flags:
  -u, --username [USER_NAME]         Specify the username for command execution.
  -g, --groupname [GROUP_NAME]       Specify the group name for command execution.
  --env="KEY"                        Pass an environment variable, reading its value
                                     from the current shell. This keeps the value off
                                     your local alpacon command line—use it for
                                     secrets such as passwords or tokens.
  --env="KEY=VALUE"                  Set 'KEY' to a literal value. Discouraged: the
                                     value stays on your local alpacon command line,
                                     so it lands in shell history, ps output, and CI
                                     job logs. Never pass credentials this way.
  -s, --share                        Share the terminal via a temporary link.
  --read-only=[true|false]           Set shared session to read-only (default: false).
  --work-session [UUID]              Attach this session to a work-session.
                                     Overrides the workspace's active session
                                     set via 'alpacon work-session use'.

Note: All flags must be placed before the server name.
      Everything after the server name is treated as the remote command.`,
		// Positional args after the server name (e.g. "ls -la") must reach the remote command, so flags
		// are parsed by hand in runWebsh.
		DisableFlagParsing: true,
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			return runWebsh(ios, cmd, args, newClient)
		}),
	}
	cmd.AddCommand(
		newJoinCommand(newClient),
		newListCommand(newClient, ios),
		newDescribeCommand(newClient, ios),
		newCloseCommand(newClient, ios),
		newForceCloseCommand(newClient, ios),
		newInviteCommand(newClient, ios),
		newWatchCommand(newClient),
		newRecordsCommand(newClient, ios),
	)
	return cmd
}

// agentTerminalRefusal gives watch and invite their own advice because neither accepts --work-session.
func agentTerminalRefusal(err error) error {
	if utils.StructuredErrorCode(err) != utils.WorkSessionAgentSessionRequired {
		return nil
	}
	if utils.KeepsOwnWording(err) || utils.HasExecutableRefusalStep(err) {
		return nil
	}
	err = utils.Reword(err, "An AI agent can't use a terminal opened by a person. That person can share it from the console or their own CLI.")
	return utils.NewEnvelopeExitError("", err, "%s", err)
}

func runWebsh(ios *utils.IOStreams, cmd *cobra.Command, args []string, newClient clientFactory) error {
	parsed, parseErr := ParseWebshArgs(ios, args)
	if err := ios.ResolveOutput(parsed.OutputFormat, parsed.OutputGiven); err != nil && !errors.Is(parseErr, errOutputMissingValue) {
		return utils.NewUsageExitError("%s", err)
	}
	if errors.Is(parseErr, errHelpRequested) {
		return cmd.Help()
	}
	if parseErr != nil {
		return ios.NewParseExitError(cmd, "", parseErr.Error())
	}

	username := parsed.Username
	groupname := parsed.Groupname
	serverName := parsed.ServerName
	commandArgs := parsed.CommandArgs
	share := parsed.Share
	readOnly := parsed.ReadOnly
	env := parsed.Env

	if serverName == "" {
		return utils.NewUsageExitError("Server name is required.")
	}

	if share && len(commandArgs) > 0 {
		return utils.NewUsageExitError("The --share flag cannot be used with remote commands. Use --share for interactive sessions only.")
	}

	serverName, username = utils.ParseServerTarget(serverName, username)

	// Command mode is an alias for exec: delegate to the shared runner so the
	// pending-approval exit code, sudo-denial hints, and JSON buffering match
	// exec. Wait is left false—websh has no --wait, so the blocking wait never runs.
	if len(commandArgs) > 0 {
		return execCmd.RemoteExec(ios, newClient, ios.Out, ios.ErrOut, buildRemoteExecArgs(parsed, username, serverName))
	}

	// Interactive websh has no channel for env: CreateWebshSession takes none.
	// Warn rather than silently drop, since the help frames --env as the secrets channel.
	if len(env) > 0 {
		ios.Warning("--env has no effect on an interactive websh session; it applies only when running a command")
	}

	authMethod := config.ResolveAuthMethod()

	alpaconClient, err := newClient()
	if err != nil {
		return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
	}

	sel, err := selectWorkSession(ios, alpaconClient, parsed.WorkSessionID, worksession.Need{Operation: worksession.Websh, Server: serverName, Account: username})
	if err != nil {
		return utils.NewExitError("%s", err)
	}

	session, err := createWebshSession(alpaconClient, serverName, username, groupname, share, readOnly, sel.ID())

	if err != nil {
		err = utils.HandleCommonErrors(err, serverName, sel.Offer(mfa.ErrorCallbacks(alpaconClient, func() error {
			session, err = createWebshSession(alpaconClient, serverName, username, groupname, share, readOnly, sel.ID())
			return err
		})))

		if err != nil {
			if exitErr, ok := errors.AsType[*utils.ExitError](err); ok {
				return exitErr
			}
			if gateErr := sel.WorkSessionExitError(err, utils.OperationWebsh, serverName, authMethod); gateErr != nil {
				return gateErr
			}
			return utils.NewExitError("Failed to create websh session for '%s' server: %s.", serverName, utils.InteractiveOnly(err, "open an interactive Websh terminal"))
		}
	}
	// Start the sudo MFA listener in the background so it does not delay the terminal; a sudo
	// typed before it is ready lets the approval request expire, and the user can retry.
	defer runInBackground(func() func() {
		if sl := setupSudoListener(ios, alpaconClient, serverName, session.ID); sl != nil {
			return sl.Stop
		}
		return nil
	}, sudoListenerExitGrace)()

	if err = websh.OpenNewTerminal(alpaconClient, session); err != nil {
		// A session the client could not get back to says so on its own terms:
		// wrapping it in "ended with error" would read as the shell having
		// failed, when what failed is the connection to it.
		switch {
		case errors.Is(err, websh.ErrReconnectFailed):
			return utils.NewExitErrorWithCode(utils.ExitCodeGeneralError, "Could not reconnect to the session.")
		case errors.Is(err, websh.ErrSessionGone):
			return utils.NewExitErrorWithCode(utils.ExitCodeGeneralError, "The session is no longer open.")
		case utils.IsAgentBlocked(err):
			return utils.NewExitError("Websh session ended: %s.", err)
		default:
			return utils.NewExitErrorWithCode(utils.ExitCodeGeneralError, "Websh session ended with error: %s.", err)
		}
	}
	return nil
}

// isFlag reports whether arg is one of names, alone or as name=value.
func isFlag(arg string, names ...string) bool {
	for _, name := range names {
		if arg == name || strings.HasPrefix(arg, name+"=") {
			return true
		}
	}
	return false
}

func extractValue(args []string, i int) (string, int) {
	if strings.Contains(args[i], "=") { // --username=admins
		parts := strings.SplitN(args[i], "=", 2)
		return parts[1], i
	}
	if i+1 < len(args) { // --username admin
		return args[i+1], i + 1
	}
	return "", i
}

// sudoListenerExitGrace is how long exit waits for a sudo listener still being set up.
const sudoListenerExitGrace = 3 * time.Second

// runInBackground runs start on its own goroutine and returns the stop for the caller to defer.
// The stop waits up to grace for start and runs the stop it returned; one that arrives later
// runs when it does, so nothing start set up outlives the command.
func runInBackground(start func() (stop func()), grace time.Duration) func() {
	started := make(chan func(), 1)
	go func() { started <- start() }()
	return func() {
		select {
		case stop := <-started:
			if stop != nil {
				stop()
			}
		case <-time.After(grace): // don't block exit if setup is stuck
			go func() {
				if stop := <-started; stop != nil {
					stop()
				}
			}()
		}
	}
}

// setupSudoListener starts the sudo MFA listener for the given websh session.
// Returns nil when it cannot connect.
func setupSudoListener(ios *utils.IOStreams, ac *client.AlpaconClient, serverName, sessionID string) *event.SudoListener {
	if ios.AgentMode() {
		return nil
	}
	listener := event.NewSudoListener(ac, serverName, sessionID)
	listener.Start()

	if !listener.WaitConnected(5 * time.Second) {
		listener.Stop()
		if warning := sudoListenerWarning(ac.AgentBlockOr(listener.Err())); warning != "" {
			// Not utils.CliWarning: this runs in a goroutine racing
			// OpenNewTerminal, so the terminal may already be in raw mode,
			// where a bare newline leaves the cursor where it stood.
			_, _ = fmt.Fprintf(ios.ErrOut, "\r\n%s: %s\r\n%s", ios.Yellow("Warning"), warning, ios.RawTerminalHintLines(listener.Err()))
		}
		return nil
	}

	return listener
}

// sudoListenerWarning explains why the sudo MFA listener never connected, or returns ""
// when the failure is not worth telling the user about: a 404 is an older server without
// the events API, and the websh session runs fine without it. A blocked AI agent's session
// ends with the refusal, so nothing is said here either. The server's own text is
// sanitized because this command is about to put the terminal into raw mode.
func sudoListenerWarning(cause error) string {
	if utils.HTTPStatusCode(cause) == http.StatusNotFound || utils.IsAgentBlocked(cause) {
		return ""
	}
	reason := "timed out connecting to the event channel"
	if cause != nil {
		reason = utils.SanitizeTerminalText(cause.Error())
	}
	return fmt.Sprintf("Sudo MFA listener unavailable: %s", reason)
}
