package utils

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/alpacax/alpacon-cli/pkg/localsignal"
	"github.com/alpacax/alpacon-cli/pkg/testutil"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWithExitError_SilencesCobraOnlyForAnExitError(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		err         error
		wantSilence bool
	}{
		{name: "exit error", err: NewSilentExitError(ExitCodeGeneralError), wantSilence: true},
		{name: "plain error", err: errors.New("unreported"), wantSilence: false},
		{name: "success", err: nil, wantSilence: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cmd := &cobra.Command{}
			runE := WithExitError(func(*cobra.Command, []string) error { return tc.err })

			err := runE(cmd, nil)

			assert.Equal(t, tc.err, err)
			assert.Equal(t, tc.wantSilence, cmd.SilenceErrors)
			assert.Equal(t, tc.wantSilence, cmd.SilenceUsage)
		})
	}
}

func TestFprintExitError_PrintsTheFailureItsConstructorNames(t *testing.T) {
	t.Parallel()
	usageCause := MarkUsageError(errors.New("bad flag"))
	cases := []struct {
		name       string
		err        error
		wantCode   int
		wantLine   string
		wantFooter bool
	}{
		{name: "general error keeps the footer", err: NewExitError("lookup failed: %s", errors.New("boom")), wantCode: ExitCodeGeneralError, wantLine: "lookup failed: boom\n", wantFooter: true},
		{name: "chosen code drops the footer", err: NewExitErrorWithCode(ExitCodeServerBusy, "server busy"), wantCode: ExitCodeServerBusy, wantLine: "server busy\n"},
		{name: "usage error", err: NewUsageExitError("expected one %s", "ENDPOINT"), wantCode: ExitCodeUsageError, wantLine: "expected one ENDPOINT\n"},
		{name: "empty message still prints the error line", err: NewExitError(""), wantCode: ExitCodeGeneralError, wantLine: ": \n", wantFooter: true},
		{name: "usage cause promotes exit one to two", err: NewExitError("%s", usageCause), wantCode: ExitCodeUsageError, wantLine: "bad flag\n"},
		{name: "silent prints nothing", err: NewSilentExitError(ExitCodeGeneralError), wantCode: ExitCodeGeneralError},
		{name: "envelope error keeps the footer", err: NewEnvelopeExitError("wait", errors.New("boom"), "subscribe failed."), wantCode: ExitCodeGeneralError, wantLine: "subscribe failed.\n", wantFooter: true},
		{name: "envelope usage cause promotes exit one to two", err: NewEnvelopeExitError("wait", usageCause, "bad target."), wantCode: ExitCodeUsageError, wantLine: "bad target.\n"},
		{name: "envelope usage error", err: NewUsageEnvelopeExitError("wait", "--type is required."), wantCode: ExitCodeUsageError, wantLine: "--type is required.\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			exitErr, ok := errors.AsType[*ExitError](tc.err)
			require.True(t, ok, "want a *ExitError, got %T", tc.err)

			FprintExitError(&out, exitErr)

			assert.Equal(t, tc.wantCode, exitErr.Code)
			if tc.wantLine == "" {
				assert.Empty(t, out.String())
				return
			}
			assert.Contains(t, out.String(), tc.wantLine)
			if tc.wantFooter {
				assert.Contains(t, out.String(), gitIssueURL)
			} else {
				assert.NotContains(t, out.String(), gitIssueURL)
			}
		})
	}
}

func TestExitError_UnwrapsTheCauseAmongItsArguments(t *testing.T) {
	t.Parallel()
	cause := errors.New("boom")

	err := NewExitError("lookup failed: %s", cause)

	require.ErrorIs(t, err, cause)
	assert.EqualError(t, err, "lookup failed: boom")
}

