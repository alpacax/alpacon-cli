package websh

import (
	"net/http"
	"testing"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
)

const testJoinURL = "https://myws.us1.alpacon.io/websh/join?channel=550e8400-e29b-41d4-a716-446655440000&region=us1"

func TestJoinSendsTheURLsChannelFromEitherForm(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args []string
	}{
		{name: "positional URL", args: []string{"join", testJoinURL, "-p", "my-session-pass"}},
		{name: "positional URL after the password", args: []string{"join", "--password", "my-session-pass", testJoinURL}},
		{name: "url flag", args: []string{"join", "--url", testJoinURL, "--password", "my-session-pass"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var requests []string
			newClient := stubClient(func(r *http.Request) (int, string) {
				requests = append(requests, r.Method+" "+r.URL.Path)
				return http.StatusForbidden, `{"detail": "boom"}`
			})

			stderr, code := executeWebsh(newClient, tt.args...)

			assert.Equal(t, utils.ExitCodeGeneralError, code)
			assert.Contains(t, stderr, "Failed to join the session:")
			assert.Equal(t, []string{"POST /api/websh/user-channels/550e8400-e29b-41d4-a716-446655440000/join/"}, requests)
		})
	}
}

func TestJoinRefusesAMissingDoubledOrBlankURLBeforeAnyRequest(t *testing.T) {
	t.Parallel()
	const (
		missing = "Provide the shared session URL, as an argument or with --url."
		doubled = "Give the shared session URL once: as an argument or with --url, not both."
		blank   = "The shared session URL is empty."
	)
	tests := []struct {
		name       string
		args       []string
		wantStderr string
	}{
		{name: "neither form", args: []string{"join", "-p", "x"}, wantStderr: missing},
		{name: "both forms", args: []string{"join", testJoinURL, "--url", testJoinURL, "-p", "x"}, wantStderr: doubled},
		{name: "positional URL with an empty url flag", args: []string{"join", testJoinURL, "--url=", "-p", "x"}, wantStderr: doubled},
		{name: "empty url flag", args: []string{"join", "--url=", "-p", "x"}, wantStderr: blank},
		{name: "empty positional URL", args: []string{"join", "", "-p", "x"}, wantStderr: blank},
		{name: "url flag of spaces", args: []string{"join", "--url", "  ", "-p", "x"}, wantStderr: blank},
		{name: "two positional URLs", args: []string{"join", testJoinURL, testJoinURL, "-p", "x"}, wantStderr: "accepts at most 1 arg(s), received 2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			built := false
			newClient := func() (*client.AlpaconClient, error) {
				built = true
				return noClient()
			}

			ios, _, _ := utils.TestIOStreams()

			stderr, code := cmdtest.Run(NewWebshCmd(newClient, ios), tt.args...)

			assert.Equal(t, utils.ExitCodeUsageError, code)
			assert.Contains(t, stderr, tt.wantStderr)
			assert.False(t, built, "no client may be built, so no request is sent")
		})
	}
}
