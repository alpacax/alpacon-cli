package iam

import (
	"errors"
	"fmt"
	"io"

	"github.com/alpacax/alpacon-cli/api"
	"github.com/alpacax/alpacon-cli/api/iam"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/config"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newUserCreateCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	return &cobra.Command{
		Use:   "create",
		Short: "Create a workspace member",
		Long: `Answer interactive prompts to create a member in a workspace that adds members directly.
If Alpacon generates a password, the command prints it once on stdout.
Members with a company password use it to sign in.
Create administrator and superuser accounts in the Alpacon web console.`,
		Example: "  alpacon user create",
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			if err := ios.AgentInputError(""); err != nil {
				return err
			}

			isSaaS, err := config.IsSaaS()
			if err != nil {
				return utils.NewExitError("Not logged in. Run 'alpacon login' first.")
			}
			if isSaaS {
				return utils.NewExitError("This command is only available for self-hosted workspaces. Use 'alpacon user invite' instead.")
			}

			alpaconClient, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			if err := alpaconClient.LoadCurrentUser(); err != nil {
				return utils.NewExitError("Failed to load current user: %s", err)
			}

			if alpaconClient.Privileges == "general" {
				return utils.NewExitError("Insufficient permissions to create users. This action requires staff or superuser privileges. Please contact your administrator to request elevated permissions")
			}

			userRequest, err := promptForUser(alpaconClient)
			if err != nil {
				return err
			}

			created, err := iam.CreateUser(alpaconClient, userRequest)
			if err != nil {
				if utils.KeepsOwnWording(err) {
					return utils.NewExitError("%s", err)
				}
				return utils.NewExitError("%s", utils.Reword(err, fmt.Sprintf("Failed to create the new user: %s", err)))
			}

			return reportUserCreation(ios, userRequest.Username, created)
		}),
	}
}

// promptForUser collects member details and rejects privilege requests from older scripts.
func promptForUser(ac *client.AlpaconClient) (iam.UserCreateRequest, error) {
	var userRequest iam.UserCreateRequest

	fields := []struct {
		value    *string
		prompt   string
		required bool
	}{
		{&userRequest.Username, "Username(required): ", true},
		{&userRequest.FirstName, "First name(required): ", true},
		{&userRequest.LastName, "Last name(required): ", true},
		{&userRequest.Email, "Email(required): ", true},
		{&userRequest.Phone, "Phone number(optional): ", false},
		{&userRequest.Tags, "Tags (optional, comma-separated, e.g., #dev, #ops): ", false},
		{&userRequest.Description, "Description(optional): ", false},
		{&userRequest.Shell, "Shell(optional, enter the absolute path to the user's shell. default: /bin/bash): ", false},
	}
	for _, f := range fields {
		read := utils.ReadInput
		if f.required {
			read = utils.ReadRequiredInput
		}
		input, err := read(f.prompt)
		if err != nil {
			return userRequest, err
		}
		*f.value = input
	}

	userRequest.IsLdapUser = utils.PromptForBool("LDAP status")

	// Only superusers were offered two privilege prompts after the LDAP answer.
	if ac.Privileges == "superuser" && utils.QueuedInputHasYes(2) {
		return userRequest, utils.NewUsageExitError("Create administrator and superuser accounts in the Alpacon web console.")
	}

	return userRequest, nil
}

func reportUserCreation(ios *utils.IOStreams, username string, created iam.UserCreateResponse) error {
	if created.PasswordSource == "setup_failed" {
		failure := utils.NewExitErrorWithCode(utils.ExitCodeGeneralError,
			"User %q was created, but the directory account could not be set up. Make sure the member has a working account in your company directory, then have a superuser enable LDAP management for this user in the Alpacon web console.", username)
		id, err := api.RequireResponseID(created.ID, "user")
		if exitErr, ok := errors.AsType[*utils.ExitError](failure); ok && err == nil {
			return exitErr.KeepCreatedSteps(utils.WithCreatedSteps(failure, utils.CreatedStep{Step: "user", ID: id.String()}))
		}
		return failure
	}

	ios.Success("User created: %s", username)
	switch created.PasswordSource {
	case "company":
		ios.Info("The member signs in with their company password.")
		return nil
	case "unknown":
		ios.Info("The directory could not be checked. The member may have a company password.")
	}
	if err := printGeneratedPassword(ios.Out, ios.Info, created.Password); err != nil {
		return utils.NewExitError("The user was created, but %s. Set a new password for the user before they can log in.", err)
	}
	return nil
}

// printGeneratedPassword keeps stdout to the password line alone so a script can capture it.
func printGeneratedPassword(stdout io.Writer, info func(string, ...any), password string) error {
	if password == "" {
		return errors.New("the server returned no password")
	}
	if _, altered := utils.SanitizeTerminalLine(password); altered {
		return errors.New("the generated password contains characters that cannot be shown safely")
	}
	info("This is the generated password. It is shown only once; pass it to the user securely.")
	_, err := fmt.Fprintln(stdout, password)
	return err
}
