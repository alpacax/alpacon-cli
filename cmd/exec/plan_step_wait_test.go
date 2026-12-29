package exec

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alpacax/alpacon-cli/client"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	previousStep         = "5f0c6c1e-8f4a-4d7e-9a51-2b7c1d3e4f60"
	previousStepDetail   = "/api/events/commands/" + previousStep + "/"
	previousStepWait     = `{"kind":"wait_for_command","command":"` + previousStep + `","status_path":"` + previousStepDetail + `"}`
	heldStepAnswer       = `{"code":"command_execution_plan_step_waiting","decision":"held","reason_class":"execution_order","next_step":` + previousStepWait + `}`
	previousStepRunning  = `{"id":"` + previousStep + `","status":"running","success":null,"exit_code":null}`
	previousStepApproval = `{"id":"` + previousStep + `","status":"awaiting_approval","success":null,"exit_code":null}`
	previousStepFailed   = `{"id":"` + previousStep + `","status":"completed","success":false,"exit_code":3}`
	previousStepDone     = `{"id":"` + previousStep + `","status":"completed","success":true,"exit_code":0}`
	previousStepLogs     = `[{"command":"alpacon exec logs ` + previousStep + `","description":"read the previous plan step's command"}]`
	heldStepLead         = "Held: the previous plan step (command " + previousStep + ") has not finished, so this command was not submitted. Waiting up to 60s for it...\n"
	heldStepTellTheUser  = ", so this command cannot follow it. Tell the user, and do not send this command again unless they ask."
	heldStepFinished     = "The previous plan step finished but failed (status: completed, exit code 3)" + heldStepTellTheUser
	heldStepIfSucceeded  = "Send this command again only if that step succeeded and this is still the next step. If it failed or never ran, tell the user instead."
)

func heldStepUnfinished(status string) string {
	return "The previous plan step has not finished within 60s (status: " + status + "). Check it with 'alpacon exec logs " + previousStep + "' before sending this command again."
}

func heldStepJSON(message, previous string) string {
	return `{"ok":false,"status":"plan_step_waiting","exit_code":11,"message":"` + message + `","decision":"held","reason_class":"execution_order","previous_command":` + previous + `,"next_actions":` + previousStepLogs + `}`
}

type heldStepReply struct {
	status     int
	body       string
	retryAfter string
}

// heldStepServer answers every submission with conflict and the reads of the previous step's
// command with reads in turn, the last one repeating. It counts both. With stream it also opens
// the event stream a submission goes through, and counts those; without, exec falls back to polling.
type heldStepServer struct {
	conflict               string
	reads                  []heldStepReply
	stream                 bool
	submits, gets, streams atomic.Int32
}

