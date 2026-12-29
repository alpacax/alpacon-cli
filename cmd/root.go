package cmd

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/cmd/acl"
	"github.com/alpacax/alpacon-cli/cmd/agent"
	apicmd "github.com/alpacax/alpacon-cli/cmd/api"
	"github.com/alpacax/alpacon-cli/cmd/approval"
	"github.com/alpacax/alpacon-cli/cmd/audit"
	"github.com/alpacax/alpacon-cli/cmd/authority"
	"github.com/alpacax/alpacon-cli/cmd/cert"
	"github.com/alpacax/alpacon-cli/cmd/csr"
	"github.com/alpacax/alpacon-cli/cmd/edit"
	"github.com/alpacax/alpacon-cli/cmd/event"
	"github.com/alpacax/alpacon-cli/cmd/exec"
	"github.com/alpacax/alpacon-cli/cmd/ftp"
	"github.com/alpacax/alpacon-cli/cmd/iam"
	"github.com/alpacax/alpacon-cli/cmd/kube"
	"github.com/alpacax/alpacon-cli/cmd/log"
	"github.com/alpacax/alpacon-cli/cmd/metric"
	"github.com/alpacax/alpacon-cli/cmd/note"
	"github.com/alpacax/alpacon-cli/cmd/revoke"
	"github.com/alpacax/alpacon-cli/cmd/server"
	"github.com/alpacax/alpacon-cli/cmd/token"
	"github.com/alpacax/alpacon-cli/cmd/tunnel"
	"github.com/alpacax/alpacon-cli/cmd/username"
	"github.com/alpacax/alpacon-cli/cmd/webftp"
	"github.com/alpacax/alpacon-cli/cmd/webhook"
	"github.com/alpacax/alpacon-cli/cmd/websh"
	"github.com/alpacax/alpacon-cli/cmd/worksession"
	"github.com/alpacax/alpacon-cli/cmd/workspace"
	"github.com/alpacax/alpacon-cli/config"
	"github.com/alpacax/alpacon-cli/pkg/aiagent"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

// clientFactory builds the API client a command talks to.
type clientFactory = func() (*client.AlpaconClient, error)

