package revoke

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync"
	"testing"

	"github.com/alpacax/alpacon-cli/pkg/cmdtest"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	revokeCertID      = "550e8400-e29b-41d4-a716-446655440000"
	revokeRequestID   = "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47"
	revokeCreateRoute = "POST /api/cert/revoke-requests/"
)

func recordingServer(t *testing.T) (*httptest.Server, func() []map[string]any) {
	t.Helper()
	var mu sync.Mutex
	var bodies []map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method+" "+r.URL.Path != revokeCreateRoute {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		raw, err := io.ReadAll(r.Body)
		var body map[string]any
		if err == nil {
			err = json.Unmarshal(raw, &body)
		}
		if err != nil {
			t.Errorf("unreadable request body: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id": "` + revokeRequestID + `"}`))
	}))
	t.Cleanup(ts.Close)
	return ts, func() []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		return bodies
	}
}

// withoutTerminal runs the test as if stdin were not a terminal: the prompt gate reads false and stdin is at EOF.
func withoutTerminal(t *testing.T) {
	t.Helper()
	oldInteractive, oldStdin := isInteractive, os.Stdin
	in, w, err := os.Pipe()
	require.NoError(t, err)
	require.NoError(t, w.Close())
	isInteractive = func() bool { return false }
	os.Stdin = in
	t.Cleanup(func() {
		isInteractive, os.Stdin = oldInteractive, oldStdin
		_ = in.Close()
	})
}

func TestRevokeCreateWithoutTerminalSendsWithoutAskingForADescription(t *testing.T) {
	withoutTerminal(t)
	tests := []struct {
		name string
		args []string
		want map[string]any
	}{
		{
			name: "no description is sent when none is given",
			args: []string{"--certificate", revokeCertID, "--reason", "1"},
			want: map[string]any{"certificate": revokeCertID, "reason": float64(1)},
		},
		{
			name: "reason zero and a given description are both sent",
			args: []string{"--certificate", revokeCertID, "--reason", "0", "--requested-reason", "Key left on a laptop"},
			want: map[string]any{"certificate": revokeCertID, "reason": float64(0), "requested_reason": "Key left on a laptop"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts, bodies := recordingServer(t)

			_, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command {
				return newRevokeCreateCmd(cmdtest.ClientFactory(ts), ios)
			}, tt.args...)

			assert.Equal(t, 0, code, stderr)
			assert.Contains(t, stderr, "Revoke request created: "+revokeRequestID)
			require.Len(t, bodies(), 1)
			assert.Equal(t, tt.want, bodies()[0])
		})
	}
}

func TestRevokeCreateRefusesBeforeAnyRequest(t *testing.T) {
	withoutTerminal(t)
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "certificate blank", args: []string{"--certificate", "  ", "--reason", "1"}, want: "Non-interactive mode requires --certificate."},
		{name: "reason missing", args: []string{"--certificate", revokeCertID}, want: "Non-interactive mode requires --reason."},
		{name: "both missing", args: nil, want: "Non-interactive mode requires --certificate and --reason."},
		{name: "reason not accepted with a valid certificate", args: []string{"--certificate", revokeCertID, "--reason", "7"}, want: "Invalid --reason 7. Accepted values: 0=Unspecified, 1=Key compromise, 2=CA compromise, 3=Affiliation changed, 4=Superseded, 5=Cessation of operation, 6=Certificate hold, 9=Privilege withdrawn, 10=AA compromise."},
		{name: "reason not accepted and certificate missing", args: []string{"--reason", "7"}, want: "Non-interactive mode requires --certificate. Invalid --reason 7. Accepted values: 0=Unspecified, 1=Key compromise, 2=CA compromise, 3=Affiliation changed, 4=Superseded, 5=Cessation of operation, 6=Certificate hold, 9=Privilege withdrawn, 10=AA compromise."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := cmdtest.Server(t, map[string]cmdtest.Reply{
				revokeCreateRoute: {Status: http.StatusCreated, Body: `{"id": "` + revokeRequestID + `"}`},
			})

			_, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command {
				return newRevokeCreateCmd(ts.Factory(), ios)
			}, tt.args...)

			assert.Equal(t, utils.ExitCodeUsageError, code)
			assert.Contains(t, stderr, tt.want)
			assert.NotContains(t, stderr, "No input received")
			assert.Zero(t, ts.Hits(revokeCreateRoute))
		})
	}
}

func TestRevokeCreateHelpListsTheAcceptedReasons(t *testing.T) {
	t.Parallel()

	stdout, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command {
		return newRevokeCreateCmd(cmdtest.NoClient, ios)
	}, "--help")

	assert.Equal(t, 0, code, stderr)
	for _, r := range revokeReasons {
		assert.Contains(t, stdout, strconv.Itoa(r.code)+" = "+r.name)
		assert.Contains(t, stdout, strconv.Itoa(r.code)+"="+r.name)
	}
	assert.NotContains(t, stdout, "0-10")
}

func TestRevokeCreateInTerminalPromptsOnlyForWhatIsMissing(t *testing.T) {
	oldInteractive, oldStdin := isInteractive, os.Stdin
	isInteractive = func() bool { return true }
	t.Cleanup(func() { isInteractive, os.Stdin = oldInteractive, oldStdin })

	tests := []struct {
		name     string
		args     []string
		input    string
		want     map[string]any
		wantWarn string
	}{
		{
			name:     "rejected reason is asked for again and a given description is not asked for",
			args:     []string{"--certificate", revokeCertID, "--requested-reason", ""},
			input:    "7\n1\n",
			want:     map[string]any{"certificate": revokeCertID, "reason": float64(1)},
			wantWarn: "Reason 7 is not accepted.",
		},
		{
			name:  "every omitted value is asked for",
			args:  nil,
			input: revokeCertID + "\n4\nReplaced by a new key\n",
			want:  map[string]any{"certificate": revokeCertID, "reason": float64(4), "requested_reason": "Replaced by a new key"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in, w, err := os.Pipe()
			require.NoError(t, err)
			_, err = w.WriteString(tt.input)
			require.NoError(t, err)
			require.NoError(t, w.Close())
			t.Cleanup(func() { _ = in.Close() })
			os.Stdin = in
			ts, bodies := recordingServer(t)

			_, stderr, code := cmdtest.RunCaptured(func(ios *utils.IOStreams) *cobra.Command {
				return newRevokeCreateCmd(cmdtest.ClientFactory(ts), ios)
			}, tt.args...)

			assert.Equal(t, 0, code, stderr)
			assert.Contains(t, stderr, "Revoke request created: "+revokeRequestID)
			if tt.wantWarn != "" {
				assert.Contains(t, stderr, tt.wantWarn)
			}
			require.Len(t, bodies(), 1)
			assert.Equal(t, tt.want, bodies()[0])
		})
	}
}

func TestRevokeCreateAgentWithOptionalDescription(t *testing.T) {
	withoutTerminal(t)
	ts, bodies := recordingServer(t)
	build := func(ios *utils.IOStreams) *cobra.Command {
		ios.SetOutputDefaults("", true)
		return newRevokeCreateCmd(cmdtest.ClientFactory(ts), ios)
	}
	args := []string{"--certificate", revokeCertID, "--reason", "0"}

	isInteractive = func() bool { return true }
	stdout, stderr, code := cmdtest.RunCaptured(build, args...)
	assert.Equal(t, utils.ExitCodeUsageError, code)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, `"error_code":"usage_error"`)
	assert.Contains(t, stderr, "--requested-reason")
	assert.Empty(t, bodies())

	isInteractive = func() bool { return false }
	_, stderr, code = cmdtest.RunCaptured(build, args...)
	assert.Equal(t, 0, code, stderr)
	require.Len(t, bodies(), 1)
	assert.Equal(t, map[string]any{"certificate": revokeCertID, "reason": float64(0)}, bodies()[0])
}
