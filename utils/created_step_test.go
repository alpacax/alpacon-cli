package utils

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCompletedSteps_ReadsEveryStepThroughWrapping(t *testing.T) {
	t.Parallel()
	upload := CompletedStep{Step: "upload", ID: "550e8400-e29b-41d4-a716-446655440000"}
	download := CompletedStep{Step: "download", ID: "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47"}
	err := NewExitError("Failed to copy: %s", errors.Join(
		WithCompletedSteps(typedMFARefusal(), upload),
		WithCompletedSteps(errors.New("fetch failed"), download),
	))

	got := CompletedSteps(err)

	assert.Equal(t, []CompletedStep{upload, download}, got)
}

func TestWithCompletedSteps_LeavesSuccessAlone(t *testing.T) {
	t.Parallel()

	err := WithCompletedSteps(nil, CompletedStep{Step: "upload", ID: "550e8400-e29b-41d4-a716-446655440000"})

	assert.NoError(t, err)
}

func TestFailureEnvelope_ListsCompletedStepsInContext(t *testing.T) {
	t.Parallel()
	upload := CompletedStep{Step: "upload", ID: "550e8400-e29b-41d4-a716-446655440000"}
	tests := []struct {
		name string
		err  error
		want []CompletedStep
	}{
		{name: "steps that took effect", err: WithCompletedSteps(typedMFARefusal(), upload), want: []CompletedStep{upload}},
		{name: "nothing took effect", err: typedMFARefusal()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			env := newFailureEnvelope(ExitCodeGeneralError, "", "upload", tt.err, "Failed to upload")

			assert.Equal(t, tt.want, env.Context.Completed)
		})
	}
}