// newRootCmd builds the whole command tree, handing each command the client factory and the streams it takes.
func newRootCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	var showVersion bool
	var output string
	versionCmd := newVersionCmd(ios)
	root := &cobra.Command{
		Use:           "alpacon",
		Aliases:       []string{"ac"},
		SilenceErrors: true, // Execute reports every error once, in the --output format
		SilenceUsage:  true,
		Short:         "Use Alpacon, the AI-native PAM, from the terminal",
		Long: `Alpacon CLI is the command-line client for Alpacon, the AI-native PAM.
Humans, AI agents, and CI/CD run commands—each assessed, recorded, and subject
to access controls.

Quick start (for humans and AI agents):

  1. alpacon server ls                      # find the server to target
  2. alpacon work-session create \          # open + activate a scoped session
       --purpose "<what you're doing>" \    #   (prints a SESSION_ID)
       --scope command,websh \              #   (scopes: command, editor, sudo, tunnel, webftp, websh)
                                            #   (to run a script in step 3: --scope command,webftp)
       --server <SERVER> \
       --expires-in 1h \                    #   (required non-interactively; or --expires-at <RFC3339>)
       --use --wait
  3. alpacon exec <SERVER> -- <COMMAND>     # run one command line inside the session
     alpacon exec --upload --file /path/on/server.sh --file-from ./script.sh <SERVER>
                                            # run a script (needs --scope command,webftp in step 2)
  4. alpacon work-session complete <SESSION_ID>  # finish the session when done

AI agents can start with --scope command. Add webftp for scripts.
Use --scope command,sudo only if a step is likely to need sudo.
If you know which commands, name each in full with --sudo, without the leading sudo.
If you need sudo later, update the same session by ID.
Commas separate patterns. Omit --sudo for commands containing commas.
  ALPACON_OUTPUT=json alpacon server ls
  ALPACON_OUTPUT=json alpacon work-session create --requester-type agent \
    --purpose "<what you're doing>" --scope command --server <SERVER> --expires-in 1h
  # Or, if restarting rsyslog needs sudo, use this instead:
  ALPACON_OUTPUT=json alpacon work-session create --requester-type agent \
    --purpose "Restart rsyslog" --scope command,sudo --sudo "systemctl restart rsyslog" \
    --server <SERVER> --expires-in 1h
On exit 0, read work_session_id from the JSON result and pass it to exec:
  ALPACON_OUTPUT=json alpacon exec --work-session <SESSION_ID> <SERVER> -- <COMMAND>
Run a script with exec --upload --file as in step 3.
On exit 4, follow next_actions and wait for approval before running exec.

Detected agents default to JSON without color, progress, or prompts.
Use --output table or ALPACON_OUTPUT=table to restore the human interface.
See 'alpacon help output' for the full precedence and output contract.

For a Kubernetes cluster, 'alpacon kube login <CLUSTER>' finds or creates a
session that targets the cluster (scopes kube_read, kube_write, kube_exec)
and writes the kubeconfig context kubectl uses.

Every command, flag and exit code as one JSON document: 'alpacon commands'.
See 'alpacon work-session --help' for session lifecycle and error codes.`,
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			if cmd.DisableFlagParsing {
				return nil
			}
			return ios.ResolveOutput(output, cmd.Flags().Changed("output"))
		},
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			if showVersion {
				return runVersion(ios)
			}
			if ios.AgentMode() {
				return cmd.Help()
			}
			utils.ShowLogo(buildWelcomeLines())
			return nil
		}),
	}
	// A local, not utils.OutputFormat: binding the global would write its default each time a tree is built.
	root.PersistentFlags().StringVar(&output, "output", "", "Output format (table or json). Defaults to ALPACON_OUTPUT, then json for detected agents, otherwise table.")
	root.Flags().BoolVarP(&showVersion, "version", "v", false, versionCmd.Short)
	root.SetErr(ios.ErrOut) // Cobra defaults to os.Stderr itself, past the tracker
	defaultHelp := root.HelpFunc()
	root.SetHelpFunc(func(cmd *cobra.Command, args []string) {
		if flag := root.PersistentFlags().Lookup("output"); flag.Changed && !cmd.DisableFlagParsing {
			_ = ios.ResolveOutput(output, true)
		}
		if ios.IsJSON() {
			cmd.SetOut(cmd.ErrOrStderr())
		}
		defaultHelp(cmd, args)
	})
	root.AddCommand(
		newOutputHelpCmd(),
		newCommandsCmd(ios),
		versionCmd,
		newUpdateCmd(ios),
		newLoginCmd(newClient, ios),
		newLogoutCmd(newClient, ios),
		iam.NewUserCmd(newClient, ios),
		iam.NewGroupCmd(newClient, ios),
		server.NewServerCmd(newClient, ios),
		agent.NewAgentCmd(newClient, ios),
		apicmd.NewAPICmd(newClient),
		websh.NewWebshCmd(newClient, ios),
		exec.NewExecCmd(newClient, ios),
		ftp.NewCpCmd(newClient, ios),
		edit.NewEditCmd(newClient, ios),
		log.NewLogCmd(newClient, ios),
		metric.NewMetricCmd(newClient, ios),
		event.NewEventCmd(newClient, ios),
		note.NewNoteCmd(newClient, ios),
		authority.NewAuthorityCmd(newClient, ios),
		csr.NewCsrCmd(newClient, ios),
		cert.NewCertCmd(newClient, ios),
		token.NewTokenCmd(newClient, ios),
		tunnel.NewTunnelCmd(newClient, ios),
		username.NewUsernameCmd(newClient, ios),
		workspace.NewWorkspaceCmd(newClient, ios),
		revoke.NewRevokeCmd(newClient, ios),
		audit.NewAuditCmd(newClient, ios),
		webhook.NewWebhookCmd(newClient, ios),
		webftp.NewWebFTPCmd(newClient, ios),
		worksession.NewWorkSessionCmd(newClient, ios),
		approval.NewApprovalCmd(newClient, ios),
		kube.NewKubeCmd(newClient, ios),
		acl.NewACLCmd(ios),
		newWhoamiCmd(newClient, ios),
	)
	return root
}