// Serial: OutputFormat is process-wide.
func TestNewExitErrorWithErrorCode_KeepsTheFooterOnlyOnExitOne(t *testing.T) {
	saved := OutputFormat
	t.Cleanup(func() { OutputFormat = saved })
	usageCause := MarkUsageError(errors.New("bad flag"))
	cases := []struct {
		name          string
		err           error
		wantExitCode  int
		wantErrorCode string
		wantFooter    bool
	}{
		{name: "general", err: NewExitErrorWithErrorCode(ExitCodeGeneralError, ErrorCodeNotLoggedIn, "Not logged in."), wantExitCode: ExitCodeGeneralError, wantErrorCode: ErrorCodeNotLoggedIn, wantFooter: true},
		{name: "chosen exit", err: NewExitErrorWithErrorCode(ExitCodeNotApproved, ErrorCodeNotApproved, "refused"), wantExitCode: ExitCodeNotApproved, wantErrorCode: ErrorCodeNotApproved},
		{name: "usage promotion", err: NewExitErrorWithErrorCode(ExitCodeGeneralError, ErrorCodeNotLoggedIn, "Failed: %s.", usageCause), wantExitCode: ExitCodeUsageError, wantErrorCode: ErrorCodeUsage},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exitErr, ok := errors.AsType[*ExitError](tc.err)
			require.True(t, ok)
			assert.Equal(t, tc.wantExitCode, exitErr.Code)

			var table bytes.Buffer
			OutputFormat = OutputFormatTable
			FprintExitError(&table, exitErr)
			assert.Equal(t, tc.wantFooter, bytes.Contains(table.Bytes(), []byte(gitIssueURL)))

			var jsonOutput bytes.Buffer
			OutputFormat = OutputFormatJSON
			FprintExitError(&jsonOutput, exitErr)
			var env JSONErrorEnvelope[cliErrorCtx]
			require.NoError(t, json.Unmarshal(jsonOutput.Bytes(), &env))
			assert.Equal(t, tc.wantExitCode, env.ExitCode)
			assert.Equal(t, tc.wantErrorCode, env.ErrorCode)
		})
	}
}

type hintedAPIError struct {
	fakeAPIError
	hint string
}

func (e *hintedAPIError) ErrorHint() string { return e.hint }

// Serial: OutputFormat is process-wide.
func TestFprintExitError_UnderJSONPrintsOneEnvelope(t *testing.T) {
	saved := OutputFormat
	OutputFormat = OutputFormatJSON
	t.Cleanup(func() { OutputFormat = saved })
	refusal := &hintedAPIError{fakeAPIError: fakeAPIError{code: "rbac_permission_required", status: 403}, hint: sampleHint}
	cases := []struct {
		name           string
		err            error
		wantErrorCode  string
		wantHTTPStatus int
		wantHint       bool
	}{
		{name: "server refusal", err: NewExitError("request failed: %s", refusal), wantErrorCode: "rbac_permission_required", wantHTTPStatus: 403, wantHint: true},
		{name: "usage error", err: NewUsageExitError("expected one %s", "ENDPOINT"), wantErrorCode: ErrorCodeUsage},
		{name: "confirmation required", err: confirmationRequiredError(), wantErrorCode: ErrorCodeConfirmationRequired},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exitErr, ok := errors.AsType[*ExitError](tc.err)
			require.True(t, ok, "want a *ExitError, got %T", tc.err)
			var out bytes.Buffer

			FprintExitError(&out, exitErr)

			var env JSONErrorEnvelope[cliErrorCtx]
			require.NoError(t, json.Unmarshal(out.Bytes(), &env))
			assert.Equal(t, exitErr.Code, env.ExitCode)
			assert.Equal(t, tc.wantErrorCode, env.ErrorCode)
			assert.Equal(t, tc.wantHTTPStatus, env.HTTPStatus)
			if tc.wantHint {
				assert.Contains(t, env.NextActions, NextAction{Description: sampleHint})
			} else {
				assert.Empty(t, env.NextActions)
			}
			assert.NotContains(t, out.String(), gitIssueURL)
		})
	}
}

