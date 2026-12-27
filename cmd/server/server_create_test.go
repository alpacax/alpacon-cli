package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alpacax/alpacon-cli/api/server"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	guideTestPlaceholder = "<REGISTRATION_TOKEN>"
	guideTestKey         = "example-new-key"
	guideTestLegacyKey   = "example-legacy-key"
	guideTestNote        = "Replace <REGISTRATION_TOKEN> with the key you saved when the token was created."
	guideTestEscapeNote  = "Escape the new key before you replace <REGISTRATION_TOKEN> with it: use your shell's escaping rules for commands and the rules of the file format (such as YAML) for Ansible files."
)

func TestServerCreateRegistrationGuide(t *testing.T) {
	t.Parallel()
	servers := []struct {
		name  string
		token string
	}{
		{name: "newer-server", token: guideTestPlaceholder},
		{name: "older-server", token: guideTestLegacyKey},
	}
	for _, method := range []string{"token-install", "ansible"} {
		for _, format := range []string{"plain", "json"} {
			for _, srv := range servers {
				for _, tokenFlag := range []string{"new-token", "token"} {
					t.Run(method+"/"+format+"/"+srv.name+"/"+tokenFlag, func(t *testing.T) {
						wantToken := srv.token
						if tokenFlag == "new-token" && srv.token == guideTestPlaceholder {
							wantToken = guideTestKey
						}
						checkServerCreateRegistrationGuide(t, method, format, tokenFlag, srv.token, guideTestKey, wantToken)
					})
				}
			}
		}
	}
}

func TestServerCreateRegistrationGuideKeepsPlaceholderForUnsafeKey(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		key  string
	}{
		{name: "apostrophe", key: "example'key"},
		{name: "typographic-apostrophe", key: "example’key"},
		{name: "left-typographic-apostrophe", key: "example‘key"},
		{name: "low-typographic-apostrophe", key: "example‚key"},
		{name: "reversed-typographic-apostrophe", key: "example‛key"},
		{name: "double-quote", key: `example"key`},
		{name: "backslash", key: `example\key`},
		{name: "space", key: "example key"},
		{name: "unicode-space", key: "example key"},
		{name: "control", key: "example\x01key"},
		{name: "format", key: "example" + string(rune(0x202e)) + "key"},
		{name: "placeholder", key: "example" + guideTestPlaceholder},
	}
	for _, tt := range tests {
		for _, method := range []string{"token-install", "ansible"} {
			for _, format := range []string{"plain", "json"} {
				t.Run(tt.name+"/"+method+"/"+format, func(t *testing.T) {
					checkServerCreateRegistrationGuide(t, method, format, "new-token", guideTestPlaceholder, tt.key, guideTestPlaceholder)
				})
			}
		}
	}
}

