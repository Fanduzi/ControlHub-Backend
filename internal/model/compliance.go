package model

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// ComplianceControlStatus is the strictly closed posture evaluation status enum (ADR-1).
type ComplianceControlStatus string

const (
	ComplianceControlPass             ComplianceControlStatus = "pass"
	ComplianceControlWarn             ComplianceControlStatus = "warn"
	ComplianceControlFail             ComplianceControlStatus = "fail"
	ComplianceControlInsufficientData ComplianceControlStatus = "insufficient_data"
)

const (
	ComplianceWindow7d  = "7d"
	ComplianceWindow30d = "30d"
	ComplianceWindow90d = "90d"

	DefaultComplianceExportWindowDays = 30
	MaxComplianceExportWindowDays     = 90
	DefaultComplianceExportMaxRows    = 5000
	MaxComplianceExportMaxRows        = 10000
	// MaxComplianceExportArchiveBytes caps ZIP size at 12 MiB so responses stay
	// safely below Console BFF's 16 MiB defaultMaxProxyResponseBytes limit (ADR-2).
	MaxComplianceExportArchiveBytes = 12 * 1024 * 1024

	ComplianceEvidenceManifestSchemaVersion = "1.0"

	ComplianceAttestationNote = "Point-in-time technical control posture computed from live ControlHub database state. This is factual operational evidence, not an external SOC2 or ISO/IEC 27001 auditor attestation."
)

// Closed compliance evidence pack artifact allowlist (canonical lexicographical order).
const (
	ComplianceArtifactPostureSummary       = "posture_summary"
	ComplianceArtifactAuditEvents          = "audit_events"
	ComplianceArtifactUsersAndRBAC         = "users_and_rbac"
	ComplianceArtifactQueryAccessRequests  = "query_access_requests"
	ComplianceArtifactQueryExecutions      = "query_executions"
	ComplianceArtifactChangeRequests       = "change_requests"
	ComplianceArtifactGovernanceWindows    = "governance_windows"
	ComplianceArtifactRunbookExecutions    = "runbook_executions"
	ComplianceArtifactIncidents            = "incidents"
	ComplianceArtifactServiceSLOs          = "service_slos"
	ComplianceArtifactIntegrationInventory = "integration_inventory"
)

// AllComplianceArtifacts returns a fresh slice of all allowed artifact names in canonical order.
func AllComplianceArtifacts() []string {
	return []string{
		ComplianceArtifactPostureSummary,
		ComplianceArtifactAuditEvents,
		ComplianceArtifactUsersAndRBAC,
		ComplianceArtifactQueryAccessRequests,
		ComplianceArtifactQueryExecutions,
		ComplianceArtifactChangeRequests,
		ComplianceArtifactGovernanceWindows,
		ComplianceArtifactRunbookExecutions,
		ComplianceArtifactIncidents,
		ComplianceArtifactServiceSLOs,
		ComplianceArtifactIntegrationInventory,
	}
}

// ParseComplianceWindow validates a closed posture window in {7d, 30d, 90d}.
func ParseComplianceWindow(raw string) (string, int, error) {
	w := strings.TrimSpace(raw)
	if w == "" {
		return ComplianceWindow30d, 30, nil
	}
	switch w {
	case ComplianceWindow7d:
		return ComplianceWindow7d, 7, nil
	case ComplianceWindow30d:
		return ComplianceWindow30d, 30, nil
	case ComplianceWindow90d:
		return ComplianceWindow90d, 90, nil
	default:
		return "", 0, fmt.Errorf("window must be one of 7d, 30d, or 90d")
	}
}

// NormalizeComplianceArtifacts validates and deduplicates requested artifacts
// into canonical archive order. Empty input selects all allowed artifacts.
func NormalizeComplianceArtifacts(requested []string) ([]string, error) {
	all := AllComplianceArtifacts()
	if len(requested) == 0 {
		return all, nil
	}
	allowed := make(map[string]struct{}, len(all))
	for _, name := range all {
		allowed[name] = struct{}{}
	}
	selected := make(map[string]struct{}, len(requested))
	for _, raw := range requested {
		name := strings.TrimSpace(raw)
		if _, ok := allowed[name]; !ok {
			return nil, fmt.Errorf("unsupported compliance artifact %q", name)
		}
		selected[name] = struct{}{}
	}
	out := make([]string, 0, len(selected))
	for _, name := range all {
		if _, ok := selected[name]; ok {
			out = append(out, name)
		}
	}
	return out, nil
}

