package mfa

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/alpacax/alpacon-cli/api/iam"
	"github.com/alpacax/alpacon-cli/api/server"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/utils"
)

const (
	mfaURL           = "/api/auth0/mfa"
	mfaCompletionURL = "/api/auth0/mfa/completion/"
)

// stepUpPollInterval and stepUpTimeout bound the StepUpForSudo wait. They match the
// websh sudo listener (api/event/sudolistener.go) so both terminals behave alike.
const (
	stepUpPollInterval = 500 * time.Millisecond
	stepUpTimeout      = 60 * time.Second
)

// ErrNoMFALink is what a link request returns when the server answers 200 with no link, as it
// does once this client's MFA is already fresh. The error still reads as a missing link, so a
// caller that needs the link fails as before. An empty answer is not proof of a fresh MFA on its
// own, so a caller that needs only the MFA (kube mfa, LinkForAgent) confirms it with a completion check.
var ErrNoMFALink = errors.New("the server issued no MFA link")

const (
	// agentLinkTimeout bounds the link lookup and completion probe together: the refusal is
	// already in hand, so a stalled server must not keep it from being reported.
	agentLinkTimeout  = 15 * time.Second
	maxAgentLinkBytes = 2048 // a longer link is refused, not cut
)

var (
	errAgentLinkTimeout = errors.New("the MFA link lookup timed out")
	errUnusableMFALink  = errors.New("the server issued an MFA link that is not an https URL")
)

type mfaResponse struct {
	MFAURL string `json:"mfa_url"`
}

type mfaCompletionResponse struct {
	Completed bool `json:"completed"`
}

func HandleMFAError(ac *client.AlpaconClient, serverName string) error {
	mfaURL, err := GetMFALinkByServerName(ac, serverName)
	if err != nil {
		return err
	}

	fmt.Fprintf(utils.TrackedStderr(), "\nMFA authentication required. Please visit:\n%s\n\n", mfaURL)
	utils.OpenBrowser(mfaURL)

	return nil
}

// HandleMFAErrorForServerID is HandleMFAError for a caller that holds the
// server's ID, such as a transfer already created on it.
func HandleMFAErrorForServerID(ac *client.AlpaconClient, serverID string) error {
	if err := requireWorkspace(ac); err != nil {
		return err
	}
	mfaURL, err := GetMFALink(ac, serverID)
	if err != nil {
		return err
	}

	fmt.Fprintf(utils.TrackedStderr(), "\nMFA authentication required. Please visit:\n%s\n\n", mfaURL)
	utils.OpenBrowser(mfaURL)

	return nil
}

// CheckMFACompletion reports whether the server has recorded a fresh MFA for
// this client. It serves steps with no request safe to retry: the exec sudo
// step-up, whose refused command already ran, and kube mfa.
func CheckMFACompletion(ac *client.AlpaconClient) (bool, error) {
	return checkMFACompletion(context.Background(), ac)
}

// checkMFACompletion is CheckMFACompletion bounded by ctx, so a wait's deadline also ends a
// check still in flight: once connected, the HTTP client caps no transfer on its own.
func checkMFACompletion(ctx context.Context, ac *client.AlpaconClient) (bool, error) {
	responseBody, err := ac.SendGetRequestWithContext(ctx, mfaCompletionURL)
	if err != nil {
		return false, fmt.Errorf("failed to check MFA completion: %w", err)
	}

	var resp mfaCompletionResponse
	if err := json.Unmarshal(responseBody, &resp); err != nil {
		return false, fmt.Errorf("failed to parse MFA completion response: %w", err)
	}

	return resp.Completed, nil
}

// ErrorCallbacks returns the standard callback set commands hand to
// utils.HandleCommonErrors: MFA and username-required handling. The retry
// function re-runs the operation that failed, and after an MFA prompt it is
// also what tells the wait that MFA went through.
func ErrorCallbacks(ac *client.AlpaconClient, retry func() error) utils.ErrorHandlerCallbacks {
	return utils.ErrorHandlerCallbacks{
		OnMFARequired: func(serverName string) error {
			return HandleMFAError(ac, serverName)
		},
		MFALink: ServerLinkForAgent(ac),
		OnUsernameRequired: func() error {
			_, err := iam.HandleUsernameRequired(ac)
			return err
		},
		RetryOperation: retry,
	}
}

