package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	iamAPI "github.com/alpacax/alpacon-cli/api/iam"
	serverAPI "github.com/alpacax/alpacon-cli/api/server"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

func newTokenCreateCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a new server registration token",
		Long: `Generates a new server registration token.
The token key is displayed once at creation time and cannot be retrieved again.`,
		Example: `
    alpacon server token create --name k8s-nodes --groups infra --expires-in-days 365
    alpacon server token create  # interactive mode`,
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			name, _ := cmd.Flags().GetString("name")
			groups, _ := cmd.Flags().GetStringSlice("groups")
			expiresInDays, _ := cmd.Flags().GetInt("expires-in-days")

			if expiresInDays < 0 {
				return utils.NewUsageExitError("--expires-in-days must be 0 (the workspace maximum) or a positive number, got %d.", expiresInDays)
			}

			interactive := name == ""

			if name == "" {
				if err := ios.AgentInputError("--name (and optionally --groups)"); err != nil {
					return err
				}
				var err error
				if name, err = utils.ReadRequiredInput("Token name: "); err != nil {
					return err
				}
			}
			if interactive && len(groups) == 0 {
				input, err := utils.ReadInput("Allowed group names or UUIDs (comma-separated, optional): ")
				if err != nil {
					return err
				}
				groups = utils.SplitAndTrim(input, ",")
			}

			alpaconClient, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			groupIDs, err := resolveGroupIDs(alpaconClient, groups)
			if err != nil {
				return utils.NewExitError("Failed to resolve groups: %s.", err)
			}

			req := serverAPI.RegistrationTokenRequest{
				Name:          name,
				AllowedGroups: groupIDs,
			}
			if expiresInDays > 0 {
				req.ExpiresAt = utils.TimeFormat(expiresInDays)
			}

			resp, err := serverAPI.CreateRegistrationToken(alpaconClient, req)
			if pending, ok := errors.AsType[*utils.PendingWrite](err); ok {
				message := "The group assignments have not been applied yet. This token cannot register servers while waiting for approval."
				if strings.TrimSpace(resp.Key) == "" {
					return ios.PendingWriteExit(pending, message+" No key was returned. Check the token list before creating another token.", nil)
				}
				if ios.IsJSON() {
					return ios.PendingWriteExit(pending, message+" Save the one-time key now.", resp)
				}
				if writeErr := warnTokenKey(ios, "Save this key now—it will not be shown again", resp.Key); writeErr != nil {
					return tokenOutputError(writeErr, name, resp.ID)
				}
				return ios.PendingWriteExit(pending, message, nil)
			}
			if err != nil {
				return utils.NewExitError("Failed to create registration token: %s.", err)
			}

			if strings.TrimSpace(resp.Key) == "" {
				return tokenOutputError(errors.New("received no key from the server"), name, resp.ID)
			}
			if ios.IsJSON() {
				data, err := json.Marshal(resp)
				if err != nil {
					return utils.NewExitError("Failed to marshal response: %s.", err)
				}
				err = ios.PrintJSON(data)
				if !errors.Is(err, utils.ErrOutput) {
					return err
				}
				return tokenOutputError(err, name, resp.ID)
			}

			if err := ios.WriteSuccess("Registration token created: %s", resp.Name); err != nil {
				return tokenOutputError(err, name, resp.ID)
			}
			if err := warnTokenKey(ios, "Save this key now—it will not be shown again", resp.Key); err != nil {
				return tokenOutputError(err, name, resp.ID)
			}
			if resp.ExpiresAt != nil {
				ios.Info("Token expires at: %s", *resp.ExpiresAt)
			}
			return nil
		}),
	}
	cmd.Flags().StringP("name", "n", "", "A name to identify the token.")
	cmd.Flags().StringSliceP("groups", "g", []string{}, "Group names or UUIDs to assign on registration (comma-separated).")
	cmd.Flags().Int("expires-in-days", 0, "Number of days until the token expires (0 = the workspace maximum lifetime; a longer one is refused).")
	return cmd
}

// resolveGroupIDs converts group names or UUIDs to UUIDs, resolving names through
// the IAM API and skipping blank entries.
func resolveGroupIDs(ac *client.AlpaconClient, entries []string) ([]string, error) {
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if utils.IsUUID(entry) {
			ids = append(ids, entry)
		} else {
			id, err := iamAPI.GetGroupIDByName(ac, entry)
			if err != nil {
				return nil, fmt.Errorf("failed to resolve group %q: %w", entry, err)
			}
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// warnTokenKey prints the one-time key like CliWarning, except it colors the
// key after sanitizing—CliWarning would strip the highlight with the escapes.
func warnTokenKey(ios *utils.IOStreams, prefix, key string) error {
	return ios.WriteResultNotice(fmt.Sprintf("%s: %s: %s\n",
		ios.Yellow("Warning"), prefix, ios.Green(utils.SanitizeTerminalText(key))))
}

func tokenOutputError(err error, name, id string) error {
	result := utils.Failure{
		Message: fmt.Sprintf("Registration token %q was created", name),
		NextActions: []utils.NextAction{{
			Command:     "alpacon server token ls",
			Description: "Find the token by name. If you lost its key, delete it with alpacon server token delete TOKEN.",
		}},
	}
	if id != "" {
		result.Created = []utils.CreatedStep{{Step: "registration_token", ID: id}}
	}
	return utils.MutationOutputError(err, result)
}
