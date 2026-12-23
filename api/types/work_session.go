package types

import "slices"

var endedWorkSessionStatuses = []string{"completed", "expired", "revoked", "rejected", "cancelled"}

// EndedWorkSessionStatuses returns a copy of the statuses from which a work session cannot resume.
func EndedWorkSessionStatuses() []string { return slices.Clone(endedWorkSessionStatuses) }

// IsEndedWorkSessionStatus reports whether the status prevents a work session from resuming.
func IsEndedWorkSessionStatus(status string) bool {
	return slices.Contains(endedWorkSessionStatuses, status)
}
