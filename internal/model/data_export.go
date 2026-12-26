package model

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Governed Asynchronous Data Export Ticket constants (v1.12.0).
const (
	DataExportEngineMySQL      = "mysql"
	DataExportEngineTiDB       = "tidb"
	DataExportEnginePostgreSQL = "postgresql"

	DataExportFormatCSV  = "csv"
	DataExportFormatJSON = "json"
	DataExportFormatXLSX = "xlsx"

	DataExportMaskingModeRedactMasked = "redact_masked"

	DataExportStatusPendingApproval = "pending_approval"
	DataExportStatusApproved        = "approved"
	DataExportStatusRunning         = "running"
	DataExportStatusReady           = "ready"
	DataExportStatusConsumed        = "consumed"
	DataExportStatusRejected        = "rejected"
	DataExportStatusCancelled       = "cancelled"
	DataExportStatusRevoked         = "revoked"
	DataExportStatusExpired         = "expired"
	DataExportStatusFailed          = "failed"

	DefaultDataExportMaxRowsNonProd = 10000
	MaxDataExportMaxRowsNonProd     = 50000
	DefaultDataExportMaxRowsProd    = 5000
	MaxDataExportMaxRowsProd        = 10000

	DefaultDataExportTTLHours     = 24
	MinDataExportTTLHours         = 1
	MaxDataExportTTLHours         = 72
	DefaultDataExportMaxDownloads = 1
	MinDataExportMaxDownloads     = 1
	MaxDataExportMaxDownloads     = 5

	MaxDataExportArchiveBytes     = 12 * 1024 * 1024 // 12 MiB hard ZIP ceiling
	MaxDataExportStatementRunes   = 65536
	MaxDataExportReasonRunes      = 500
	MinDataExportReasonRunes      = 5
	MaxDataExportDecisionNoteRune = 500

	DataExportManifestSchemaVersion = "controlhub.data_export.manifest.v1"
)

// ValidDataExportStatuses returns the closed status vocabulary.
func IsValidDataExportStatus(status string) bool {
	switch status {
	case DataExportStatusPendingApproval,
		DataExportStatusApproved,
		DataExportStatusRunning,
		DataExportStatusReady,
		DataExportStatusConsumed,
		DataExportStatusRejected,
		DataExportStatusCancelled,
		DataExportStatusRevoked,
		DataExportStatusExpired,
		DataExportStatusFailed:
		return true
	default:
		return false
	}
}

// IsValidDataExportFormat reports whether format is in the closed {csv, json, xlsx} set.
func IsValidDataExportFormat(format string) bool {
	return format == DataExportFormatCSV || format == DataExportFormatJSON || format == DataExportFormatXLSX
}

// ComputeDataExportSpecSHA256 produces the canonical anti-TOCTOU approval pin
// over every immutable execution parameter of a data export ticket.
func ComputeDataExportSpecSHA256(
	targetResourceID uint64,
	engine, databaseName, schemaName, statementSHA256, format string,
	maxRows int,
	maskingMode string,
	ttlHours, maxDownloads int,
) string {
	canonical := fmt.Sprintf(
		"v1|target=%d|engine=%s|db=%d:%s|schema=%d:%s|stmt=%s|fmt=%s|maxRows=%d|mask=%s|ttl=%d|dl=%d",
		targetResourceID,
		engine,
		len(databaseName), databaseName,
		len(schemaName), schemaName,
		statementSHA256,
		format,
		maxRows,
		maskingMode,
		ttlHours,
		maxDownloads,
	)
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:])
}

// BuildDataExportStatementPreview builds a bounded single-line SQL preview.
func BuildDataExportStatementPreview(stmt string) string {
	fields := strings.Fields(stmt)
	joined := strings.Join(fields, " ")
	if utf8.RuneCountInString(joined) <= 240 {
		return joined
	}
	runes := []rune(joined)
	return string(runes[:237]) + "..."
}

