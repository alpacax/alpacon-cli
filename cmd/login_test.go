package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alpacax/alpacon-cli/api/auth0"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/config"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type promptCall struct {
	prompt       string
	defaultValue string
	required     bool
}

func TestLoginHelpShowsPasswordPrompt(t *testing.T) {
	t.Parallel()
	ios, _, _ := utils.TestIOStreams()
	cmd := newLoginCmd(cmdtest.NoClient, ios)

	assert.Contains(t, cmd.Example, "alpacon login alpacon.example.com -u admin\n")
	assert.Contains(t, cmd.Example, "asks for your password")
	assert.Contains(t, cmd.Flags().Lookup("password").Usage, "shell history")
}

func TestFormatHostURL(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		host     string
		expected string
	}{
		{
			name:     "plain hostname gets https",
			host:     "alpacon.example.com",
			expected: "https://alpacon.example.com",
		},
		{
			name:     "direct API URL gets https",
			host:     "myworkspace.us1.alpacon.io",
			expected: "https://myworkspace.us1.alpacon.io",
		},
		{
			name:     "localhost gets http",
			host:     "localhost:8000",
			expected: "http://localhost:8000",
		},
		{
			name:     "127.0.0.1 gets http",
			host:     "127.0.0.1:8000",
			expected: "http://127.0.0.1:8000",
		},
		{
			name:     "already has https prefix",
			host:     "https://myworkspace.us1.alpacon.io",
			expected: "https://myworkspace.us1.alpacon.io",
		},
		{
			name:     "already has uppercase HTTPS prefix",
			host:     "HTTPS://myworkspace.us1.alpacon.io",
			expected: "HTTPS://myworkspace.us1.alpacon.io",
		},
		{
			name:     "already has http prefix",
			host:     "http://localhost:8000",
			expected: "http://localhost:8000",
		},
		{
			name:     "trailing slash is stripped",
			host:     "alpacon.example.com/",
			expected: "https://alpacon.example.com",
		},
		{
			name:     "https with trailing slash is stripped",
			host:     "https://alpacon.example.com/",
			expected: "https://alpacon.example.com",
		},
		{
			name:     "bare localhost gets http",
			host:     "localhost",
			expected: "http://localhost",
		},
		{
			name:     "localhost-prefixed host stays https",
			host:     "localhost.example.com",
			expected: "https://localhost.example.com",
		},
		{
			name:     "127.0.0.1-prefixed host stays https",
			host:     "127.0.0.1.attacker.com",
			expected: "https://127.0.0.1.attacker.com",
		},
		{
			name:     "uppercase localhost gets http",
			host:     "LOCALHOST:8000",
			expected: "http://LOCALHOST:8000",
		},
		{
			name:     "mixed-case localhost gets http",
			host:     "Localhost",
			expected: "http://Localhost",
		},
		{
			name:     "surrounding whitespace is trimmed",
			host:     "  alpacon.example.com  ",
			expected: "https://alpacon.example.com",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := formatHostURL(tt.host)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestValidateHostTarget(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		host    string
		wantErr bool
	}{
		{name: "plain host", host: "alpacon.example.com", wantErr: false},
		{name: "host with scheme and port", host: "https://alpacon.example.com:8443", wantErr: false},
		{name: "empty host", host: "", wantErr: true},
		{name: "whitespace only", host: "   ", wantErr: true},
		{name: "port only", host: ":8443", wantErr: true},
		{name: "path is rejected", host: "alpacon.example.com/login", wantErr: true},
		{name: "query is rejected", host: "alpacon.example.com?a=b", wantErr: true},
		{name: "bare query separator is rejected", host: "alpacon.example.com?", wantErr: true},
		{name: "fragment is rejected", host: "alpacon.example.com#frag", wantErr: true},
		{name: "bare fragment separator is rejected", host: "alpacon.example.com#", wantErr: true},
		{name: "port with bare fragment is rejected", host: "alpacon.example.com:8443#", wantErr: true},
		{name: "userinfo is rejected", host: "admin@alpacon.example.com", wantErr: true},
		{name: "http scheme allowed", host: "http://alpacon.example.com", wantErr: false},
		{name: "non-http(s) scheme is rejected", host: "ssh://alpacon.example.com", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateHostTarget(tt.host)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestBuildCloudWorkspaceURL(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		workspace string
		region    string
		expected  string
	}{
		{
			name:      "us1 region",
			workspace: "myworkspace",
			region:    "us1",
			expected:  "https://myworkspace.us1.alpacon.io",
		},
		{
			name:      "ap1 region",
			workspace: "myworkspace",
			region:    "ap1",
			expected:  "https://myworkspace.ap1.alpacon.io",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := buildCloudWorkspaceURL(tt.workspace, tt.region)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestParseCloudWorkspaceURL(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		workspaceURL  string
		wantWorkspace string
		wantRegion    string
		wantOK        bool
	}{
		{
			name:          "cloud URL with us1",
			workspaceURL:  "https://demo.us1.alpacon.io",
			wantWorkspace: "demo",
			wantRegion:    "us1",
			wantOK:        true,
		},
		{
			name:          "cloud URL with ap1 and trailing slash",
			workspaceURL:  "https://demo.ap1.alpacon.io/",
			wantWorkspace: "demo",
			wantRegion:    "ap1",
			wantOK:        true,
		},
		{
			name:          "cloud URL with mixed-case base domain",
			workspaceURL:  "https://demo.us1.Alpacon.io",
			wantWorkspace: "demo",
			wantRegion:    "us1",
			wantOK:        true,
		},
		{
			name:         "self-hosted URL is not cloud",
			workspaceURL: "https://alpacon.example.com",
		},
		{
			name:          "future region is still parsed from cloud URL shape",
			workspaceURL:  "https://demo.zz9.alpacon.io",
			wantWorkspace: "demo",
			wantRegion:    "zz9",
			wantOK:        true,
		},
		{
			name:         "missing workspace is not cloud",
			workspaceURL: "https://us1.alpacon.io",
		},
		{
			name:         "empty URL is not cloud",
			workspaceURL: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workspace, region, ok := parseCloudWorkspaceURL(tt.workspaceURL)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.wantWorkspace, workspace)
			assert.Equal(t, tt.wantRegion, region)
		})
	}
}

func TestCloudLoginDefaults(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		cfg           config.Config
		wantWorkspace string
		wantRegion    string
	}{
		{
			name:          "uses workspace and region from cloud URL",
			cfg:           config.Config{WorkspaceURL: "https://demo.ap1.alpacon.io"},
			wantWorkspace: "demo",
			wantRegion:    "ap1",
		},
		{
			name:          "URL workspace wins over stale workspace name",
			cfg:           config.Config{WorkspaceURL: "https://demo.us1.alpacon.io", WorkspaceName: "stale"},
			wantWorkspace: "demo",
			wantRegion:    "us1",
		},
		{
			name:          "falls back to saved workspace name",
			cfg:           config.Config{WorkspaceName: "saved"},
			wantWorkspace: "saved",
			wantRegion:    knownCloudRegions[0],
		},
		{
			name:       "empty config uses default region",
			cfg:        config.Config{},
			wantRegion: knownCloudRegions[0],
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workspace, region := cloudLoginDefaults(tt.cfg)
			assert.Equal(t, tt.wantWorkspace, workspace)
			assert.Equal(t, tt.wantRegion, region)
		})
	}
}

func TestIsCloudWorkspaceURL(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		workspaceURL string
		expected     bool
	}{
		{
			name:         "canonical cloud URL",
			workspaceURL: "https://demo.us1.alpacon.io",
			expected:     true,
		},
		{
			name:         "cloud host without scheme normalizes to canonical URL",
			workspaceURL: "demo.us1.alpacon.io",
			expected:     true,
		},
		{
			name:         "mixed-case cloud base domain is canonical",
			workspaceURL: "https://demo.us1.Alpacon.io",
			expected:     true,
		},
		{
			name:         "mixed-case cloud scheme is canonical",
			workspaceURL: "HTTPS://demo.us1.alpacon.io",
			expected:     true,
		},
		{
			name:         "http cloud-shaped URL is non-canonical",
			workspaceURL: "http://demo.us1.alpacon.io",
			expected:     false,
		},
		{
			name:         "cloud-shaped URL with port is non-canonical",
			workspaceURL: "https://demo.us1.alpacon.io:8443",
			expected:     false,
		},
		{
			name:         "cloud-shaped URL with path is non-canonical",
			workspaceURL: "https://demo.us1.alpacon.io/foo",
			expected:     false,
		},
		{
			name:         "self-hosted URL",
			workspaceURL: "https://alpacon.example.com",
			expected:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isCloudWorkspaceURL(tt.workspaceURL)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestPromptForLoginTarget(t *testing.T) {
	t.Parallel()
	t.Run("saved cloud target prompts with workspace and region defaults", func(t *testing.T) {
		workspaceURL, workspaceName, baseDomain, calls, err := runPromptForLoginTarget(t, config.Config{
			WorkspaceURL: "https://demo.ap1.alpacon.io",
		}, "", "")

		require.NoError(t, err)
		assert.Equal(t, "https://demo.ap1.alpacon.io", workspaceURL)
		assert.Equal(t, "demo", workspaceName)
		assert.Equal(t, defaultBaseDomain, baseDomain)
		assert.Equal(t, []promptCall{
			{prompt: "Workspace name [demo]: ", defaultValue: "demo"},
			{prompt: "Region [ap1] (us1, ap1): ", defaultValue: "ap1"},
		}, calls)
	})

	t.Run("saved self-hosted target prompts with host default and preserves base domain", func(t *testing.T) {
		workspaceURL, workspaceName, baseDomain, calls, err := runPromptForLoginTarget(t, config.Config{
			WorkspaceURL:  "https://tenant.private.example.com",
			BaseDomain:    "private.example.com",
			WorkspaceName: "tenant",
		}, "")

		require.NoError(t, err)
		assert.Equal(t, "https://tenant.private.example.com", workspaceURL)
		assert.Equal(t, "tenant", workspaceName)
		assert.Equal(t, "private.example.com", baseDomain)
		assert.Equal(t, []promptCall{
			{prompt: "Host [https://tenant.private.example.com]: ", defaultValue: "https://tenant.private.example.com"},
		}, calls)
	})

	t.Run("saved self-hosted target preserves workspace name when host is unchanged", func(t *testing.T) {
		workspaceURL, workspaceName, baseDomain, calls, err := runPromptForLoginTarget(t, config.Config{
			WorkspaceURL:  "https://gateway.example.com",
			WorkspaceName: "tenant",
		}, "")

		require.NoError(t, err)
		assert.Equal(t, "https://gateway.example.com", workspaceURL)
		assert.Equal(t, "tenant", workspaceName)
		assert.Equal(t, "example.com", baseDomain)
		assert.Equal(t, []promptCall{
			{prompt: "Host [https://gateway.example.com]: ", defaultValue: "https://gateway.example.com"},
		}, calls)
	})

	t.Run("edited custom-domain target under saved base domain preserves base domain", func(t *testing.T) {
		workspaceURL, workspaceName, baseDomain, calls, err := runPromptForLoginTarget(t, config.Config{
			WorkspaceURL:  "https://tenant.us1.private.example.com",
			BaseDomain:    "private.example.com",
			WorkspaceName: "tenant",
		}, "https://other.us1.private.example.com")

		require.NoError(t, err)
		assert.Equal(t, "https://other.us1.private.example.com", workspaceURL)
		assert.Equal(t, "other", workspaceName)
		assert.Equal(t, "private.example.com", baseDomain)
		assert.Equal(t, []promptCall{
			{prompt: "Host [https://tenant.us1.private.example.com]: ", defaultValue: "https://tenant.us1.private.example.com"},
		}, calls)
	})

	t.Run("non-canonical cloud-shaped target is confirmed as host to avoid URL rewrite", func(t *testing.T) {
		workspaceURL, workspaceName, baseDomain, calls, err := runPromptForLoginTarget(t, config.Config{
			WorkspaceURL: "http://demo.us1.alpacon.io:8443",
		}, "")

		require.NoError(t, err)
		assert.Equal(t, "http://demo.us1.alpacon.io:8443", workspaceURL)
		assert.Equal(t, "demo", workspaceName)
		assert.Equal(t, defaultBaseDomain, baseDomain)
		assert.Equal(t, []promptCall{
			{prompt: "Host [http://demo.us1.alpacon.io:8443]: ", defaultValue: "http://demo.us1.alpacon.io:8443"},
		}, calls)
	})

	t.Run("saved host default with path returns path validation error", func(t *testing.T) {
		_, _, _, calls, err := runPromptForLoginTarget(t, config.Config{
			WorkspaceURL: "https://demo.us1.alpacon.io/foo",
		}, "")

		require.Error(t, err)
		require.ErrorContains(t, err, "paths, queries, and fragments are not supported")
		assert.Equal(t, []promptCall{
			{prompt: "Host [https://demo.us1.alpacon.io/foo]: ", defaultValue: "https://demo.us1.alpacon.io/foo"},
		}, calls)
	})

	t.Run("typed host with path returns path validation error", func(t *testing.T) {
		_, _, _, calls, err := runPromptForLoginTarget(t, config.Config{
			WorkspaceURL: "https://tenant.private.example.com",
		}, "alpacon.example.com/foo")

		require.Error(t, err)
		require.ErrorContains(t, err, "paths, queries, and fragments are not supported")
		assert.Equal(t, []promptCall{
			{prompt: "Host [https://tenant.private.example.com]: ", defaultValue: "https://tenant.private.example.com"},
		}, calls)
	})

	t.Run("typed host with query returns host validation error", func(t *testing.T) {
		_, _, _, calls, err := runPromptForLoginTarget(t, config.Config{
			WorkspaceURL: "https://tenant.private.example.com",
		}, "alpacon.example.com?x=1")

		require.Error(t, err)
		require.ErrorContains(t, err, "paths, queries, and fragments are not supported")
		assert.Equal(t, []promptCall{
			{prompt: "Host [https://tenant.private.example.com]: ", defaultValue: "https://tenant.private.example.com"},
		}, calls)
	})

	t.Run("typed host with fragment returns host validation error", func(t *testing.T) {
		_, _, _, calls, err := runPromptForLoginTarget(t, config.Config{
			WorkspaceURL: "https://tenant.private.example.com",
		}, "alpacon.example.com#frag")

		require.Error(t, err)
		require.ErrorContains(t, err, "paths, queries, and fragments are not supported")
		assert.Equal(t, []promptCall{
			{prompt: "Host [https://tenant.private.example.com]: ", defaultValue: "https://tenant.private.example.com"},
		}, calls)
	})

	t.Run("typed host with invalid escaped path returns host validation error", func(t *testing.T) {
		_, _, _, calls, err := runPromptForLoginTarget(t, config.Config{
			WorkspaceURL: "https://tenant.private.example.com",
		}, "alpacon.example.com/%zz")

		require.Error(t, err)
		require.ErrorContains(t, err, "paths, queries, and fragments are not supported")
		assert.Equal(t, []promptCall{
			{prompt: "Host [https://tenant.private.example.com]: ", defaultValue: "https://tenant.private.example.com"},
		}, calls)
	})

	t.Run("typed host with invalid escaped query returns host validation error", func(t *testing.T) {
		_, _, _, calls, err := runPromptForLoginTarget(t, config.Config{
			WorkspaceURL: "https://tenant.private.example.com",
		}, "alpacon.example.com?x=%zz")

		require.Error(t, err)
		require.ErrorContains(t, err, "paths, queries, and fragments are not supported")
		assert.Equal(t, []promptCall{
			{prompt: "Host [https://tenant.private.example.com]: ", defaultValue: "https://tenant.private.example.com"},
		}, calls)
	})

	t.Run("typed workspace with path returns validation error", func(t *testing.T) {
		_, _, _, calls, err := runPromptForLoginTarget(t, config.Config{}, "demo/foo", "")

		require.Error(t, err)
		require.ErrorContains(t, err, "workspace must contain only letters, numbers, and hyphens")
		assert.Equal(t, []promptCall{
			{prompt: "Workspace name: ", required: true},
			{prompt: "Region [us1] (us1, ap1): ", defaultValue: "us1"},
		}, calls)
	})

	t.Run("typed region with path returns validation error", func(t *testing.T) {
		_, _, _, calls, err := runPromptForLoginTarget(t, config.Config{
			WorkspaceURL: "https://demo.us1.alpacon.io",
		}, "", "us1/foo")

		require.Error(t, err)
		require.ErrorContains(t, err, "region must contain only letters, numbers, and hyphens")
		assert.Equal(t, []promptCall{
			{prompt: "Workspace name [demo]: ", defaultValue: "demo"},
			{prompt: "Region [us1] (us1, ap1): ", defaultValue: "us1"},
		}, calls)
	})

	t.Run("empty config requires workspace and defaults region", func(t *testing.T) {
		workspaceURL, workspaceName, baseDomain, calls, err := runPromptForLoginTarget(t, config.Config{}, "demo", "")

		require.NoError(t, err)
		assert.Equal(t, "https://demo.us1.alpacon.io", workspaceURL)
		assert.Equal(t, "demo", workspaceName)
		assert.Equal(t, defaultBaseDomain, baseDomain)
		assert.Equal(t, []promptCall{
			{prompt: "Workspace name: ", required: true},
			{prompt: "Region [us1] (us1, ap1): ", defaultValue: "us1"},
		}, calls)
	})
	t.Run("no input for a required workspace returns the prompt failure", func(t *testing.T) {
		noInput := errors.New("no input received")
		failRequired := func(string) (string, error) { return "", noInput }
		unused := func(promptText, _ string) (string, error) {
			t.Errorf("unexpected prompt %q after the required prompt failed", promptText)
			return "", nil
		}

		_, _, _, err := promptForLoginTargetWithPrompts(config.Config{}, unused, failRequired)

		require.ErrorIs(t, err, noInput)
	})
}

func TestValidateInteractiveLoginTargetPrompt(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		isInteractive bool
		wantErr       bool
	}{
		{name: "bare no-target login can prompt in an interactive shell", isInteractive: true},
		{name: "bare no-target login errors in non-interactive mode", wantErr: true},
		{name: "token without target still errors in non-interactive mode", wantErr: true},
		{name: "no-browser without target still errors in non-interactive mode", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateInteractiveLoginTargetPrompt(tt.isInteractive)
			if tt.wantErr {
				require.Error(t, err)
				require.ErrorContains(t, err, "login target is required in non-interactive mode")
				assert.ErrorContains(t, err, "--workspace and --region")
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestLoginNonInteractiveNoTargetCommand(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "bare no-target login with saved config", args: []string{"login"}},
		{name: "token without target with saved config", args: []string{"login", "-t", "token-value"}},
		{name: "no-browser without target with saved config", args: []string{"login", "--no-browser"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, stderr, exitCode := runLoginCommandHelper(t, tt.args)

			assert.Equal(t, utils.ExitCodeUsageError, exitCode)
			assert.Contains(t, stderr, "login target is required in non-interactive mode")
			assert.Contains(t, stderr, "--workspace and --region")
			assert.NotContains(t, stderr, "Using saved workspace")
			assert.NotContains(t, stderr, "Workspace '")
			assert.NotContains(t, stderr, "Device code request failed")
		})
	}
}

func TestNormalizeCloudFlags(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		workspace     string
		region        string
		wantWorkspace string
		wantRegion    string
		wantBlank     bool
	}{
		{name: "trims surrounding spaces", workspace: " demo ", region: " us1 ", wantWorkspace: "demo", wantRegion: "us1"},
		{name: "no flags is not blank", workspace: "", region: "", wantWorkspace: "", wantRegion: ""},
		{name: "whitespace-only both is blank", workspace: " ", region: "  ", wantBlank: true},
		{name: "whitespace-only region only is blank", workspace: "", region: " ", wantBlank: true},
		{name: "valid workspace with blank region is not blank", workspace: "demo", region: " ", wantWorkspace: "demo", wantRegion: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w, r, blank := normalizeCloudFlags(tt.workspace, tt.region)
			assert.Equal(t, tt.wantWorkspace, w)
			assert.Equal(t, tt.wantRegion, r)
			assert.Equal(t, tt.wantBlank, blank)
		})
	}
}

func TestResolveLoginTarget(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		args       []string
		workspace  string
		region     string
		wantOK     bool
		wantURL    string
		wantName   string
		wantDomain string
		wantErrSub string
	}{
		{name: "self-hosted host", args: []string{"alpacon.example.com"}, wantOK: true, wantURL: "https://alpacon.example.com", wantName: "alpacon", wantDomain: "example.com"},
		{name: "cloud flags", workspace: "demo", region: "us1", wantOK: true, wantURL: "https://demo.us1.alpacon.io", wantName: "demo", wantDomain: "alpacon.io"},
		{name: "no args no flags falls back", wantOK: false},
		{name: "host plus workspace flag", args: []string{"alpacon.example.com"}, workspace: "demo", wantErrSub: "cannot combine a HOST"},
		{name: "host plus region flag", args: []string{"alpacon.example.com"}, region: "us1", wantErrSub: "cannot combine a HOST"},
		// Blank guard fires before the combine guard, even when a HOST is present.
		{name: "host plus blank flag is blank not combine", args: []string{"alpacon.example.com"}, workspace: " ", wantErrSub: "cannot be blank"},
		{name: "blank both flags", workspace: " ", region: " ", wantErrSub: "cannot be blank"},
		{name: "blank region only", region: " ", wantErrSub: "cannot be blank"},
		{name: "workspace without region", workspace: "demo", wantErrSub: "--region is required"},
		{name: "region without workspace", region: "us1", wantErrSub: "--workspace is required"},
		{name: "host with path", args: []string{"alpacon.io/demo"}, wantErrSub: "paths, queries, and fragments are not supported"},
		{name: "host with query", args: []string{"alpacon.example.com?x=1"}, wantErrSub: "paths, queries, and fragments are not supported"},
		{name: "host with fragment", args: []string{"alpacon.example.com#frag"}, wantErrSub: "paths, queries, and fragments are not supported"},
		{name: "host with userinfo", args: []string{"admin@alpacon.example.com"}, wantErrSub: "credentials"},
		{name: "host with non-http(s) scheme", args: []string{"ssh://alpacon.example.com"}, wantErrSub: "scheme must be http or https"},
		{name: "host with invalid escaped path", args: []string{"alpacon.example.com/%zz"}, wantErrSub: "paths, queries, and fragments are not supported"},
		{name: "host with invalid escaped query", args: []string{"alpacon.example.com?x=%zz"}, wantErrSub: "paths, queries, and fragments are not supported"},
		{name: "cloud direct url accepted", args: []string{"demo.us1.alpacon.io"}, wantOK: true, wantURL: "https://demo.us1.alpacon.io", wantName: "demo", wantDomain: "alpacon.io"},
		{name: "cloud direct url with path reports path error", args: []string{"demo.us1.alpacon.io/foo"}, wantErrSub: "paths, queries, and fragments are not supported"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url, name, domain, ok, err := resolveLoginTarget(tt.args, tt.workspace, tt.region)
			if tt.wantErrSub != "" {
				require.ErrorContains(t, err, tt.wantErrSub)
				assert.False(t, ok)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantOK, ok)
			if tt.wantOK {
				assert.Equal(t, tt.wantURL, url)
			}
			if tt.wantName != "" {
				assert.Equal(t, tt.wantName, name)
			}
			if tt.wantDomain != "" {
				assert.Equal(t, tt.wantDomain, domain)
			}
		})
	}
}