func (s *heldStepServer) handler(t *testing.T) http.Handler {
	t.Helper()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.stream && r.URL.Path == "/ws/" {
			conn, err := upgrader.Upgrade(w, r, nil)
			if !assert.NoError(t, err) {
				return
			}
			defer func() { _ = conn.Close() }()
			s.streams.Add(1)
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if s.stream && r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /api/servers/servers/":
			_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"550e8400-e29b-41d4-a716-446655440000","name":"my-server"}]}`))
		case "POST /api/events/sessions/":
			if !s.stream {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`{"id":"s","websocket_url":"ws://` + r.Host + `/ws/","channel_id":"ch"}`))
		case "POST /api/events/commands/":
			s.submits.Add(1)
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(s.conflict))
		case "GET " + previousStepDetail:
			n := int(s.gets.Add(1))
			if len(s.reads) == 0 {
				t.Errorf("the previous step was read, but this test gives no answer for it")
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			reply := s.reads[min(n, len(s.reads))-1]
			if reply.retryAfter != "" {
				w.Header().Set("Retry-After", reply.retryAfter)
			}
			if reply.status != 0 {
				w.WriteHeader(reply.status)
			}
			_, _ = w.Write([]byte(reply.body))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
}

// runHeldStepInBubble runs exec against s on the fake clock of a synctest bubble and returns how
// long the run took on it. Serial: it sets HOME and swaps stdio.
func runHeldStepInBubble(t *testing.T, s *heldStepServer, args ...string) (stdout, stderr string, exitCode int, elapsed time.Duration) {
	t.Helper()
	var ps *testutil.PipeServer
	newClient := func() (*client.AlpaconClient, error) {
		ac, err := testClientFactory(ps.URL)()
		if err != nil {
			return nil, err
		}
		ac.HTTPClient = ps.Client()
		return ac, nil
	}
	around := func(run func()) {
		synctest.Test(t, func(t *testing.T) {
			ps = testutil.NewPipeServer(t, s.handler(t))
			started := time.Now()
			run()
			elapsed = time.Since(started)
		})
	}
	stdout, stderr, exitCode = runInProcessAround(t, testutil.PipeServerURL, newClient, around, "", "", args)
	return stdout, stderr, exitCode, elapsed
}

// runHeldStep runs exec against s served by httptest on the real clock. Serial, as runExecHelper.
func runHeldStep(t *testing.T, s *heldStepServer, args ...string) (stdout, stderr string, exitCode int) {
	t.Helper()
	ts := httptest.NewServer(s.handler(t))
	t.Cleanup(ts.Close)
	return runExecHelper(t, ts.URL, args...)
}

// A held plan step waits for the previous step's command and reports it once it has finished,
// with that command's own exit code. Only a reported success lets the caller send the next step.
// The held command is never sent again.
func TestHeldPlanStepReportsTheFinishedPreviousStep(t *testing.T) {
	const id = `{"id":"` + previousStep + `",`
	for _, tc := range []struct {
		name, format, last, stdout, stderr string
	}{
		{
			name: "table", format: utils.OutputFormatTable, last: previousStepFailed,
			stderr: heldStepLead + heldStepFinished + "\n",
		},
		{
			name: "json", format: utils.OutputFormatJSON, last: previousStepFailed,
			stdout: heldStepJSON(heldStepFinished, id+`"status":"completed","finished":true,"success":false,"exit_code":3}`),
		},
		{
			name: "succeeded", format: utils.OutputFormatJSON, last: previousStepDone,
			stdout: heldStepJSON("The previous plan step finished (status: completed, exit code 0). Send this command again if it is still the next step.",
				id+`"status":"completed","finished":true,"success":true,"exit_code":0}`),
		},
		{
			name: "failed without a success field", format: utils.OutputFormatJSON,
			last: id + `"status":"failed","success":null,"exit_code":23}`,
			stdout: heldStepJSON("The previous plan step finished but failed (status: failed, exit code 23)"+heldStepTellTheUser,
				id+`"status":"failed","finished":true,"success":null,"exit_code":23}`),
		},
		{
			name: "a status this CLI does not know", format: utils.OutputFormatJSON,
			last: id + `"status":"future_status","success":null,"exit_code":null}`,
			stdout: heldStepJSON("The previous plan step ended, but the server did not say whether it succeeded (status: future_status). Check it with 'alpacon exec logs "+previousStep+"'. "+heldStepIfSucceeded,
				id+`"status":"future_status","finished":true,"success":null,"exit_code":null}`),
		},
		{
			name: "terminated while running", format: utils.OutputFormatJSON,
			last: id + `"status":"cancelled","error_phase":"terminated","success":false,"exit_code":null,"result":"partial"}`,
			stdout: heldStepJSON("The previous plan step finished but failed (status: cancelled)"+heldStepTellTheUser,
				id+`"status":"cancelled","finished":true,"success":false,"exit_code":null}`),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &heldStepServer{conflict: heldStepAnswer, reads: []heldStepReply{{body: previousStepRunning}, {body: tc.last}}}
			stdout, stderr, code, _ := runHeldStepInBubble(t, s, "--output", tc.format, "my-server", "id")
			assert.Equal(t, utils.ExitCodePlanStepWaiting, code, stderr)
			if tc.stdout == "" {
				assert.Empty(t, stdout)
			} else {
				assert.JSONEq(t, tc.stdout, stdout)
			}
			if tc.format == utils.OutputFormatJSON {
				assert.Empty(t, stderr)
			} else {
				assert.Equal(t, tc.stderr, stderr)
			}
			assert.Equal(t, int32(1), s.submits.Load())
			assert.Equal(t, int32(2), s.gets.Load())
		})
	}
}

// A previous step that does not finish ends the wait within 60 seconds, reporting its last state.
func TestHeldPlanStepEndsWithinTheWindow(t *testing.T) {
	t.Run("json", func(t *testing.T) {
		s := &heldStepServer{conflict: heldStepAnswer, reads: []heldStepReply{{body: previousStepRunning}}}
		stdout, stderr, code, elapsed := runHeldStepInBubble(t, s, "--output", "json", "my-server", "id")
		assert.Equal(t, utils.ExitCodePlanStepWaiting, code, stderr)
		assert.JSONEq(t, heldStepJSON(heldStepUnfinished("running"), `{"id":"`+previousStep+`","status":"running","finished":false,"success":null,"exit_code":null}`), stdout)
		assert.LessOrEqual(t, elapsed, 60*time.Second)
		assert.GreaterOrEqual(t, elapsed, 50*time.Second)
		assert.Equal(t, int32(1), s.submits.Load())
		assert.Greater(t, s.gets.Load(), int32(2))
	})
	t.Run("table", func(t *testing.T) {
		s := &heldStepServer{conflict: heldStepAnswer, reads: []heldStepReply{{body: previousStepRunning}}}
		stdout, stderr, code, _ := runHeldStepInBubble(t, s, "my-server", "id")
		assert.Equal(t, utils.ExitCodePlanStepWaiting, code, stderr)
		assert.Empty(t, stdout)
		assert.Equal(t, heldStepLead+heldStepUnfinished("running")+"\n", stderr)
		assert.Equal(t, int32(1), s.submits.Load())
	})
}

// Between an approval and its delivery to the agent the server reports a phase-less error, which
// still counts as unfinished.
func TestHeldPlanStepWaitsThroughTheDeliveryAfterApproval(t *testing.T) {
	const delivering = `{"id":"` + previousStep + `","status":"error","error_phase":null,"success":null,"exit_code":null}`
	s := &heldStepServer{conflict: heldStepAnswer, reads: []heldStepReply{{body: delivering}, {body: previousStepRunning}, {body: previousStepDone}}}
	stdout, stderr, code, _ := runHeldStepInBubble(t, s, "--output", "json", "my-server", "id")
	assert.Equal(t, utils.ExitCodePlanStepWaiting, code, stderr)
	assert.JSONEq(t, heldStepJSON("The previous plan step finished (status: completed, exit code 0). Send this command again if it is still the next step.",
		`{"id":"`+previousStep+`","status":"completed","finished":true,"success":true,"exit_code":0}`), stdout)
	assert.Equal(t, int32(1), s.submits.Load())
	assert.Equal(t, int32(3), s.gets.Load())
}

// A command the server refused or cancelled never ran, so the held step cannot follow it.
func TestHeldPlanStepReportsAPreviousStepThatNeverRan(t *testing.T) {
	for _, status := range []string{"denied", "rejected", "cancelled"} {
		t.Run(status, func(t *testing.T) {
			s := &heldStepServer{conflict: heldStepAnswer, reads: []heldStepReply{
				{body: `{"id":"` + previousStep + `","status":"` + status + `","success":false,"exit_code":null}`},
			}}
			stdout, stderr, code, elapsed := runHeldStepInBubble(t, s, "--output", "json", "my-server", "id")

			assert.Equal(t, utils.ExitCodePlanStepWaiting, code, stderr)
			assert.JSONEq(t, heldStepJSON("The previous plan step ended without running (status: "+status+"), so this command cannot follow it. Tell the user, and do not send this command again unless they ask.",
				`{"id":"`+previousStep+`","status":"`+status+`","finished":false,"success":false,"exit_code":null}`), stdout)
			assert.Equal(t, int32(1), s.gets.Load())
			assert.Less(t, elapsed, time.Second)
		})
	}
}

// The server may still accept a late result for a command whose agent timed out, and a phase-less
// error is a command on its way to the agent, whichever read shows it first.
func TestHeldPlanStepKeepsWaitingWhileThePreviousStepIsOpen(t *testing.T) {
	for _, tc := range []struct{ name, fields string }{
		{name: "late result", fields: `"status":"stuck","error_phase":"agent_timeout"`},
		{name: "delivering", fields: `"status":"error","error_phase":null`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &heldStepServer{conflict: heldStepAnswer, reads: []heldStepReply{
				{body: `{"id":"` + previousStep + `",` + tc.fields + `,"success":null,"exit_code":null}`},
				{body: `{"id":"` + previousStep + `","status":"completed","success":true,"exit_code":0}`},
			}}
			stdout, stderr, code, _ := runHeldStepInBubble(t, s, "--output", "json", "my-server", "id")

			assert.Equal(t, utils.ExitCodePlanStepWaiting, code, stderr)
			assert.Contains(t, stdout, `"exit_code": 0`)
			assert.Equal(t, int32(2), s.gets.Load())
		})
	}
}

// A script --upload wrote before the held submission stays on the server, so the command to send
// next must not upload it again.
func TestHeldPlanStepAfterAnUploadSaysNotToUploadAgain(t *testing.T) {
	original := uploadContentAs
	t.Cleanup(func() { uploadContentAs = original })
	uploadContentAs = func(*client.AlpaconClient, string, string, []byte, string, string, string, bool) (utils.CreatedStep, error) {
		return utils.CreatedStep{Step: "upload", ID: "550e8400-e29b-41d4-a716-446655440000"}, nil
	}
	local := t.TempDir() + "/deploy.sh"
	require.NoError(t, os.WriteFile(local, []byte("echo ok\n"), 0600))
	s := &heldStepServer{conflict: heldStepAnswer, reads: []heldStepReply{{body: previousStepFailed}}}

	stdout, stderr, code := runHeldStep(t, s, "--output", "json", "--upload", "--file", "/tmp/deploy.sh", "--file-from", local, "my-server")

	assert.Equal(t, utils.ExitCodePlanStepWaiting, code, stderr)
	assert.Contains(t, stdout, "The script is already on the server, so leave out --upload and --overwrite when you send it again.")
}

// --detach promises not to wait, so a held step answers at once, without reading the previous one.
func TestHeldPlanStepUnderDetachReturnsAtOnce(t *testing.T) {
	const held = "The previous plan step (command " + previousStep + ") has not finished, so this command was not submitted. Check it with 'alpacon exec logs " + previousStep + "' before sending this command again."
	for _, tc := range []struct{ format, stdout, stderr string }{
		{format: utils.OutputFormatTable, stderr: held + "\n"},
		{format: utils.OutputFormatJSON, stdout: heldStepJSON(held, `{"id":"`+previousStep+`","finished":false,"success":null,"exit_code":null}`)},
	} {
		t.Run(tc.format, func(t *testing.T) {
			s := &heldStepServer{conflict: heldStepAnswer}
			stdout, stderr, code, elapsed := runHeldStepInBubble(t, s, "--output", tc.format, "--detach", "my-server", "id")

			assert.Equal(t, utils.ExitCodePlanStepWaiting, code, stderr)
			assert.Equal(t, tc.stderr, stderr)
			if tc.stdout == "" {
				assert.Empty(t, stdout)
			} else {
				assert.JSONEq(t, tc.stdout, stdout)
			}
			assert.Less(t, elapsed, time.Second)
			assert.Equal(t, int32(1), s.submits.Load())
			assert.Zero(t, s.gets.Load())
		})
	}
}

// A purpose demand stays open for about a minute, so the wait ends at once and names its answer.
func TestHeldPlanStepStopsWhenThePreviousStepNeedsItsPurpose(t *testing.T) {
	s := &heldStepServer{conflict: heldStepAnswer, reads: []heldStepReply{
		{body: `{"id":"` + previousStep + `","status":"awaiting_purpose","success":null,"exit_code":null}`},
	}}
	stdout, stderr, code, elapsed := runHeldStepInBubble(t, s, "--output", "json", "my-server", "id")

	assert.Equal(t, utils.ExitCodePlanStepWaiting, code, stderr)
	var report struct {
		Message         string `json:"message"`
		PreviousCommand struct {
			Status   string `json:"status"`
			Finished bool   `json:"finished"`
		} `json:"previous_command"`
		NextActions []utils.NextAction `json:"next_actions"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &report))
	assert.Equal(t, "awaiting_purpose", report.PreviousCommand.Status)
	assert.False(t, report.PreviousCommand.Finished)
	assert.Contains(t, report.Message, "alpacon exec purpose "+previousStep)
	assert.Contains(t, report.Message, "Send this command again only if that step succeeded")
	assert.Contains(t, report.Message, "If it failed or never ran, tell the user instead.")
	require.Len(t, report.NextActions, 2)
	assert.Contains(t, report.NextActions[0].Command, "alpacon exec purpose "+previousStep)
	assert.Less(t, elapsed, time.Second)
	assert.Equal(t, int32(1), s.gets.Load())
}