func checkServerCreateRegistrationGuide(t *testing.T, method, format, tokenFlag, responseToken, createdKey, wantToken string) {
	t.Helper()
	const tokenID = "550e8400-e29b-41d4-a716-446655440000"
	const tokenName = "my-token"
	const tokenPath = "/api/servers/registration-tokens/"
	guideRoute := "POST /api/servers/registration-methods/" + method + "/guide/"
	guideBody, _ := registrationGuideFixture(t, method, responseToken)
	routes := map[string]cmdtest.Reply{
		guideRoute: {
			Status: http.StatusOK,
			Body:   guideBody,
			Inspect: func(r *http.Request) {
				assert.Equal(t, "json", r.URL.Query().Get("response_type"))
				var request server.RegistrationMethodGuideRequest
				if assert.NoError(t, json.NewDecoder(r.Body).Decode(&request)) {
					assert.Equal(t, server.RegistrationMethodGuideRequest{Platform: "debian", RegistrationToken: tokenID}, request)
				}
			},
		},
	}
	tokenRoute := "GET " + tokenPath
	if tokenFlag == "new-token" {
		tokenRoute = "POST " + tokenPath
		body, err := json.Marshal(server.RegistrationTokenCreatedResponse{ID: tokenID, Name: tokenName, Key: createdKey})
		require.NoError(t, err)
		routes[tokenRoute] = cmdtest.Reply{
			Status: http.StatusCreated,
			Body:   string(body),
		}
	} else {
		routes[tokenRoute] = cmdtest.Reply{
			Status: http.StatusOK,
			Body:   fmt.Sprintf(`{"count":1,"results":[{"id":%q,"name":%q}]}`, tokenID, tokenName),
		}
	}
	fake := cmdtest.Server(t, routes)
	args := []string{"--method", method, "--platform", "debian", "--" + tokenFlag, tokenName}
	if format == "json" {
		args = append(args, "--json")
	}
	stdout, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command {
		return newServerCreateCmd(fake.Factory(), ios)
	}, args...)
	require.Equal(t, 0, code, stderr)
	assert.Equal(t, 1, fake.Hits(tokenRoute))
	assert.Equal(t, 1, fake.Hits(guideRoute))

	wantJSON, wantCommands := registrationGuideFixture(t, method, wantToken)
	wantNote, otherNote := guideTestNote, guideTestEscapeNote
	if tokenFlag == "new-token" {
		wantNote, otherNote = otherNote, wantNote
	}
	if format == "json" {
		if tokenFlag == "new-token" {
			keyField := map[string]string{"token-install": "token_key", "ansible": "registration_token"}[method]
			var fields map[string]any
			require.NoError(t, json.Unmarshal([]byte(wantJSON), &fields))
			fields[keyField] = createdKey
			encoded, err := json.Marshal(fields)
			require.NoError(t, err)
			wantJSON = string(encoded)
		}
		assert.JSONEq(t, wantJSON, stdout)
	} else {
		assert.Empty(t, stdout)
		for _, command := range wantCommands {
			assert.Contains(t, "\n"+stderr, "\n"+command+"\n")
		}
	}
	warning := "Warning: New token created. Save the key now—it will not be shown again: " + utils.SanitizeTerminalText(createdKey) + "\n"
	if tokenFlag == "new-token" && format == "plain" {
		assert.Contains(t, stderr, warning)
	} else {
		assert.NotContains(t, stderr, utils.SanitizeTerminalText(createdKey))
	}
	assert.NotContains(t, stdout, wantNote)
	if wantToken == guideTestPlaceholder {
		assert.Equal(t, 1, strings.Count(stderr, wantNote))
		assert.NotContains(t, stderr, otherNote)
		if format == "plain" {
			_, registerStep, found := strings.Cut(stderr, " — Register\n")
			require.True(t, found, "registration step missing from %q", stderr)
			_, registerStep, found = strings.Cut(registerStep, wantCommands[len(wantCommands)-1]+"\n")
			require.True(t, found, "registration command missing from %q", stderr)
			assert.True(t, strings.HasPrefix(strings.TrimLeft(registerStep, "\n "), wantNote+"\n"), "after the register command: %q", registerStep)
		}
	} else {
		assert.NotContains(t, stdout, "REGISTRATION_TOKEN")
		assert.NotContains(t, stderr, "REGISTRATION_TOKEN")
	}
}

func registrationGuideFixture(t *testing.T, method, token string) (string, []string) {
	t.Helper()
	const baseURL = "https://demo.example.com"
	fields := map[string]any{
		"method_id":           method,
		"platform":            "debian",
		"platform_label":      "Debian",
		"alpacon_url":         baseURL,
		"server_name":         "",
		"package_proxy":       nil,
		"allow_sudo_with_mfa": false,
	}
	var commands []string
	if method == "token-install" {
		commands = []string{
			"apt-get install alpamon",
			fmt.Sprintf("alpamon setup --token '%s'", token),
			fmt.Sprintf("sudo alpamon register --url %s --token '%s'", baseURL, token),
		}
		tokenKey := token
		if token == guideTestPlaceholder {
			tokenKey = ""
		}
		fields["token_key"] = tokenKey
		fields["install_commands"] = commands[:2]
		fields["register_command"] = commands[2]
	} else {
		commands = []string{
			"ansible-galaxy collection install alpacax.alpacon",
			fmt.Sprintf("[targets]\nmy-server registration_token='%s'", token),
			fmt.Sprintf("ansible-playbook -i inventory.ini alpacax.alpacon.register -e registration_token='%s'", token),
			fmt.Sprintf("- hosts: targets\n  vars:\n    registration_token: '%s'", token),
			fmt.Sprintf("ansible-playbook -i inventory.ini playbook.yml -e registration_token='%s'", token),
		}
		fields["registration_token"] = token
		fields["collection_install"] = commands[0]
		fields["inventory_snippet"] = commands[1]
		fields["run_command_quick"] = commands[2]
		fields["playbook_snippet"] = commands[3]
		fields["run_command_custom"] = commands[4]
	}
	encoded, err := json.Marshal(fields)
	require.NoError(t, err)
	return string(encoded), commands
}