// Serial: OutputFormat is process-wide.
func TestFprintExitError_ConfirmationRequiredKeepsItsEnvelope(t *testing.T) {
	saved := OutputFormat
	OutputFormat = OutputFormatJSON
	t.Cleanup(func() { OutputFormat = saved })
	var out bytes.Buffer

	FprintExitError(&out, confirmationRequiredError())

	assert.JSONEq(t, `{"ok":false,"exit_code":2,"error_code":"confirmation_required",`+
		`"message":"This operation requires confirmation. Use --yes (-y) to skip the prompt in non-interactive mode.",`+
		`"context":{"operation":""}}`, out.String())
}

func TestFprintExitError_SilentPrintsNothingUnderJSON(t *testing.T) {
	saved := OutputFormat
	OutputFormat = OutputFormatJSON
	t.Cleanup(func() { OutputFormat = saved })
	exitErr, ok := errors.AsType[*ExitError](NewSilentExitError(ExitCodeGeneralError))
	require.True(t, ok)
	var out bytes.Buffer

	FprintExitError(&out, exitErr)

	assert.Empty(t, out.String())
}

// Serial: it swaps deliverLocalSignal, OutputFormat and stderr.
func TestPrintExitError_SignalsThePauseItReports(t *testing.T) {
	savedDeliver, savedFormat := deliverLocalSignal, OutputFormat
	t.Cleanup(func() { deliverLocalSignal, OutputFormat = savedDeliver, savedFormat })
	paused := &signalRefusalStub{code: "session_paused", gate: "session"}
	cases := []struct {
		name      string
		format    string
		err       error
		wantKinds []localsignal.Kind
	}{
		{name: "table", format: OutputFormatTable, err: NewExitError("command failed: %s", paused), wantKinds: []localsignal.Kind{localsignal.Paused}},
		{name: "json", format: OutputFormatJSON, err: NewExitError("command failed: %s", paused), wantKinds: []localsignal.Kind{localsignal.Paused}},
		{name: "empty message", format: OutputFormatTable, err: NewExitError("", paused), wantKinds: []localsignal.Kind{localsignal.Paused}},
		{name: "silent", format: OutputFormatTable, err: NewSilentExitError(ExitCodeGeneralError)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var kinds []localsignal.Kind
			deliverLocalSignal = func(kind localsignal.Kind, _ localsignal.Fields) { kinds = append(kinds, kind) }
			OutputFormat = tc.format
			exitErr, ok := errors.AsType[*ExitError](tc.err)
			require.True(t, ok, "want a *ExitError, got %T", tc.err)

			_, _ = testutil.CaptureOutput(t, func() { PrintExitError(exitErr) })

			assert.Equal(t, tc.wantKinds, kinds)
		})
	}
}

func TestWorkSessionExitError_PrintsTheGateDiagnosticAndExits3(t *testing.T) {
	t.Parallel()
	refusal := &fakeAPIError{code: WorkSessionRequired, status: 403}

	err := WorkSessionExitError(refusal, OperationWebsh, "my-server", "Browser login", "")

	require.ErrorIs(t, err, refusal)
	exitErr, ok := errors.AsType[*ExitError](err)
	require.True(t, ok, "want an ExitError, got %v", err)
	assert.Equal(t, ExitCodeWorkSessionDenied, exitErr.Code)
	var stderr bytes.Buffer
	FprintExitError(&stderr, exitErr)
	assert.Equal(t, buildWorkSessionDiagnostic(WorkSessionRequired, OperationWebsh, "my-server", "Browser login", "", "")+"\n", stderr.String())
}

