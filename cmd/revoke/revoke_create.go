package revoke

import (
	"fmt"
	"slices"
	"strings"

	"github.com/alpacax/alpacon-cli/api/cert"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

type revokeReason struct {
	code int
	name string
}

var revokeReasons = []revokeReason{
	{0, "Unspecified"},
	{1, "Key compromise"},
	{2, "CA compromise"},
	{3, "Affiliation changed"},
	{4, "Superseded"},
	{5, "Cessation of operation"},
	{6, "Certificate hold"},
	{9, "Privilege withdrawn"},
	{10, "AA compromise"},
}

var isInteractive = utils.IsInteractiveShell

func isRevokeReason(code int) bool {
	return slices.ContainsFunc(revokeReasons, func(r revokeReason) bool { return r.code == code })
}

func revokeReasonList() string {
	parts := make([]string, len(revokeReasons))
	for i, r := range revokeReasons {
		parts[i] = fmt.Sprintf("%d=%s", r.code, r.name)
	}
	return strings.Join(parts, ", ")
}

func revokeReasonTable() string {
	var b strings.Builder
	for _, r := range revokeReasons {
		fmt.Fprintf(&b, "  %2d = %s\n", r.code, r.name)
	}
	return b.String()
}

func newRevokeCreateCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	var reason int
	var certificate, requestedReason string
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a new certificate revoke request",
		Long: `Create a new certificate revoke request.

In a terminal, you are prompted for each of --certificate, --reason and
--requested-reason that is omitted; leave the description blank to omit it from
the request.
When stdin is not a terminal, --certificate and --reason are required and
no description is sent unless --requested-reason is given.

Reason codes:
` + revokeReasonTable(),
		Example: `
	alpacon revoke create
	alpacon revoke create --certificate=550e8400-e29b-41d4-a716-446655440000 --reason=1 --requested-reason="Key was compromised"
	`,
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			certificate = strings.TrimSpace(certificate)
			reasonGiven := cmd.Flags().Changed("reason")
			interactive := isInteractive()
			var problems, missing []string
			if !interactive && certificate == "" {
				missing = append(missing, "--certificate")
			}
			if !interactive && !reasonGiven {
				missing = append(missing, "--reason")
			}
			if len(missing) > 0 {
				problems = append(problems, fmt.Sprintf("Non-interactive mode requires %s.", strings.Join(missing, " and ")))
			}
			if reasonGiven && !isRevokeReason(reason) {
				problems = append(problems, fmt.Sprintf("Invalid --reason %d. Accepted values: %s.", reason, revokeReasonList()))
			}
			if len(problems) > 0 {
				return utils.NewUsageExitError("%s", strings.Join(problems, " "))
			}

			var err error
			if certificate == "" {
				if err := ios.AgentInputError("--certificate"); err != nil {
					return err
				}
				if certificate, err = utils.ReadRequiredInput("Certificate ID: "); err != nil {
					return err
				}
			}
			for !reasonGiven {
				if err := ios.AgentInputError("--reason"); err != nil {
					return err
				}
				if reason, err = utils.ReadRequiredIntInput("Reason code (" + revokeReasonList() + "): "); err != nil {
					return err
				}
				if reasonGiven = isRevokeReason(reason); !reasonGiven {
					ios.Warning("Reason %d is not accepted. Choose one of the listed codes.", reason)
				}
			}
			if interactive && !cmd.Flags().Changed("requested-reason") {
				if err := ios.AgentInputError("--requested-reason"); err != nil {
					return err
				}
				if requestedReason, err = utils.ReadInput("Requested reason (description, optional): "); err != nil {
					return err
				}
			}

			request := cert.RevokeRequestCreate{
				Certificate:     certificate,
				Reason:          reason,
				RequestedReason: requestedReason,
			}

			alpaconClient, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			response, err := cert.CreateRevokeRequest(alpaconClient, request)
			if err != nil {
				return utils.NewExitError("Failed to create revoke request: %s.", err)
			}

			ios.Success("Revoke request created: %s", response.ID)
			return nil
		}),
	}
	cmd.Flags().StringVar(&certificate, "certificate", "", "Certificate ID to revoke (required in non-interactive mode)")
	cmd.Flags().IntVar(&reason, "reason", 0, "Revocation reason code: "+revokeReasonList()+" (required in non-interactive mode)")
	cmd.Flags().StringVar(&requestedReason, "requested-reason", "", "Detailed reason description (optional)")
	return cmd
}
