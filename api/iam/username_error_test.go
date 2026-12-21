package iam

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUsernameErrorMessage(t *testing.T) {
	t.Parallel()
	tests := []struct {
		code      string
		wantOK    bool
		wantMatch string
	}{
		{"user_username_invalid", true, "lowercase letters"},
		{"user_username_disallowed", true, "reserved"},
		{"user_username_in_use", true, "already in use"},
		{"user_username_already_set", true, "already set"},
		{"approval_superuser_approve_required", true, "superuser approval"},
		{"some_unknown_code", false, ""},
		{"", false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.code, func(t *testing.T) {
			msg, ok := UsernameErrorMessage(tt.code)
			assert.Equal(t, tt.wantOK, ok)
			if tt.wantOK {
				assert.Contains(t, msg, tt.wantMatch)
			} else {
				assert.Empty(t, msg)
			}
		})
	}
}

func TestIsRetryableUsernameError(t *testing.T) {
	t.Parallel()
	assert.True(t, isRetryableUsernameError("user_username_invalid"))
	assert.True(t, isRetryableUsernameError("user_username_disallowed"))
	assert.True(t, isRetryableUsernameError("user_username_in_use"))
	assert.False(t, isRetryableUsernameError("user_username_already_set"))
	assert.False(t, isRetryableUsernameError("approval_superuser_approve_required"))
	assert.False(t, isRetryableUsernameError("unknown"))
}

func TestHandleUsernameRequired_NonTTY(t *testing.T) {
	// Replace stdin with a pipe so IsInteractiveShell() reports non-TTY; otherwise
	// running `go test` from a terminal would enter the prompt loop and hang.
	orig := os.Stdin
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		os.Stdin = orig
		_ = r.Close()
		_ = w.Close()
	})
	os.Stdin = r

	_, err = HandleUsernameRequired(nil)
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "alpacon username set")
		assert.NotContains(t, err.Error(), "Please enter")
	}
}

// usernameRefusal is a coded refusal of the username update.
type usernameRefusal struct{ code, hint string }

func (e usernameRefusal) Error() string       { return "permission denied (HTTP 403, code: " + e.code + ")" }
func (e usernameRefusal) ErrorCode() string   { return e.code }
func (e usernameRefusal) ErrorSource() string { return "" }
func (e usernameRefusal) ErrorHint() string   { return e.hint }

func TestUsernameFailure(t *testing.T) {
	t.Parallel()
	const hint = "Nobody but you could approve this request; it needs a superuser's approval."

	t.Run("a hinted refusal stops with the refusal kept", func(t *testing.T) {
		t.Parallel()
		refusal := usernameRefusal{code: codeUsernameApproval, hint: hint}
		warning, alreadySet, stop := usernameFailure(refusal)
		assert.Empty(t, warning)
		assert.False(t, alreadySet)
		require.Error(t, stop)
		assert.Equal(t, "failed to set username: "+refusal.Error(), stop.Error())
		assert.NotContains(t, stop.Error(), "pending superuser approval")
		assert.Equal(t, hint, utils.RefusalHint(stop))
		code, _ := utils.ParseErrorResponse(stop)
		assert.Equal(t, codeUsernameApproval, code)
	})

	t.Run("the same code without a hint keeps the local message", func(t *testing.T) {
		t.Parallel()
		_, _, stop := usernameFailure(usernameRefusal{code: codeUsernameApproval})
		require.Error(t, stop)
		assert.Equal(t, usernameErrors[codeUsernameApproval].message, stop.Error())
	})

	t.Run("a retryable code asks again", func(t *testing.T) {
		t.Parallel()
		warning, alreadySet, stop := usernameFailure(usernameRefusal{code: codeUsernameInUse})
		assert.Equal(t, usernameErrors[codeUsernameInUse].message, warning)
		assert.False(t, alreadySet)
		assert.NoError(t, stop)
	})

	t.Run("an already set username carries on", func(t *testing.T) {
		t.Parallel()
		warning, alreadySet, stop := usernameFailure(usernameRefusal{code: codeUsernameAlreadySet})
		assert.Empty(t, warning)
		assert.True(t, alreadySet)
		assert.NoError(t, stop)
	})

	t.Run("an unmapped refusal keeps its chain", func(t *testing.T) {
		t.Parallel()
		_, _, stop := usernameFailure(usernameRefusal{code: "permission_denied", hint: hint})
		require.Error(t, stop)
		assert.Equal(t, hint, utils.RefusalHint(stop))
	})
}

