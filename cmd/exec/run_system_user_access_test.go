package exec

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const systemUserAccessDeniedSentence = "the account is login-disabled or expired—run as an account that can log in"

// Serial: runExecHelper sets HOME.
func TestExecSystemUserAccessDeniedExplainsTheRefusal(t *testing.T) {
	for _, format := range []string{utils.OutputFormatTable, utils.OutputFormatJSON} {
		t.Run(format, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/servers/servers/":
					_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47","name":"my-server"}]}`))
				case "/api/events/commands/":
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"code":"system_user_access_denied","field_errors":{"non_field_errors":[{"code":"system_user_access_denied","message":"Invalid input."}]}}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer ts.Close()

			stdout, stderr, exit := runExecHelper(t, ts.URL, "--output", format, "bob@my-server", "--", "uptime")
			assert.Equal(t, utils.ExitCodeGeneralError, exit, stderr)
			assert.Empty(t, stdout)
			if format == utils.OutputFormatTable {
				assert.Equal(t, "Error: failed to execute command on 'my-server' server: "+systemUserAccessDeniedSentence+"\n", stderr)
				return
			}
			var envelope utils.JSONErrorEnvelope[map[string]any]
			require.NoError(t, json.Unmarshal([]byte(stderr), &envelope), stderr)
			assert.Equal(t, "system_user_access_denied", envelope.ErrorCode)
			assert.Equal(t, "failed to execute command on 'my-server' server: "+systemUserAccessDeniedSentence, envelope.Message)
		})
	}
}