// WorkspaceErrorCallbacks is ErrorCallbacks for a workspace-level change: a workspace-wide
// setting or role binding names no server, so the server-scoped MFA link's lookup would be
// handed an empty name. No username handling; a caller that needs it, such as the kube
// session open, handles it itself.
func WorkspaceErrorCallbacks(ac *client.AlpaconClient, retry func() error) utils.ErrorHandlerCallbacks {
	return utils.ErrorHandlerCallbacks{
		OnMFARequired: func(_ string) error {
			mfaURL, err := GetWorkspaceSecurityMFALink(ac)
			if err != nil {
				return err
			}

			fmt.Fprintf(utils.TrackedStderr(), "\nMFA authentication required. Please visit:\n%s\n\n", mfaURL)
			utils.OpenBrowser(mfaURL)
			return nil
		},
		MFALink: func(string) (string, error) {
			return LinkForAgent(ac, func(ctx context.Context) (string, error) { return workspaceSecurityMFALink(ctx, ac) })
		},
		RetryOperation: retry,
	}
}

// ServerLinkForAgent is the utils.ErrorHandlerCallbacks MFALink for a server-scoped refusal.
func ServerLinkForAgent(ac *client.AlpaconClient) func(serverName string) (string, error) {
	return func(serverName string) (string, error) {
		return LinkForAgent(ac, func(ctx context.Context) (string, error) {
			return GetMFALinkByServerNameWithContext(ctx, ac, serverName)
		})
	}
}

// ServerIDLinkForAgent is ServerLinkForAgent for a caller holding the server's ID.
func ServerIDLinkForAgent(ac *client.AlpaconClient, serverID string) func(string) (string, error) {
	return func(string) (string, error) {
		return LinkForAgent(ac, func(ctx context.Context) (string, error) { return mfaLink(ctx, ac, serverID) })
	}
}

// LinkForAgent returns the https link fetch gets, printing and opening nothing, and cancels the lookup
// or probe in flight at agentLinkTimeout. "" with no error means one probe confirmed MFA is fresh.
func LinkForAgent(ac *client.AlpaconClient, fetch func(context.Context) (string, error)) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), agentLinkTimeout)
	defer cancel()
	link, err := linkForAgent(ctx, ac, fetch)
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "", ac.AgentBlockOr(errAgentLinkTimeout)
	}
	return link, err
}

func linkForAgent(ctx context.Context, ac *client.AlpaconClient, fetch func(context.Context) (string, error)) (string, error) {
	link, err := fetch(ctx)
	if err == nil {
		if !isAgentLink(link) {
			return "", errUnusableMFALink
		}
		return link, nil
	}
	if !errors.Is(err, ErrNoMFALink) {
		return "", err
	}
	completed, checkErr := checkMFACompletion(ctx, ac)
	if utils.IsAgentBlocked(checkErr) {
		return "", checkErr
	}
	if checkErr != nil || !completed {
		return "", err
	}
	return "", nil
}

// GetMFALinkByServerName is GetMFALink for a caller holding a server name. The link
// names the client's workspace, not the config's, which can change in the minutes an
// editor session or a long transfer puts between building the client and the prompt.
func GetMFALinkByServerName(ac *client.AlpaconClient, serverName string) (string, error) {
	return GetMFALinkByServerNameWithContext(context.Background(), ac, serverName)
}

// GetMFALinkByServerNameWithContext is GetMFALinkByServerName ended early by ctx.
func GetMFALinkByServerNameWithContext(ctx context.Context, ac *client.AlpaconClient, serverName string) (string, error) {
	// Checked before the lookup so a missing workspace fails without a round trip.
	if err := requireWorkspace(ac); err != nil {
		return "", err
	}

	serverID, err := server.GetServerIDByNameWithContext(ctx, ac, serverName)
	if err != nil {
		return "", fmt.Errorf("failed to resolve server: %w", err)
	}

	return mfaLink(ctx, ac, serverID)
}

// StepUpForSudo runs an interactive MFA step-up for an exec-sudo presence denial
// (SUDO_PRESENCE_REQUIRED). It prints the verification link, opens the browser
// when the user presses Enter, and polls until the server records the MFA. It
// returns nil once presence is fresh, or an error on timeout.
//
// Enter never gates progress: the poll runs regardless, so a link opened by hand
// still completes and an absent user ends at the timeout. Callers should still
// gate this on an interactive terminal; scripts, CI, and AI agents are handed the
// link instead.
func StepUpForSudo(ac *client.AlpaconClient, serverName string) error {
	return stepUpForSudo(ac, serverName, stepUpPollInterval, stepUpTimeout)
}

