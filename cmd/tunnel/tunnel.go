package tunnel

import (
	"errors"
	"fmt"

	"github.com/alpacax/alpacon-cli/api/mfa"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/cmd/worksession"
	"github.com/alpacax/alpacon-cli/config"
	tunnelruntime "github.com/alpacax/alpacon-cli/pkg/tunnel/runtime"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

type tunnelFlagValues struct {
	localPort     string
	remotePort    string
	username      string
	groupname     string
	verbose       bool
	workSessionID string
	sel           *worksession.Selection
	authMethod    string // read once in runTunnel, not a flag
}

type tunnelCommandRuntime interface {
	LocalAddress() string
	RemoteAddress() string
	CheckReady() error
	Done() <-chan struct{}
	Cause() error
	Close(cause error)
}

var startTunnel = func(opts tunnelruntime.StartOptions) (tunnelCommandRuntime, error) {
	return tunnelruntime.Start(opts)
}

var selectTunnelWorkSession = worksession.Select

func NewTunnelCmd(newAPIClient func() (*client.AlpaconClient, error), ios *utils.IOStreams) *cobra.Command {
	var flags tunnelFlagValues
	cmd := &cobra.Command{
		Use:   "tunnel [flags] SERVER [-- COMMAND...]", // [flags] stays before --: words after it go to the local command
		Short: "Create a TCP tunnel (optionally run a command)",
		Long: `
	Create a TCP tunnel that forwards local TCP traffic to a remote server port.
	Use -l/--local and -r/--remote to configure local and remote ports.
	If '-- COMMAND [ARGS...]' is provided, Alpacon runs the local command
	in the same session. When the local command exits, Alpacon closes the tunnel.

	Use '--' before the local command so Alpacon parses tunnel flags and forwards
	the rest to the local program exactly as provided.

	Use --work-session to attach this tunnel to a specific work-session. This
	overrides the workspace's active work-session set via 'alpacon work-session use'.

	Requires an active WorkSession when using Browser login (Auth0). Token auth (API
	token or Service token) cannot open a tunnel—that needs 'alpacon login' without -t
	(on a machine without a browser, open the printed URL on another device).

	Exit code 3 indicates a WorkSession gate denial; run with --output json to
	parse a machine-readable diagnostic on stderr. With '-- COMMAND', once the
	tunnel is open the exit code is the local command's own, which can also be 3.
	`,
		Example: `
	# Forward local 9000 to remote 8082
	alpacon tunnel my-server -l 9000 -r 8082

	# Same using long flags
	alpacon tunnel my-server --local 9000 --remote 8082

	# Forward local 2222 to remote SSH port 22
	alpacon tunnel my-server -l 2222 -r 22

	# Specify username and groupname for the tunnel
	alpacon tunnel my-server -l 9000 -r 8082 -u admin -g developers

	# Attach the tunnel to a work-session
	alpacon tunnel my-server -l 9000 -r 8082 --work-session 550e8400-e29b-41d4-a716-446655440000

	# Run psql with attached tunnel session
	alpacon tunnel prod-db -l 5432 -r 5432 -- psql -h 127.0.0.1 -p 5432 -U app appdb

	# Run kubectl with attached tunnel session
	alpacon tunnel prod-k8s -l 6443 -r 6443 -- kubectl --server=https://127.0.0.1:6443 get pods
	`,
		Args: validateTunnelArgs,
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			return runTunnel(ios, cmd, args, flags, newAPIClient)
		}),
	}
	bindTunnelFlags(cmd, &flags)
	return cmd
}

func bindTunnelFlags(cmd *cobra.Command, flags *tunnelFlagValues) {
	cmd.Flags().StringVarP(&flags.localPort, "local", "l", "", "Local port to listen on (required)")
	cmd.Flags().StringVarP(&flags.remotePort, "remote", "r", "", "Remote port to connect to (required)")
	cmd.Flags().StringVarP(&flags.username, "username", "u", "", "Username for the tunnel")
	cmd.Flags().StringVarP(&flags.groupname, "groupname", "g", "", "Groupname for the tunnel")
	cmd.Flags().BoolVarP(&flags.verbose, "verbose", "v", false, "Show connection logs")
	cmd.Flags().StringVar(&flags.workSessionID, "work-session", "", "Attach this tunnel to a work-session (overrides 'work-session use')")

	if err := cmd.MarkFlagRequired("local"); err != nil {
		panic(err)
	}
	if err := cmd.MarkFlagRequired("remote"); err != nil {
		panic(err)
	}
}

func (f tunnelFlagValues) toStartOptions(ac *client.AlpaconClient, serverName string) tunnelruntime.StartOptions {
	return tunnelruntime.StartOptions{
		ServerName:    serverName,
		LocalPort:     f.localPort,
		RemotePort:    f.remotePort,
		Username:      f.username,
		Groupname:     f.groupname,
		Verbose:       f.verbose,
		WorkSessionID: f.sel.ID(),
		Client:        ac,
	}
}