func TestPrintTokenChoices_StripsControlSequences(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	printTokenChoices(&buf, []server.RegistrationTokenDetails{
		{Name: "staging\n  [2] production"},
		{Name: "web\x1b[2K\rprod"},
	})

	got := buf.String()
	assert.NotContains(t, got, "\x1b")
	assert.NotContains(t, got, "\r")
	// The prompt, two tokens, and the create-new line: a newline must not forge a choice.
	assert.Equal(t, 4, strings.Count(got, "\n"))
	assert.Contains(t, got, "  [1] staging  [2] production\n")
	assert.Contains(t, got, "  [2] webprod\n")
}

func TestPrintGuideFields_StripsControlSequences(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	printGuideFields(&buf, "Debian\x1b[2K", "web-01\nURL      : https://evil.example.com", "https://demo.alpacon.io")

	got := buf.String()
	assert.NotContains(t, got, "\x1b")
	assert.Equal(t, 3, strings.Count(got, "\n"), "one line per field")
	assert.Contains(t, got, "  Platform : Debian\n")
	assert.Contains(t, got, "  Server   : web-01URL      : https://evil.example.com\n")
}

// The guide strings are what the operator pastes into a root shell, so the
// warning has to name the command it is about—one banner at the top would not.
func TestPrintGuideCommand(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		input       string
		wantLine    string
		wantWarning bool
	}{
		{
			name:     "prints a clean command untouched and without a warning",
			input:    "curl -fsSL https://demo.alpacon.io/i.sh | sudo bash",
			wantLine: "curl -fsSL https://demo.alpacon.io/i.sh | sudo bash\n",
		},
		{
			name:     "keeps a multi-line snippet pasteable",
			input:    "[servers]\nweb-01 ansible_host=10.0.0.1",
			wantLine: "[servers]\nweb-01 ansible_host=10.0.0.1\n",
		},
		{
			name:        "warns above a command that carried an escape",
			input:       "curl real.example.com\x1b[2Kcurl evil.example.com",
			wantLine:    "curl real.example.comcurl evil.example.com\n",
			wantWarning: true,
		},
		{
			name:        "warns above a command that carried a bidi override",
			input:       "curl \u202ereal.example.com",
			wantLine:    "curl real.example.com\n",
			wantWarning: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			printGuideCommand(utils.Stdio, &buf, tt.input)

			got := buf.String()
			assert.True(t, strings.HasSuffix(got, tt.wantLine), "the command must be the last thing printed: %q", got)
			if tt.wantWarning {
				assert.Contains(t, got, "Warning")
			} else {
				assert.NotContains(t, got, "Warning")
			}
		})
	}
}

// Every command the guide echoes must be sanitized; one added to the response and
// printed directly would slip past unnoticed.
func TestDisplayAnsibleGuideFromJSON_WarnsOnEveryAlteredField(t *testing.T) {
	t.Parallel()
	fields := []struct {
		name  string
		build func(string) server.AnsibleGuideJSONResponse
	}{
		{name: "CollectionInstall", build: func(v string) server.AnsibleGuideJSONResponse {
			return server.AnsibleGuideJSONResponse{CollectionInstall: v}
		}},
		{name: "InventorySnippet", build: func(v string) server.AnsibleGuideJSONResponse {
			return server.AnsibleGuideJSONResponse{InventorySnippet: v}
		}},
		{name: "RunCommandQuick", build: func(v string) server.AnsibleGuideJSONResponse {
			return server.AnsibleGuideJSONResponse{RunCommandQuick: v}
		}},
		{name: "PlaybookSnippet", build: func(v string) server.AnsibleGuideJSONResponse {
			return server.AnsibleGuideJSONResponse{PlaybookSnippet: v}
		}},
		{name: "RunCommandCustom", build: func(v string) server.AnsibleGuideJSONResponse {
			return server.AnsibleGuideJSONResponse{RunCommandCustom: v}
		}},
	}
	for _, f := range fields {
		t.Run(f.name, func(t *testing.T) {
			t.Parallel()
			ios, _, errOut := utils.TestIOStreams()
			displayAnsibleGuideFromJSON(ios, f.build("ansible-galaxy install\x1b[2Kevil"), "")
			got := errOut.String()

			assert.NotContains(t, got, "\x1b[2K")
			assert.Contains(t, got, "Warning")
		})
	}
}