func TestValidateCloudFlags(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		workspace string
		region    string
		contains  []string
		valid     bool
	}{
		{
			name:      "both set is valid",
			workspace: "demo",
			region:    "us1",
			valid:     true,
		},
		{
			name:      "both empty is valid",
			workspace: "",
			region:    "",
			valid:     true,
		},
		{
			name:      "workspace without region",
			workspace: "demo",
			region:    "",
			contains:  []string{"--region is required", "us1, ap1", "alpacon login --workspace demo --region us1"},
		},
		{
			name:      "region without workspace",
			workspace: "",
			region:    "ap1",
			contains:  []string{"--workspace is required", "--region ap1"},
		},
		{
			name:      "workspace with path",
			workspace: "demo/foo",
			region:    "us1",
			contains:  []string{"workspace must contain only letters, numbers, and hyphens"},
		},
		{
			name:      "region with path",
			workspace: "demo",
			region:    "us1/foo",
			contains:  []string{"region must contain only letters, numbers, and hyphens"},
		},
		{
			name:      "workspace URL is rejected",
			workspace: "https://demo.us1.alpacon.io",
			region:    "us1",
			contains:  []string{"workspace must contain only letters, numbers, and hyphens"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateCloudFlags(tt.workspace, tt.region)
			if tt.valid {
				assert.NoError(t, err)
				return
			}
			for _, sub := range tt.contains {
				assert.ErrorContains(t, err, sub)
			}
		})
	}
}

