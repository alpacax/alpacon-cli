package acl

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/alpacax/alpacon-cli/api/acl"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const fileTokenID = "3f6c1b2a-4d5e-4f60-8a7b-9c0d1e2f3a4b"

// fileItem is a valid --file item with fields overridden; a nil value drops the
// field.
func fileItem(overrides map[string]any) map[string]any {
	item := map[string]any{"principal_id": fileTokenID, "command_pattern": "uptime", "username": "*", "server_ids": []string{}}
	for key, value := range overrides {
		if value == nil {
			delete(item, key)
			continue
		}
		item[key] = value
	}
	return item
}

func fileOf(t *testing.T, items ...map[string]any) []byte {
	t.Helper()
	data, err := json.Marshal(items)
	require.NoError(t, err)
	return data
}

func TestParseEntryFile(t *testing.T) {
	t.Parallel()
	data := fileOf(t,
		fileItem(map[string]any{"command_pattern": "  uptime ", "username": " * ", "groupname": " deploy "}),
		fileItem(map[string]any{
			"command_pattern": "df -h", "username": "root", "server_ids": []string{"6ba7b810-9dad-11d1-80b4-00c04fd430c8"},
			"expires_at": "2099-01-15T10:00:00Z", "enabled": false,
		}),
	)

	entries, err := parseEntryFile(data)

	require.NoError(t, err)
	assert.Equal(t, []entryDraft{
		{EntryRequest: acl.EntryRequest{PrincipalID: fileTokenID, CommandPattern: "uptime", Username: "*", Groupname: "deploy", ServerIDs: []string{}, Enabled: true}},
		{EntryRequest: acl.EntryRequest{PrincipalID: fileTokenID, CommandPattern: "df -h", Username: "root",
			ServerIDs: []string{"6ba7b810-9dad-11d1-80b4-00c04fd430c8"}, ExpiresAt: "2099-01-15T10:00:00Z", Enabled: false}},
	}, entries)
}

func TestParseEntryFile_AllowsTrailingWhitespace(t *testing.T) {
	t.Parallel()
	_, err := parseEntryFile(append(fileOf(t, fileItem(nil)), "\n\n"...))
	assert.NoError(t, err)
}

func TestParseEntryFile_NullUsername(t *testing.T) {
	t.Parallel()
	item := fileItem(nil)
	item["username"] = nil

	entries, err := parseEntryFile(fileOf(t, fileItem(nil), item))

	require.ErrorContains(t, err, "entry 1: username must be a string, not null")
	assert.Nil(t, entries)
	assert.True(t, utils.IsUsageError(err), "a null username must be a usage error: %v", err)
}

func TestParseEntryFile_NullGroupname(t *testing.T) {
	t.Parallel()
	item := fileItem(nil)
	item["groupname"] = nil

	entries, err := parseEntryFile(fileOf(t, fileItem(nil), item))

	require.ErrorContains(t, err, "entry 1: groupname must be a string, not null")
	assert.Nil(t, entries)
	assert.True(t, utils.IsUsageError(err), "a null groupname must be a usage error: %v", err)
}