// ComplianceControlResult captures one deterministic SOC2 / ISO27001 technical control evaluation.
type ComplianceControlResult struct {
	ID            string                  `json:"id"`
	Title         string                  `json:"title"`
	FrameworkRefs []string                `json:"frameworkRefs"`
	Status        ComplianceControlStatus `json:"status"`
	Summary       string                  `json:"summary"`
	Evidence      map[string]any          `json:"evidence"`
}

// CompliancePostureSummary aggregates factual integer control counts without
// fabricated percentage scores (ADR-1).
type CompliancePostureSummary struct {
	Passed           int `json:"passed"`
	Warned           int `json:"warned"`
	Failed           int `json:"failed"`
	InsufficientData int `json:"insufficientData"`
	Total            int `json:"total"`
}

// CompliancePostureResponse is returned by GET /admin/compliance/posture.
type CompliancePostureResponse struct {
	Window          string                    `json:"window"`
	WindowFrom      time.Time                 `json:"windowFrom"`
	WindowTo        time.Time                 `json:"windowTo"`
	GeneratedAt     time.Time                 `json:"generatedAt"`
	AttestationNote string                    `json:"attestationNote"`
	Summary         CompliancePostureSummary  `json:"summary"`
	Controls        []ComplianceControlResult `json:"controls"`
}

// ComplianceEvidencePackRequest configures POST /admin/compliance/evidence-packs.
type ComplianceEvidencePackRequest struct {
	From               *time.Time `json:"from,omitempty"`
	To                 *time.Time `json:"to,omitempty"`
	Artifacts          []string   `json:"artifacts,omitempty"`
	MaxRowsPerArtifact int        `json:"maxRowsPerArtifact,omitempty"`
}

// ComplianceManifestFile records exact cryptographic integrity and row counts
// for one file inside a compliance evidence pack ZIP.
type ComplianceManifestFile struct {
	Path         string `json:"path"`
	SHA256       string `json:"sha256"`
	Bytes        int64  `json:"bytes"`
	RowCount     int    `json:"rowCount"`
	TotalMatched int64  `json:"totalMatched"`
	Truncated    bool   `json:"truncated"`
}

// ComplianceEvidenceManifest is written as manifest.json at the root of every
// exported compliance evidence pack ZIP.
type ComplianceEvidenceManifest struct {
	ExportKey        string                   `json:"exportKey"`
	SchemaVersion    string                   `json:"schemaVersion"`
	GeneratedAt      time.Time                `json:"generatedAt"`
	From             time.Time                `json:"from"`
	To               time.Time                `json:"to"`
	ExportedByUserID uint64                   `json:"exportedByUserId"`
	KMSProvider      string                   `json:"kmsProvider"`
	Files            []ComplianceManifestFile `json:"files"`
	RootHash         string                   `json:"rootHash"`
}

// ComplianceEvidenceExportRecord represents one immutable ledger row from
// compliance_evidence_exports.
type ComplianceEvidenceExportRecord struct {
	ID                 uint64    `json:"id"`
	ExportKey          string    `json:"exportKey"`
	ExportedByUserID   uint64    `json:"exportedByUserId"`
	WindowFrom         time.Time `json:"windowFrom"`
	WindowTo           time.Time `json:"windowTo"`
	Artifacts          []string  `json:"artifacts"`
	MaxRowsPerArtifact int       `json:"maxRowsPerArtifact"`
	TotalRows          uint64    `json:"totalRows"`
	Truncated          bool      `json:"truncated"`
	ArchiveBytes       uint64    `json:"archiveBytes"`
	ManifestSHA256     string    `json:"manifestSha256"`
	ArchiveSHA256      string    `json:"archiveSha256"`
	CreatedAt          time.Time `json:"createdAt"`
}

// ComplianceEvidenceExportListResponse is the paginated response for
// GET /admin/compliance/evidence-packs.
type ComplianceEvidenceExportListResponse struct {
	Items    []ComplianceEvidenceExportRecord `json:"items"`
	PageInfo PageInfo                         `json:"pageInfo"`
}

// ComplianceEvidencePackOutput bundles the persisted export ledger record,
// manifest metadata, and exact deterministic ZIP bytes for HTTP delivery.
type ComplianceEvidencePackOutput struct {
	Record   ComplianceEvidenceExportRecord
	Manifest ComplianceEvidenceManifest
	ZipBytes []byte
}

// IsValidComplianceArtifact reports whether name is in the closed artifact allowlist.
func IsValidComplianceArtifact(name string) bool {
	return slices.Contains(AllComplianceArtifacts(), name)
}
