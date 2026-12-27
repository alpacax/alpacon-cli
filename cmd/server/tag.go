package server

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/spf13/cobra"

	"github.com/alpacax/alpacon-cli/api/mfa"
	"github.com/alpacax/alpacon-cli/api/server"
	"github.com/alpacax/alpacon-cli/utils"
)

func newTagCmd(newClient clientFactory, ios *utils.IOStreams, token bool) *cobra.Command {
	arg, resource, example := "SERVER", "server", "alpacon server tag %s my-server"
	lookup := server.ServerTagTarget
	if token {
		arg, resource, example = "TOKEN", "registration token", "alpacon server token tag %s my-token"
		lookup = server.TokenTagTarget
	}
	group := &cobra.Command{
		Use:   "tag",
		Short: "Manage " + resource + " tags",
		Long:  "Edit one tag by " + resource + " name. A concurrent change to the same key stops the edit.\nChange registered policy tags in the web console with policy authority.",
		RunE:  func(cmd *cobra.Command, args []string) error { return utils.RequireSubcommand(cmd) },
	}
	run := utils.WithExitError(func(cmd *cobra.Command, args []string) error {
		name := strings.TrimSpace(args[0])
		if name == "" {
			return utils.NewUsageExitError("%s is required", arg)
		}
		key, value, assigned := strings.Cut(args[1], "=")
		var set *string
		if cmd.Name() == "set" {
			if !assigned || strings.TrimSpace(key) == "" {
				return utils.NewUsageExitError("Use KEY=VALUE to set a tag.")
			}
			set = &value
		} else if assigned || strings.TrimSpace(key) == "" {
			return utils.NewUsageExitError("Use KEY alone to remove a tag.")
		}
		ac, err := newClient()
		if err != nil {
			return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
		}
		target, err := lookup(ac, name)
		if err != nil {
			return utils.NewExitError("Failed to read %s tags: %s", resource, err)
		}
		var body []byte
		submit := func() error {
			var err error
			body, err = target.Edit(ac, key, set)
			return err
		}
		callbacks := mfa.WorkspaceErrorCallbacks(ac, submit)
		if !token {
			callbacks = utils.ErrorHandlerCallbacks{
				OnMFARequired:  func(srv string) error { return mfa.HandleMFAError(ac, srv) },
				MFALink:        mfa.ServerLinkForAgent(ac),
				RetryOperation: submit,
			}
		}
		if err := utils.HandleCommonErrors(submit(), name, callbacks); err != nil {
			return tagEditError(err)
		}
		return ios.PrintChangedJSON(body, "Tags on %s %q were updated", resource, name)
	})
	group.AddCommand(&cobra.Command{
		Use:     "set " + arg + " KEY=VALUE",
		Short:   "Add or change one " + resource + " tag",
		Long:    "Set one tag by " + resource + " name and print all resulting tags. Use KEY= for an empty value.",
		Example: "  " + fmt.Sprintf(example, "set") + " team=ops",
		Args:    cobra.ExactArgs(2),
		RunE:    run,
	}, &cobra.Command{
		Use:     "delete " + arg + " KEY",
		Aliases: []string{"rm"},
		Short:   "Remove one " + resource + " tag",
		Long:    "Remove one tag by " + resource + " name and print all remaining tags.",
		Example: "  " + fmt.Sprintf(example, "delete") + " team",
		Args:    cobra.ExactArgs(2),
		RunE:    run,
	})
	return group
}

func tagEditError(err error) error {
	if exit, ok := errors.AsType[*utils.ExitError](err); ok {
		return exit
	}
	if utils.RefusalHint(err) == "" && !utils.HasIssuedRefusalStep(err) {
		switch utils.StructuredErrorCode(err) {
		case "server_tags_stale":
			err = utils.Reword(err, "The tag changed during the edit. Check the current tags before retrying. "+err.Error())
		case "server_tags_policy_key_console_only", "server_tags_policy_key_authority_required":
			err = utils.Reword(err, "Changing a registered tag requires policy authority in the web console. "+err.Error())
		case "server_tags_policy_value_loosens":
			err = utils.Reword(err, "This tag change could weaken an approval policy. "+err.Error())
		default:
			if status := utils.HTTPStatusCode(err); status == http.StatusNotFound || status == http.StatusMethodNotAllowed {
				err = utils.Reword(err, "Tag edit unavailable. Check access to the target. An older server may not support tag edits. "+err.Error())
			}
		}
	}
	return utils.NewEnvelopeExitErrorWithCode(utils.ExitCodeGeneralError, "", err, "Failed to edit tag: %s", err)
}