// stepUpForSudo takes its pacing as arguments, not package vars a test would
// overwrite: the poll runs beside a stdin goroutine, so a var written mid-suite races.
func stepUpForSudo(ac *client.AlpaconClient, serverName string, pollInterval, timeout time.Duration) error {
	// The location=cli link is what lets CheckMFACompletion observe the completion.
	stepUpURL, err := GetMFALinkByServerName(ac, serverName)
	if err != nil {
		return fmt.Errorf("failed to get the MFA step-up link: %w", err)
	}

	fmt.Fprintf(utils.TrackedStderr(), "\nsudo needs a recent MFA to proceed. Open this link to verify:\n%s\n", stepUpURL)
	fmt.Fprintf(utils.TrackedStderr(), "Press Enter to open it in your browser, or open the link manually.\n")

	// Open the browser on Enter without blocking the poll. The done guard makes a late
	// Enter a no-op, EOF on stdin just skips the auto-open, and the goroutine lives
	// until process exit if Enter never comes.
	done := make(chan struct{})
	defer close(done)
	go func() {
		if _, rerr := bufio.NewReader(os.Stdin).ReadString('\n'); rerr != nil {
			return
		}
		select {
		case <-done:
		default:
			utils.OpenBrowser(stepUpURL)
		}
	}()

	spinner := utils.NewSpinner("Waiting for MFA verification...")
	spinner.Start()

	// A fixed tick, as in the websh sudo listener: a person finishes MFA in a browser
	// inside one 60s window, so a widened tail would turn a half-second detection lag
	// into five and could miss a late completion. utils.NextPollTick paces for a
	// service token's quota, and no script or agent reaches a step-up.
	deadline := time.After(timeout)
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	// lastRefusal is the latest completion check's refusal, if any, so a timeout
	// still carries its hint.
	var lastRefusal error
	for {
		select {
		case <-deadline:
			spinner.Stop()
			timedOut := fmt.Sprintf("MFA step-up timed out after %v", timeout)
			// Only the refusal's hint goes with the timeout: its code would read
			// as that refusal to an MFA retry.
			return ac.AgentBlockOr(utils.HintOnly(timedOut, lastRefusal))
		case <-ticker.C:
			completed, cerr := CheckMFACompletion(ac)
			if utils.IsAgentBlocked(cerr) {
				spinner.Stop()
				return cerr
			}
			lastRefusal = nil
			if cerr != nil && utils.IsRefusalStatus(utils.HTTPStatusCode(cerr)) {
				lastRefusal = cerr
			}
			if cerr != nil || !completed {
				continue // The endpoint may lag the browser; keep polling.
			}
			spinner.Stop()
			if rerr := ac.RefreshToken(); rerr != nil {
				return fmt.Errorf(
					"failed to refresh token after MFA; run 'alpacon login' to re-authenticate: %w",
					rerr,
				)
			}
			return nil
		}
	}
}

// ErrMFAWaitTimedOut marks the timeout AwaitMFACompletion returns. The MFA may still complete
// after it, since the browser leg credits the client on its own, so a caller tells this apart
// from a refusal rather than reporting it as one.
var ErrMFAWaitTimedOut = errors.New("MFA verification timed out")

// mfaWaitTimeout is the timeout AwaitMFACompletion returns. It reads as its own message and
// carries the last refusal's hint, never its code or status, so it stays a timeout to anything
// that classifies errors.
type mfaWaitTimeout struct{ hinted error }

func (e *mfaWaitTimeout) Error() string   { return e.hinted.Error() }
func (e *mfaWaitTimeout) Unwrap() []error { return []error{ErrMFAWaitTimedOut, e.hinted} }