func TestWorkSessionExitError_PrintsFollowUpsAfterItsOwnActions(t *testing.T) {
	t.Parallel()
	check := NextAction{Command: "alpacon api /api/webftp/uploads/550e8400-e29b-41d4-a716-446655440000/status/", Description: "Check its status"}
	err := WorkSessionExitError(&fakeAPIError{code: WorkSessionExpired, status: 403}, OperationWebFTP, "my-server", "Browser login", "")
	exitErr, ok := errors.AsType[*ExitError](err)
	require.True(t, ok, "want an ExitError, got %v", err)
	jsonIOS, _, _ := TestIOStreams()
	require.NoError(t, jsonIOS.SetOutputFormat(OutputFormatJSON))
	tableIOS, _, _ := TestIOStreams()
	var jsonOut, tableOut bytes.Buffer

	appended := exitErr.AppendFollowUps([]NextAction{check})
	jsonIOS.FprintExitError(&jsonOut, exitErr)
	tableIOS.FprintExitError(&tableOut, exitErr)

	assert.True(t, appended)
	var got struct {
		NextActions []NextAction `json:"next_actions"`
	}
	require.NoError(t, json.Unmarshal(jsonOut.Bytes(), &got), "stderr: %s", jsonOut.String())
	require.NotEmpty(t, got.NextActions)
	assert.Equal(t, check, got.NextActions[len(got.NextActions)-1])
	assert.Contains(t, tableOut.String(), "Also:\n  "+check.PlainText()+"\n")
}

func TestWorkSessionExitError_PrintsFollowUpsAddedAfterKeepCreatedSteps(t *testing.T) {
	t.Parallel()
	upload := CreatedStep{Step: "upload", ID: "550e8400-e29b-41d4-a716-446655440000"}
	check := NextAction{Command: "alpacon api /api/webftp/uploads/550e8400-e29b-41d4-a716-446655440000/status/", Description: "Check its status"}
	err := WorkSessionExitError(&fakeAPIError{code: WorkSessionExpired, status: 403}, OperationWebFTP, "my-server", "Browser login", "")
	exitErr, ok := errors.AsType[*ExitError](err)
	require.True(t, ok, "want an ExitError, got %v", err)
	exitErr = exitErr.KeepCreatedSteps(WithCreatedSteps(exitErr, upload))
	jsonIOS, _, _ := TestIOStreams()
	require.NoError(t, jsonIOS.SetOutputFormat(OutputFormatJSON))
	tableIOS, _, _ := TestIOStreams()
	var jsonOut, tableOut bytes.Buffer

	appended := exitErr.AppendFollowUps([]NextAction{check})
	jsonIOS.FprintExitError(&jsonOut, exitErr)
	tableIOS.FprintExitError(&tableOut, exitErr)

	assert.True(t, appended)
	var got struct {
		NextActions []NextAction `json:"next_actions"`
		Context     struct {
			Created []CreatedStep `json:"created"`
		} `json:"context"`
	}
	require.NoError(t, json.Unmarshal(jsonOut.Bytes(), &got), "stderr: %s", jsonOut.String())
	assert.Contains(t, got.NextActions, check)
	assert.Equal(t, []CreatedStep{upload}, got.Context.Created)
	assert.Contains(t, tableOut.String(), "Also:\n  "+check.PlainText()+"\n")
}

func TestAppendFollowUps_RefusesAFailureWhoseLayoutHasNoPlaceForThem(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "plain failure", err: NewExitError("failed"), want: true},
		{name: "usage error", err: NewUsageExitError("bad flag")},
		{name: "silent failure", err: NewSilentExitError(ExitCodeGeneralError)},
		{name: "custom layout", err: NewMFARequiredExitError("upload", "MFA required", nil)},
		{name: "gate diagnostic", err: WorkSessionExitError(&fakeAPIError{code: WorkSessionRequired, status: 403}, OperationWebFTP, "my-server", "Browser login", ""), want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			exitErr, ok := errors.AsType[*ExitError](tc.err)
			require.True(t, ok, "want an ExitError, got %v", tc.err)

			appended := exitErr.AppendFollowUps([]NextAction{{Command: "alpacon api /api/webftp/uploads/550e8400-e29b-41d4-a716-446655440000/status/"}})

			assert.Equal(t, tc.want, appended)
		})
	}
}

