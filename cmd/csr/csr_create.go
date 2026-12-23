package csr

import (
	"errors"
	"fmt"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"

	certapi "github.com/alpacax/alpacon-cli/api/cert"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/cert"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

var currentUser = user.Current

const (
	infoMessage = "Please specify the paths for the private key and CSR files.\n" +
		"If an existing key is found at the specified path, it will be used.\n" +
		"Otherwise, a new key will be generated.\n" +
		"Note: Some paths may require root privileges."
)

func newCsrCreateCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	var csrFlags struct {
		domains   string
		ips       string
		validDays int
		keyPath   string
		csrPath   string
	}
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a CSR",
		Long: `
	Generates a new Certificate Signing Request based on provided information,
	which can then be submitted for signing to a certificate authority.
	`,
		Example: `
	alpacon csr create                                   # interactive
	alpacon csr create --domain test-cli.alpacax.lab     # non-interactive
	alpacon csr create -d "a.com,b.com" --valid-days 90
	`,
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			nonInteractive := cmd.Flags().Changed("domain") || cmd.Flags().Changed("ip")
			if !nonInteractive {
				if err := ios.AgentInputError("--domain or --ip"); err != nil {
					return err
				}
			}
			usr, err := currentUser()
			if err != nil {
				return utils.NewExitError("Failed to obtain the current user information: %v", err)
			}
			defaultPrivateKeyDir := filepath.Join(usr.HomeDir, "tmp/private/")
			defaultCSRDir := filepath.Join(usr.HomeDir, "tmp/")

			alpaconClient, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}

			var signRequest certapi.SignRequest
			var certPath cert.CertificatePath

			if !nonInteractive && (cmd.Flags().Changed("valid-days") || cmd.Flags().Changed("key") || cmd.Flags().Changed("out")) {
				return utils.NewUsageExitError("--valid-days, --key, and --out require --domain or --ip to be specified.")
			}
			if nonInteractive {
				if cmd.Flags().Changed("valid-days") {
					if err := utils.CheckPositiveInt("valid-days", csrFlags.validDays); err != nil {
						return err
					}
				}
				signRequest = newSignRequest(csrFlags.domains, csrFlags.ips, csrFlags.validDays)
				if len(signRequest.DomainList) == 0 && len(signRequest.IPList) == 0 {
					return utils.NewUsageExitError("You must provide at least one valid domain or IP address.")
				}
				commonName := firstOf(signRequest.DomainList, signRequest.IPList)
				certPath.PrivateKeyPath = csrFlags.keyPath
				if certPath.PrivateKeyPath == "" {
					certPath.PrivateKeyPath = filepath.Join(defaultPrivateKeyDir, commonName+".key")
				}
				certPath.CSRPath = csrFlags.csrPath
				if certPath.CSRPath == "" {
					certPath.CSRPath = filepath.Join(defaultCSRDir, commonName+".csr")
				}
			} else {
				signRequest, certPath, err = promptForCert(ios, defaultPrivateKeyDir, defaultCSRDir)
				if err != nil {
					return err
				}
			}

			if err := EnsureSecureConnection(ios, alpaconClient); err != nil {
				return err
			}

			response, err := certapi.CreateSignRequest(alpaconClient, signRequest)
			if err != nil {
				return utils.NewExitError("%s", utils.Reword(err, createSignRequestErrorText(err, signRequest.ValidDays)))
			}

			csr, err := cert.CreateCSR(response, certPath)
			if err != nil {
				return utils.NewExitError("Failed to create CSR file: %s.", err)
			}

			err = certapi.SubmitCSR(alpaconClient, csr, response)
			if err != nil {
				return utils.NewExitError("Failed to submit the CSR file to the server: %s.", err)
			}

			ios.Success("CSR created (ID: %s). After approval, run: alpacon csr download-crt %s", response.ID, response.ID)
			return nil
		}),
	}
	cmd.Flags().StringVarP(&csrFlags.domains, "domain", "d", "", "Comma-separated domain list (e.g., a.com,b.com)")
	cmd.Flags().StringVarP(&csrFlags.ips, "ip", "i", "", "Comma-separated IP list (e.g., 192.168.1.1)")
	cmd.Flags().IntVar(&csrFlags.validDays, "valid-days", 0, "Certificate validity in days (default: the CA's default validity)")
	cmd.Flags().StringVarP(&csrFlags.keyPath, "key", "k", "", "Path for the private key file")
	cmd.Flags().StringVarP(&csrFlags.csrPath, "out", "o", "", "Path for the CSR output file")
	return cmd
}

