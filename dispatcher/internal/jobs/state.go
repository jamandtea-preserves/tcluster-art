// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package jobs

// validTransitions encodes the state diagram from design doc 010.
// The key is the source status; the value is the set of statuses
// reachable from it.
var validTransitions = map[JobStatus]map[JobStatus]bool{
	StatusAccepted: {
		StatusUploading: true,
		StatusFailed:    true,
		StatusTimeout:   true,
		StatusCancelled: true,
	},
	StatusUploading: {
		StatusQueued:    true,
		StatusFailed:    true,
		StatusTimeout:   true,
		StatusCancelled: true,
	},
	StatusQueued: {
		StatusRunning:   true,
		StatusCompleted: true, // ComfyUI can complete before poll sees running
		StatusFailed:    true,
		StatusTimeout:   true,
		StatusCancelled: true,
	},
	StatusRunning: {
		StatusCompleted: true,
		StatusFailed:    true,
		StatusTimeout:   true,
		StatusCancelled: true,
	},
}

// ValidTransition reports whether transitioning from one status to
// another is allowed by the job lifecycle state machine.
func ValidTransition(from, to JobStatus) bool {
	targets, ok := validTransitions[from]
	if !ok {
		return false // terminal or unknown source status
	}
	return targets[to]
}

// terminalStatuses is the set of statuses from which no further
// transitions are possible.
var terminalStatuses = map[JobStatus]bool{
	StatusCompleted: true,
	StatusFailed:    true,
	StatusTimeout:   true,
	StatusCancelled: true,
}

// IsTerminal reports whether the given status is a terminal state.
func IsTerminal(status JobStatus) bool {
	return terminalStatuses[status]
}

// Redis EXPIRE TTLs (seconds) applied on terminal transitions.
const (
	CompletedTTL = 3600  // 1 hour
	FailedTTL    = 86400 // 24 hours
)

// TTLForStatus returns the Redis EXPIRE TTL in seconds for a terminal
// status. Non-terminal statuses return 0 (no expiry).
func TTLForStatus(status JobStatus) int {
	switch status {
	case StatusCompleted:
		return CompletedTTL
	case StatusFailed, StatusTimeout, StatusCancelled:
		return FailedTTL
	default:
		return 0
	}
}

// Active deadline defaults and caps.
const (
	DefaultDeadlineSeconds = 600  // 10 minutes — includes queue wait time
	MaxDeadlineSeconds     = 1200 // 20 minutes
)