func TestPromptUsername_EndsOnceStopped(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// lines are what successive reads return.
		lines []string
		// stopAtRead stops the caller during that read (from 1); 0 never stops.
		stopAtRead int
		// stopAtStart stops the caller before the prompt asks at all.
		stopAtStart bool
		// noStopCheck passes no stop function, as HandleUsernameRequired does.
		noStopCheck bool
		// firstRefusal makes the first POST answer 400 with this code.
		firstRefusal string
		// stopOnRefusal stops the caller when that refusal is answered.
		stopOnRefusal bool
		wantErr       error
		wantReads     int
		wantPosts     int32
	}{
		{name: "running", lines: []string{"alice"}, wantReads: 1, wantPosts: 1},
		{name: "no stop check", lines: []string{"alice"}, noStopCheck: true, wantReads: 1, wantPosts: 1},
		{name: "empty line asks again", lines: []string{"", "alice"}, wantReads: 2, wantPosts: 1},
		{name: "stopped before the prompt", lines: []string{"alice"}, stopAtStart: true, wantErr: ErrUsernameSetupStopped},
		{name: "stopped during the read", lines: []string{"alice"}, stopAtRead: 1, wantErr: ErrUsernameSetupStopped, wantReads: 1},
		{name: "empty line after a stop", lines: []string{""}, stopAtRead: 1, wantErr: ErrUsernameSetupStopped, wantReads: 1},
		{name: "stopped after a retryable refusal", lines: []string{"alice", "bob"}, firstRefusal: codeUsernameInUse,
			stopOnRefusal: true, wantErr: ErrUsernameSetupStopped, wantReads: 1, wantPosts: 1},
		{name: "retryable refusal asks again", lines: []string{"alice", "bob"}, firstRefusal: codeUsernameInUse,
			wantReads: 2, wantPosts: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var stopped atomic.Bool
			stopped.Store(tt.stopAtStart)
			var posts atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != usernameURL {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if posts.Add(1) == 1 && tt.firstRefusal != "" {
					if tt.stopOnRefusal {
						stopped.Store(true)
					}
					w.WriteHeader(http.StatusBadRequest)
					_, _ = fmt.Fprintf(w, `{"code":%q}`, tt.firstRefusal)
					return
				}
				_, _ = io.WriteString(w, `{"username":"alice"}`)
			}))
			t.Cleanup(ts.Close)
			ac := &client.AlpaconClient{HTTPClient: ts.Client(), BaseURL: ts.URL}
			reads := 0
			read := func() (string, error) {
				reads++
				if reads == tt.stopAtRead {
					stopped.Store(true)
				}
				if reads > len(tt.lines) {
					t.Errorf("read %d past the scripted lines", reads)
					return "", errors.New("no more input")
				}
				return tt.lines[reads-1], nil
			}
			stop := stopped.Load
			if tt.noStopCheck {
				stop = nil
			}

			response, err := promptUsername(ac, read, stop)

			assert.Equal(t, tt.wantReads, reads)
			assert.Equal(t, tt.wantPosts, posts.Load())
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				assert.Nil(t, response)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "alice", response.Username)
		})
	}
}

// The refusal answers a redirect hop, so asking again would send a second update.
func TestUsernameFailureStopsAtAnUnknownOutcome(t *testing.T) {
	t.Parallel()
	for _, code := range []string{codeUsernameInUse, codeUsernameAlreadySet, codeUsernameApproval} {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			marked := utils.MarkOutcomeUnknown(usernameRefusal{code: code})

			warning, alreadySet, stop := usernameFailure(marked)

			assert.Empty(t, warning)
			assert.False(t, alreadySet)
			assert.True(t, utils.IsOutcomeUnknown(stop), "error: %v", stop)
		})
	}
}
