// Package model provides domain entities for the resource management system.
package model

import "time"

type AuditChangeOperation string

const (
	AuditChangeAdd    AuditChangeOperation = "add"
	AuditChangeUpdate AuditChangeOperation = "update"
	AuditChangeRemove AuditChangeOperation = "remove"
)

// AuditChange is one safe domain field change. Field names are server-owned;
// write paths must never copy arbitrary request keys into this structure.
type AuditChange struct {
	Field     string               `json:"field"`
	Operation AuditChangeOperation `json:"operation"`
	Before    any                  `json:"before,omitempty"`
	After     any                  `json:"after,omitempty"`
}

type AuditExportFormat string

const (
	AuditExportFormatCSV  AuditExportFormat = "csv"
	AuditExportFormatJSON AuditExportFormat = "json"
)

// AuditExportQuery holds validated parameters for GET /audit-events/export.
type AuditExportQuery struct {
	TargetResourceID *uint64
	EnvironmentID    *uint64
	EventTypes       []string
	Results          []string
	Query            string
	Format           AuditExportFormat
	Limit            int
}

// AuditExportResult is the bounded audit payload returned to an authorized admin.
type AuditExportResult struct {
	ExportedAt    time.Time         `json:"exportedAt"`
	Format        AuditExportFormat `json:"format"`
	Limit         int               `json:"limit"`
	TotalMatched  int               `json:"totalMatched"`
	ExportedCount int               `json:"exportedCount"`
	Truncated     bool              `json:"truncated"`
	Items         []AuditEvent      `json:"items"`
}

// AuditEvent is an append-only record for resource changes and authentication
// outcomes. ActorUserID and ActorMachinePrincipalID are mutually exclusive;
// both are nil for unauthenticated events where no verified identity exists.
type AuditEvent struct {
	ID                      uint64               `json:"id"`
	ActorUserID             *uint64              `json:"actorUserId"`
	ActorEmail              *string              `json:"actorEmail,omitempty"`
	ActorMachinePrincipalID *uint64              `json:"actorMachinePrincipalId"`
	Actor                   *QueryExecutionActor `json:"actor"`
	TargetResourceID        *uint64              `json:"targetResourceId"`
	EventType               string               `json:"eventType"`
	Result                  string               `json:"result"`
	Changes                 []AuditChange        `json:"changes,omitempty"`
	CreatedAt               time.Time            `json:"createdAt"`
}