// An approval takes a person, so the wait ends at once and says so.
func TestHeldPlanStepStopsWhenThePreviousStepNeedsApproval(t *testing.T) {
	s := &heldStepServer{conflict: heldStepAnswer, reads: []heldStepReply{{body: previousStepApproval}}}
	stdout, stderr, code, elapsed := runHeldStepInBubble(t, s, "--output", "json", "my-server", "id")

	assert.Equal(t, utils.ExitCodePlanStepWaiting, code, stderr)
	assert.JSONEq(t, heldStepJSON("The previous plan step is waiting for a person to approve it. Tell the user, then check the result with 'alpacon exec logs "+previousStep+"'. "+heldStepIfSucceeded,
		`{"id":"`+previousStep+`","status":"awaiting_approval","finished":false,"success":null,"exit_code":null}`), stdout)
	assert.Less(t, elapsed, time.Second)
	assert.Equal(t, int32(1), s.gets.Load())
}

// A throttled or failed read is retried inside the window, and what the last good read showed is
// what gets reported.
func TestHeldPlanStepRetriesAFailedRead(t *testing.T) {
	running, done := heldStepReply{body: previousStepRunning}, heldStepReply{body: previousStepDone}
	throttled := heldStepReply{status: http.StatusTooManyRequests, body: `{"detail":"Slow down."}`, retryAfter: "30"}
	failing := heldStepReply{status: http.StatusBadGateway, body: `{"detail":"Bad gateway."}`}
	const early = "The previous plan step had not finished when the wait ended early, after 31s, because reading it kept failing or the server asked to slow down (status: running). Check it with 'alpacon exec logs " + previousStep + "' before sending this command again."
	for _, tc := range []struct {
		name    string
		reads   []heldStepReply
		code    int
		want    string
		gets    int32
		elapsed time.Duration
	}{
		{name: "after a 429's Retry-After", reads: []heldStepReply{throttled, done}, code: utils.ExitCodePlanStepWaiting, want: "The previous plan step finished", gets: 2, elapsed: 30 * time.Second},
		{name: "a 429 that outlasts the window", reads: []heldStepReply{running, throttled}, code: utils.ExitCodePlanStepWaiting, want: early, gets: 3, elapsed: 31 * time.Second},
		{name: "429 on every read", reads: []heldStepReply{throttled}, code: utils.ExitCodeGeneralError, gets: 2, elapsed: 30 * time.Second},
		{name: "a server error that clears", reads: []heldStepReply{failing, failing, done}, code: utils.ExitCodePlanStepWaiting, want: "The previous plan step finished", gets: 3, elapsed: 3 * time.Second},
		{name: "server errors up to the cap", reads: []heldStepReply{running, failing}, code: utils.ExitCodeGeneralError, gets: 1 + utils.MaxConsecutivePollFailures, elapsed: 16 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &heldStepServer{conflict: heldStepAnswer, reads: tc.reads}
			stdout, stderr, code, elapsed := runHeldStepInBubble(t, s, "--output", "json", "my-server", "id")

			assert.Equal(t, tc.code, code, stderr)
			if tc.want == "" {
				assert.Empty(t, stdout)
				assert.Contains(t, stderr, "command_execution_plan_step_waiting")
			} else {
				assert.Contains(t, stdout, tc.want)
			}
			assert.Equal(t, tc.gets, s.gets.Load())
			assert.InDelta(t, tc.elapsed.Seconds(), elapsed.Seconds(), 1)
			assert.Equal(t, int32(1), s.submits.Load())
		})
	}
}