func promptForCert(ios *utils.IOStreams, defaultPrivateKeyDir, defaultCSRDir string) (certapi.SignRequest, cert.CertificatePath, error) {
	var signRequest certapi.SignRequest
	var certPath cert.CertificatePath

	domains, err := utils.ReadInput("Domain list (e.g., domain1.com, domain2.com): ")
	if err != nil {
		return signRequest, certPath, err
	}
	signRequest.DomainList = splitAndTrim(domains)
	ips, err := utils.ReadInput("IP list (e.g., 192.168.1.1, 10.0.0.1): ")
	if err != nil {
		return signRequest, certPath, err
	}
	signRequest.IPList = splitAndTrim(ips)

	if (len(signRequest.DomainList) == 0) && (len(signRequest.IPList) == 0) {
		return signRequest, certPath, utils.NewExitError("You must enter at least a domain list or an IP list.")
	}

	for {
		input, err := utils.ReadInput("Valid days (default: the CA's default validity): ")
		if err != nil {
			return signRequest, certPath, err
		}
		validDays, err := parseValidDaysInput(input)
		if err == nil {
			signRequest.ValidDays = validDays
			break
		}
		ios.Warning("%s. Please try again.", err)
	}

	var commonName string
	if len(signRequest.DomainList) > 0 {
		commonName = signRequest.DomainList[0]
	} else {
		commonName = signRequest.IPList[0]
	}

	defaultKeyPath := fmt.Sprintf("%s/%s.key", defaultPrivateKeyDir, commonName)
	defaultCSRPath := fmt.Sprintf("%s/%s.csr", defaultCSRDir, commonName)

	ios.Info(infoMessage)

	if certPath.PrivateKeyPath, err = utils.ReadInput(fmt.Sprintf("Path for the Private Key file (default: %s): ", defaultKeyPath)); err != nil {
		return signRequest, certPath, err
	}
	if certPath.PrivateKeyPath == "" {
		certPath.PrivateKeyPath = defaultKeyPath
	}

	if certPath.CSRPath, err = utils.ReadInput(fmt.Sprintf("Path for the CSR file (default: %s): ", defaultCSRPath)); err != nil {
		return signRequest, certPath, err
	}
	if certPath.CSRPath == "" {
		certPath.CSRPath = defaultCSRPath
	}

	return signRequest, certPath, nil
}

func newSignRequest(domains, ips string, validDays int) certapi.SignRequest {
	return certapi.SignRequest{
		DomainList: splitAndTrim(domains),
		IPList:     splitAndTrim(ips),
		ValidDays:  validDays,
	}
}

// parseValidDaysInput reads the interactive valid-days answer; a blank answer
// is zero.
func parseValidDaysInput(input string) (int, error) {
	input = strings.TrimSpace(input)
	if input == "" {
		return 0, nil
	}
	validDays, err := strconv.Atoi(input)
	if err != nil || validDays <= 0 {
		return 0, errors.New("validity period in days must be a positive integer")
	}
	return validDays, nil
}

// createSignRequestErrorText words a failed sign request; validDays is what the
// request carried, zero meaning the CA's default.
func createSignRequestErrorText(err error, validDays int) string {
	// A server hint is the guidance when the refusal carries one, and the error
	// output prints it under this line.
	if code, _ := utils.ParseErrorResponse(err); code == certapi.CodeInvalidPeriod && !utils.KeepsOwnWording(err) {
		if validDays == 0 {
			return "The CA's default validity exceeds its own maximum (Default and Max Valid Days in " +
				"'alpacon authority ls'). Request a validity within the maximum, or ask someone with permission " +
				"to update the CA to correct its settings."
		}
		return fmt.Sprintf("The CA refused a validity of %d days: it must be between 1 and the CA's maximum "+
			"(Max Valid Days in 'alpacon authority ls'). Request a validity within the maximum, or leave "+
			"it out to use the CA's default.", validDays)
	}
	return fmt.Sprintf("Failed to send the signing request to the server: %s.", err)
}

// EnsureSecureConnection checks if the server uses HTTPS and prompts the user
// to confirm proceeding with an insecure connection if necessary.
func EnsureSecureConnection(ios *utils.IOStreams, client *client.AlpaconClient) error {
	isTLS, err := client.IsUsingHTTPS()
	if err != nil {
		return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
	}
	if !isTLS {
		if err := ios.AgentInputError(""); err != nil {
			return err
		}
		ios.Warning("The connection to %s might not be secure.", client.BaseURL)

		if !utils.IsInteractiveShell() {
			return utils.NewExitError("Cannot confirm insecure connection in a non-interactive environment. Configure the Alpacon API endpoint to use HTTPS.")
		}

		proceed := utils.PromptForBool("Do you want to proceed with the CSR submission?")
		if !proceed {
			return utils.NewExitError("CSR submission cancelled by user.")
		}
	}
	return nil
}

func splitAndTrim(s string) []string {
	parts := strings.Split(s, ",")
	result := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			result = append(result, p)
		}
	}
	return result
}

func firstOf(a, b []string) string {
	if len(a) > 0 {
		return a[0]
	}
	if len(b) > 0 {
		return b[0]
	}
	return ""
}