type stubStatusErr struct {
	status int
	code   string
}

func (e stubStatusErr) Error() string       { return "stub" }
func (e stubStatusErr) HTTPStatusCode() int { return e.status }
func (e stubStatusErr) ErrorCode() string   { return e.code }
func (e stubStatusErr) ErrorSource() string { return "" }

func TestClassifyWhoamiVerification(t *testing.T) {
	t.Parallel()
	assert.Equal(t, whoamiVerified, classifyWhoamiVerification(nil))
	assert.Equal(t, whoamiFallback, classifyWhoamiVerification(stubStatusErr{status: http.StatusNotFound}))
	// 401 must fail, never fall back, so an invalid token cannot slip through.
	assert.Equal(t, whoamiFail, classifyWhoamiVerification(stubStatusErr{status: http.StatusUnauthorized}))
	assert.Equal(t, whoamiFail, classifyWhoamiVerification(errors.New("network down")))
}

func TestLoginFailureMessages_VerificationUnavailableAsksToRetry(t *testing.T) {
	t.Parallel()
	outage := stubStatusErr{status: http.StatusServiceUnavailable, code: utils.AuthVerificationUnavailable}
	rejected := stubStatusErr{status: http.StatusUnauthorized, code: utils.AuthAuthenticationFailed}

	tests := []struct {
		name        string
		message     string
		contains    []string
		notContains []string
	}{
		{
			name:        "login outage keeps the user from re-checking a credential that was not refused",
			message:     loginFailureMessage(outage),
			contains:    []string{"could not verify", "not rejected", "try again in a moment"},
			notContains: []string{"verify your username", "log in again", "logging in again"},
		},
		{
			name:     "login refusal keeps the credential hint",
			message:  loginFailureMessage(rejected),
			contains: []string{"Please verify your username, password, and workspace URL"},
		},
		{
			name:        "whoami outage says the login is saved and to retry whoami",
			message:     whoamiFailureMessage(outage),
			contains:    []string{"saved", "alpacon whoami", "try again in a moment"},
			notContains: []string{"log in again", "logging in again"},
		},
		{
			name:     "whoami refusal keeps the log-in-again hint",
			message:  whoamiFailureMessage(rejected),
			contains: []string{"Please try logging in again."},
		},
		{
			name:        "profile outage says the login is saved and to retry",
			message:     profileFailureMessage(outage),
			contains:    []string{"saved", "alpacon whoami", "try again in a moment"},
			notContains: []string{"log in again", "logging in again"},
		},
		{
			name:     "profile refusal keeps the log-in-again hint",
			message:  profileFailureMessage(rejected),
			contains: []string{"Please try logging in again."},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			for _, sub := range tt.contains {
				assert.Contains(t, tt.message, sub)
			}
			for _, sub := range tt.notContains {
				assert.NotContains(t, tt.message, sub)
			}
		})
	}
}