// A blocked AI agent has to stop, so the refusal of the read is the final error, not the held
// answer with its command to run.
func TestHeldPlanStepReportsABlockedAgent(t *testing.T) {
	for code, body := range map[string]string{
		utils.AgentBlocked:           testutil.AgentBlockedBody,
		utils.WorkspaceAgentsBlocked: testutil.WorkspaceAgentsBlockedBody,
	} {
		t.Run(code, func(t *testing.T) {
			s := &heldStepServer{conflict: heldStepAnswer, reads: []heldStepReply{{body: previousStepRunning}, {status: http.StatusForbidden, body: body}}}
			stdout, stderr, exitCode, _ := runHeldStepInBubble(t, s, "--output", "json", "my-server", "id")

			assert.Equal(t, utils.ExitCodeGeneralError, exitCode, stderr)
			assert.Empty(t, stdout)
			var envelope utils.JSONErrorEnvelope[map[string]any]
			require.NoError(t, json.Unmarshal([]byte(stderr), &envelope), stderr)
			assert.Equal(t, code, envelope.ErrorCode)
			assert.NotContains(t, stderr, "exec logs")
			assert.Equal(t, int32(2), s.gets.Load())
			assert.Equal(t, int32(1), s.submits.Load())
		})
	}
}

// The streaming path, which submits through the event stream, waits the same way.
func TestHeldPlanStepOnTheStreamingPath(t *testing.T) {
	s := &heldStepServer{conflict: heldStepAnswer, stream: true, reads: []heldStepReply{{body: previousStepFailed}}}
	stdout, stderr, code := runHeldStep(t, s, "--output", "json", "my-server", "id")
	assert.Equal(t, utils.ExitCodePlanStepWaiting, code, stderr)
	assert.JSONEq(t, heldStepJSON(heldStepFinished, `{"id":"`+previousStep+`","status":"completed","finished":true,"success":false,"exit_code":3}`), stdout)
	assert.Equal(t, int32(1), s.streams.Load())
	assert.Equal(t, int32(1), s.submits.Load())
	assert.Equal(t, int32(1), s.gets.Load())
}