func TestParseEntryFile_NonStringAccountFields(t *testing.T) {
	for _, tt := range []struct {
		name, field string
		value       any
	}{
		{name: "numeric username", field: "username", value: 42},
		{name: "object username", field: "username", value: map[string]any{}},
		{name: "numeric groupname", field: "groupname", value: 42},
		{name: "object groupname", field: "groupname", value: map[string]any{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			data := fileOf(t, fileItem(nil), fileItem(map[string]any{tt.field: tt.value}))
			entries, err := parseEntryFile(data)
			require.ErrorContains(t, err, "entry 1: "+tt.field+":")
			assert.Nil(t, entries)
			assert.True(t, utils.IsUsageError(err), "a non-string %s must be a usage error: %v", tt.field, err)

			file := t.TempDir() + "/entries.json"
			require.NoError(t, os.WriteFile(file, data, 0600))
			entryAddCmd := newEntryAddCmd(utils.Stdio)
			require.NoError(t, entryAddCmd.Flags().Parse([]string{"--file", file}))
			oldFormat := utils.OutputFormat
			utils.OutputFormat = utils.OutputFormatJSON
			t.Cleanup(func() { utils.OutputFormat = oldFormat })

			err = runEntryAdd(utils.Stdio, entryAddCmd, nil)
			var exitErr *utils.ExitError
			require.ErrorAs(t, err, &exitErr)
			assert.Equal(t, utils.ExitCodeUsageError, exitErr.Code)
			var stderr bytes.Buffer
			utils.FprintExitError(&stderr, exitErr)
			var envelope utils.JSONErrorEnvelope[map[string]any]
			require.NoError(t, json.Unmarshal(stderr.Bytes(), &envelope))
			assert.Equal(t, utils.ErrorCodeUsage, envelope.ErrorCode)
			assert.Equal(t, utils.ExitCodeUsageError, envelope.ExitCode)
			assert.Contains(t, envelope.Message, "entry 1: "+tt.field+":")
		})
	}
}

func TestParseEntryFile_Refusals(t *testing.T) {
	t.Parallel()
	valid := string(fileOf(t, fileItem(nil)))
	tests := []struct {
		name    string
		data    string
		wantErr string
	}{
		{name: "not an array", data: `{"command_pattern": "uptime"}`, wantErr: "JSON array"},
		{name: "empty array", data: `[]`, wantErr: "no entries"},
		{name: "misspelled field", data: string(fileOf(t, fileItem(map[string]any{"server_id": []string{"x"}}))), wantErr: "server_id"},
		{name: "trailing data", data: valid + ` {"unexpected": true}`, wantErr: "continues after it"},
		{name: "second array", data: `[] ` + valid, wantErr: "continues after it"},
		{name: "personal API token", data: string(fileOf(t, fileItem(map[string]any{"principal_type": "api_token"}))), wantErr: "entry 0: principal_type"},
		{name: "other principal type", data: string(fileOf(t, fileItem(map[string]any{"principal_type": "user"}))), wantErr: "entry 0: principal_type"},
		{name: "principal id missing", data: string(fileOf(t, fileItem(map[string]any{"principal_id": nil}))), wantErr: "entry 0: principal_id"},
		{name: "principal id not an id", data: string(fileOf(t, fileItem(map[string]any{"principal_id": "deploy-bot"}))), wantErr: "entry 0: principal_id"},
		{name: "blank command", data: string(fileOf(t, fileItem(map[string]any{"command_pattern": "  "}))), wantErr: "entry 0: command_pattern"},
		{name: "server ids omitted", data: string(fileOf(t, fileItem(map[string]any{"server_ids": nil}))), wantErr: "entry 0: server_ids is required"},
		{name: "server ids null", data: strings.Replace(valid, `"server_ids":[]`, `"server_ids":null`, 1), wantErr: "entry 0: server_ids is required"},
		{name: "empty server id", data: string(fileOf(t, fileItem(map[string]any{"server_ids": []string{""}}))), wantErr: "entry 0: a server value is empty"},
		{name: "expiry in the past", data: string(fileOf(t, fileItem(map[string]any{"expires_at": "2001-01-01T00:00:00Z"}))), wantErr: "entry 0: --expires-at 2001-01-01T00:00:00Z is not in the future"},
		{name: "unreadable expiry", data: string(fileOf(t, fileItem(map[string]any{"expires_at": "tomorrow"}))), wantErr: "entry 0: --expires-at must be an RFC 3339 time"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := parseEntryFile([]byte(tt.data))
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestPartitionServerRefs(t *testing.T) {
	t.Parallel()
	ids, names, err := partitionServerRefs([]string{"web-01", " 6ba7b810-9dad-11d1-80b4-00c04fd430c8 ", "web-02"})

	require.NoError(t, err)
	assert.Equal(t, []string{"6ba7b810-9dad-11d1-80b4-00c04fd430c8"}, ids)
	assert.Equal(t, []string{"web-01", "web-02"}, names)
}

// An empty scope means every server, so a stray empty value must not be read
// as "leave --server out".
func TestValidateServerRefs_RefusesAnEmptyValue(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		given bool
		refs  []string
	}{
		{name: "explicit empty flag", given: true, refs: nil},
		{name: "trailing comma", given: true, refs: []string{"web-01", ""}},
		{name: "blank component", given: true, refs: []string{"  "}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.ErrorIs(t, validateServerRefs(tt.given, tt.refs), errEmptyServerScope)
		})
	}
	require.NoError(t, validateServerRefs(false, nil), "leaving --server out covers every server on purpose")
	require.NoError(t, validateServerRefs(true, []string{"web-01"}))
}

// What cobra hands over for the shapes a person types: an explicit empty value
// arrives as no values with the flag marked changed, a stray comma as an empty
// component. Both have to reach the refusal.
func TestEntryAdd_ServerFlagEmptyShapesAreRefused(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"--server", ""}, {"--server", "web-01,"}, {"--server=,"}} {
		cmd := newEntryAddCmd(utils.Stdio)

		require.NoError(t, cmd.Flags().Parse(args))
		refs, err := cmd.Flags().GetStringSlice("server")
		require.NoError(t, err)
		assert.Error(t, validateServerRefs(cmd.Flags().Changed("server"), refs), "args %q", args)
	}
}

