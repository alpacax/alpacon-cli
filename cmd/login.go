package cmd

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"strings"

	"github.com/alpacax/alpacon-cli/api/auth"
	"github.com/alpacax/alpacon-cli/api/auth0"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/config"
	"github.com/alpacax/alpacon-cli/pkg/cloud"
	"github.com/alpacax/alpacon-cli/pkg/httpclient"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
)

const (
	defaultBaseDomain = cloud.DefaultBaseDomain

	whoamiVerified = "verified"
	whoamiFallback = "fallback"
	whoamiFail     = "fail"
)

// knownCloudRegions are the Alpacon Cloud regions shown when --region is omitted; the first is the
// default. Add a region here when it launches.
var knownCloudRegions = []string{"us1", "ap1"}

func newLoginCmd(newClient clientFactory, ios *utils.IOStreams) *cobra.Command {
	var (
		insecure, noBrowser       bool
		workspaceFlag, regionFlag string
	)
	cmd := &cobra.Command{
		Use:   "login [HOST]",
		Short: "Log in to Alpacon",
		Long: `Log in to Alpacon.

Browser authentication is the default interactive flow. The CLI opens the
browser automatically and waits for completion. Use -t with an explicit
target for CI/CD or automation. Do not use --no-browser unless running in a
headless environment (SSH, containers) where no browser is available.

  Alpacon Cloud:
    alpacon login                                      (interactive prompts)
    alpacon login --workspace <name> --region <region>  (explicit target)

  Self-hosted:
    alpacon login <host>

Re-login: in an interactive shell, 'alpacon login' without arguments prompts
with the saved target as the default. Non-interactive login requires a HOST or
--workspace/--region.`,
		Example: `  # Alpacon Cloud login (interactive)
  alpacon login

  # Alpacon Cloud login with an explicit target
  alpacon login --workspace myworkspace --region us1

  # Alpacon Cloud login with an API token (for CI/CD or AI agents)
  alpacon login --workspace myworkspace --region us1 -t <api-token>

  # Self-hosted
  alpacon login alpacon.example.com

  # Self-hosted with an API token
  alpacon login alpacon.example.com -t <api-token>

  # Self-hosted login (the CLI asks for your password)
  alpacon login alpacon.example.com -u admin

  # Self-signed certificates
  alpacon login alpacon.example.com --insecure

  # Manual headless login (no browser available)
  alpacon login --workspace myworkspace --region us1 --no-browser
  ALPACON_NO_BROWSER=1 alpacon login --workspace myworkspace --region us1

  # Alpacon Cloud via direct URL with an API token (deprecated; prefer --workspace/--region)
  alpacon login myworkspace.us1.alpacon.io -t <api-token>`,
		Args: cobra.MaximumNArgs(1),
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			workspaceURL, workspaceName, baseDomain, ok, err := resolveLoginTarget(args, workspaceFlag, regionFlag)
			if err != nil {
				return utils.NewUsageExitError("%s", err.Error())
			}

			if !ok {
				if err := validateInteractiveLoginTargetPrompt(!ios.AgentMode() && utils.IsInteractiveShell()); err != nil {
					return utils.NewUsageExitError("%s", err.Error())
				}
				workspaceURL, workspaceName, baseDomain, err = promptForLoginTarget(loadLoginPromptDefaults(ios))
				if err != nil {
					return utils.NewExitError("%s", err.Error())
				}
			}

			httpClient := httpclient.New(insecure)

			envInfo, err := auth0.FetchAuthEnv(workspaceURL, httpClient)
			if err != nil {
				if isWorkspaceNotFound(err) {
					return utils.NewExitError("Workspace not found. Please check your workspace name and region")
				}
				return utils.NewExitError("Workspace '%s' is unreachable or returned an error: %v", workspaceURL, err)
			}

			username, _ := cmd.Flags().GetString("username")
			password, _ := cmd.Flags().GetString("password")
			token, _ := cmd.Flags().GetString("token")

			ios.Progress("Logging in to %s", workspaceURL)

			if envInfo.Auth0.Method == "auth0" && token == "" {
				if err := ios.AgentInputError("--token"); err != nil {
					return err
				}
				deviceCode, err := auth0.RequestDeviceCode(workspaceName, httpClient, envInfo)
				if err != nil {
					return utils.NewExitError("Device code request failed. %v", err)
				}

				promptURI := printDeviceCodePrompt(ios.ErrOut, deviceCode.VerificationURIComplete, deviceCode.UserCode)
				if !noBrowser {
					utils.OpenBrowser(promptURI)
				}

				tokenRes, err := auth0.PollForToken(deviceCode, envInfo)
				if err != nil {
					return utils.NewExitError("%s", err.Error())
				}

				err = config.CreateConfig(workspaceURL, workspaceName, "", "", tokenRes.AccessToken, tokenRes.RefreshToken, baseDomain, tokenRes.ExpiresIn, insecure)
				if err != nil {
					return utils.NewExitError("Failed to save config: %v", err)
				}

			} else {
				if (username == "" || password == "") && token == "" {
					if err := ios.AgentInputError("--token, or --username and --password"); err != nil {
						return err
					}
					if username, password, err = promptForCredentials(username, password); err != nil {
						return err
					}
				}

				loginRequest := &auth.LoginRequest{
					WorkspaceURL:  workspaceURL,
					Username:      username,
					Password:      password,
					WorkspaceName: workspaceName,
					BaseDomain:    baseDomain,
				}

				err = auth.LoginAndSaveCredentials(loginRequest, token, insecure)
				if utils.IsAgentBlocked(err) {
					return utils.NewExitError("Login failed: %s.", err)
				}
				if err != nil {
					if token == "" && utils.HTTPStatusCode(err) == http.StatusNotFound {
						return utils.NewExitError("Login endpoint not found. This workspace may not support username/password login")
					}
					return utils.NewExitError("%s", loginFailureMessage(err))
				}

			}

			persistWorkspaceEnv(ios, workspaceURL, envInfo)

			ac, err := newClient()
			if err != nil {
				return utils.NewExitError("Connection to Alpacon API failed: %s. Try logging in again.", err)
			}
			who, whoErr := auth.GetWhoami(ac)
			switch classifyWhoamiVerification(whoErr) {
			case whoamiVerified:
				if who.PrincipalType == auth.PrincipalTypeApplication && who.Application != nil {
					ios.Info("Authenticated as application '%s'.", who.Application.Name)
				}
			case whoamiFallback:
				// Old server without whoami: fall back to legacy prefix-based verification.
				if err := verifyLoginLegacy(ios, ac, token); err != nil {
					return err
				}
			default:
				return utils.NewExitError("%s", utils.Reword(whoErr, whoamiFailureMessage(whoErr)))
			}

			ios.Success("Login succeeded!")
			return nil
		}),
	}
	var username, password, token string
	cmd.Flags().StringVarP(&username, "username", "u", "", "Username for login")
	cmd.Flags().StringVarP(&password, "password", "p", "", "Password for login. Omit -p to enter it at the prompt and keep it out of your shell history")
	cmd.Flags().StringVarP(&token, "token", "t", "", "API token for login")
	cmd.Flags().BoolVar(&insecure, "insecure", false, "Skip TLS certificate verification for the workspace and file transfers, never for the sign-in service")
	cmd.Flags().BoolVar(&noBrowser, "no-browser", false, "Do not open the browser automatically")
	cmd.Flags().StringVar(&workspaceFlag, "workspace", "", "Workspace name for Alpacon Cloud login")
	cmd.Flags().StringVar(&regionFlag, "region", "", "Region for Alpacon Cloud login (e.g., us1, ap1)")
	return cmd
}

