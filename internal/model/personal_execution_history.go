package model

import "time"

const PersonalExecutionPageSize = 20

// PersonalExecutionSummary contains persisted execution metadata. The decimal
// execution ID stays exact for browser clients throughout the BIGINT range.
type PersonalExecutionSummary struct {
	ExecutionID  uint64               `json:"executionId,string"`
	TargetID     uint64               `json:"targetId"`
	TargetName   string               `json:"targetName"`
	Engine       string               `json:"engine"`
	Principal    string               `json:"principal"`
	Database     string               `json:"database,omitempty"`
	Schema       string               `json:"schema,omitempty"`
	Status       QueryExecutionStatus `json:"status"`
	RowCount     int                  `json:"rowCount"`
	CreatedAt    time.Time            `json:"createdAt"`
	LockEvidence *PGLockEvidence      `json:"lockEvidence,omitempty"`
}

type PersonalExecutionPage struct {
	Items        []PersonalExecutionSummary `json:"items"`
	NextBeforeID uint64                     `json:"nextBeforeId,string,omitempty"`
}
