package utils

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestJobActions_NameTheCommandOnlyForAUUID(t *testing.T) {
	t.Parallel()
	const id = "550e8400-e29b-41d4-a716-446655440000"
	tests := []struct {
		name      string
		commandID string
		wantLogs  NextAction
		wantWait  NextAction
		wantState NextAction
	}{
		{
			name:      "uuid",
			commandID: id,
			wantLogs:  NextAction{Command: "alpacon exec logs " + id, Description: "check it"},
			wantWait:  NextAction{Command: "alpacon exec logs --wait " + id, Description: "check it"},
			wantState: NextAction{Command: "alpacon exec purpose " + id + " 'WHAT THIS COMMAND IS FOR'", Description: "answer it"},
		},
		{
			name:      "not a uuid",
			commandID: "job-1",
			wantLogs:  NextAction{Description: "check it: alpacon exec logs refuses the ID the server returned, so look the command up in the Alpacon web console"},
			wantWait:  NextAction{Description: "check it: alpacon exec logs refuses the ID the server returned, so look the command up in the Alpacon web console"},
			wantState: NextAction{Description: "alpacon exec purpose refuses the ID the server returned, so this purpose request cannot be answered from the CLI"},
		},
		{
			name:      "shell syntax",
			commandID: "a b$(x)",
			wantLogs:  NextAction{Description: "check it: alpacon exec logs refuses the ID the server returned, so look the command up in the Alpacon web console"},
			wantWait:  NextAction{Description: "check it: alpacon exec logs refuses the ID the server returned, so look the command up in the Alpacon web console"},
			wantState: NextAction{Description: "alpacon exec purpose refuses the ID the server returned, so this purpose request cannot be answered from the CLI"},
		},
		{
			name:      "uuid with control text",
			commandID: id + "\x1b[2K",
			wantLogs:  NextAction{Description: "check it: alpacon exec logs refuses the ID the server returned, so look the command up in the Alpacon web console"},
			wantWait:  NextAction{Description: "check it: alpacon exec logs refuses the ID the server returned, so look the command up in the Alpacon web console"},
			wantState: NextAction{Description: "alpacon exec purpose refuses the ID the server returned, so this purpose request cannot be answered from the CLI"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			logs := ExecLogsAction(tt.commandID, "check it")
			wait := ExecLogsWaitAction(tt.commandID, "check it")
			state := execPurposeAction(tt.commandID, "answer it")

			assert.Equal(t, tt.wantLogs, logs)
			assert.Equal(t, tt.wantWait, wait)
			assert.Equal(t, tt.wantState, state)
		})
	}
}
