package server

import (
	"errors"
	"fmt"

	"github.com/alpacax/alpacon-cli/api/mfa"
	"github.com/alpacax/alpacon-cli/api/server"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

// AddConfirmFlag registers the shared -y flag of an action that asks before it runs.
func AddConfirmFlag(cmd *cobra.Command) {
	cmd.Flags().BoolP("yes", "y", false, "Skip confirmation prompt")
}

// AddDisruptiveActionFlags registers the shared -y/--force flags.
func AddDisruptiveActionFlags(cmd *cobra.Command) {
	AddConfirmFlag(cmd)
	cmd.Flags().Bool("force", false, "Override the busy guard even with open Websh or WebFTP sessions or commands in progress")
}

// RunDisruptiveServerAction runs the action with confirmation, MFA retry, and busy-guard handling.
func RunDisruptiveServerAction(ios *utils.IOStreams, newClient clientFactory, serverName, action, confirmMsg, successMsg, failMsg string, yes, force bool) error {
	if !yes {
		if proceed, err := utils.Confirm(confirmMsg, serverName); err != nil || !proceed {
			return err
		}
	}

	alpaconClient, err := newClient()
	if err != nil {
		return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
	}

	if err := requestServerActionWithMFA(alpaconClient, serverName, action, force); err != nil {
		if exitErr, ok := errors.AsType[*utils.ExitError](err); ok {
			return exitErr
		}

		if code, _ := utils.ParseErrorResponse(err); code == utils.ServerBusyWithUserWork && !utils.IsOutcomeUnknown(err) {
			return utils.NewExitErrorWithCode(utils.ExitCodeServerBusy, "%s", busyGuardMessage(serverName, force))
		}
		return utils.NewExitError("%s: %s.", failMsg, err)
	}

	ios.Success("%s", successMsg)
	return nil
}

// RunServerAction runs a non-disruptive action with confirmation and MFA retry.
// The server applies no busy guard to it, so there is no --force to pass.
func RunServerAction(ios *utils.IOStreams, newClient clientFactory, serverName, action, confirmMsg, successMsg, failMsg string, yes bool) error {
	if !yes {
		if proceed, err := utils.Confirm(confirmMsg, serverName); err != nil || !proceed {
			return err
		}
	}

	alpaconClient, err := newClient()
	if err != nil {
		return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
	}

	if err := requestServerActionWithMFA(alpaconClient, serverName, action, false); err != nil {
		if exitErr, ok := errors.AsType[*utils.ExitError](err); ok {
			return exitErr
		}

		return utils.NewExitError("%s: %s.", failMsg, err)
	}

	ios.Success("%s", successMsg)
	return nil
}

// requestServerActionWithMFA submits the action and, when the workspace asks
// for MFA, walks the user through it and retries until the step-up clears; an
// agent gets the link instead.
func requestServerActionWithMFA(alpaconClient *client.AlpaconClient, serverName, action string, force bool) error {
	err := server.RequestServerAction(alpaconClient, serverName, action, force)
	if err != nil {
		err = utils.HandleCommonErrors(err, serverName, utils.ErrorHandlerCallbacks{
			OnMFARequired: func(srv string) error {
				return mfa.HandleMFAError(alpaconClient, srv)
			},
			MFALink: mfa.ServerLinkForAgent(alpaconClient),
			RetryOperation: func() error {
				return server.RequestServerAction(alpaconClient, serverName, action, force)
			},
		})
	}
	return err
}

func busyGuardMessage(serverName string, force bool) string {
	if force {
		return fmt.Sprintf("Server '%s' is still busy with user activity "+
			"(open Websh/WebFTP session or in-flight command) despite --force. "+
			"Retry when idle", serverName)
	}
	return fmt.Sprintf("Server '%s' is busy with user activity "+
		"(open Websh/WebFTP session or in-flight command). "+
		"Retry when idle, or pass --force to override", serverName)
}
