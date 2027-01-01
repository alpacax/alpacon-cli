package auth

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/alpacax/alpacon-cli/api"
	"github.com/alpacax/alpacon-cli/client"

	"github.com/alpacax/alpacon-cli/config"
	"github.com/alpacax/alpacon-cli/pkg/aiagent"
	"github.com/alpacax/alpacon-cli/pkg/httpclient"
	"github.com/alpacax/alpacon-cli/utils"
)

const (
	loginURL       = "/api/auth/login/"
	logoutURL      = "/api/auth/logout/"
	tokenURL       = "/api/auth/tokens/"
	tokenScopesURL = "/api/auth/tokens/scopes/"
	statusURL      = "/api/status/"
	whoamiURL      = "/api/auth/whoami/"

	// Only the error code is read, so an oversized error body is cut off here.
	maxErrorBody = 64 << 10
)

// GetWhoami fetches the caller's identity; a 404 means the endpoint is absent (old server).
func GetWhoami(ac *client.AlpaconClient) (*WhoamiResponse, error) {
	body, err := ac.SendGetRequest(whoamiURL)
	if err != nil {
		return nil, err
	}

	var resp WhoamiResponse
	if err = json.Unmarshal(body, &resp); err != nil {
		return nil, err
	}
	// Fail closed: a 200 without a principal_type is a malformed identity response.
	if resp.PrincipalType == "" {
		return nil, errors.New("whoami response missing principal_type")
	}
	return &resp, nil
}

func LoginAndSaveCredentials(loginReq *LoginRequest, token string, insecure bool) error {
	httpClient := httpclient.New(insecure)

	workspaceName, baseDomain := loginTargetMetadata(loginReq)

	if token != "" {
		alpaconClient := &client.AlpaconClient{
			HTTPClient:    httpClient,
			BaseURL:       loginReq.WorkspaceURL,
			WorkspaceName: workspaceName,
			Token:         token,
			UserAgent:     utils.GetUserAgent(),
		}

		_, err := alpaconClient.SendGetRequest(statusURL)
		if err != nil {
			return err
		}

		err = config.CreateConfig(loginReq.WorkspaceURL, workspaceName, token, "", "", "", baseDomain, 0, insecure)
		if err != nil {
			return err
		}

		return nil
	}

	workspaceURL := loginReq.WorkspaceURL

	reqBody, err := json.Marshal(loginReq)
	if err != nil {
		return err
	}

	resp, err := postLogin(httpClient, workspaceURL, reqBody)
	if err != nil {
		return utils.WithRedirectStatus(err, resp)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < http.StatusOK || resp.StatusCode > http.StatusFound {
		return newLoginStatusError(resp)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}

	var loginResponse LoginResponse
	err = json.Unmarshal(body, &loginResponse)
	if err != nil {
		return err
	}

	if loginResponse.Token == "" { // saving it would replace a working login with none
		return errors.New("the server accepted the login but returned no token")
	}

	err = config.CreateConfig(workspaceURL, workspaceName, loginResponse.Token, loginResponse.ExpiresAt, "", "", baseDomain, 0, insecure)
	if err != nil {
		return err
	}

	return nil
}

func postLogin(httpClient *http.Client, workspaceURL string, reqBody []byte) (*http.Response, error) {
	apiURL, err := utils.BuildURL(workspaceURL, loginURL, nil)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequest(http.MethodPost, apiURL, bytes.NewBuffer(reqBody))
	if err != nil {
		return nil, err
	}

	httpReq.Header.Add("Content-Type", "application/json")
	httpReq.Header.Set("User-Agent", utils.GetUserAgent())
	aiagent.FromEnvironment().SetHeaders(httpReq.Header)

	return httpClient.Do(httpReq)
}

// loginStatusError keeps the status and the server's error code of a refused
// login so callers can tell an outage (503) from a rejection.
type loginStatusError struct {
	status     string
	statusCode int
	code       string
	hint       string
}

func (e *loginStatusError) Error() string       { return "response status: " + e.status }
func (e *loginStatusError) HTTPStatusCode() int { return e.statusCode }
func (e *loginStatusError) ErrorCode() string   { return e.code }
func (e *loginStatusError) ErrorSource() string { return "" }
func (e *loginStatusError) ErrorHint() string   { return e.hint }

func newLoginStatusError(resp *http.Response) error {
	e := &loginStatusError{status: resp.Status, statusCode: resp.StatusCode}
	if body, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody)); err == nil {
		var parsed utils.ErrorResponse
		if json.Unmarshal(body, &parsed) == nil {
			e.code = parsed.Code
			e.hint = utils.ParseRefusalHint(body, resp.StatusCode)
		}
	}
	return e
}