func TestExitError_KeepCreatedStepsReachesTheEnvelope(t *testing.T) {
	t.Parallel()
	upload := CreatedStep{Step: "upload", ID: "550e8400-e29b-41d4-a716-446655440000"}
	var inner *ExitError
	require.ErrorAs(t, NewExitError("MFA authentication failed: %s", errors.New("link unavailable")), &inner)
	err := WithCreatedSteps(inner, upload)
	ios, _, errOut := TestIOStreams()
	require.NoError(t, ios.SetOutputFormat(OutputFormatJSON))

	ios.FprintExitError(errOut, inner.KeepCreatedSteps(err))

	assert.Contains(t, errOut.String(), `"created":[{"step":"upload","id":"550e8400-e29b-41d4-a716-446655440000"}]`)
}

func TestWorkSessionExitError_ListsCreatedStepsInTheEnvelope(t *testing.T) {
	t.Parallel()
	upload := CreatedStep{Step: "upload", ID: "550e8400-e29b-41d4-a716-446655440000"}
	refusal := WithCreatedSteps(&fakeAPIError{code: WorkSessionRequired, status: 403}, upload)
	var exitErr *ExitError
	require.ErrorAs(t, WorkSessionExitError(refusal, OperationWebFTP, "my-server", "Browser login", ""), &exitErr)
	ios, _, errOut := TestIOStreams()
	require.NoError(t, ios.SetOutputFormat(OutputFormatJSON))

	ios.FprintExitError(errOut, exitErr)

	assert.Contains(t, errOut.String(), `"created":[{"step":"upload","id":"550e8400-e29b-41d4-a716-446655440000"}]`)
}

func TestWorkSessionExitError_IsNilForAnyOtherError(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
	}{
		{name: "nil", err: nil},
		{name: "other code", err: &fakeAPIError{code: AuthMFARequired, status: 401}},
		{name: "gate code only in message text", err: errors.New(`{"code": "work_session_required"}`)},
		{name: "no code", err: errors.New("connection refused")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := WorkSessionExitError(tc.err, OperationWebsh, "my-server", "Browser login", "")

			assert.NoError(t, err)
		})
	}
}

func TestNewParseExitError_PointsToTheCommandsHelp(t *testing.T) {
	t.Parallel()
	cmd := &cobra.Command{Use: "websh"}

	err := NewParseExitError(cmd, "", "unknown flag: --bogus")

	exitErr, ok := errors.AsType[*ExitError](err)
	require.True(t, ok, "want an ExitError, got %v", err)
	assert.Equal(t, ExitCodeUsageError, exitErr.Code)
	assert.Equal(t, "unknown flag: --bogus\nRun 'websh --help' for usage.", exitErr.Error())
}

func TestCheckPositiveInt_RefusesZeroAndBelowAsAUsageError(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		value    int
		wantCode int
	}{
		{name: "positive", value: 1},
		{name: "zero", value: 0, wantCode: ExitCodeUsageError},
		{name: "negative", value: -3, wantCode: ExitCodeUsageError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := CheckPositiveInt("tail", tc.value)

			if tc.wantCode == 0 {
				assert.NoError(t, err)
				return
			}
			exitErr, ok := errors.AsType[*ExitError](err)
			require.True(t, ok, "want an ExitError, got %v", err)
			assert.Equal(t, tc.wantCode, exitErr.Code)
			assert.Equal(t, "--tail must be a positive integer.", exitErr.Error())
		})
	}
}

func TestExitError_UnwrapsAnEnvelopeCauseKeptOutOfTheMessage(t *testing.T) {
	t.Parallel()
	cause := errors.New("boom")

	err := NewEnvelopeExitError("wait", cause, "%s.", "boom")

	require.ErrorIs(t, err, cause)
	assert.EqualError(t, err, "boom.")
}

