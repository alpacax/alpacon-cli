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
	previousStepLogs     = `[{"command":"alpacon exec logs ` + previousStep + `","description":"read the previous plan step's command"}]`
	heldStepLead         = "Held: the previous plan step (command " + previousStep + ") has not finished, so this command was not submitted. Waiting up to 60s for it...\n"
	heldStepFinished     = "The previous plan step finished but failed (status: completed, exit code 3), so this command cannot follow it. Tell the user, and do not send this command again unless they ask."
)

func heldStepUnfinished(status string) string {
	return "The previous plan step has not finished within 60s (status: " + status + "). Check it with 'alpacon exec logs " + previousStep + "' before sending this command again."
}

func heldStepJSON(message, previous string) string {
	return `{"ok":false,"status":"plan_step_waiting","exit_code":11,"message":"` + message + `","decision":"held","reason_class":"execution_order","previous_command":` + previous + `,"next_actions":` + previousStepLogs + `}`
}

type heldStepReply struct {
	status int
	body   string
}

// heldStepServer answers every submission with conflict and the reads of the previous step's
// command with reads in turn, the last one repeating. It counts both.
type heldStepServer struct {
	conflict      string
	reads         []heldStepReply
	submits, gets atomic.Int32
}

func (s *heldStepServer) handler(t *testing.T) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /api/servers/servers/":
			_, _ = w.Write([]byte(`{"count":1,"results":[{"id":"550e8400-e29b-41d4-a716-446655440000","name":"my-server"}]}`))
		case "POST /api/events/sessions/":
			w.WriteHeader(http.StatusForbidden)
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
// with that command's own exit code. The held command is never sent again.
func TestHeldPlanStepReportsTheFinishedPreviousStep(t *testing.T) {
	for _, tc := range []struct {
		name, format, stdout, stderr string
	}{
		{
			name: "table", format: utils.OutputFormatTable,
			stderr: heldStepLead + heldStepFinished + "\n",
		},
		{
			name: "json", format: utils.OutputFormatJSON,
			stdout: heldStepJSON(heldStepFinished, `{"id":"`+previousStep+`","status":"completed","finished":true,"success":false,"exit_code":3}`),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &heldStepServer{conflict: heldStepAnswer, reads: []heldStepReply{{body: previousStepRunning}, {body: previousStepFailed}}}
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

// A previous step that does not finish ends the wait within 60 seconds, reporting its last
// state; one held for approval has not finished either.
func TestHeldPlanStepEndsWithinTheWindow(t *testing.T) {
	for _, tc := range []struct{ name, body, status string }{
		{name: "running", body: previousStepRunning, status: "running"},
		{name: "awaiting approval", body: previousStepApproval, status: "awaiting_approval"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &heldStepServer{conflict: heldStepAnswer, reads: []heldStepReply{{body: tc.body}}}
			stdout, stderr, code, elapsed := runHeldStepInBubble(t, s, "--output", "json", "my-server", "id")
			assert.Equal(t, utils.ExitCodePlanStepWaiting, code, stderr)
			assert.JSONEq(t, heldStepJSON(heldStepUnfinished(tc.status), `{"id":"`+previousStep+`","status":"`+tc.status+`","finished":false,"success":null,"exit_code":null}`), stdout)
			assert.LessOrEqual(t, elapsed, 60*time.Second)
			assert.GreaterOrEqual(t, elapsed, 50*time.Second)
			assert.Equal(t, int32(1), s.submits.Load())
			assert.Greater(t, s.gets.Load(), int32(2))
		})
	}
	t.Run("table", func(t *testing.T) {
		s := &heldStepServer{conflict: heldStepAnswer, reads: []heldStepReply{{body: previousStepRunning}}}
		stdout, stderr, code, _ := runHeldStepInBubble(t, s, "my-server", "id")
		assert.Equal(t, utils.ExitCodePlanStepWaiting, code, stderr)
		assert.Empty(t, stdout)
		assert.Equal(t, heldStepLead+heldStepUnfinished("running")+"\n", stderr)
		assert.Equal(t, int32(1), s.submits.Load())
	})
}

// Between an approval and its delivery to the agent the server reports a phase-less error, which a
// previous step seen on hold has not finished with.
func TestHeldPlanStepWaitsThroughTheDeliveryAfterApproval(t *testing.T) {
	const delivering = `{"id":"` + previousStep + `","status":"error","error_phase":null,"success":null,"exit_code":null}`
	const succeeded = `{"id":"` + previousStep + `","status":"completed","success":true,"exit_code":0}`
	s := &heldStepServer{conflict: heldStepAnswer, reads: []heldStepReply{{body: previousStepApproval}, {body: delivering}, {body: succeeded}}}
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

// A step that succeeded lets the caller send the next one.
func TestHeldPlanStepAfterASuccessfulStepSaysToSendAgain(t *testing.T) {
	s := &heldStepServer{conflict: heldStepAnswer, reads: []heldStepReply{
		{body: `{"id":"` + previousStep + `","status":"completed","success":true,"exit_code":0}`},
	}}
	stdout, stderr, code, _ := runHeldStepInBubble(t, s, "--output", "json", "my-server", "id")

	assert.Equal(t, utils.ExitCodePlanStepWaiting, code, stderr)
	assert.JSONEq(t, heldStepJSON("The previous plan step finished (status: completed, exit code 0). Send this command again if it is still the next step.",
		`{"id":"`+previousStep+`","status":"completed","finished":true,"success":true,"exit_code":0}`), stdout)
}

// The streaming path, which submits through the event stream, waits the same way.
func TestHeldPlanStepOnTheStreamingPath(t *testing.T) {
	s := &heldStepServer{conflict: heldStepAnswer, reads: []heldStepReply{{body: previousStepFailed}}}
	stdout, stderr, code := runHeldStep(t, s, "--output", "json", "my-server", "id")
	assert.Equal(t, utils.ExitCodePlanStepWaiting, code, stderr)
	assert.JSONEq(t, heldStepJSON(heldStepFinished, `{"id":"`+previousStep+`","status":"completed","finished":true,"success":false,"exit_code":3}`), stdout)
	assert.Equal(t, int32(1), s.submits.Load())
	assert.Equal(t, int32(1), s.gets.Load())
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