// AwaitMFACompletion polls the completion endpoint until it reports this client's MFA fresh, and
// returns nil then. The answer is a freshness check rather than a mark left by one link, so it can
// be true on the first poll when an earlier MFA is still fresh.
//
// The tick is fixed, as in the other MFA waits: a person is finishing MFA in a browser, and a
// widening gap would only add to how long they wait for the CLI to notice. A 429 stretches the
// next gap to its Retry-After within NextPollBackoff's cap and ends nothing. A failure the next
// poll may not repeat (no response, a 5xx, a 408) is ridden through at the same tick, or its
// Retry-After, up to MaxConsecutivePollFailures in a row; a 429 neither counts toward that run
// nor ends it. Any other failure is returned at once, since polling again cannot change it.
// The wait never runs past timeout: a poll that would start after it is never sent, and one
// still in flight when it passes is cancelled. Either way the wait returns an error that
// matches ErrMFAWaitTimedOut.
//
// Pacing is passed in rather than read from package variables, so a test sets its own without
// racing a parallel one.
func AwaitMFACompletion(ac *client.AlpaconClient, tick, timeout time.Duration) error {
	start := time.Now()
	ctx, cancel := context.WithDeadline(context.Background(), start.Add(timeout))
	defer cancel()
	throttle := utils.NewThrottleBudget(timeout)
	delay := tick
	failures := 0
	// lastRefusal is the latest refusal a poll got, so a timeout still carries its hint.
	var lastRefusal error
	timedOut := func() error {
		return ac.AgentBlockOr(&mfaWaitTimeout{hinted: utils.HintOnly(fmt.Sprintf("MFA verification timed out after %v", timeout), lastRefusal)})
	}
	for {
		if remaining := timeout - time.Since(start); delay > remaining {
			return timedOut()
		}
		time.Sleep(delay)

		completed, err := checkMFACompletion(ctx, ac)
		if ctx.Err() != nil {
			return timedOut()
		}
		status := utils.HTTPStatusCode(err)
		switch {
		case err == nil:
			if completed {
				return nil
			}
			lastRefusal = nil
			failures = 0
			delay = tick
			throttle.Reset()
		case status == http.StatusTooManyRequests:
			lastRefusal = err
			delay = max(tick, utils.NextPollBackoff(tick, 0, utils.RetryAfter(err)))
			throttle.WarnThrottled(delay)
		case utils.IsTransientRequestError(err):
			failures++
			if failures >= utils.MaxConsecutivePollFailures {
				return err
			}
			delay = max(tick, utils.NextPollBackoff(tick, 0, utils.RetryAfter(err)))
		default:
			return err
		}
	}
}

// GetWorkspaceSecurityMFALink uses location "cli" so the mfa-success page credits
// the MFA to this client, which is what the retried request is then checked against.
func GetWorkspaceSecurityMFALink(ac *client.AlpaconClient) (string, error) {
	return workspaceSecurityMFALink(context.Background(), ac)
}

func workspaceSecurityMFALink(ctx context.Context, ac *client.AlpaconClient) (string, error) {
	return fetchMFALink(ctx, ac, map[string]string{
		"location":  "cli",
		"workspace": ac.WorkspaceName,
	})
}

// GetMFALink scopes the link to one server. The workspace is the client's own,
// never caller-supplied: no link may name a workspace the request is not going to.
func GetMFALink(ac *client.AlpaconClient, serverID string) (string, error) {
	return mfaLink(context.Background(), ac, serverID)
}

func mfaLink(ctx context.Context, ac *client.AlpaconClient, serverID string) (string, error) {
	return fetchMFALink(ctx, ac, map[string]string{
		"location":  "cli",
		"server":    serverID,
		"workspace": ac.WorkspaceName,
	})
}

// requireWorkspace rejects a client that can name no workspace: every link carries one.
func requireWorkspace(ac *client.AlpaconClient) error {
	if ac.WorkspaceName == "" {
		return errors.New("no workspace name on the client; run 'alpacon login' first")
	}
	return nil
}

// fetchMFALink rejects an empty URL with ErrNoMFALink, so no caller shows or hands
// on a blank link. The workspace is checked first, or the link would name none.
func fetchMFALink(ctx context.Context, ac *client.AlpaconClient, params map[string]string) (string, error) {
	if err := requireWorkspace(ac); err != nil {
		return "", err
	}

	linkURL, err := utils.BuildURL(mfaURL, "", params)
	if err != nil {
		return "", err
	}
	responseBody, err := ac.SendGetRequestWithContext(ctx, linkURL)
	if err != nil {
		return "", fmt.Errorf("failed to get the MFA URL: %w", err)
	}

	var mfaResp mfaResponse
	if err := json.Unmarshal(responseBody, &mfaResp); err != nil {
		return "", fmt.Errorf("failed to parse MFA URL response: %w", err)
	}
	// The server answers 200 with no link once this client's MFA is already fresh.
	if mfaResp.MFAURL == "" {
		return "", fmt.Errorf("MFA URL is empty in server response: %w", ErrNoMFALink)
	}

	return mfaResp.MFAURL, nil
}

func isAgentLink(link string) bool {
	if len(link) > maxAgentLinkBytes {
		return false
	}
	parsed, err := url.Parse(link)
	return err == nil && parsed.Scheme == "https" && parsed.Hostname() != ""
}