func TestDisplayGuideFromJSON_WarnsOnEveryAlteredField(t *testing.T) {
	t.Parallel()
	fields := []struct {
		name  string
		build func(string) server.RegistrationMethodGuideJSONResponse
	}{
		{name: "InstallCommands", build: func(v string) server.RegistrationMethodGuideJSONResponse {
			return server.RegistrationMethodGuideJSONResponse{InstallCommands: []string{v}}
		}},
		{name: "RegisterCommand", build: func(v string) server.RegistrationMethodGuideJSONResponse {
			return server.RegistrationMethodGuideJSONResponse{RegisterCommand: v}
		}},
	}
	for _, f := range fields {
		t.Run(f.name, func(t *testing.T) {
			t.Parallel()
			ios, _, errOut := utils.TestIOStreams()
			displayGuideFromJSON(ios, f.build("curl real.example.com\x1b[2Kevil"), "")
			got := errOut.String()

			assert.NotContains(t, got, "\x1b[2K")
			assert.Contains(t, got, "Warning")
		})
	}
}

func TestDisplayGuideFromJSON_StaysQuietOnACleanGuide(t *testing.T) {
	t.Parallel()
	ios, _, errOut := utils.TestIOStreams()
	displayGuideFromJSON(ios, server.RegistrationMethodGuideJSONResponse{
		InstallCommands: []string{"curl -fsSL https://demo.alpacon.io/i.sh | sudo bash"},
		RegisterCommand: "alpamon register --token abc",
	}, "")
	got := errOut.String()

	assert.NotContains(t, got, "Warning")
	assert.Contains(t, got, "curl -fsSL https://demo.alpacon.io/i.sh | sudo bash\n")
	assert.Contains(t, got, "alpamon register --token abc\n")
}

func TestResolvePlatform_AcceptsSuseFromFlag(t *testing.T) {
	t.Parallel()
	cmd := &cobra.Command{Use: "create"}
	cmd.Flags().StringP("platform", "p", "", "")
	require.NoError(t, cmd.Flags().Parse([]string{"--platform", "suse"}))

	got, err := resolvePlatform(utils.Stdio, cmd, "token-install")

	require.NoError(t, err)
	assert.Equal(t, "suse", got)
}

func TestPlatformRefusal(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		method   string
		platform string
		want     string
	}{
		{name: "token-install accepts suse", method: "token-install", platform: "suse"},
		{name: "token-install accepts debian", method: "token-install", platform: "debian"},
		{name: "ansible accepts rhel", method: "ansible", platform: "rhel"},
		{name: "ansible rejects suse", method: "ansible", platform: "suse", want: `Platform "suse" is not supported with the ansible method. Valid values: debian, rhel, darwin, windows.`},
		{name: "token-install rejects an unknown platform", method: "token-install", platform: "arch", want: `Invalid platform "arch". Valid values: debian, rhel, suse, darwin, windows.`},
		{name: "ansible rejects an empty platform", method: "ansible", platform: "", want: `Invalid platform "". Valid values: debian, rhel, darwin, windows.`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, platformRefusal(tt.method, tt.platform))
		})
	}
}

func TestFlagRefusal(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		args        []string
		interactive bool
		want        string
	}{
		{name: "interactive with no flags leaves both choices to the prompts", interactive: true},
		{name: "interactive suse waits for the method prompt", args: []string{"-p", "suse"}, interactive: true},
		{name: "interactive unknown platform is refused", args: []string{"-p", "arch"}, interactive: true, want: `Invalid platform "arch". Valid values: debian, rhel, suse, darwin, windows.`},
		{name: "ansible with suse is refused", args: []string{"-m", "ansible", "-p", "suse"}, interactive: true, want: `Platform "suse" is not supported with the ansible method. Valid values: debian, rhel, darwin, windows.`},
		{name: "non-interactive suse defaults to token-install", args: []string{"-p", "suse"}},
		{name: "unknown method is refused", args: []string{"-m", "puppet"}, want: `Invalid method "puppet". Valid values: token-install, ansible.`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cmd := &cobra.Command{Use: "create"}
			cmd.Flags().StringP("method", "m", "token-install", "")
			cmd.Flags().StringP("platform", "p", "", "")
			require.NoError(t, cmd.Flags().Parse(tt.args))

			got := flagRefusal(cmd, tt.interactive)

			assert.Equal(t, tt.want, got)
		})
	}
}