// DataExportTicket represents one governed asynchronous data export ticket.
type DataExportTicket struct {
	ID                 uint64                    `json:"id"`
	TargetResourceID   uint64                    `json:"targetResourceId"`
	TargetDisplayName  string                    `json:"targetDisplayName"`
	TargetEnvironment  string                    `json:"targetEnvironment"`
	TargetTier         string                    `json:"targetTier"`
	Engine             string                    `json:"engine"`
	DatabaseName       string                    `json:"databaseName"`
	SchemaName         string                    `json:"schemaName,omitempty"`
	Statement          string                    `json:"statement,omitempty"`
	StatementSHA256    string                    `json:"statementSha256"`
	StatementPreview   string                    `json:"statementPreview"`
	SpecSHA256         string                    `json:"specSha256"`
	Format             string                    `json:"format"`
	MaxRows            int                       `json:"maxRows"`
	MaskingMode        string                    `json:"maskingMode"`
	TTLHours           int                       `json:"ttlHours"`
	MaxDownloads       int                       `json:"maxDownloads"`
	Reason             string                    `json:"reason"`
	Status             string                    `json:"status"`
	ProjectedColumns   []string                  `json:"projectedColumns"`
	MaskedColumns      []string                  `json:"maskedColumns"`
	RequesterUserID    uint64                    `json:"requesterUserId"`
	RequesterEmail     string                    `json:"requesterEmail,omitempty"`
	RequesterName      string                    `json:"requesterName,omitempty"`
	ReviewerUserID     *uint64                   `json:"reviewerUserId,omitempty"`
	ReviewerEmail      string                    `json:"reviewerEmail,omitempty"`
	ReviewerName       string                    `json:"reviewerName,omitempty"`
	DecisionNote       string                    `json:"decisionNote,omitempty"`
	ApprovedAt         *time.Time                `json:"approvedAt,omitempty"`
	RejectedAt         *time.Time                `json:"rejectedAt,omitempty"`
	CancelledAt        *time.Time                `json:"cancelledAt,omitempty"`
	RevokedAt          *time.Time                `json:"revokedAt,omitempty"`
	StartedAt          *time.Time                `json:"startedAt,omitempty"`
	CompletedAt        *time.Time                `json:"completedAt,omitempty"`
	ExpiresAt          *time.Time                `json:"expiresAt,omitempty"`
	RowCount           uint64                    `json:"rowCount"`
	Truncated          bool                      `json:"truncated"`
	ArtifactBytes      uint64                    `json:"artifactBytes"`
	ArtifactSHA256     string                    `json:"artifactSha256,omitempty"`
	DownloadCount      int                       `json:"downloadCount"`
	LastDownloadedAt   *time.Time                `json:"lastDownloadedAt,omitempty"`
	ErrorCode          string                    `json:"errorCode,omitempty"`
	ErrorMessage       string                    `json:"errorMessage,omitempty"`
	CanApprove         bool                      `json:"canApprove"`
	CanCancel          bool                      `json:"canCancel"`
	CanRevoke          bool                      `json:"canRevoke"`
	CanDownload        bool                      `json:"canDownload"`
	RequiresStepUpTOTP bool                      `json:"requiresStepUpTotp"`
	Version            uint32                    `json:"version"`
	CreatedAt          time.Time                 `json:"createdAt"`
	UpdatedAt          time.Time                 `json:"updatedAt"`
	ApprovalWorkflow   *ApprovalWorkflowProgress `json:"approvalWorkflow,omitempty"`
}

// DataExportCreateRequest submits a new governed asynchronous data export ticket.
type DataExportCreateRequest struct {
	TargetResourceID uint64 `json:"targetResourceId"`
	DatabaseName     string `json:"databaseName"`
	SchemaName       string `json:"schemaName,omitempty"`
	Statement        string `json:"statement"`
	Format           string `json:"format"`
	MaxRows          *int   `json:"maxRows,omitempty"`
	TTLHours         *int   `json:"ttlHours,omitempty"`
	MaxDownloads     *int   `json:"maxDownloads,omitempty"`
	Reason           string `json:"reason"`
}

// DataExportApproveRequest approves a pending data export ticket with anti-TOCTOU
// spec pinning and optional production Step-Up TOTP code.
type DataExportApproveRequest struct {
	ExpectedSpecSHA256    string `json:"expectedSpecSha256"`
	Note                  string `json:"note,omitempty"`
	TOTPCode              string `json:"totpCode,omitempty"`
	ExpectedStageOrder    *int   `json:"expectedStageOrder,omitempty"`
	ExpectedWorkflowRound *int   `json:"expectedWorkflowRound,omitempty"`
}

// DataExportDecisionRequest carries an optional note for reject, cancel, or revoke.
type DataExportDecisionRequest struct {
	Note                  string `json:"note,omitempty"`
	ExpectedStageOrder    *int   `json:"expectedStageOrder,omitempty"`
	ExpectedWorkflowRound *int   `json:"expectedWorkflowRound,omitempty"`
}

// DataExportListQuery filters governed data export tickets.
type DataExportListQuery struct {
	Status           string
	TargetResourceID uint64
	MineOnly         bool
	Page             int
	PageSize         int
}

// DataExportListResponse returns paginated governed data export tickets.
type DataExportListResponse struct {
	Items      []DataExportTicket `json:"items"`
	Pagination PageInfo           `json:"pagination"`
}

// DataExportDownloadPayload carries a decrypted deterministic ZIP archive for
// streaming to the authenticated requester.
type DataExportDownloadPayload struct {
	Ticket   DataExportTicket
	Filename string
	ZipBytes []byte
}

// DataExportManifest is written as manifest.json inside every exported ZIP.
type DataExportManifest struct {
	SchemaVersion    string    `json:"schemaVersion"`
	ExportID         uint64    `json:"exportId"`
	TargetResourceID uint64    `json:"targetResourceId"`
	Engine           string    `json:"engine"`
	DatabaseName     string    `json:"databaseName"`
	SchemaName       string    `json:"schemaName,omitempty"`
	StatementSHA256  string    `json:"statementSha256"`
	SpecSHA256       string    `json:"specSha256"`
	Format           string    `json:"format"`
	DataFile         string    `json:"dataFile"`
	DataFileSHA256   string    `json:"dataFileSha256"`
	DataFileBytes    int64     `json:"dataFileBytes"`
	RowCount         uint64    `json:"rowCount"`
	MaxRows          int       `json:"maxRows"`
	Truncated        bool      `json:"truncated"`
	MaskingMode      string    `json:"maskingMode"`
	ProjectedColumns []string  `json:"projectedColumns"`
	MaskedColumns    []string  `json:"maskedColumns"`
	RequesterUserID  uint64    `json:"requesterUserId"`
	ReviewerUserID   uint64    `json:"reviewerUserId"`
	GeneratedAt      time.Time `json:"generatedAt"`
}