func TestShouldFailOnProfileError(t *testing.T) {
	t.Parallel()
	assert.True(t, shouldFailOnProfileError(""))
	// Service tokens skip the preload; the alpst case checks the predicate alone.
	assert.False(t, shouldFailOnProfileError("alpst-x"))
	assert.False(t, shouldFailOnProfileError("alpat-x"))
}

func runPromptForLoginTarget(t *testing.T, cfg config.Config, responses ...string) (workspaceURL, workspaceName, baseDomain string, calls []promptCall, err error) {
	t.Helper()

	nextResponse := func() string {
		require.NotEmpty(t, responses, "missing fake prompt response")
		response := responses[0]
		responses = responses[1:]
		return response
	}

	promptWithDefault := func(promptText, defaultValue string) (string, error) {
		calls = append(calls, promptCall{prompt: promptText, defaultValue: defaultValue})
		response := nextResponse()
		if response == "" {
			return defaultValue, nil
		}
		return response, nil
	}
	promptRequired := func(promptText string) (string, error) {
		calls = append(calls, promptCall{prompt: promptText, required: true})
		response := nextResponse()
		require.NotEmpty(t, response, "fake required prompt response cannot be empty")
		return response, nil
	}

	workspaceURL, workspaceName, baseDomain, err = promptForLoginTargetWithPrompts(cfg, promptWithDefault, promptRequired)
	require.Empty(t, responses, "unused fake prompt responses")
	return workspaceURL, workspaceName, baseDomain, calls, err
}

