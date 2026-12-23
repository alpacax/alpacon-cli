package iam

import (
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUserUpdateSessionPrincipalRefusal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in editor is a shell script")
	}

	const userPath = "/api/iam/users/550e8400-e29b-41d4-a716-446655440000/"
	build := func(user string) cmdtest.Build {
		server := cmdtest.Server(t, map[string]cmdtest.Reply{
			"GET /api/iam/users/": {Status: http.StatusOK, Body: `{"count":1,"results":[{"id":"550e8400-e29b-41d4-a716-446655440000","username":"alice"}]}`},
			"GET " + userPath:     {Status: http.StatusOK, Body: user},
			"PATCH " + userPath:   {Status: http.StatusForbidden, Body: sessionPrincipalRefusal},
		})
		return func(ios *utils.IOStreams) *cobra.Command { return newUserUpdateCmd(server.Factory(), ios) }
	}

	editor := filepath.Join(t.TempDir(), "editor")
	script := "#!/bin/sh\nsed 's/false/true/' \"$1\" > \"$1.new\" && cat \"$1.new\" > \"$1\" && rm \"$1.new\"\n"
	require.NoError(t, os.WriteFile(editor, []byte(script), 0o700))
	t.Setenv("EDITOR", editor)

	t.Run("reactivation points to the console", func(t *testing.T) {
		reactivate := build(`{"username":"alice","is_active":false}`)
		_, stderr, code := cmdtest.RunCaptured(reactivate, "alice")
		assertConsoleOnlyText(t, stderr, code)

		_, stderr, code = cmdtest.RunJSON(reactivate, "alice")
		assertConsoleOnlyJSON(t, sessionPrincipalRefusal, stderr, code)
	})

	t.Run("another field keeps the server hint", func(t *testing.T) {
		_, stderr, code := cmdtest.RunCaptured(build(`{"username":"alice","is_ldap_user":false}`), "alice")
		assert.Equal(t, utils.ExitCodeGeneralError, code)
		assert.Contains(t, stderr, "Hint: Only a person signed in can do this")
		assert.NotContains(t, stderr, consoleOnlyMessage)
	})
}
