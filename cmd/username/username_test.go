package username

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/config"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSetUsernameErrorText(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		err        error
		wantMatch  string
		wantDetail string
	}{
		{name: "in_use mapped", err: hintedRefusal{code: "user_username_in_use"}, wantMatch: "already in use"},
		{name: "disallowed mapped", err: hintedRefusal{code: "user_username_disallowed"}, wantMatch: "reserved"},
		{name: "invalid mapped", err: hintedRefusal{code: "user_username_invalid"}, wantMatch: "lowercase letters"},
		{name: "unknown falls back", err: errors.New("some network failure"), wantMatch: "Failed to set username", wantDetail: "some network failure"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := setUsernameErrorText(tt.err)
			assert.Contains(t, got, tt.wantMatch)
			if tt.wantDetail != "" {
				assert.Contains(t, got, tt.wantDetail)
			}
		})
	}
}

func TestUsernameGetCommand_StripsControlSequences(t *testing.T) {
	usernameGetCmd := newUsernameGetCmd(client.NewAlpaconAPIClient, utils.Stdio)
	// JSON escapes it on the wire, so what reaches the printer is a real ESC byte.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"username":"alice\u001b[2K\rroot"}`))
	}))
	defer ts.Close()

	t.Setenv("HOME", t.TempDir())
	require.NoError(t, config.CreateConfig(ts.URL, "ws", "token", "", "", "", "", 0, false))

	got := testutil.CaptureStdout(t, func() { assert.NoError(t, usernameGetCmd.RunE(usernameGetCmd, nil)) })

	assert.NotContains(t, got, "\x1b")
	assert.NotContains(t, got, "\r")
	assert.Contains(t, got, "alice")
	assert.Contains(t, got, "root")
}

type hintedRefusal struct{ code, hint string }

func (e hintedRefusal) Error() string       { return "request refused (code: " + e.code + ")" }
func (e hintedRefusal) ErrorCode() string   { return e.code }
func (e hintedRefusal) ErrorSource() string { return "" }
func (e hintedRefusal) ErrorHint() string   { return e.hint }

func TestSetUsernameErrorText_ServerHintReplacesTheLocalSentence(t *testing.T) {
	t.Parallel()
	const hint = "Pick a username nobody else in the workspace uses."
	err := hintedRefusal{code: "user_username_in_use", hint: hint}

	got := setUsernameErrorText(err)
	assert.Equal(t, "Failed to set username: "+err.Error(), got)
	assert.Equal(t, hint, utils.RefusalHint(utils.Reword(err, got)))

	assert.Contains(t, setUsernameErrorText(hintedRefusal{code: "user_username_in_use"}), "already in use")
}

func TestSetUsernameErrorTextKeepsTheWarningOfAnUnknownOutcome(t *testing.T) {
	t.Parallel()
	marked := utils.MarkOutcomeUnknown(hintedRefusal{code: "user_username_in_use"})

	got := setUsernameErrorText(marked)

	assert.Contains(t, got, "the server may already have acted on it")
}