func Execute() {
	utils.LocalSignalConsoleOrigin = localSignalConsoleOrigin
	ios := utils.Stdio
	root := newRootCmd(client.NewAlpaconAPIClient, ios)
	args := os.Args[1:]
	cmd, err := executeInvocation(root, ios, args, os.Getenv, aiagent.FromEnvironment().Detected(), kubernetesSurfaceEnabled, func(cmd *cobra.Command) {
		utils.CommandName = commandName(root, cmd)
	})
	if err == nil {
		utils.WaitForTokenRefreshes()
		return
	}
	exitErr := ios.CommandExitError(cmd, args, err)
	utils.PrintExitError(exitErr)
	utils.Exit(exitErr.Code)
}

func executeInvocation(root *cobra.Command, ios *utils.IOStreams, args []string, getenv func(string) string, detected bool, surfaceEnabled func() bool, onCommand func(*cobra.Command)) (*cobra.Command, error) {
	root.InitDefaultCompletionCmd()
	root.InitDefaultHelpCmd()
	keepWithOwnParser(root, args)
	original, remaining, _ := root.Find(args)

	ios.SetOutputDefaults(getenv("ALPACON_OUTPUT"), detected)
	format, given, missing := invocationOutput(original, remaining)
	formatErr := ios.ResolveOutput(format, given)

	kube.ApplySurfaceGate(root, ios, surfaceEnabled())
	rejectUnknownSubcommands(root)
	restore := utils.MarkHookErrors(root)
	defer restore()
	cmd, _, findErr := root.Find(args)
	if onCommand != nil && findErr == nil {
		onCommand(cmd)
	}
	root.SetArgs(append([]string{}, args...))
	if formatErr == nil || missing || cmd.DisableFlagParsing {
		originalOut := ios.Out
		out := utils.TrackOutput(originalOut)
		ios.Out = out
		root.SetOut(out)
		defer func() { ios.Out = originalOut; root.SetOut(originalOut) }()
		executed, err := root.ExecuteC()
		return executed, out.Finish(err)
	}

	failure := utils.NewUsageExitError("%s", formatErr)
	if !given {
		return cmd, failure
	}
	// Block help before PersistentPreRunE can validate --output. If parsing fails,
	// prefer an invalid output value only when Cobra reached that flag.
	defaultHelp := root.HelpFunc()
	root.SetHelpFunc(func(*cobra.Command, []string) {})
	defer root.SetHelpFunc(defaultHelp)
	failed, parseErr := root.ExecuteC()
	if parseErr != nil {
		if flag := failed.Flag("output"); flag != nil && flag.Changed {
			if outputErr := ios.ResolveOutput(flag.Value.String(), true); outputErr != nil {
				return failed, utils.NewUsageExitError("%s", outputErr)
			}
		}
		return failed, parseErr
	}
	return cmd, failure
}

func invocationOutput(cmd *cobra.Command, args []string) (format string, given, missing bool) {
	// Cobra adds these commands in ExecuteC. The shell's query words are
	// completion data and can contain an incomplete output flag.
	if !cmd.HasParent() {
		for i := 0; i < len(args); i++ {
			arg := args[i]
			if arg == "--" {
				break
			}
			if arg == cobra.ShellCompRequestCmd || arg == cobra.ShellCompNoDescRequestCmd {
				return utils.OutputFormatIn(cmd, args[:i])
			}
			if !strings.HasPrefix(arg, "-") {
				break
			}
			if arg == "--output" {
				i++
			}
		}
	}
	if cmd.DisableFlagParsing {
		switch cmd.Name() {
		case "exec":
			parsed := exec.ParseRemoteExecArgs(nil, args)
			return parsed.OutputFormat, parsed.OutputGiven, parsed.OutputMissing
		case "websh":
			return websh.OutputIn(args)
		}
	}
	return utils.OutputFormatIn(cmd, args)
}

