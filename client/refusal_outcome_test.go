package client

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	priorCommand = "5f0c6c1e-8f4a-4d7e-9a51-2b7c1d3e4f60"
	priorStatus  = "/api/events/commands/" + priorCommand + "/"
	priorStep    = `{"kind":"wait_for_command","command":"` + priorCommand + `","status_path":"` + priorStatus + `"}`
	issuedWait   = `,"reason_class":"execution_order","next_step":` + priorStep
)

func TestRefusalOutcomeWireGoldens(t *testing.T) {
	t.Parallel()
	for _, status := range []int{402, 403, 405, 429} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()
			body := `{"code":"permission_denied","gate":"role","missing":"role","hint":"See your roles.","next":"/api/work-sessions/sessions/1/"` + issuedWait + `}`
			err := sendRefusalWithRetryAfter(t, status, "12", body)
			assert.Equal(t, status, utils.HTTPStatusCode(err))
			assert.Equal(t, "permission_denied", utils.StructuredErrorCode(err))
			assert.NotContains(t, err.Error(), "reason_class")
			assert.NotContains(t, err.Error(), "next_step")
			assert.Equal(t, 12*time.Second, utils.RetryAfter(err))
			assert.Equal(t, []utils.NextAction{{Command: "alpacon exec logs " + priorCommand, Argv: []string{"alpacon", "exec", "logs", priorCommand}}}, utils.RefusalNextActions(err))
			assertRefusalFields(t, err, `{"gate":"role","missing":"role","hint":"See your roles.","next":"/api/work-sessions/sessions/1/"`+issuedWait+`}`)
		})
	}
	t.Run("an authentication refusal without an outcome", func(t *testing.T) {
		t.Parallel()
		err := sendRefusal(t, http.StatusUnauthorized, `{"code":"auth_ip_not_allowed"}`)
		assert.Equal(t, "auth_ip_not_allowed", utils.StructuredErrorCode(err))
		assert.Empty(t, utils.RefusalNextActions(err))
		assertRefusalFields(t, err, `null`)
	})
	t.Run("trailing data", func(t *testing.T) {
		t.Parallel()
		err := sendRefusal(t, http.StatusTooManyRequests, `{"code":"api_rate_limited"`+issuedWait+`} {}`)
		assert.False(t, utils.HasRefusalOutcome(err))
		assert.Empty(t, utils.RefusalNextActions(err))
		assertRefusalFields(t, err, `null`)
	})
}

func TestRefusalWithoutObjectEnvelope(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body, message string
	}{
		{"JSON string", `"Retry after \u0036\u0030 seconds."`, "Retry after 60 seconds."},
		{"JSON string with controls", `"\u001b[31mRetry later.\u001b[0m\nCheck your quota."`, "Retry later. Check your quota."},
		{"unreadable object", `{"detail":"Retry after 60 seconds."} {}`, "HTTP 429"},
		{"null", `null`, "HTTP 429"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := sendRefusal(t, http.StatusTooManyRequests, tc.body)
			require.EqualError(t, err, tc.message)
			assert.Equal(t, http.StatusTooManyRequests, utils.HTTPStatusCode(err))
		})
	}
}

func TestRefusalProjectionAllowlist(t *testing.T) {
	t.Parallel()
	body := `{"code":"permission_denied","gate":"role","sequence":9007199254740993,"detail_extra":{"keep":[1,true]},"reason_class":"execution_order","next_step":{"kind":"wait_for_command","command":"` + priorCommand + `","status_path":"` + priorStatus + `","rule":"CANARY","rule_body":{"secret":"CANARY","number":1e400}}}`
	err := sendRefusal(t, http.StatusMethodNotAllowed, body)
	fields := assertRefusalFields(t, err, `{"gate":"role","sequence":9007199254740993,"detail_extra":{"keep":[1,true]}`+issuedWait+`}`)
	assert.Contains(t, fields, `"sequence":9007199254740993`)
	assert.NotContains(t, err.Error(), "CANARY")
}

