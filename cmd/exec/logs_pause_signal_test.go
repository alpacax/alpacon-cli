package exec

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/alpacax/alpacon-cli/utils"
)

const (
	pausedBannerTitle    = "==== ALPACON: SESSION PAUSED ===="
	definiteHoldPause    = "is paused by a held command. An authorized person must use Resume on it"
	conditionalHoldPause = "may be paused by a held command. If it is, an authorized person must use Resume on it"
)

// TestHeldCommandPauseBannerFollowsTheCurrentSessionState pins when a hold's pause marker raises the banner.
func TestHeldCommandPauseBannerFollowsTheCurrentSessionState(t *testing.T) {
	const session = `"work_session":{"id":"550e8400-e29b-41d4-a716-446655440000","status":`
	tests := []struct {
		name       string
		fields     string
		wantBanner int
		wantBody   string
	}{
		{name: "marker_and_paused", fields: `,"work_session_paused":true,` + session + `"paused"}`, wantBanner: 1, wantBody: definiteHoldPause},
		{name: "marker_without_a_session_state", fields: `,"work_session_paused":true`, wantBanner: 1, wantBody: conditionalHoldPause},
		{name: "marker_and_active", fields: `,"work_session_paused":true,` + session + `"active"}`},
		{name: "marker_and_expired", fields: `,"work_session_paused":true,` + session + `"expired"}`},
		{name: "paused_without_a_marker", fields: `,` + session + `"paused"}`},
	}
	paths := []struct {
		name string
		run  func(t *testing.T, url string) (string, int)
	}{
		{name: "exec", run: func(t *testing.T, url string) (string, int) {
			t.Helper()
			_, stderr, code := runExecHelper(t, url, "prod", "--", "sudo", "reboot")
			return stderr, code
		}},
		{name: "logs", run: func(t *testing.T, url string) (string, int) {
			t.Helper()
			_, stderr, code := runExecLogsHelper(t, url, utils.OutputFormatTable, assigneeJobID)
			return stderr, code
		}},
		{name: "logs_wait", run: func(t *testing.T, url string) (string, int) {
			t.Helper()
			_, stderr, code := runExecLogsHelper(t, url, utils.OutputFormatTable, "--wait", "--timeout", "50ms", assigneeJobID)
			return stderr, code
		}},
	}
	for _, tt := range tests {
		for _, path := range paths {
			t.Run(tt.name+"/"+path.name, func(t *testing.T) {
				ts := newHeldCommandServer(t, tt.fields)

				stderr, exitCode := path.run(t, ts.URL)

				assert.Equal(t, utils.ExitCodePendingApproval, exitCode, "stderr: %s", stderr)
				assert.Equal(t, tt.wantBanner, strings.Count(stderr, pausedBannerTitle), "stderr: %s", stderr)
				assert.NotContains(t, stderr, "critical denial")
				if tt.wantBody != "" {
					assert.Contains(t, stderr, tt.wantBody)
				}
			})
		}
	}
}

// TestRefusedCommandPauseBannerFollowsThePauseCodeAndTheCurrentSessionState pins a refusal's pause banner in exec logs.
func TestRefusedCommandPauseBannerFollowsThePauseCodeAndTheCurrentSessionState(t *testing.T) {
	const session = `,"work_session":{"id":"550e8400-e29b-41d4-a716-446655440000","status":`
	tests := []struct {
		name       string
		read       string
		wantBanner int
	}{
		{name: "denied_by_a_pause_another_command_raised", read: `"status":"denied","denial_code":"session_paused"` + session + `"paused"}`, wantBanner: 1},
		{name: "superseded_by_a_pause", read: `"status":"denied","denial_code":"superseded_by_pause"` + session + `"paused"}`, wantBanner: 1},
		{name: "rejected_hold_that_paused_the_session", read: `"status":"rejected","rejection_cause":"approval_rejected","rejection_gate":"approval","work_session_paused":true` + session + `"paused"}`, wantBanner: 1},
		{name: "rejected_hold_whose_session_resumed", read: `"status":"rejected","rejection_cause":"approval_rejected","rejection_gate":"approval","work_session_paused":true` + session + `"active"}`},
	}
	for _, tt := range tests {
		for _, wait := range []bool{false, true} {
			name := tt.name + "/logs"
			args := []string{logsWaitJobID}
			if wait {
				name, args = tt.name+"/logs_wait", []string{"--wait", "--timeout", "10s", logsWaitJobID}
			}
			t.Run(name, func(t *testing.T) {
				ts, _ := newJobServer(t, ok(`{"id":"`+logsWaitJobID+`",`+tt.read+`}`))

				_, stderr, exitCode := runExecLogsHelper(t, ts.URL, utils.OutputFormatTable, args...)

				assert.Equal(t, utils.ExitCodeNotApproved, exitCode, "stderr: %s", stderr)
				assert.Equal(t, tt.wantBanner, strings.Count(stderr, pausedBannerTitle), "stderr: %s", stderr)
			})
		}
	}
}