func runLoginCommandHelper(t *testing.T, args []string) (stdout, stderr string, exitCode int) {
	t.Helper()

	home := t.TempDir()
	t.Setenv(homeEnvVar(), home)
	writeLoginCommandTestConfig(t, home)

	token := ""
	noBrowserValue := false
	for i, arg := range args {
		switch arg {
		case "-t", "--token":
			if i+1 < len(args) {
				token = args[i+1]
			}
		case "--no-browser":
			noBrowserValue = true
		}
	}
	loginCmd := newLoginCmd(client.NewAlpaconAPIClient, utils.Stdio)
	require.NoError(t, loginCmd.Flags().Set("token", token))
	require.NoError(t, loginCmd.Flags().Set("no-browser", fmt.Sprintf("%t", noBrowserValue)))

	var runErr error
	stdout, stderr = testutil.CaptureOutput(t, func() {
		runErr = loginCmd.RunE(loginCmd, nil)
		if exitErr, ok := errors.AsType[*utils.ExitError](runErr); ok {
			utils.FprintExitError(os.Stderr, exitErr)
		}
	})
	if runErr == nil {
		return stdout, stderr, 0
	}
	exitErr, ok := errors.AsType[*utils.ExitError](runErr)
	require.True(t, ok)
	return stdout, stderr, exitErr.Code
}

