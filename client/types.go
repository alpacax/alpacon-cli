package client

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/alpacax/alpacon-cli/config"
)

type AlpaconClient struct {
	HTTPClient    *http.Client
	BaseURL       string
	WorkspaceName string // the workspace BaseURL points at; config can be rewritten mid-flight
	BaseDomain    string // loaded with BaseURL, so console links use the same workspace identity
	Token         string
	accessToken   string
	Privileges    string
	Username      string
	UserAgent     string
	// Insecure records that this workspace was configured to skip TLS
	// verification, so a credential written for another client (a kubeconfig)
	// can say the same instead of failing where this client succeeds.
	Insecure bool
	// noRenewal skips the refresh-token renewal on a 401: it mints a workspace-
	// audience token, which a client for another audience (the signer) cannot use.
	noRenewal bool
	// dropsRefusalNext clears a refusal's "next": it names a path on this host,
	// and the `alpacon api` action that renders it reads the workspace instead.
	dropsRefusalNext bool

	// tokenMu guards accessToken, which sendRequest renews mid-flight. Unexporting
	// the field keeps other packages out, token_boundary_test.go keeps this one out.
	tokenMu sync.Mutex
	// refreshMu serializes the refresh-token grant so one expiry costs one round trip. The grant
	// has no timeout (no HTTP client on that path sets one), so it never runs under tokenMu,
	// which every request takes.
	refreshMu sync.Mutex
	// failedGrants counts failed grants, so a request that waited behind one shares its result.
	failedGrants atomic.Int64
	// login pins the identity across refreshes, including rotations on disk.
	login    *config.Config
	loadOnce sync.Once
	loadErr  error

	// agentBlock is the first refusal of a blocked AI agent; every later request returns it unsent.
	agentBlock atomic.Pointer[error]
	// untilBlocked ends once agentBlock is set. Reach it through blockContext, which makes it.
	untilBlocked     context.Context
	endUntilBlocked  context.CancelFunc
	untilBlockedOnce sync.Once
}

type RawResponse struct {
	// WriteRequest includes the GET that starts an upload.
	WriteRequest bool `json:"-"`

	Status     string
	StatusCode int
	Proto      string
	Header     http.Header
	Body       []byte

	// OutcomeUnknown is set when this response does not answer a sent write: a redirect left unfollowed,
	// or a non-2xx answer from the address the write was redirected to.
	OutcomeUnknown bool
}

type CurrentUserResponse struct {
	Username    string `json:"username"`
	IsStaff     bool   `json:"is_staff"`
	IsSuperuser bool   `json:"is_superuser"`
}