// persistWorkspaceEnv records the schema name, which stays fixed when the URL slug is renamed, and
// surfaces.kubernetes after every branch's CreateConfig reset both; a failed write warns, not fails.
func persistWorkspaceEnv(ios *utils.IOStreams, workspaceURL string, envInfo *auth0.AuthEnvResponse) {
	err := config.SetWorkspaceEnv(workspaceURL, envInfo.Auth0.SchemaName, envInfo.Surfaces.Kubernetes)
	switch {
	case errors.Is(err, config.ErrWorkspaceChanged):
		ios.Warning("Did not save the workspace identity and Kubernetes support for %s: %s since this login started.", workspaceURL, err)
	case err != nil:
		ios.Warning("Could not save the workspace identity and Kubernetes support: %s. Run 'alpacon login' again if workspace or kube commands fail.", err)
	}
}

// loadLoginPromptDefaults reads the saved login the prompts offer as defaults. An unreadable
// config only warns and offers none, since logging in is how it gets replaced.
func loadLoginPromptDefaults(ios *utils.IOStreams) config.Config {
	cfg, err := config.LoadConfig()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		ios.Warning("Could not read the saved login, so no defaults are offered: %s", err)
	}
	return cfg
}

func promptForLoginTarget(cfg config.Config) (workspaceURL, workspaceName, baseDomain string, err error) {
	return promptForLoginTargetWithPrompts(cfg, utils.ReadInputWithDefault, utils.ReadRequiredInput)
}

