package model

import "time"

const (
	PGLockWaitObserved = "lock_wait_observed"
	PGLockNotObserved  = "not_observed"
)

// PGLockWait describes only the sampled execution's wait. Blocker identities
// and activity text are outside the execution owner's disclosure boundary.
type PGLockWait struct {
	ObservedAt       time.Time `json:"observedAt"`
	BlockingSessions uint32    `json:"blockingSessions"`
}

type PGLockEvidence struct {
	ExecutionID string      `json:"executionId"`
	TargetID    uint64      `json:"targetId"`
	RecordedAt  time.Time   `json:"recordedAt"`
	Status      string      `json:"status"`
	Wait        *PGLockWait `json:"wait,omitempty"`
}
