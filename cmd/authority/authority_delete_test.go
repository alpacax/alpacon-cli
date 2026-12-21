package authority

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alpacax/alpacon-cli/api/cert"
	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// deleteError returns the error cert.DeleteCA gives back through the real
// client when the server answers status with body.
func deleteError(t *testing.T, status int, contentType, body string) error {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	ac := &client.AlpaconClient{HTTPClient: server.Client(), BaseURL: server.URL, Token: "test-token"}
	err := cert.DeleteCA(ac, "test-ca-id")
	require.Error(t, err)
	return err
}

func TestDeleteCAErrorText(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		contentType string
		body        string
		transport   error // set: the error never came from the server
		wantMatch   string
		wantNoMatch string
	}{
		{
			name:        "history refusal mapped",
			contentType: "application/json",
			body:        `{"code":"cert_authority_cannot_be_deleted"}`,
			wantMatch:   "run 'alpamon unregister' on that host",
			wantNoMatch: "Failed to delete the CA",
		},
		{
			name:        "another coded 400 falls back",
			contentType: "application/json",
			body:        `{"code":"cert_request_in_progress"}`,
			wantMatch:   "Failed to delete the CA",
			wantNoMatch: "alpamon unregister",
		},
		{
			name:        "non-JSON 400 falls back",
			contentType: "text/html",
			body:        "<html>Bad Request</html>",
			wantMatch:   "Failed to delete the CA",
			wantNoMatch: "alpamon unregister",
		},
		{
			name:      "transport error falls back",
			transport: errors.New("some network failure"),
			wantMatch: "Failed to delete the CA: some network failure",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := tt.transport
			if err == nil {
				err = deleteError(t, http.StatusBadRequest, tt.contentType, tt.body)
			}
			got := deleteCAErrorText("my-authority", err)
			assert.Contains(t, got, tt.wantMatch)
			if tt.wantNoMatch != "" {
				assert.NotContains(t, got, tt.wantNoMatch)
			}
		})
	}
}

// A refusal carrying the server's hint gives way to it: the local sentence is
// dropped and the reworded error the command prints keeps the hint.
func TestDeleteCAErrorText_ServerHintReplacesTheLocalSentence(t *testing.T) {
	t.Parallel()
	const hint = "Your roles do not allow this action; it needs a role that covers it."
	err := deleteError(t, http.StatusForbidden, "application/json", `{"code": "`+cert.CodeAuthorityCannotBeDeleted+`", "hint": "`+hint+`"}`)

	got := deleteCAErrorText("my-authority", err)
	assert.Equal(t, "Failed to delete the CA: "+err.Error()+".", got)
	assert.NotContains(t, got, "alpamon unregister")
	assert.Equal(t, hint, utils.RefusalHint(utils.Reword(err, got)))

	// The same code without a hint reaches the local sentence, so the case
	// above is the hint giving way and not a code the branch never matches.
	plain := deleteError(t, http.StatusForbidden, "application/json", `{"code": "`+cert.CodeAuthorityCannotBeDeleted+`"}`)
	assert.Contains(t, deleteCAErrorText("my-authority", plain), "alpamon unregister")
}

func TestDeleteCAErrorTextKeepsTheWarningOfAnUnknownOutcome(t *testing.T) {
	t.Parallel()
	refusal := deleteError(t, http.StatusForbidden, "application/json", `{"code": "`+cert.CodeAuthorityCannotBeDeleted+`"}`)

	got := deleteCAErrorText("my-authority", utils.MarkOutcomeUnknown(refusal))

	assert.Contains(t, got, "the server may already have acted on it")
}