func promptForLoginTargetWithPrompts(
	cfg config.Config,
	promptWithDefault func(promptText, defaultValue string) (string, error),
	promptRequired func(promptText string) (string, error),
) (workspaceURL, workspaceName, baseDomain string, err error) {
	if cfg.WorkspaceURL != "" && !isCloudWorkspaceURL(cfg.WorkspaceURL) {
		savedURL := formatHostURL(cfg.WorkspaceURL)
		host, err := promptWithDefault(
			fmt.Sprintf("Host [%s]: ", savedURL),
			savedURL,
		)
		if err != nil {
			return "", "", "", err
		}
		if err := validateHostTarget(host); err != nil {
			return "", "", "", err
		}
		workspaceURL = formatHostURL(host)
		baseDomain = utils.ExtractBaseDomain(workspaceURL)
		if hostBelongsToBaseDomain(workspaceURL, cfg.BaseDomain) {
			baseDomain = cfg.BaseDomain
		}
		workspaceName = utils.ExtractWorkspaceName(workspaceURL)
		if workspaceURL == savedURL && cfg.WorkspaceName != "" {
			workspaceName = cfg.WorkspaceName
		}
		return workspaceURL, workspaceName, baseDomain, nil
	}

	defaultWorkspace, defaultRegion := cloudLoginDefaults(cfg)
	if defaultWorkspace == "" {
		if workspaceName, err = promptRequired("Workspace name: "); err != nil {
			return "", "", "", err
		}
	} else {
		workspaceName, err = promptWithDefault(
			fmt.Sprintf("Workspace name [%s]: ", defaultWorkspace),
			defaultWorkspace,
		)
		if err != nil {
			return "", "", "", err
		}
	}

	region, err := promptWithDefault(
		fmt.Sprintf("Region [%s] (%s): ", defaultRegion, cloudRegionsHint()),
		defaultRegion,
	)
	if err != nil {
		return "", "", "", err
	}
	workspaceName = strings.TrimSpace(workspaceName)
	region = strings.TrimSpace(region)
	if err := validateCloudTargetParts(workspaceName, region); err != nil {
		return "", "", "", err
	}
	return buildCloudWorkspaceURL(workspaceName, region), workspaceName, defaultBaseDomain, nil
}

func validateInteractiveLoginTargetPrompt(isInteractive bool) error {
	if isInteractive {
		return nil
	}
	return errors.New("login target is required in non-interactive mode. Pass a HOST or use --workspace and --region; use -t with an explicit target for CI/CD or automation")
}

