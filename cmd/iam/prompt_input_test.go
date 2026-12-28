package iam

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/alpacax/alpacon-cli/api/server"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Serial: it swaps os.Stdin and sets HOME.
// An exiting prompt would end the test binary here instead of returning.
func TestPromptPaths_ReturnTheNoInputFailureOnClosedStdin(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	savedStdin := os.Stdin
	t.Cleanup(func() { os.Stdin = savedStdin })
	tests := []struct {
		name string
		run  func() error
	}{
		{name: "member add", run: func() error {
			cmd := newMemberAddCmd(cmdtest.NoClient, utils.Stdio)
			return cmd.RunE(cmd, nil)
		}},
		{name: "member delete", run: func() error {
			cmd := newMemberDeleteCmd(cmdtest.NoClient, utils.Stdio)
			return cmd.RunE(cmd, nil)
		}},
		{name: "group create", run: func() error { _, err := promptForGroup(utils.Stdio, nil); return err }},
		{name: "user create", run: func() error { _, err := promptForUser(nil); return err }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stdin, err := os.Open(os.DevNull)
			require.NoError(t, err)
			t.Cleanup(func() { _ = stdin.Close() })
			os.Stdin = stdin

			err = tt.run()

			exitErr, ok := errors.AsType[*utils.ExitError](err)
			require.True(t, ok, "want an ExitError, got %v", err)
			assert.Equal(t, utils.ExitCodeGeneralError, exitErr.Code)
			assert.Equal(t, "No input received.", exitErr.Error())
		})
	}
}

// Serial: it swaps os.Stdin.
func TestSelectServerIDsTakesTheIDsFromTheListShown(t *testing.T) {
	savedStdin := os.Stdin
	t.Cleanup(func() { os.Stdin = savedStdin })
	servers := []server.ServerAttributes{{ID: "id-web", Name: "web-01"}, {ID: "id-db", Name: "db-01"}, {Name: "no-id"}}
	tests := []struct {
		name    string
		input   string
		want    []string
		wantErr string
	}{
		{name: "chosen order", input: "2,1\n", want: []string{"id-db", "id-web"}},
		{name: "past the list", input: "4\n", wantErr: "Invalid server index: 4"},
		{name: "listed without an ID", input: "1,3\n", wantErr: `Failed to select server "no-id": the server returned an unusable server ID`},
		{name: "zero", input: "0\n", wantErr: "Invalid server index: 0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "stdin")
			require.NoError(t, os.WriteFile(path, []byte(tt.input), 0o600))
			stdin, err := os.Open(path)
			require.NoError(t, err)
			t.Cleanup(func() { _ = stdin.Close() })
			os.Stdin = stdin

			got, err := selectServerIDs(servers)

			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