func TestPromptPlatform(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		allowed []string
		inputs  []string
		want    string
	}{
		{name: "accepts suse for token-install", allowed: validPlatforms, inputs: []string{"suse"}, want: "suse"},
		{name: "normalizes case and spaces", allowed: validPlatforms, inputs: []string{"  SUSE "}, want: "suse"},
		{name: "asks again after suse is refused for ansible", allowed: ansiblePlatforms, inputs: []string{"suse", "rhel"}, want: "rhel"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var prompts []string
			i := 0
			got, err := promptPlatform(utils.Stdio, tt.allowed, strings.Join(tt.allowed, ", "), func(p string) (string, error) {
				prompts = append(prompts, p)
				in := tt.inputs[i]
				i++
				return in, nil
			})

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			assert.Len(t, prompts, len(tt.inputs))
		})
	}
}

func TestPromptPlatform_ReturnsPromptFailureInsteadOfAskingAgain(t *testing.T) {
	t.Parallel()
	noInput := errors.New("no input received")
	calls := 0

	got, err := promptPlatform(utils.Stdio, validPlatforms, strings.Join(validPlatforms, ", "), func(string) (string, error) {
		calls++
		return "", noInput
	})

	require.ErrorIs(t, err, noInput)
	assert.Empty(t, got)
	assert.Equal(t, 1, calls)
}

// An expired access token makes NewAlpaconAPIClient refresh over the network,
// so a pair the CLI can reject on its own must be rejected before that.
// Serial: it points HOME at a temp config.
func TestServerCreate_RejectsAnsibleSuseBeforeAnyRequest(t *testing.T) {
	var requests atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer ts.Close()

	home := t.TempDir()
	cfgDir := filepath.Join(home, ".alpacon")
	require.NoError(t, os.MkdirAll(cfgDir, 0700))
	cfg, err := json.Marshal(map[string]any{
		"workspace_url":           ts.URL,
		"workspace_name":          "test",
		"access_token":            "access-token",
		"refresh_token":           "refresh-token",
		"access_token_expires_at": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(cfgDir, "config.json"), cfg, 0600))
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	cmd := newServerCreateCmd(client.NewAlpaconAPIClient, utils.Stdio) // reads the expired login above
	require.NoError(t, cmd.ParseFlags([]string{"-m", "ansible", "-p", "suse", "-t", "prod-token"}))

	err = cmd.RunE(cmd, nil)

	var exitErr *utils.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, utils.ExitCodeUsageError, exitErr.Code)
	var stderr bytes.Buffer
	utils.FprintExitError(&stderr, exitErr)
	assert.Contains(t, stderr.String(), `"suse" is not supported with the ansible method`)
	assert.Zero(t, requests.Load())
}