var promptPassword = utils.PromptForPassword // a seam: a test cannot type Ctrl+C into a terminal

func promptForCredentials(username, password string) (string, string, error) {
	if username == "" {
		var err error
		if username, err = utils.ReadRequiredInput("Username: "); err != nil {
			return "", "", err
		}
	}

	if password == "" {
		var err error
		if password, err = promptPassword("Password: "); err != nil {
			return "", "", err
		}
	}

	return username, password, nil
}

func cloudRegionsHint() string {
	return strings.Join(knownCloudRegions, ", ")
}

func cloudLoginDefaults(cfg config.Config) (workspace, region string) {
	workspace, region, ok := parseCloudWorkspaceURL(cfg.WorkspaceURL)
	if ok {
		return workspace, region
	}

	if cfg.WorkspaceName != "" {
		workspace = cfg.WorkspaceName
	}
	return workspace, knownCloudRegions[0]
}

func hostBelongsToBaseDomain(workspaceURL, baseDomain string) bool {
	baseDomain = strings.Trim(strings.ToLower(strings.TrimSpace(baseDomain)), ".")
	if baseDomain == "" {
		return false
	}

	parsed, err := url.Parse(formatHostURL(workspaceURL))
	if err != nil {
		return false
	}
	hostname := strings.Trim(strings.ToLower(parsed.Hostname()), ".")
	return hostname == baseDomain || strings.HasSuffix(hostname, "."+baseDomain)
}

func buildCloudWorkspaceURL(workspace, region string) string {
	return fmt.Sprintf("https://%s.%s.%s", workspace, region, defaultBaseDomain)
}

func validateCloudTargetParts(workspace, region string) error {
	if err := validateDNSLabel("workspace", workspace); err != nil {
		return err
	}
	if err := validateDNSLabel("region", region); err != nil {
		return err
	}
	return nil
}

func validateDNSLabel(name, value string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return fmt.Errorf("%s cannot be blank", name)
	}
	if len(value) > 63 {
		return fmt.Errorf("%s must be 63 characters or fewer", name)
	}
	if strings.HasPrefix(value, "-") || strings.HasSuffix(value, "-") {
		return fmt.Errorf("%s cannot start or end with '-'", name)
	}
	for _, r := range value {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' {
			continue
		}
		return fmt.Errorf("%s must contain only letters, numbers, and hyphens", name)
	}
	return nil
}

// isCloudWorkspaceURL reports true only for the canonical cloud form, so a custom self-hosted URL is never rewritten.
func isCloudWorkspaceURL(workspaceURL string) bool {
	workspace, region, ok := parseCloudWorkspaceURL(workspaceURL)
	if !ok {
		return false
	}
	return strings.EqualFold(formatHostURL(workspaceURL), buildCloudWorkspaceURL(workspace, region))
}

func parseHostURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	return url.Parse(raw)
}