// A 409 the server did not mark held is a refusal, even when it names a command to wait for.
func TestConflictWithoutAHeldDecisionIsNotWaitedOn(t *testing.T) {
	for name, decision := range map[string]string{"absent": "", "denied": `"decision":"denied",`} {
		t.Run(name, func(t *testing.T) {
			s := &heldStepServer{conflict: `{"code":"future_conflict",` + decision + `"reason_class":"execution_order","next_step":` + previousStepWait + `}`}
			stdout, stderr, code := runHeldStep(t, s, "--output", "json", "my-server", "id")
			assert.Equal(t, utils.ExitCodeGeneralError, code, stderr)
			assert.Empty(t, stdout)
			assert.Contains(t, stderr, "future_conflict")
			assert.Equal(t, int32(1), s.submits.Load())
			assert.Zero(t, s.gets.Load())
		})
	}
}

// A 409 without reason_class is an ordinary conflict: no wait, and the error it always was.
func TestConflictWithoutReasonClassIsNotWaitedOn(t *testing.T) {
	s := &heldStepServer{conflict: `{"code":"future_conflict","decision":"held","next_step":` + previousStepWait + `}`}
	stdout, stderr, code := runHeldStep(t, s, "--output", "json", "--detach", "my-server", "id")
	assert.Equal(t, utils.ExitCodeGeneralError, code, stderr)
	assert.Empty(t, stdout)
	var envelope utils.JSONErrorEnvelope[map[string]any]
	require.NoError(t, json.Unmarshal([]byte(stderr), &envelope), stderr)
	assert.Equal(t, "future_conflict", envelope.ErrorCode)
	assert.Equal(t, http.StatusConflict, envelope.HTTPStatus)
	assert.Empty(t, envelope.NextActions)
	assert.Equal(t, int32(1), s.submits.Load())
	assert.Zero(t, s.gets.Load())
}