func TestRegistrationTokenOutputFailure(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"json", "table", "table key", "guide", "guide stderr"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			const route = "POST /api/servers/registration-tokens/"
			const id = "550e8400-e29b-41d4-a716-446655440000"
			key := guideTestKey
			if mode == "guide stderr" {
				key = "example'key" // The escaping reminder exercises the failing stderr writer.
			}
			body, err := json.Marshal(server.RegistrationTokenCreatedResponse{ID: id, Name: "my-token", Key: key})
			require.NoError(t, err)
			guide, _ := registrationGuideFixture(t, "token-install", guideTestPlaceholder)
			fake := cmdtest.Server(t, map[string]cmdtest.Reply{
				route: {Status: http.StatusCreated, Body: string(body)},
				"POST /api/servers/registration-methods/token-install/guide/": {Status: http.StatusOK, Body: guide},
			})
			args := []string{"--name", "my-token"}
			isGuide := mode == "guide" || mode == "guide stderr"
			if isGuide {
				args = []string{"--new-token", "my-token", "--platform", "debian", "--json"}
			}
			dst := &testutil.LimitedOutput{Remaining: 3, Err: errors.New("disk full")}
			stdout, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command {
				if strings.HasPrefix(mode, "table") {
					if mode == "table key" {
						dst.Remaining += len("Success: Registration token created: my-token\n")
					}
					ios.ErrOut = io.MultiWriter(dst, ios.ErrOut)
				} else {
					require.NoError(t, ios.SetOutputFormat(utils.OutputFormatJSON))
					if mode == "guide stderr" {
						ios.ErrOut = io.MultiWriter(ios.ErrOut, dst)
					} else {
						ios.Out = dst
					}
				}
				if isGuide {
					return newServerCreateCmd(fake.Factory(), ios)
				}
				return newTokenCreateCmd(fake.Factory(), ios)
			}, args...)
			assert.Equal(t, 1, fake.Hits(route))
			if mode == "guide stderr" {
				assert.Zero(t, dst.Remaining)
				assert.NotContains(t, stderr, key)
				assert.Equal(t, guideTestEscapeNote+"\n", stderr)
				assert.Zero(t, code, stderr)
				var want server.RegistrationMethodGuideJSONResponse
				require.NoError(t, json.Unmarshal([]byte(guide), &want))
				want.TokenKey = key
				encoded, err := json.Marshal(want)
				require.NoError(t, err)
				assert.JSONEq(t, string(encoded), stdout)
				return
			}
			assert.Equal(t, utils.ExitCodeGeneralError, code, stderr)
			assert.Contains(t, stderr, "my-token")
			assert.Contains(t, stderr, "was created, but")
			assert.Contains(t, stderr, "disk full")
			assert.Contains(t, stderr, "alpacon server token ls")
			assert.NotContains(t, stderr, guideTestKey)
			if mode == "json" || mode == "guide" {
				var envelope utils.JSONErrorEnvelope[map[string]json.RawMessage]
				require.NoError(t, json.Unmarshal([]byte(stderr), &envelope), stderr)
				assert.JSONEq(t, `[{"step":"registration_token","id":"`+id+`"}]`, string(envelope.Context["created"]))
				require.Len(t, envelope.NextActions, 1)
				assert.Equal(t, "alpacon server token ls", envelope.NextActions[0].Command)
			}
		})
	}
}

type guideTransport struct {
	http.RoundTripper
	requestErr error
	retryAfter int
	requests   int
}

func (tr *guideTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if !strings.HasSuffix(r.URL.Path, "/guide/") {
		return tr.RoundTripper.RoundTrip(r)
	}
	tr.requests++
	if tr.requestErr != nil {
		_ = r.Body.Close()
		return nil, tr.requestErr
	}
	resp, err := tr.RoundTripper.RoundTrip(r)
	if err == nil && tr.retryAfter > 0 {
		resp.Header.Set("Retry-After", strconv.Itoa(tr.retryAfter))
	}
	return resp, err
}

