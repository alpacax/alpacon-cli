package utils

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCreatedSteps_ReadsEveryStepThroughWrapping(t *testing.T) {
	t.Parallel()
	upload := CreatedStep{Step: "upload", ID: "550e8400-e29b-41d4-a716-446655440000"}
	download := CreatedStep{Step: "download", ID: "3f1c9a2e-7b4d-4e8a-9c6f-0d2b5e8a1f47"}
	err := NewExitError("Failed to copy: %s", errors.Join(
		WithCreatedSteps(typedMFARefusal(), upload),
		WithCreatedSteps(errors.New("fetch failed"), download),
	))

	got := CreatedSteps(err)

	assert.Equal(t, []CreatedStep{upload, download}, got)
}

func TestWithCreatedSteps_LeavesSuccessAlone(t *testing.T) {
	t.Parallel()

	err := WithCreatedSteps(nil, CreatedStep{Step: "upload", ID: "550e8400-e29b-41d4-a716-446655440000"})

	assert.NoError(t, err)
}

func TestFailureEnvelope_ListsCreatedStepsInContext(t *testing.T) {
	t.Parallel()
	upload := CreatedStep{Step: "upload", ID: "550e8400-e29b-41d4-a716-446655440000"}
	tests := []struct {
		name string
		err  error
		want []CreatedStep
	}{
		{name: "created steps", err: WithCreatedSteps(typedMFARefusal(), upload), want: []CreatedStep{upload}},
		{name: "nothing created", err: typedMFARefusal()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			env := newFailureEnvelope(ExitCodeGeneralError, "", "upload", tt.err, "Failed to upload")

			assert.Equal(t, tt.want, env.Context.Created)
		})
	}
}