func commandName(root, cmd *cobra.Command) string {
	if cmd == root {
		return ""
	}
	return strings.TrimPrefix(cmd.CommandPath(), root.Name()+" ")
}

// keepWithOwnParser detaches the subcommands of a command that parses its own flags when a flag Cobra
// does not know comes before the subcommand's name: Cobra took the server for that flag's value.
func keepWithOwnParser(root *cobra.Command, args []string) {
	cmd, _, err := root.Find(args)
	if err != nil || !cmd.HasParent() || cmd.Parent() == root {
		return
	}
	parent := cmd.Parent()
	if parent.Parent() != root || !parent.DisableFlagParsing {
		return
	}
	at := slices.IndexFunc(args, func(arg string) bool { return arg == parent.Name() || parent.HasAlias(arg) })
	for _, arg := range args[at+1:] {
		if arg == cmd.Name() || cmd.HasAlias(arg) {
			return
		}
		if strings.HasPrefix(arg, "-") && !knownFlag(parent, arg) {
			parent.RemoveCommand(parent.Commands()...)
			return
		}
	}
}

func knownFlag(c *cobra.Command, arg string) bool {
	if name, ok := strings.CutPrefix(arg, "--"); ok {
		name, _, _ = strings.Cut(name, "=")
		return c.Flags().Lookup(name) != nil
	}
	return len(arg) == 2 && c.Flags().ShorthandLookup(arg[1:]) != nil
}

// rejectUnknownSubcommands does below the root what Cobra does only at the root, for each group that leaves Args and flag parsing to Cobra.
func rejectUnknownSubcommands(c *cobra.Command) {
	if c.HasParent() && c.HasSubCommands() && c.Args == nil && !c.DisableFlagParsing {
		c.Args = utils.RejectUnknownSubcommand()
	}
	for _, sub := range c.Commands() {
		rejectUnknownSubcommands(sub)
	}
}

// kubernetesSurfaceEnabled reads the answer the last login or switch recorded;
// no readable config or no credential means nothing can reach the clusters.
func kubernetesSurfaceEnabled() bool {
	cfg, err := config.LoadConfig()
	if err != nil {
		return false
	}
	return (cfg.AccessToken != "" || cfg.Token != "") && cfg.KubernetesSurface
}

// localSignalConsoleOrigin names the console a local signal links to, from the saved login.
func localSignalConsoleOrigin() (string, string) {
	cfg, err := config.LoadConfig()
	if err != nil {
		return "", ""
	}
	return cfg.WorkspaceURL, cfg.BaseDomain
}

// buildWelcomeLines composes the lines shown beside the Pacabot art when alpacon
// runs with no subcommand: version, workspace URL (or login prompt or config
// error), and a help hint.
func buildWelcomeLines() []string {
	header := fmt.Sprintf("alpacon %s", utils.GetCLIVersion())
	helpHint := "'alpacon --help' for commands"

	cfg, err := config.LoadConfig()
	if err != nil {
		// A missing config means not logged in; any other error surfaces so the user can
		// act on it rather than see a misleading login prompt.
		if errors.Is(err, os.ErrNotExist) {
			return []string{header, "Not logged in — run 'alpacon login'", helpHint}
		}
		return []string{header, "Config read error — run 'alpacon login' to reset", helpHint}
	}
	if cfg.AccessToken == "" && cfg.Token == "" {
		return []string{header, "Not logged in — run 'alpacon login'", helpHint}
	}

	host := hostFromURL(cfg.WorkspaceURL)
	if host == "" {
		host = cfg.WorkspaceName
	}
	return []string{header, host, helpHint}
}

func hostFromURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return rawURL
	}
	return u.Host
}