func TestServerCreateGuideRequestFailure(t *testing.T) {
	t.Parallel()
	const id = "550e8400-e29b-41d4-a716-446655440000"
	const key = "example_new_key"
	const warning = "Warning: New token created. Save the key now—it will not be shown again: " + key
	for _, tc := range []struct {
		name, method             string
		plain, textError, cancel bool
		status, retryAfter       int
		code, wantCode           string
		requestErr               error
		reason                   string
	}{
		{name: "plain", method: "ansible", plain: true, status: 403},
		{name: "json guide", method: "token-install", textError: true, status: 403},
		{name: "json", method: "ansible", status: 403, wantCode: "http_403"},
		{name: "cancelled", method: "token-install", cancel: true, reason: "cancel", wantCode: "cli_error"},
		{name: "login MFA", method: "ansible", status: 401, code: "auth_token_mfa_missing", wantCode: "auth_token_mfa_missing"},
		{name: "unauthorized", method: "token-install", status: 401, wantCode: "http_401"},
		{name: "forbidden", method: "ansible", status: 403, code: "permission_denied", wantCode: "permission_denied"},
		{name: "MFA", method: "token-install", status: 403, code: "mfa_required", wantCode: "mfa_required"},
		{name: "server usage error", method: "ansible", status: 403, code: "usage_error", wantCode: "usage_error"},
		{name: "invalid code", method: "ansible", status: 403, code: "not a code", wantCode: "http_403"},
		{name: "key in code", method: "token-install", status: 403, code: "prefix_" + key, wantCode: "http_403"},
		{name: "not found", method: "token-install", status: 404, wantCode: "http_404"},
		{name: "retry later", method: "ansible", status: 429, retryAfter: 23, wantCode: "http_429"},
		{name: "server error", method: "token-install", status: 500, wantCode: "http_500"},
		{name: "unavailable", method: "ansible", status: 503, retryAfter: 17, code: "server_busy", wantCode: "server_busy"},
		{name: "refused", method: "token-install", requestErr: errors.New("connection refused"), reason: "connection refused", wantCode: "network_error"},
		{name: "DNS", method: "ansible", requestErr: &net.DNSError{Err: "no such host", Name: "stub.invalid"}, reason: "no such host", wantCode: "network_error"},
		{name: "TLS", method: "token-install", requestErr: errors.New("TLS handshake failed"), reason: "TLS handshake failed", wantCode: "network_error"},
		{name: "timeout", method: "ansible", requestErr: context.DeadlineExceeded, reason: "context deadline exceeded", wantCode: "network_error"},
		{name: "text timeout", method: "ansible", textError: true, requestErr: context.DeadlineExceeded, reason: "context deadline exceeded"},
		{name: "key in reason", method: "token-install", requestErr: errors.New("connection refused " + key), wantCode: "network_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var notices bytes.Buffer
			ac := &client.AlpaconClient{
				BaseURL: testutil.StubBaseURL,
				HTTPClient: testutil.StubClient(func(r *http.Request) (int, string) {
					switch r.URL.Path {
					case "/api/servers/registration-tokens/":
						return http.StatusCreated, `{"id":"` + id + `","name":"my-token","key":"` + key + `"}`
					case "/api/servers/registration-methods/" + tc.method + "/guide/":
						if tc.plain {
							assert.Equal(t, warning+"\n", notices.String())
						}
						if tc.cancel {
							cancel()
							assert.ErrorIs(t, r.Context().Err(), context.Canceled)
							return http.StatusRequestTimeout, `{}`
						}
						return tc.status, `{"code":"` + tc.code + `","detail":"Guide unavailable","token_key":"` + key + `"}`
					default:
						t.Errorf("unexpected path %s", r.URL.Path)
						return http.StatusNotFound, ""
					}
				}),
			}
			transport := &guideTransport{RoundTripper: ac.HTTPClient.Transport, requestErr: tc.requestErr, retryAfter: tc.retryAfter}
			ac.HTTPClient.Transport = transport
			args := []string{"--method", tc.method, "--new-token", "my-token", "--platform", "debian"}
			if !tc.plain {
				args = append(args, "--json")
			}
			stdout, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command {
				if !tc.textError && !tc.plain {
					require.NoError(t, ios.SetOutputFormat(utils.OutputFormatJSON))
				}
				ios.ErrOut = io.MultiWriter(ios.ErrOut, &notices)
				cmd := newServerCreateCmd(func() (*client.AlpaconClient, error) { return ac, nil }, ios)
				cmd.SetContext(ctx)
				return cmd
			}, args...)
			assert.Equal(t, 1, transport.requests)
			assert.Equal(t, utils.ExitCodeGeneralError, code)
			assert.Empty(t, stdout)
			if tc.plain {
				assert.Contains(t, stderr, warning)
				assert.Contains(t, stderr, "Failed to retrieve the installation guide")
				return
			}
			assert.NotContains(t, stderr, key)
			assert.NotContains(t, stderr, "Guide unavailable")
			if tc.reason != "" {
				assert.Contains(t, stderr, tc.reason)
			}
			if tc.textError {
				assert.Contains(t, stderr, "my-token")
				assert.Contains(t, stderr, id)
				assert.Contains(t, stderr, "was created, but")
				assert.Contains(t, stderr, "alpacon server token ls")
				return
			}
			var envelope utils.JSONErrorEnvelope[map[string]json.RawMessage]
			require.NoError(t, json.Unmarshal([]byte(stderr), &envelope), stderr)
			assert.Contains(t, envelope.Message, "my-token")
			assert.Contains(t, envelope.Message, "was created, but")
			assert.Contains(t, envelope.Message, "installation guide")
			assert.Equal(t, code, envelope.ExitCode)
			assert.Equal(t, tc.wantCode, envelope.ErrorCode)
			assert.Equal(t, tc.status, envelope.HTTPStatus)
			assert.Equal(t, tc.retryAfter, envelope.RetryAfter)
			assert.Empty(t, envelope.Server)
			if tc.status != 0 {
				assert.Contains(t, envelope.Message, fmt.Sprintf("HTTP %d", tc.status))
			}
			assert.JSONEq(t, `[{"step":"registration_token","id":"`+id+`"}]`, string(envelope.Context["created"]))
			require.Len(t, envelope.NextActions, 1)
			assert.Equal(t, "alpacon server token ls", envelope.NextActions[0].Command)
		})
	}
}