func parseCloudWorkspaceURL(workspaceURL string) (workspace, region string, ok bool) {
	if strings.TrimSpace(workspaceURL) == "" {
		return "", "", false
	}

	parsed, err := parseHostURL(workspaceURL)
	if err != nil {
		return "", "", false
	}

	parts := strings.Split(parsed.Hostname(), ".")
	if len(parts) != 4 {
		return "", "", false
	}
	if !strings.EqualFold(strings.Join(parts[2:], "."), defaultBaseDomain) {
		return "", "", false
	}
	if parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// normalizeCloudFlags trims flag values and reports whether the user passed only
// blank values, which must be rejected rather than read as no flags.
func normalizeCloudFlags(workspace, region string) (w, r string, blank bool) {
	w, r = strings.TrimSpace(workspace), strings.TrimSpace(region)
	blank = (workspace != "" || region != "") && w == "" && r == ""
	return w, r, blank
}

// resolveLoginTarget resolves the non-interactive login target from the HOST
// argument and the --workspace/--region flags. ok is false when neither was
// supplied, so the caller falls back to saved config or interactive prompts.
func resolveLoginTarget(args []string, workspace, region string) (workspaceURL, workspaceName, baseDomain string, ok bool, err error) {
	workspace, region, blank := normalizeCloudFlags(workspace, region)
	if blank {
		return "", "", "", false, errors.New("--workspace/--region cannot be blank")
	}
	if len(args) > 0 && (workspace != "" || region != "") {
		return "", "", "", false, errors.New("cannot combine a HOST argument with --workspace/--region. Use a HOST for self-hosted, or --workspace/--region for Alpacon Cloud")
	}

	switch {
	case len(args) > 0:
		// Host mode: self-hosted, plus deprecated Alpacon Cloud direct URLs (backward compat).
		if err := validateHostTarget(args[0]); err != nil {
			return "", "", "", false, err
		}
		workspaceURL = formatHostURL(args[0])
		return workspaceURL, utils.ExtractWorkspaceName(workspaceURL), utils.ExtractBaseDomain(workspaceURL), true, nil
	case workspace != "" || region != "":
		if err := validateCloudFlags(workspace, region); err != nil {
			return "", "", "", false, err
		}
		return buildCloudWorkspaceURL(workspace, region), workspace, defaultBaseDomain, true, nil
	default:
		return "", "", "", false, nil
	}
}

func validateCloudFlags(workspace, region string) error {
	if workspace == "" && region == "" {
		return nil
	}
	if workspace != "" && region == "" {
		return fmt.Errorf(
			"--region is required for Alpacon Cloud.\nAvailable regions: %s\nTry: alpacon login --workspace %s --region %s",
			cloudRegionsHint(), workspace, knownCloudRegions[0],
		)
	}
	if region != "" && workspace == "" {
		return fmt.Errorf(
			"--workspace is required for Alpacon Cloud.\nTry: alpacon login --workspace <name> --region %s",
			region,
		)
	}
	return validateCloudTargetParts(workspace, region)
}

// validateHostTarget rejects HOST values beyond scheme, host, and optional port.
func validateHostTarget(host string) error {
	parsed, err := parseHostURL(host)
	if err != nil {
		return unsupportedHostTargetError()
	}
	if parsed.Hostname() == "" {
		return errors.New("host is required (e.g. 'alpacon login alpacon.example.com')")
	}
	// Only http/https are valid; anything else (e.g. ssh://) would otherwise
	// slip past formatHostURL and produce a malformed URL like https://ssh://host.
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return unsupportedHostTargetError()
	}
	// A bare '#' yields an empty Fragment with no ForceFragment flag (net/url has
	// no such field), so check the raw input directly—'#' is never valid in an authority.
	if strings.Contains(host, "#") {
		return unsupportedHostTargetError()
	}
	if parsed.User != nil || parsed.Opaque != "" || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || strings.TrimSuffix(parsed.Path, "/") != "" {
		return unsupportedHostTargetError()
	}
	return nil
}

func unsupportedHostTargetError() error {
	return errors.New("URL credentials, paths, queries, and fragments are not supported, and the scheme must be http or https. For Alpacon Cloud use 'alpacon login --workspace <name> --region <region>'; for self-hosted pass only the host, with optional http/https scheme and port (e.g. 'alpacon login alpacon.example.com')")
}

func isWorkspaceNotFound(err error) bool {
	return utils.HTTPStatusCode(err) == http.StatusNotFound
}