func TestIssuedOutcomeSurvivesEnvironmentErrorRedaction(t *testing.T) {
	t.Parallel()
	err := sendRefusal(t, http.StatusTooManyRequests, `{"code":"command_invalid_env","secret":"CANARY"`+issuedWait+`}`)
	assert.True(t, utils.HasIssuedRefusalStep(err))
	assert.True(t, utils.IsUnprocessedRequestError(utils.MarkSubmission(err)))
	assertRefusalFields(t, err, `{`+strings.TrimPrefix(issuedWait, ",")+`}`)
}

func TestPlanStopKeepsRefusalOutput(t *testing.T) {
	t.Parallel()
	const fields = `"gate":"plan","axis":"server","hint":"Free a server slot or upgrade your plan.","reason_class":"plan","next_step":{"kind":"stop"}`
	for _, contentType := range []string{"application/json", "application/problem+json"} {
		t.Run(contentType, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", contentType)
				w.WriteHeader(http.StatusPaymentRequired)
				_, _ = w.Write([]byte(`{"code":"server_limit_exceeded",` + fields + `}`))
			}))
			t.Cleanup(ts.Close)
			_, err := newTestClient(ts.URL).SendPostRequest("/api/test/", struct{}{})
			require.EqualError(t, err, "plan limit reached: servers. Upgrade: "+selfHostedBillingWords+". Talk to us: "+talkToUsURL)
			assert.True(t, utils.HasIssuedRefusalStep(err))
			assert.False(t, utils.IsUnprocessedRequestError(utils.MarkSubmission(err)))
			assertRefusalFields(t, err, `{`+fields+`}`)
			ios, _, stderr := utils.TestIOStreams()
			ios.PrintRefusalHints(stderr, err)
			assert.Equal(t, "Hint: Free a server slot or upgrade your plan.\nReason: plan\nNext step: stop\n", stderr.String())
		})
	}
}

func TestThrottleKeepsRetryAfterDespiteResponseReadErrors(t *testing.T) {
	t.Parallel()
	const body = `{"next_step":` + priorStep + `}`
	for _, tc := range []struct {
		name, contentType, body string
		truncated, issued       bool
	}{
		{name: "JSON subtype", contentType: "application/problem+json", body: body, issued: true},
		{name: "truncated framing with step", contentType: "application/json", body: body, truncated: true, issued: true},
		{name: "truncated framing without step", contentType: "application/json", body: `{}`, truncated: true},
		{name: "incomplete JSON and framing", contentType: "application/json", body: `{"code":`, truncated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				w.Header().Set("Retry-After", "7")
				if tc.truncated {
					w.Header().Set("Content-Length", strconv.Itoa(len(tc.body)+1))
				}
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(ts.Close)
			_, err := newTestClient(ts.URL).SendPostRequest("/api/test/", struct{}{})
			require.Error(t, err)
			assert.Equal(t, tc.issued, utils.HasIssuedRefusalStep(err))
			assert.False(t, utils.HasRefusalOutcome(err))
			assert.False(t, utils.HasExecutableRefusalStep(err))
			assert.True(t, utils.IsUnprocessedRequestError(utils.MarkSubmission(err)))
			assert.Equal(t, 7*time.Second, utils.RetryAfter(err))
			if tc.issued {
				assertRefusalFields(t, err, `null`)
			}
		})
	}
}