func TestValidateExpiry(t *testing.T) {
	orig := now
	t.Cleanup(func() { now = orig })
	now = func() time.Time { return time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC) }

	require.NoError(t, validateExpiry(""))
	require.NoError(t, validateExpiry("2027-01-15T10:00:00+09:00"))
	require.ErrorContains(t, validateExpiry("2027-01-15"), "RFC 3339")
	require.ErrorContains(t, validateExpiry("2026-10-26T12:00:00Z"), "not in the future", "now is not in the future either")
	assert.ErrorContains(t, validateExpiry("2026-10-25T12:00:00Z"), "not in the future")
}

func TestWorkspaceNames_FetchesOnlyWhatTheEntriesNeed(t *testing.T) {
	tests := []struct {
		name      string
		entries   []acl.EntryResponse
		wantPaths []string
	}{
		{name: "no entries", entries: nil, wantPaths: nil},
		{name: "only unscoped entries", entries: []acl.EntryResponse{{PrincipalType: "service_token", PrincipalID: fileTokenID}},
			wantPaths: []string{"/api/auth/service-tokens/tokens/"}},
		{name: "only a legacy api_token entry with servers", entries: []acl.EntryResponse{{PrincipalType: "api_token", ServerIDs: []string{"s1"}}},
			wantPaths: []string{"/api/servers/servers/"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var paths []string
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths = append(paths, r.URL.Path)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"count": 0, "next": null, "results": []}`))
			}))
			defer ts.Close()
			installSeams(t, &sessionSeams{})
			newWorkspaceClient = func() (*client.AlpaconClient, error) {
				return &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}, nil
			}
			session := &ledgerSession{workspaceURL: ts.URL}

			session.workspaceNames(tt.entries)

			assert.Equal(t, tt.wantPaths, paths)
		})
	}
}

// Serial: it captures stderr.
func TestWorkspaceNames_WarnsOnlyWhenTheAgentIsBlocked(t *testing.T) {
	entries := []acl.EntryResponse{{PrincipalType: "api_token", ServerIDs: []string{"s1"}}}
	for _, body := range []string{testutil.AgentBlockedBody, testutil.OtherForbiddenBodies["detail only"]} {
		session := &ledgerSession{workspace: &client.AlpaconClient{BaseURL: testutil.StubBaseURL, HTTPClient: testutil.StubClient(func(*http.Request) (int, string) {
			return http.StatusForbidden, body
		})}, workspaceURL: testutil.StubBaseURL}

		_, stderr := testutil.CaptureOutput(t, func() { session.workspaceNames(entries) })

		if body == testutil.AgentBlockedBody {
			assert.Equal(t, 1, strings.Count(stderr, testutil.AgentBlockedHint), stderr)
		} else {
			assert.Empty(t, stderr)
		}
	}
}

func TestParseEntryFile_DefaultApplicationAccount(t *testing.T) {
	t.Parallel()
	entries, err := parseEntryFile(fileOf(t, fileItem(map[string]any{"username": nil})))
	require.NoError(t, err)
	assert.Empty(t, entries[0].Username)
	assert.True(t, entries[0].usernameOmitted, "an absent username must default to the application account")
}

func TestEntryRemove_RequiresConfirmationInProcess(t *testing.T) {
	stdin, err := os.CreateTemp(t.TempDir(), "stdin")
	require.NoError(t, err)
	previousStdin := os.Stdin
	os.Stdin = stdin
	t.Cleanup(func() { os.Stdin = previousStdin; _ = stdin.Close() })
	for _, count := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d entries", count), func(t *testing.T) {
			args := []string{"550e8400-e29b-41d4-a716-446655440000", "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47"}[:count]
			previous := utils.OutputFormat
			utils.OutputFormat = utils.OutputFormatJSON
			t.Cleanup(func() { utils.OutputFormat = previous })

			entryRemoveCmd := newEntryRemoveCmd(utils.Stdio)
			err := entryRemoveCmd.RunE(entryRemoveCmd, args)

			var exitErr *utils.ExitError
			require.ErrorAs(t, err, &exitErr)
			assert.Equal(t, utils.ExitCodeUsageError, exitErr.Code)
			var output bytes.Buffer
			utils.FprintExitError(&output, exitErr)
			var envelope utils.JSONErrorEnvelope[map[string]any]
			require.NoError(t, json.Unmarshal(output.Bytes(), &envelope))
			assert.Equal(t, utils.ErrorCodeConfirmationRequired, envelope.ErrorCode)
		})
	}
}

func TestAdminRevoke_RequiresConfirmationBeforeDeleting(t *testing.T) {
	installSeams(t, &sessionSeams{cfg: loggedIn("cached"), env: ledgerEnv()})
	deleted := false
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/acl/me/":
			_, _ = fmt.Fprint(w, adminOfWorkspace)
		case "/api/acl/admins/":
			_, _ = fmt.Fprint(w, `{"count":1,"results":[{"id":"550e8400-e29b-41d4-a716-446655440000","subject":"alice"}]}`)
		default:
			deleted = r.Method == http.MethodDelete
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	t.Setenv(client.SignerURLEnvVar, ts.URL)
	stdin, err := os.CreateTemp(t.TempDir(), "stdin")
	require.NoError(t, err)
	previousStdin, previousFormat := os.Stdin, utils.OutputFormat
	os.Stdin, utils.OutputFormat = stdin, utils.OutputFormatJSON
	t.Cleanup(func() { os.Stdin, utils.OutputFormat = previousStdin, previousFormat; _ = stdin.Close() })

	adminRevokeCmd := newAdminRevokeCmd(utils.Stdio)
	err = adminRevokeCmd.RunE(adminRevokeCmd, []string{"alice"})

	var exitErr *utils.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, utils.ExitCodeUsageError, exitErr.Code)
	assert.False(t, deleted, "confirmation must precede the delete request")
	var output bytes.Buffer
	utils.FprintExitError(&output, exitErr)
	var envelope utils.JSONErrorEnvelope[map[string]any]
	require.NoError(t, json.Unmarshal(output.Bytes(), &envelope))
	assert.Equal(t, utils.ErrorCodeConfirmationRequired, envelope.ErrorCode)
}