func loginTargetMetadata(loginReq *LoginRequest) (workspaceName, baseDomain string) {
	workspaceName = strings.TrimSpace(loginReq.WorkspaceName)
	if workspaceName == "" {
		workspaceName = utils.ExtractWorkspaceName(loginReq.WorkspaceURL)
	}

	baseDomain = strings.TrimSpace(loginReq.BaseDomain)
	if baseDomain == "" {
		baseDomain = utils.ExtractBaseDomain(loginReq.WorkspaceURL)
	}
	return workspaceName, baseDomain
}

func CreateAPIToken(ac *client.AlpaconClient, tokenRequest APITokenRequest) (string, error) {
	resp, err := ac.SendPostRequest(tokenURL, tokenRequest)
	if err != nil {
		return "", err
	}

	var response APITokenResponse
	if err = json.Unmarshal(resp, &response); err != nil {
		return "", err
	}

	return response.Key, nil
}

func GetAPITokenList(ac *client.AlpaconClient) ([]APITokenAttributes, error) {
	tokens, err := api.FetchAllPages[APITokenResponse](ac, tokenURL, nil)
	if err != nil {
		return nil, err
	}

	var tokenList []APITokenAttributes
	for _, token := range tokens {
		tokenList = append(tokenList, APITokenAttributes{
			ID:        token.ID,
			Name:      token.Name,
			Enabled:   token.Enabled,
			UpdatedAt: utils.RelativeTime(token.UpdatedAt),
			ExpiresAt: utils.RelativeTime(token.ExpiresAt),
			Scopes:    strings.Join(token.Scopes, ", "),
		})
	}
	return tokenList, nil
}

func GetAPITokenIDByName(ac *client.AlpaconClient, tokenName string) (string, error) {
	result, err := api.ResolveByName[APITokenResponse](ac, api.ResolveByNameOptions{
		Endpoint:    tokenURL,
		FilterKey:   "name",
		Name:        tokenName,
		BlankMsg:    "token name is required",
		NotFoundMsg: "no token found with the given name",
	})
	if err != nil {
		return "", err
	}

	pathID, err := api.RequireResponseID(result.ID, "API token")
	if err != nil {
		return "", err
	}
	return pathID.String(), nil
}

func ResolveTokenID(ac *client.AlpaconClient, nameOrID string) (string, error) {
	nameOrID = strings.TrimSpace(nameOrID)
	if utils.IsUUID(nameOrID) {
		return nameOrID, nil
	}
	return GetAPITokenIDByName(ac, nameOrID)
}

func DeleteAPIToken(ac *client.AlpaconClient, tokenID string) error {
	pathID, err := api.RequireID(tokenID, "API token")
	if err != nil {
		return err
	}
	_, err = ac.SendDeleteRequest(api.IDURL(tokenURL, pathID, "", nil))
	if err != nil {
		return err
	}

	return nil
}

func DuplicateAPIToken(ac *client.AlpaconClient, tokenID, name string) (string, error) {
	pathID, err := api.RequireID(tokenID, "API token")
	if err != nil {
		return "", err
	}
	url := api.IDURL(tokenURL, pathID, "duplicate", nil)
	req := APITokenDuplicateRequest{Name: name}
	resp, err := ac.SendPostRequest(url, req)
	if err != nil {
		return "", err
	}

	var response APITokenResponse
	if err = json.Unmarshal(resp, &response); err != nil {
		return "", err
	}

	return response.Key, nil
}

func GetTokenScopes(ac *client.AlpaconClient) ([]TokenScopeAttributes, error) {
	resp, err := ac.SendGetRequest(tokenScopesURL)
	if err != nil {
		return nil, err
	}

	var response TokenScopesResponse
	if err = json.Unmarshal(resp, &response); err != nil {
		return nil, err
	}

	var result []TokenScopeAttributes
	for _, w := range response.Wildcards {
		result = append(result, TokenScopeAttributes{
			Name:    w,
			Actions: "",
			ACL:     "",
		})
	}
	for _, r := range response.Resources {
		result = append(result, TokenScopeAttributes{
			Name:    r.Name,
			Actions: strings.Join(r.Actions, ", "),
			ACL:     strings.Join(r.ACL, ", "),
		})
	}
	return result, nil
}

func Logout(ac *client.AlpaconClient) error {
	if _, err := ac.SendPostRequest(logoutURL, nil); err != nil {
		return fmt.Errorf("failed to send post request: %w", err)
	}
	return nil
}