func validateTunnelArgs(cmd *cobra.Command, args []string) error {
	dashIndex := cmd.ArgsLenAtDash()
	if dashIndex >= 0 {
		_, _, err := extractRunInvocation(args, dashIndex)
		return err
	}

	switch len(args) {
	case 1:
		return nil
	case 0:
		return errors.New("server name is required")
	default:
		if args[0] == "run" {
			return errors.New(removedRunSubcommandHint)
		}
		return errors.New(missingRunSeparatorUsage + " " + shellOneLinerHint)
	}
}

func runTunnel(ios *utils.IOStreams, cmd *cobra.Command, args []string, flags tunnelFlagValues, newAPIClient func() (*client.AlpaconClient, error)) error {
	if err := tunnelruntime.ValidatePorts(flags.remotePort, flags.localPort); err != nil {
		return utils.NewUsageExitError("%s", err)
	}
	flags.authMethod = config.ResolveAuthMethod()
	ac, err := newAPIClient()
	if err != nil {
		return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
	}
	if flags.sel, err = selectTunnelWorkSession(ios, ac, flags.workSessionID, worksession.Need{Operation: worksession.Tunnel, Server: args[0], Account: flags.username}); err != nil {
		return utils.NewExitError("%s", err)
	}

	return tunnelExitError(executeTunnelCommand(ios, ac, flags, cmd, args))
}

// tunnelExitError maps a tunnel run's exit code and error to what RunE returns.
func tunnelExitError(exitCode int, err error) error {
	if err != nil {
		if exitErr, ok := errors.AsType[*utils.ExitError](err); ok { // the gate's exit 3 and diagnostic
			return exitErr
		}
		if exitCode > 1 { // the local command's own exit code
			return utils.NewExitErrorWithCode(exitCode, "%s", err)
		}
		return utils.NewExitError("%s", err)
	}
	if exitCode != 0 {
		failure := utils.Failure{
			ExitCode:  exitCode,
			ErrorCode: utils.ErrorCodeLocalCommandFailed,
			Message:   fmt.Sprintf("the local command failed, so tunnel exits with status %d", exitCode), // a signal or forced kill also lands on 1
			Operation: "tunnel",
		}
		return utils.NewFailureExitError(failure, nil /* table: the local command already reported its failure */)
	}
	return nil
}

func executeTunnelCommand(ios *utils.IOStreams, ac *client.AlpaconClient, flags tunnelFlagValues, cmd *cobra.Command, args []string) (int, error) {
	dashIndex := cmd.ArgsLenAtDash()
	if dashIndex >= 0 {
		serverName, localCommand, err := extractRunInvocation(args, dashIndex)
		if err != nil {
			return 1, err
		}
		return executeTunnelRunWithInvocation(ios, ac, flags, serverName, localCommand)
	}

	return 0, executeTunnel(ios, ac, flags, args[0])
}

func handleTunnelStartError(ac *client.AlpaconClient, flags tunnelFlagValues, err error, serverName string, retry func() error) error {
	err = utils.HandleCommonErrors(err, serverName, flags.sel.Offer(mfa.ErrorCallbacks(ac, retry)))
	if exitErr, ok := errors.AsType[*utils.ExitError](err); ok {
		return exitErr // Recovery failed; not a refusal of this request.
	}
	if utils.StructuredErrorCode(err) != "" { // a code quoted in an agent's open-failure text is not a gate refusal
		if gateErr := utils.WorkSessionExitError(err, utils.OperationTunnel, serverName, flags.authMethod, flags.sel.ID()); gateErr != nil {
			return gateErr
		}
	}
	return utils.InteractiveOnly(err, "open a tunnel")
}

func executeTunnel(ios *utils.IOStreams, ac *client.AlpaconClient, flags tunnelFlagValues, serverName string) error {
	runtime, err := startTunnel(flags.toStartOptions(ac, serverName))
	if err != nil {
		err = handleTunnelStartError(ac, flags, err, serverName, func() error {
			runtime, err = startTunnel(flags.toStartOptions(ac, serverName))
			return err
		})
		if err != nil {
			return err
		}
	}
	defer runtime.Close(nil)
	if err := runtime.CheckReady(); err != nil {
		return fmt.Errorf("failed to establish tunnel connection: %w", err)
	}
	sigChan, stop := tunnelSignals()
	defer stop()

	local, remote := runtime.LocalAddress(), runtime.RemoteAddress()
	ios.ListenerReady(local, remote, fmt.Sprintf("Tunnel ready: %s -> %s", local, remote))
	ios.Progress("Waiting for connections... (Ctrl+C to exit)")

	userRequestedShutdown := false
	select {
	case <-sigChan:
		userRequestedShutdown = true
		ios.Progress("Shutting down tunnel...")
		runtime.Close(nil)
		<-runtime.Done()
	case <-runtime.Done():
	}

	if !userRequestedShutdown {
		if err := runtime.Cause(); err != nil {
			return fmt.Errorf("tunnel connection lost: %w", err)
		}
	}

	ios.Progress("Tunnel closed")
	return nil
}