func TestRefusalOutcomeRejectsUnsafeHandles(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, step string }{
		{"different command", strings.Replace(priorStep, priorStatus, "/api/events/commands/550e8400-e29b-41d4-a716-446655440000/", 1)},
		{"absolute URL", strings.Replace(priorStep, priorStatus, "https://my.example"+priorStatus, 1)},
		{"scheme relative URL", strings.Replace(priorStep, priorStatus, "//my.example"+priorStatus, 1)},
		{"query", strings.Replace(priorStep, priorStatus, priorStatus+"?k=v", 1)},
		{"fragment", strings.Replace(priorStep, priorStatus, priorStatus+"#job", 1)},
		{"encoded slash", strings.Replace(priorStep, priorStatus, strings.TrimSuffix(priorStatus, "/")+"%2f", 1)},
		{"traversal", strings.Replace(priorStep, priorStatus, "/api/events/commands/../commands/"+priorCommand+"/", 1)},
		{"missing trailing slash", strings.Replace(priorStep, priorStatus, strings.TrimSuffix(priorStatus, "/"), 1)},
		{"uppercase UUID", strings.ReplaceAll(priorStep, priorCommand, strings.ToUpper(priorCommand))},
		{"command of the wrong type", strings.Replace(priorStep, `"`+priorCommand+`"`, `123`, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := sendRefusal(t, http.StatusForbidden, `{"code":"permission_denied","hint":"See your roles.","reason_class":"execution_order","next_step":`+tc.step+`}`)
			assert.Equal(t, []utils.NextAction{{Description: "See your roles."}}, utils.RefusalNextActions(err))
			assertRefusalFields(t, err, `{"hint":"See your roles.","reason_class":"execution_order","next_step":{"kind":"wait_for_command"}}`)
		})
	}
	t.Run("wrong status", func(t *testing.T) {
		t.Parallel()
		err := sendRefusal(t, http.StatusBadRequest, `{"code":"permission_denied"`+issuedWait+`}`)
		assert.False(t, utils.HasRefusalOutcome(err))
		assert.Empty(t, utils.RefusalNextActions(err))
	})
	t.Run("invalid reason and kind", func(t *testing.T) {
		t.Parallel()
		err := sendRefusal(t, http.StatusMethodNotAllowed, `{"code":"permission_denied","reason_class":["CANARY"],"next_step":{"kind":"CANARY","rule":"CANARY"}}`)
		assert.False(t, utils.HasRefusalOutcome(err))
		assert.NotContains(t, err.Error(), "CANARY")
		assertRefusalFields(t, err, `null`)
	})
}