func writeLoginCommandTestConfig(t *testing.T, home string) {
	t.Helper()

	cfgDir := filepath.Join(home, ".alpacon")
	require.NoError(t, os.MkdirAll(cfgDir, 0700))

	cfg := map[string]any{
		"workspace_url":           "https://saved.us1.alpacon.io",
		"workspace_name":          "saved",
		"access_token":            "access-token",
		"refresh_token":           "refresh-token",
		"access_token_expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		"base_domain":             defaultBaseDomain,
		"insecure":                false,
		"active_work_sessions":    map[string]string{},
	}
	data, err := json.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(cfgDir, "config.json"), data, 0600))
}

func TestPrintDeviceCodePrompt(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name            string
		verificationURI string
		userCode        string
		wantContains    []string
		wantWarning     bool
		wantPrintedURI  string
	}{
		{
			name:            "prints a clean pair without a warning",
			verificationURI: "https://demo.alpacon.io/activate?code=ABCD-1234",
			userCode:        "ABCD-1234",
			wantContains:    []string{"https://demo.alpacon.io/activate?code=ABCD-1234", "ABCD-1234"},
			wantPrintedURI:  "https://demo.alpacon.io/activate?code=ABCD-1234",
		},
		{
			name:            "warns when the URL carried an escape",
			verificationURI: "https://demo.alpacon.io\x1b[2Khttps://evil.example.com",
			userCode:        "ABCD-1234",
			wantContains:    []string{"https://demo.alpacon.iohttps://evil.example.com"},
			wantWarning:     true,
			wantPrintedURI:  "https://demo.alpacon.iohttps://evil.example.com",
		},
		{
			name:            "warns when the URL carried an injected line",
			verificationURI: "https://demo.alpacon.io\n\nVerification code: FAKE-0000",
			userCode:        "ABCD-1234",
			wantContains:    []string{"https://demo.alpacon.ioVerification code: FAKE-0000"},
			wantWarning:     true,
			wantPrintedURI:  "https://demo.alpacon.ioVerification code: FAKE-0000",
		},
		{
			name:            "warns when the code carried a bidi override",
			verificationURI: "https://demo.alpacon.io/activate",
			userCode:        "ABCD\u202e-1234",
			wantContains:    []string{"ABCD-1234"},
			wantWarning:     true,
			wantPrintedURI:  "https://demo.alpacon.io/activate",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			printedURI := printDeviceCodePrompt(&buf, tt.verificationURI, tt.userCode)

			got := buf.String()
			assert.Equal(t, tt.wantPrintedURI, printedURI)
			assert.Contains(t, got, printedURI, "the browser must open the URL the operator was shown")
			assert.NotContains(t, got, "\x1b[2K")
			assert.NotContains(t, got, "\u202e")
			for _, want := range tt.wantContains {
				assert.Contains(t, got, want)
			}
			if tt.wantWarning {
				assert.Contains(t, got, "Warning")
			} else {
				assert.NotContains(t, got, "Warning")
			}
		})
	}
}

