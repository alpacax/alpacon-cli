package utils

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPrintCommandRunningWritesStatusObjectUnderJSON(t *testing.T) {
	t.Parallel()
	// Given
	ios, out, errOut := TestIOStreams()
	_ = ios.SetOutputFormat(OutputFormatJSON)

	// When
	err := ios.PrintCommandRunning("550e8400-e29b-41d4-a716-446655440000", "queued")

	// Then
	assert.JSONEq(t, `{
		"ok": true,
		"status": "running",
		"exit_code": 0,
		"message": "command is still running (status: queued).",
		"command_id": "550e8400-e29b-41d4-a716-446655440000",
		"context": {"command_id": "550e8400-e29b-41d4-a716-446655440000", "command_status": "queued"},
		"next_actions": [{"command": "alpacon exec logs 550e8400-e29b-41d4-a716-446655440000", "description": "Read the result once the command finishes; do not re-submit it"}]
	}`, out.String())
	assert.Empty(t, errOut.String())
	assert.NoError(t, err)
}

func TestPrintCommandRunningStripsServerControlTextInBothFormats(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, format, wantOut, wantErr string
	}{
		{
			name:    "table",
			format:  OutputFormatTable,
			wantErr: "command is still running (status: running).\nalpacon exec logs refuses the ID the server returned, so check the command in the Alpacon web console later.\n",
		},
		{
			name:    "json",
			format:  OutputFormatJSON,
			wantOut: `{"ok":true,"status":"running","exit_code":0,"message":"command is still running (status: running).","command_id":"job-1","context":{"command_id":"job-1","command_status":"running"},"next_actions":[{"description":"Read the result once the command finishes; do not re-submit it: alpacon exec logs refuses the ID the server returned, so look the command up in the Alpacon web console"}]}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			// Given
			ios, out, errOut := TestIOStreams()
			_ = ios.SetOutputFormat(tt.format)

			// When
			err := ios.PrintCommandRunning("job-1\x1b[2K\u202e", "run\x1b[31mning")

			// Then
			if tt.wantOut == "" {
				assert.Empty(t, out.String())
			} else {
				assert.JSONEq(t, tt.wantOut, out.String())
			}
			assert.Equal(t, tt.wantErr, errOut.String())
			assert.NoError(t, err)
		})
	}
}

func TestPrintCommandRunningBuildsItsActionFromTheRawID(t *testing.T) {
	t.Parallel()
	const rawID = "550e8400-e29b-41d4-a716-446655440000\x1b[2K"
	tests := []struct {
		name, format string
	}{
		{name: "table", format: OutputFormatTable},
		{name: "json", format: OutputFormatJSON},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			// Given
			ios, out, errOut := TestIOStreams()
			_ = ios.SetOutputFormat(tt.format)

			// When
			err := ios.PrintCommandRunning(rawID, "running")

			// Then
			require.NoError(t, err)
			if tt.format == OutputFormatTable {
				assert.Empty(t, out.String())
				assert.Equal(t, "command is still running (status: running).\nalpacon exec logs refuses the ID the server returned, so check the command in the Alpacon web console later.\n", errOut.String())
				return
			}
			var got struct {
				NextActions []NextAction `json:"next_actions"`
			}
			require.NoError(t, json.Unmarshal(out.Bytes(), &got))
			require.Len(t, got.NextActions, 1)
			assert.Empty(t, got.NextActions[0].Command)
		})
	}
}

type refusingWriter struct{}

func (refusingWriter) Write([]byte) (int, error) { return 0, errors.New("stdout closed") }

func TestPrintCommandRunningReportsAStdoutThatTakesNothing(t *testing.T) {
	t.Parallel()
	// Given
	ios, _, errOut := TestIOStreams()
	_ = ios.SetOutputFormat(OutputFormatJSON)
	ios.Out = refusingWriter{}

	// When
	err := ios.PrintCommandRunning("job-1", "running")

	// Then
	require.Error(t, err)
	assert.Contains(t, err.Error(), "stdout closed")
	assert.Empty(t, errOut.String())
}