// When the previous step cannot be read, the held answer is reported as the refusal it is,
// pointing at that command, and nothing is sent again.
func TestHeldPlanStepFallsBackWhenThePreviousStepIsUnreadable(t *testing.T) {
	s := &heldStepServer{conflict: heldStepAnswer, reads: []heldStepReply{{status: http.StatusNotFound, body: `{"detail":"Not found."}`}}}
	stdout, stderr, code := runHeldStep(t, s, "--output", "json", "my-server", "id")
	assert.Equal(t, utils.ExitCodeGeneralError, code, stderr)
	assert.Empty(t, stdout)
	lines := strings.Split(strings.TrimSuffix(stderr, "\n"), "\n")
	var envelope utils.JSONErrorEnvelope[map[string]any]
	require.NoError(t, json.Unmarshal([]byte(lines[len(lines)-1]), &envelope), stderr)
	assert.Equal(t, "command_execution_plan_step_waiting", envelope.ErrorCode)
	assert.Equal(t, http.StatusConflict, envelope.HTTPStatus)
	require.Len(t, envelope.NextActions, 1)
	assert.Equal(t, []string{"alpacon", "--output", "json", "exec", "logs", previousStep}, envelope.NextActions[0].Argv)
	assert.Equal(t, int32(1), s.submits.Load())
	assert.Equal(t, int32(1), s.gets.Load())
}

func TestExecHelpDocumentsTheHeldPlanStepExit(t *testing.T) {
	t.Parallel()
	ios, _, _ := utils.TestIOStreams()
	long := NewExecCmd(nil, ios).Long
	assert.Contains(t, long, "Exit code 11")
	assert.Contains(t, long, "finished")
	assert.Contains(t, long, "still running")
}