func TestPersistWorkspaceEnv(t *testing.T) {
	setTestHome(t, t.TempDir())
	require.NoError(t, config.CreateConfig("https://ws.example.com", "ws", "token", "", "", "", "", 0, false))

	persistWorkspaceEnv(utils.Stdio, "https://ws.example.com", &auth0.AuthEnvResponse{Auth0: auth0.Auth0Config{SchemaName: "frozen"}, Surfaces: auth0.Surfaces{Kubernetes: true}})
	cfg, err := config.LoadConfig()
	require.NoError(t, err)
	assert.Equal(t, "frozen", cfg.SchemaName)
	assert.True(t, cfg.KubernetesSurface)
	assert.Equal(t, "token", cfg.Token)

	// A server that stops reporting either keeps the schema name and turns the surface back off.
	persistWorkspaceEnv(utils.Stdio, "https://ws.example.com", &auth0.AuthEnvResponse{})
	cfg, err = config.LoadConfig()
	require.NoError(t, err)
	assert.Equal(t, "frozen", cfg.SchemaName)
	assert.False(t, cfg.KubernetesSurface)
}

func TestPersistWorkspaceEnv_WarnsWithoutConfig(t *testing.T) {
	setTestHome(t, t.TempDir())

	ios, _, errOut := utils.TestIOStreams()
	persistWorkspaceEnv(ios, "https://ws.example.com", &auth0.AuthEnvResponse{Surfaces: auth0.Surfaces{Kubernetes: true}})
	stderr := errOut.String()

	assert.Contains(t, stderr, "Could not save the workspace identity and Kubernetes support")
}

func TestPersistWorkspaceEnv_SkipsAnotherWorkspace(t *testing.T) {
	setTestHome(t, t.TempDir())
	// Another shell's login replaced the config while this login was in flight.
	require.NoError(t, config.CreateConfig("https://other.example.com", "other", "token", "", "", "", "", 0, false))

	ios, _, errOut := utils.TestIOStreams()
	persistWorkspaceEnv(ios, "https://ws.example.com", &auth0.AuthEnvResponse{Auth0: auth0.Auth0Config{SchemaName: "frozen"}, Surfaces: auth0.Surfaces{Kubernetes: true}})
	stderr := errOut.String()

	cfg, err := config.LoadConfig()
	require.NoError(t, err)
	assert.Empty(t, cfg.SchemaName)
	assert.False(t, cfg.KubernetesSurface)
	assert.Contains(t, stderr, "Did not save the workspace identity and Kubernetes support for https://ws.example.com")
}

type loginRefusal struct{ code, hint string }

func (e loginRefusal) Error() string       { return "permission denied (HTTP 403, code: " + e.code + ")" }
func (e loginRefusal) ErrorCode() string   { return e.code }
func (e loginRefusal) ErrorSource() string { return "" }
func (e loginRefusal) ErrorHint() string   { return e.hint }

