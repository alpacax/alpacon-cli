package localsignal

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestFormatNamesASessionWaitingForItsRating(t *testing.T) {
	t.Parallel()
	title, body := Format(RatingPending, Fields{Session: "ses-1"}, 0)

	assert.Equal(t, "Alpacon: risk rating pending", title)
	assert.Equal(t, "Work Session ses-1 is waiting for its AI risk rating. No approver has been asked yet.", body)
}