// Serial: it sets the process-wide OutputFormat.
func TestFprintExitError_EnvelopeClassifiesItsCauseUnderItsOperation(t *testing.T) {
	saved := OutputFormat
	OutputFormat = OutputFormatJSON
	t.Cleanup(func() { OutputFormat = saved })
	cases := []struct {
		name string
		err  error
		want string
	}{
		{name: "cause outside the message", err: NewEnvelopeExitError("wait", ErrNotLoggedIn, "%s.", "not logged in"), want: `{"ok":false,"exit_code":1,"error_code":"not_logged_in","message":"not logged in.","context":{"operation":"wait"}}`},
		{name: "usage error", err: NewUsageEnvelopeExitError("watch", "--type is required."), want: `{"ok":false,"exit_code":2,"error_code":"usage_error","message":"--type is required.","context":{"operation":"watch"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			exitErr, _ := errors.AsType[*ExitError](tc.err)

			FprintExitError(&out, exitErr)

			assert.JSONEq(t, tc.want, out.String())
		})
	}
}

func TestNewEnvelopeExitErrorWithCode_KeepsTheChosenExitAndDropsTheFooter(t *testing.T) {
	t.Parallel()
	usageCause := MarkUsageError(errors.New("bad flag"))
	cases := []struct {
		name     string
		err      error
		wantCode int
		wantLine string
	}{
		{name: "chosen code keeps its exit", err: NewEnvelopeExitErrorWithCode(ExitCodeNotApproved, "kube_login", errors.New("boom"), "not approved"), wantCode: ExitCodeNotApproved, wantLine: "not approved\n"},
		{name: "exit one drops the footer", err: NewEnvelopeExitErrorWithCode(ExitCodeGeneralError, "kube_logout", nil, "in use"), wantCode: ExitCodeGeneralError, wantLine: "in use\n"},
		{name: "usage cause promotes exit one to two", err: NewEnvelopeExitErrorWithCode(ExitCodeGeneralError, "kube_logout", usageCause, "%s", usageCause), wantCode: ExitCodeUsageError, wantLine: "bad flag\n"},
		{name: "usage cause leaves a chosen code alone", err: NewEnvelopeExitErrorWithCode(ExitCodeNotApproved, "kube_login", usageCause, "%s", usageCause), wantCode: ExitCodeNotApproved, wantLine: "bad flag\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			exitErr, _ := errors.AsType[*ExitError](tc.err)

			FprintExitError(&out, exitErr)

			assert.Equal(t, tc.wantCode, exitErr.Code)
			assert.Contains(t, out.String(), tc.wantLine)
			assert.NotContains(t, out.String(), gitIssueURL)
		})
	}
}

func TestNewSessionEnvelopeExitError_NamesTheSessionAfterTheRefusalsOwnNextActions(t *testing.T) {
	t.Parallel()
	const sessionID = "550e8400-e29b-41d4-a716-446655440000"
	describe := NextAction{Command: "alpacon work-session describe " + sessionID, Description: "read its status"}
	executable := &issuedRefusalError{
		outcome: RefusalOutcome{reasonClass: "execution_order", kind: waitForCommand, commandID: "5f0c6c1e-8f4a-4d7e-9a51-2b7c1d3e4f60"},
		code:    "future_denied",
		status:  http.StatusForbidden,
	}
	require.True(t, HasExecutableRefusalStep(executable))
	cases := []struct {
		name       string
		cause      error
		wantCode   int
		wantCtx    string
		wantNext   []NextAction
		wantTable  string
		noFollowUp bool
	}{
		{
			name: "plain cause", cause: errors.New("boom"), wantCode: ExitCodeGeneralError,
			wantCtx:   `{"operation":"create","work_session_id":"` + sessionID + `"}`,
			wantNext:  []NextAction{describe},
			wantTable: "Error: status read failed: boom\nNext:\n  alpacon work-session describe " + sessionID + "  # read its status\n",
		},
		{
			name: "hinted refusal keeps its hint first", cause: &hintedError{code: "permission_denied", hint: sampleHint}, wantCode: ExitCodeGeneralError,
			wantCtx:   `{"operation":"create","work_session_id":"` + sessionID + `"}`,
			wantNext:  []NextAction{{Description: sampleHint}, describe},
			wantTable: "Next:\n  alpacon work-session describe " + sessionID + "  # read its status\n",
		},
		{
			name: "executable step keeps the session after it", cause: executable, wantCode: ExitCodeGeneralError,
			wantCtx:   `{"operation":"create","work_session_id":"` + sessionID + `"}`,
			wantNext:  []NextAction{RefusalNextActions(executable)[0], describe},
			wantTable: "Next: " + RefusalNextActions(executable)[0].Command + "\nNext: alpacon work-session describe " + sessionID + "  # read its status\n",
		},
		{
			name: "usage cause exits two without the session", cause: MarkUsageError(errors.New("bad flag")), wantCode: ExitCodeUsageError,
			wantCtx: `{"operation":"create"}`, noFollowUp: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := NewSessionEnvelopeExitError("create", sessionID, []NextAction{describe}, tc.cause, "status read failed: %s", tc.cause)
			exitErr, ok := errors.AsType[*ExitError](err)
			require.True(t, ok, "want an ExitError, got %v", err)
			jsonIOS, _, _ := TestIOStreams()
			require.NoError(t, jsonIOS.SetOutputFormat(OutputFormatJSON))
			tableIOS, _, _ := TestIOStreams()
			var jsonOut, tableOut bytes.Buffer

			jsonIOS.FprintExitError(&jsonOut, exitErr)
			tableIOS.FprintExitError(&tableOut, exitErr)

			assert.Equal(t, tc.wantCode, exitErr.Code)
			var got struct {
				Context     json.RawMessage `json:"context"`
				NextActions []NextAction    `json:"next_actions"`
			}
			require.NoError(t, json.Unmarshal(jsonOut.Bytes(), &got), "stderr: %s", jsonOut.String())
			assert.JSONEq(t, tc.wantCtx, string(got.Context))
			assert.Equal(t, tc.wantNext, got.NextActions)
			assert.Contains(t, tableOut.String(), tc.wantTable)
			if tc.noFollowUp {
				assert.NotContains(t, tableOut.String(), "work-session describe")
			}
		})
	}
}

func TestNewSessionEnvelopeExitError_ExplicitJSONKeepsTheSessionAfterTheExecutableStep(t *testing.T) {
	t.Parallel()
	sessionID := "550e8400-e29b-41d4-a716-446655440000"
	describe := NextAction{Command: "alpacon work-session describe " + sessionID, Description: "read its status"}
	commandID := "5f0c6c1e-8f4a-4d7e-9a51-2b7c1d3e4f60"
	executable := &issuedRefusalError{
		outcome: RefusalOutcome{reasonClass: "execution_order", kind: waitForCommand, commandID: commandID},
		code:    "future_denied",
		status:  http.StatusForbidden,
	}
	err := NewSessionEnvelopeExitError("create", sessionID, []NextAction{describe}, executable, "status read failed: %s", executable)
	exitErr, ok := errors.AsType[*ExitError](err)
	require.True(t, ok, "want an ExitError, got %v", err)
	ios, _, _ := TestIOStreams()
	require.NoError(t, ios.SetExplicitOutputFormat(OutputFormatJSON))
	var out bytes.Buffer

	ios.FprintExitError(&out, exitErr)

	var got struct {
		NextActions []NextAction `json:"next_actions"`
	}
	require.NoError(t, json.Unmarshal(out.Bytes(), &got), "stderr: %s", out.String())
	want := []NextAction{{Command: "alpacon --output json exec logs " + commandID, Argv: []string{"alpacon", "--output", "json", "exec", "logs", commandID}}, describe}
	assert.Equal(t, want, got.NextActions)
}