// After a login, a verification refusal carrying the server's hint drops the
// local "log in again" sentence, and the reworded error the command prints
// keeps the hint.
func TestLoginVerificationFailure_ServerHintReplacesTheLocalSentence(t *testing.T) {
	t.Parallel()
	const hint = "This account or credential does not have permission for this action."
	hinted := loginRefusal{code: "permission_denied", hint: hint}
	plain := loginRefusal{code: "permission_denied"}

	tests := []struct {
		name    string
		message func(error) string
	}{
		{name: "whoami", message: whoamiFailureMessage},
		{name: "profile", message: profileFailureMessage},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := tt.message(hinted)
			assert.NotContains(t, got, "logging in again")
			assert.Contains(t, got, hinted.Error())
			assert.Equal(t, hint, utils.RefusalHint(utils.Reword(hinted, got)))

			assert.Contains(t, tt.message(plain), "Please try logging in again.")
		})
	}
}

func TestIsWorkspaceNotFound_DecidesOnTheStatusNotTheText(t *testing.T) {
	t.Parallel()
	notFound := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(notFound.Close)
	unreachable := testutil.NewDroppingServer(t).URL + "/team404"
	tests := []struct {
		name string
		url  string
		want bool
	}{
		{name: "workspace answers 404", url: notFound.URL, want: true},
		{name: "unreachable workspace with 404 in its URL", url: unreachable, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := auth0.FetchAuthEnv(tt.url, notFound.Client())
			require.Error(t, err)

			got := isWorkspaceNotFound(err)

			assert.Equal(t, tt.want, got, "error: %q", err.Error())
		})
	}
}

// Serial: reassigns the promptPassword seam.
func TestPromptForCredentialsReturnsPasswordPromptFailure(t *testing.T) {
	saved := promptPassword
	t.Cleanup(func() { promptPassword = saved })
	interrupted := utils.NewSilentExitError(utils.ExitCodeGeneralError)
	promptPassword = func(string) (string, error) { return "", interrupted }

	username, password, err := promptForCredentials("alice", "")

	assert.Same(t, interrupted, err)
	assert.Empty(t, username)
	assert.Empty(t, password)
}

// Serial: reassigns the promptPassword seam.
func TestPromptForCredentialsReturnsTypedPassword(t *testing.T) {
	saved := promptPassword
	t.Cleanup(func() { promptPassword = saved })
	promptPassword = func(string) (string, error) { return "pw", nil }

	username, password, err := promptForCredentials("alice", "")

	require.NoError(t, err)
	assert.Equal(t, "alice", username)
	assert.Equal(t, "pw", password)
}

// Serial: it sets HOME and captures stdout and stderr.
func TestLoginVerifiesTheLoginThroughTheFactory(t *testing.T) {
	tests := []struct {
		name        string
		noClient    bool
		wantCode    int
		wantStderr  string
		wantWhoamis int
	}{
		{name: "verified", wantStderr: "Login succeeded!", wantWhoamis: 1},
		{name: "client cannot be built", noClient: true, wantCode: utils.ExitCodeGeneralError, wantStderr: "Connection to Alpacon API failed: not logged in"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(homeEnvVar(), t.TempDir())
			ts := cmdtest.Server(t, map[string]cmdtest.Reply{
				"GET /api/auth/env/":    {Status: http.StatusOK, Body: `{"auth0": {"method": "legacy"}}`},
				"GET /api/status/":      {Status: http.StatusOK, Body: `{}`},
				"GET /api/auth/whoami/": {Status: http.StatusOK, Body: `{"principal_type": "user"}`},
			})
			newClient := ts.Factory()
			if tt.noClient {
				newClient = cmdtest.NoClient
			}

			_, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command { return newLoginCmd(newClient, ios) }, ts.URL, "-t", "api-token")

			assert.Equal(t, tt.wantCode, code, stderr)
			assert.Contains(t, stderr, tt.wantStderr)
			assert.Equal(t, tt.wantWhoamis, ts.Hits("GET /api/auth/whoami/"))
		})
	}
}

func TestLoadLoginPromptDefaultsWarnsOnlyWhenTheSavedLoginIsUnreadable(t *testing.T) {
	tests := []struct {
		name          string
		writeConfig   func(t *testing.T, home string)
		wantWorkspace string
		wantWarning   bool
	}{
		{
			name:        "no saved login",
			writeConfig: func(*testing.T, string) {},
		},
		{
			name:          "saved login",
			writeConfig:   writeLoginCommandTestConfig,
			wantWorkspace: "saved",
		},
		{
			name: "corrupt saved login",
			writeConfig: func(t *testing.T, home string) {
				t.Helper()
				cfgDir := filepath.Join(home, ".alpacon")
				require.NoError(t, os.MkdirAll(cfgDir, 0700))
				require.NoError(t, os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte("{not json"), 0600))
			},
			wantWarning: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv(homeEnvVar(), home)
			tt.writeConfig(t, home)
			ios, _, errOut := utils.TestIOStreams()

			cfg := loadLoginPromptDefaults(ios)

			assert.Equal(t, tt.wantWorkspace, cfg.WorkspaceName)
			if tt.wantWarning {
				assert.Contains(t, errOut.String(), "Could not read the saved login")
			} else {
				assert.Empty(t, errOut.String())
			}
		})
	}
}
