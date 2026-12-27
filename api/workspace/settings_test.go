package workspace

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	currentSettings = `{"first":false,"second":"kept"}`
	editedSettings  = `{"first":true,"second":"kept"}`
	savedSettings   = `{"first":true,"second":"kept","saved":true}`
)

// settingsServer answers GET with currentSettings and PATCH with savedSettings, and records each request as "METHOD body".
func settingsServer(t *testing.T, path string, getStatus, patchStatus int) (*client.AlpaconClient, *[]string) {
	t.Helper()
	var requests []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, path, r.URL.Path)
		sent, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read the %s body: %v", r.Method, err)
		}
		requests = append(requests, strings.TrimSpace(r.Method+" "+string(sent)))
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			w.WriteHeader(getStatus)
			_, _ = w.Write([]byte(currentSettings))
			return
		}
		w.WriteHeader(patchStatus)
		_, _ = w.Write([]byte(savedSettings))
	}))
	t.Cleanup(ts.Close)
	return &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}, &requests
}

// useEditor points $EDITOR at a script that turns false into true, or that changes nothing.
func useEditor(t *testing.T, changes bool) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in editor is a shell script")
	}
	script := "#!/bin/sh\n"
	if changes {
		script += "sed 's/false/true/' \"$1\" > \"$1.new\" && mv \"$1.new\" \"$1\"\n"
	}
	editor := filepath.Join(t.TempDir(), "editor")
	require.NoError(t, os.WriteFile(editor, []byte(script), 0o700))
	t.Setenv("EDITOR", editor)
}

func assertWrapsStatus(t *testing.T, err error, prefix string, status int) {
	t.Helper()
	cause := errors.Unwrap(err)
	require.Error(t, cause)
	require.EqualError(t, err, prefix+": "+cause.Error())
	assert.NotContains(t, cause.Error(), prefix)
	assert.Equal(t, status, utils.HTTPStatusCode(err))
}

func TestSettings_RetrieveFailureNamesTheSettings(t *testing.T) {
	t.Parallel()
	discardBody := func(get func(*client.AlpaconClient) ([]byte, error)) func(*client.AlpaconClient) error {
		return func(ac *client.AlpaconClient) error { _, err := get(ac); return err }
	}
	discardData := func(edit func(*client.AlpaconClient) (any, error)) func(*client.AlpaconClient) error {
		return func(ac *client.AlpaconClient) error { _, err := edit(ac); return err }
	}
	tests := []struct {
		name string
		path string
		call func(*client.AlpaconClient) error
		want string
	}{
		{"get access control", accessControlURL, discardBody(GetAccessControl), "failed to retrieve access control settings"},
		{"edit access control", accessControlURL, discardData(EditAccessControl), "failed to retrieve access control settings"},
		{"get authentication", authenticationURL, discardBody(GetAuthentication), "failed to retrieve authentication settings"},
		{"edit authentication", authenticationURL, discardData(EditAuthentication), "failed to retrieve authentication settings"},
		{"get preferences", preferencesURL, discardBody(GetPreferences), "failed to retrieve workspace preferences"},
		{"update preferences", preferencesURL, discardBody(UpdatePreferences), "failed to retrieve workspace preferences"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ac, requests := settingsServer(t, tt.path, http.StatusForbidden, http.StatusOK)

			err := tt.call(ac)

			assertWrapsStatus(t, err, tt.want, http.StatusForbidden)
			assert.Equal(t, []string{http.MethodGet}, *requests)
		})
	}
}

func TestEditSettings_ReturnsTheEditWithoutSendingIt(t *testing.T) {
	tests := []struct {
		name string
		path string
		edit func(*client.AlpaconClient) (any, error)
	}{
		{"access control", accessControlURL, EditAccessControl},
		{"authentication", authenticationURL, EditAuthentication},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			useEditor(t, true)
			ac, requests := settingsServer(t, tt.path, http.StatusOK, http.StatusOK)

			data, err := tt.edit(ac)

			require.NoError(t, err)
			assert.Equal(t, map[string]any{"first": true, "second": "kept"}, data)
			assert.Equal(t, []string{http.MethodGet}, *requests)
		})
		t.Run(tt.name+" unchanged", func(t *testing.T) {
			useEditor(t, false)
			ac, requests := settingsServer(t, tt.path, http.StatusOK, http.StatusOK)

			data, err := tt.edit(ac)

			assert.Equal(t, utils.ErrNoChanges, err)
			assert.Nil(t, data)
			assert.Equal(t, []string{http.MethodGet}, *requests)
		})
	}
}

func TestUpdatePreferences_SendsTheEdit(t *testing.T) {
	useEditor(t, true)
	ac, requests := settingsServer(t, preferencesURL, http.StatusOK, http.StatusOK)

	body, err := UpdatePreferences(ac)

	require.NoError(t, err)
	assert.JSONEq(t, savedSettings, string(body))
	assert.Equal(t, []string{http.MethodGet, http.MethodPatch + " " + editedSettings}, *requests)
}

func TestUpdatePreferences_UnchangedSendsNothing(t *testing.T) {
	useEditor(t, false)
	ac, requests := settingsServer(t, preferencesURL, http.StatusOK, http.StatusOK)

	_, err := UpdatePreferences(ac)

	assert.Equal(t, utils.ErrNoChanges, err)
	assert.Equal(t, []string{http.MethodGet}, *requests)
}

func TestUpdatePreferences_WrapsARefusedPatch(t *testing.T) {
	useEditor(t, true)
	ac, requests := settingsServer(t, preferencesURL, http.StatusOK, http.StatusForbidden)

	_, err := UpdatePreferences(ac)

	assertWrapsStatus(t, err, "failed to update workspace preferences", http.StatusForbidden)
	assert.Equal(t, []string{http.MethodGet, http.MethodPatch + " " + editedSettings}, *requests)
}