func TestRefusalOutcomeWorkspaceOrigin(t *testing.T) {
	t.Parallel()
	const serverFields = `"gate":"role","hint":"See your roles.","next":"/api/workspaces/workspaces/","billing":{"currency":"USD","estimate":"50.00"}`
	stepFields := strings.TrimSuffix(issuedWait, `}`) + `,"poll_interval":3}`
	for _, tc := range []struct {
		name, fields string
		read         func(*AlpaconClient, string) error
	}{
		{"billing", `{` + serverFields + stepFields + `}`, func(ac *AlpaconClient, base string) error {
			_, err := ac.SendGetRequestToURL(base + "/api/test/")
			return err
		}},
		{"signer", `{` + serverFields + `}`, func(ac *AlpaconClient, _ string) error {
			ac.dropsRefusalNext = true
			_, err := ac.SendGetRequest("/api/test/")
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"code":"rbac_permission_required",` + serverFields + stepFields + `}`))
			}))
			t.Cleanup(ts.Close)
			ac := newTestClient(ts.URL)
			ac.SetAccessToken("access-token")
			err := tc.read(ac, ts.URL)
			require.ErrorContains(t, err, "permission denied by the role gate")
			assert.False(t, utils.HasRefusalOutcome(err))
			ios, _, stderr := utils.TestIOStreams()
			require.NoError(t, ios.SetExplicitOutputFormat("json"))
			ios.FprintFailureJSON(stderr, utils.Failure{ExitCode: 1, Operation: "workspace usage", Err: err, Message: err.Error()})
			assert.JSONEq(t, `{"ok":false,"exit_code":1,"error_code":"rbac_permission_required","message":"permission denied by the role gate (HTTP 403, code: rbac_permission_required)","context":{"operation":"workspace usage"},"http_status":403,"server":`+tc.fields+`,"next_actions":[{"description":"See your roles."}]}`, stderr.String())
		})
	}
}

// A 409 that carries reason_class is the held answer to a plan step sent before the
// previous one finished: its decision, reason and step parse as on any refusal.
func TestHeldConflictParsesAsARefusal(t *testing.T) {
	t.Parallel()
	err := sendRefusal(t, http.StatusConflict, `{"code":"command_execution_plan_step_waiting","decision":"held"`+issuedWait+`}`)
	assert.Equal(t, http.StatusConflict, utils.HTTPStatusCode(err))
	assert.Equal(t, "command_execution_plan_step_waiting", utils.StructuredErrorCode(err))
	require.EqualError(t, err, "request failed (code: command_execution_plan_step_waiting)")
	assert.True(t, utils.HasRefusalOutcome(err))
	assert.True(t, utils.HasExecutableRefusalStep(err))
	assert.Equal(t, []utils.NextAction{{Command: "alpacon exec logs " + priorCommand, Argv: []string{"alpacon", "exec", "logs", priorCommand}}}, utils.RefusalNextActions(err))
	assertRefusalFields(t, err, `{"decision":"held"`+issuedWait+`}`)
}

func TestHeldConflictReadsHintAndNext(t *testing.T) {
	t.Parallel()
	err := sendRefusalFrom(t, newBearerClient, http.StatusConflict, "", `{"code":"future_conflict","decision":"held","hint":"Wait for the earlier step.","next":"/api/events/commands/","reason_class":"execution_order","next_step":{"kind":"stop"}}`)
	require.EqualError(t, err, "request refused (HTTP 409, code: future_conflict)")
	assert.Equal(t, []utils.NextAction{
		{Description: "Wait for the earlier step."},
		{Command: "alpacon api /api/events/commands/", Description: "Where the server says to check on this refusal"},
	}, utils.RefusalNextActions(err))
	assertRefusalFields(t, err, `{"decision":"held","hint":"Wait for the earlier step.","next":"/api/events/commands/","reason_class":"execution_order","next_step":{"kind":"stop"}}`)
}

func TestHeldConflictDropsAnInvalidDecision(t *testing.T) {
	t.Parallel()
	err := sendRefusal(t, http.StatusConflict, `{"code":"command_execution_plan_step_waiting","decision":["CANARY"]`+issuedWait+`}`)
	require.EqualError(t, err, "request failed (code: command_execution_plan_step_waiting)")
	assert.True(t, utils.HasExecutableRefusalStep(err))
	assertRefusalFields(t, err, `{`+strings.TrimPrefix(issuedWait, ",")+`}`)
}

// decision is an envelope field on every refusal status, never a field error.
func TestDecisionOnAForbiddenRefusal(t *testing.T) {
	t.Parallel()
	const body = `{"code":"permission_denied","gate":"role","missing":"role"` + issuedWait + `}`
	plain := sendRefusal(t, http.StatusForbidden, body)
	err := sendRefusal(t, http.StatusForbidden, strings.Replace(body, `"gate"`, `"decision":"refused","gate"`, 1))
	require.EqualError(t, err, plain.Error())
	assert.Equal(t, utils.RefusalNextActions(plain), utils.RefusalNextActions(err))
	assertRefusalFields(t, err, `{"decision":"refused","gate":"role","missing":"role"`+issuedWait+`}`)
}

// A 409 without reason_class is not a refusal envelope: its fields stay request
// fields and the CLI reads no hint, next path or step from it.
func TestConflictWithoutReasonClassKeepsItsHandling(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, body, message, fields string }{
		{
			name:    "step without a reason",
			body:    `{"code":"future_conflict","hint":"x","next":"/api/x/","next_step":` + priorStep + `}`,
			message: "hint: x; next: /api/x/",
			fields:  `{"hint":"x","next":"/api/x/","next_step":` + priorStep + `}`,
		},
		{
			name:    "reason that is not a string",
			body:    `{"code":"future_conflict","decision":"held","reason_class":7,"next_step":` + priorStep + `}`,
			message: "decision: held",
			fields:  `{"decision":"held","reason_class":7,"next_step":` + priorStep + `}`,
		},
		{
			name:    "gate and hint only",
			body:    `{"code":"future_conflict","gate":"role","hint":"x"}`,
			message: "gate: role; hint: x",
			fields:  `{"gate":"role","hint":"x"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := sendRefusal(t, http.StatusConflict, tc.body)
			assert.Equal(t, http.StatusConflict, utils.HTTPStatusCode(err))
			require.EqualError(t, err, tc.message)
			assert.False(t, utils.HasRefusalOutcome(err))
			assert.False(t, utils.HasIssuedRefusalStep(err))
			assert.Empty(t, utils.RefusalNextActions(err))
			assertRefusalFields(t, err, tc.fields)
		})
	}
}

func assertRefusalFields(t *testing.T, err error, want string) string {
	t.Helper()
	var refusal *apiError
	require.ErrorAs(t, err, &refusal)
	got, encodeErr := json.Marshal(refusal.ErrorFields())
	require.NoError(t, encodeErr)
	assert.JSONEq(t, want, string(got))
	return string(got)
}