// formatHostURL normalizes a host argument into a full URL. Loopback hosts
// (localhost, 127.0.0.1, ::1) default to http://, everything else to https://.
func formatHostURL(host string) string {
	host = strings.TrimSpace(host)
	lowerHost := strings.ToLower(host)
	if strings.HasPrefix(lowerHost, "http://") || strings.HasPrefix(lowerHost, "https://") {
		return strings.TrimSuffix(host, "/")
	}
	scheme := "https"
	// Match loopback by exact hostname so e.g. localhost.example.com stays https.
	if parsed, err := parseHostURL(host); err == nil {
		switch strings.ToLower(parsed.Hostname()) {
		case "localhost", "127.0.0.1", "::1":
			scheme = "http"
		}
	}
	return fmt.Sprintf("%s://%s", scheme, strings.TrimSuffix(host, "/"))
}

// isVerificationUnavailable reports whether the server could not check the
// credential (503 auth_verification_unavailable) rather than refusing it.
func isVerificationUnavailable(err error) bool {
	code, _ := utils.ParseErrorResponse(err)
	return code == utils.AuthVerificationUnavailable
}

func loginFailureMessage(err error) string {
	if isVerificationUnavailable(err) {
		return "Login failed: the server could not verify your credential right now. It was not rejected and nothing was saved, so try again in a moment"
	}
	return fmt.Sprintf("Login failed: %v. Please verify your username, password, and workspace URL are correct. If using a token, ensure it's valid and has not expired", err)
}

func whoamiFailureMessage(err error) string {
	if isVerificationUnavailable(err) {
		return "Login succeeded and your credential is saved, but the server could not verify it right now. It was not rejected, so try again in a moment with 'alpacon whoami'"
	}
	// A server hint is the guidance when the refusal carries one, and the error
	// output prints it under this line.
	if utils.RefusalHint(err) != "" {
		return fmt.Sprintf("Login succeeded but failed to verify your credential: %s.", err)
	}
	return fmt.Sprintf("Login succeeded but failed to verify your credential: %s. Please try logging in again.", err)
}

func profileFailureMessage(err error) string {
	if isVerificationUnavailable(err) {
		return "Login succeeded and your credential is saved, but the server could not verify your user profile right now. It was not rejected, so try again in a moment with 'alpacon whoami'"
	}
	if utils.RefusalHint(err) != "" {
		return fmt.Sprintf("Login succeeded but failed to verify user profile: %s.", err)
	}
	return fmt.Sprintf("Login succeeded but failed to verify user profile: %s. Please try logging in again.", err)
}

// classifyWhoamiVerification maps a whoami error to verified / fallback (404) /
// fail (401 or any other error—never swallowed as a fallback).
func classifyWhoamiVerification(whoErr error) string {
	switch {
	case whoErr == nil:
		return whoamiVerified
	case utils.HTTPStatusCode(whoErr) == http.StatusNotFound:
		return whoamiFallback
	default:
		return whoamiFail
	}
}

// verifyLoginLegacy is the pre-whoami verification used against servers without the whoami endpoint.
func verifyLoginLegacy(ios *utils.IOStreams, ac *client.AlpaconClient, token string) error {
	if config.IsServiceToken(token) {
		ios.Info("Authenticated with a service token. Service tokens are application principals and have no user profile, so user details are unavailable.")
		return nil
	}
	if err := ac.LoadCurrentUser(); err != nil {
		if shouldFailOnProfileError(token) || utils.IsAgentBlocked(err) {
			return utils.NewExitError("%s", utils.Reword(err, profileFailureMessage(err)))
		}
		ios.Info("Could not preload your user profile; continuing since the credential was verified.")
	}
	return nil
}

// shouldFailOnProfileError reports whether a failed user-profile load aborts login. It is consulted
// only for non-service-token logins; service tokens skip the preload.
// Browser and username/password logins always have a profile, so a failure is fatal;
// a personal API token was already validated against /api/status/, so it is not.
func shouldFailOnProfileError(token string) bool {
	return token == ""
}

func printDeviceCodePrompt(w io.Writer, verificationURI, userCode string) (printedURI string) {
	return utils.PrintDeviceCodePrompt(w, verificationURI, userCode)
}
