package model

import (
	"fmt"
	"net/url"
	"path"
	"strings"
	"time"
)

// Closed GitOps SQL webhook provider envelope types.
const (
	GitOpsSQLProviderGitHubActions = "github_actions"
	GitOpsSQLProviderGitLabCI      = "gitlab_ci"
	GitOpsSQLProviderGeneric       = "generic"
)

// Closed GitOps SQL revision lifecycle states.
const (
	GitOpsSQLRevisionPendingAdoption = "pending_adoption"
	GitOpsSQLRevisionAdopted         = "adopted"
	GitOpsSQLRevisionSuperseded      = "superseded"
	GitOpsSQLRevisionRejected        = "rejected"
)

// Closed commit status writeback outcomes.
const (
	GitOpsStatusWritebackSkipped   = "skipped"
	GitOpsStatusWritebackSucceeded = "succeeded"
	GitOpsStatusWritebackFailed    = "failed"
)

// Closed GitOps SQL delivery replay-guard outcomes.
const (
	GitOpsDeliveryOutcomeIngested  = "ingested"
	GitOpsDeliveryOutcomeDuplicate = "duplicate"
	GitOpsDeliveryOutcomeRejected  = "rejected"
)

// Bounded limits for GitOps SQL webhook intake.
const (
	MaxGitOpsSQLWebhookBodyBytes = 256 * 1024 // 256 KiB
	MaxGitOpsSQLBytes            = 64 * 1024  // 64 KiB
	MaxGitOpsSQLPrefixLen        = 255
	MaxGitOpsSQLFilePathLen      = 512
)

// IsValidGitOpsSQLProvider reports whether p is in the closed provider enum.
func IsValidGitOpsSQLProvider(p string) bool {
	switch p {
	case GitOpsSQLProviderGitHubActions, GitOpsSQLProviderGitLabCI, GitOpsSQLProviderGeneric:
		return true
	default:
		return false
	}
}

// ValidateGitOpsSQLPrefix normalizes and validates a safe relative repository path prefix.
func ValidateGitOpsSQLPrefix(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > MaxGitOpsSQLPrefixLen {
		return "", fmt.Errorf("sqlPathPrefix must be 1..%d characters", MaxGitOpsSQLPrefixLen)
	}
	if strings.ContainsAny(s, "\x00\r\n\\") || strings.HasPrefix(s, "/") {
		return "", fmt.Errorf("sqlPathPrefix must be a relative POSIX path without backslashes or leading slash")
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == ".." || seg == "." {
			return "", fmt.Errorf("sqlPathPrefix must not contain dot traversal segments")
		}
	}
	clean := path.Clean(s)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", fmt.Errorf("sqlPathPrefix must be a clean relative directory prefix")
	}
	if !strings.HasSuffix(clean, "/") {
		clean += "/"
	}
	return clean, nil
}

// ValidateGitOpsSQLFilePath verifies a relative .sql file path lies strictly
// under the configured normalized prefix without traversal.
func ValidateGitOpsSQLFilePath(raw, normalizedPrefix string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > MaxGitOpsSQLFilePathLen {
		return "", fmt.Errorf("filePath must be 1..%d characters", MaxGitOpsSQLFilePathLen)
	}
	if strings.ContainsAny(s, "\x00\r\n\\") || strings.HasPrefix(s, "/") {
		return "", fmt.Errorf("filePath must be a clean relative POSIX path")
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("filePath must not contain empty or dot traversal segments")
		}
	}
	clean := path.Clean(s)
	if clean != s || !strings.HasPrefix(clean, normalizedPrefix) {
		return "", fmt.Errorf("filePath must reside strictly under configured sqlPathPrefix %q", normalizedPrefix)
	}
	if !strings.HasSuffix(strings.ToLower(clean), ".sql") {
		return "", fmt.Errorf("filePath must end with .sql")
	}
	return clean, nil
}

// ValidateGitOpsRepoFullName validates an org/repo style identifier.
func ValidateGitOpsRepoFullName(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > 255 || strings.ContainsAny(s, "\x00\r\n \t\\") {
		return "", fmt.Errorf("repoFullName must be a non-empty repository path (e.g. org/repo)")
	}
	parts := strings.Split(s, "/")
	if len(parts) < 2 {
		return "", fmt.Errorf("repoFullName must contain at least owner/repo")
	}
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return "", fmt.Errorf("repoFullName contains invalid path segment")
		}
	}
	return s, nil
}

// ValidateGitOpsStatusAPIBaseURL validates an optional pinned HTTPS API base URL
// for commit status writeback (credentials, queries, and fragments are forbidden).
func ValidateGitOpsStatusAPIBaseURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if len(s) > 512 {
		return "", fmt.Errorf("allowedStatusApiBaseUrl must be at most 512 characters")
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("invalid allowedStatusApiBaseUrl: %w", err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return "", fmt.Errorf("allowedStatusApiBaseUrl must use https")
	}
	if u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("allowedStatusApiBaseUrl must not contain userinfo, query, or fragment")
	}
	return strings.TrimRight(u.String(), "/"), nil
}

// ValidateGitCommitSHA validates a 40..64 char lowercase hexadecimal Git commit SHA.
func ValidateGitCommitSHA(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if len(s) < 40 || len(s) > 64 || !IsLowerHex(s) {
		return "", fmt.Errorf("commitSha must be a 40..64 character hex SHA")
	}
	return s, nil
}

// GitOpsSQLIntegration is the sanitized API projection of a Vault-sealed (#10)
// GitOps SQL webhook integration. Ciphertexts and plaintext secrets are never included.
type GitOpsSQLIntegration struct {
	ID                      uint64    `json:"id"`
	Name                    string    `json:"name"`
	IntegrationKey          string    `json:"integrationKey"`
	WebhookPath             string    `json:"webhookPath"`
	Provider                string    `json:"provider"`
	RepoFullName            string    `json:"repoFullName"`
	SQLPathPrefix           string    `json:"sqlPathPrefix"`
	DefaultPipelineID       *uint64   `json:"defaultPipelineId,omitempty"`
	DefaultTeamID           uint64    `json:"defaultTeamId"`
	SecretKeyID             string    `json:"secretKeyId"`
	HasStatusToken          bool      `json:"hasStatusToken"`
	StatusTokenKeyID        string    `json:"statusTokenKeyId,omitempty"`
	AllowedStatusAPIBaseURL *string   `json:"allowedStatusApiBaseUrl,omitempty"`
	Enabled                 bool      `json:"enabled"`
	Version                 uint32    `json:"version"`
	CreatedByUserID         uint64    `json:"createdByUserId"`
	RotatedAt               time.Time `json:"rotatedAt"`
	CreatedAt               time.Time `json:"createdAt"`
	UpdatedAt               time.Time `json:"updatedAt"`
}

// GitOpsSQLIntegrationRecord is the internal storage record including Vault ciphertexts.
type GitOpsSQLIntegrationRecord struct {
	GitOpsSQLIntegration
	SecretSHA256          string
	SecretCiphertext      string
	StatusTokenCiphertext *string
}

// GitOpsSQLIntegrationListResponse wraps listed GitOps SQL integrations.
type GitOpsSQLIntegrationListResponse struct {
	Items []GitOpsSQLIntegration `json:"items"`
}

// GitOpsSQLIntegrationCreateRequest creates a GitOps SQL integration and issues a
// one-time webhook signing secret.
type GitOpsSQLIntegrationCreateRequest struct {
	Name                    string  `json:"name"`
	Provider                string  `json:"provider"`
	RepoFullName            string  `json:"repoFullName"`
	SQLPathPrefix           string  `json:"sqlPathPrefix,omitempty"`
	DefaultPipelineID       *uint64 `json:"defaultPipelineId,omitempty"`
	DefaultTeamID           uint64  `json:"defaultTeamId"`
	StatusToken             *string `json:"statusToken,omitempty"`
	AllowedStatusAPIBaseURL *string `json:"allowedStatusApiBaseUrl,omitempty"`
	Enabled                 *bool   `json:"enabled,omitempty"`
}

// Validate checks bounds and enum fields for GitOpsSQLIntegrationCreateRequest.
func (r GitOpsSQLIntegrationCreateRequest) Validate() error {
	if _, err := ValidatePlainTextInput("name", r.Name, 1, 128, false); err != nil {
		return err
	}
	if !IsValidGitOpsSQLProvider(r.Provider) {
		return fmt.Errorf("provider must be github_actions, gitlab_ci, or generic")
	}
	if _, err := ValidateGitOpsRepoFullName(r.RepoFullName); err != nil {
		return err
	}
	prefix := r.SQLPathPrefix
	if strings.TrimSpace(prefix) == "" {
		prefix = "migrations/"
	}
	if _, err := ValidateGitOpsSQLPrefix(prefix); err != nil {
		return err
	}
	if r.DefaultTeamID == 0 {
		return fmt.Errorf("defaultTeamId must be positive")
	}
	if r.DefaultPipelineID != nil && *r.DefaultPipelineID == 0 {
		return fmt.Errorf("defaultPipelineId must be positive when provided")
	}
	if r.StatusToken != nil && len(*r.StatusToken) > 4096 {
		return fmt.Errorf("statusToken exceeds maximum length")
	}
	if r.AllowedStatusAPIBaseURL != nil {
		if _, err := ValidateGitOpsStatusAPIBaseURL(*r.AllowedStatusAPIBaseURL); err != nil {
			return err
		}
	}
	return nil
}

// GitOpsSQLIntegrationUpdateRequest updates mutable fields under optimistic locking.
type GitOpsSQLIntegrationUpdateRequest struct {
	ExpectedVersion         uint32  `json:"expectedVersion"`
	Name                    *string `json:"name,omitempty"`
	RepoFullName            *string `json:"repoFullName,omitempty"`
	SQLPathPrefix           *string `json:"sqlPathPrefix,omitempty"`
	DefaultPipelineID       *uint64 `json:"defaultPipelineId,omitempty"`
	ClearDefaultPipeline    bool    `json:"clearDefaultPipeline,omitempty"`
	StatusToken             *string `json:"statusToken,omitempty"`
	ClearStatusToken        bool    `json:"clearStatusToken,omitempty"`
	AllowedStatusAPIBaseURL *string `json:"allowedStatusApiBaseUrl,omitempty"`
	ClearStatusAPIBaseURL   bool    `json:"clearStatusApiBaseUrl,omitempty"`
	Enabled                 *bool   `json:"enabled,omitempty"`
}

// Validate checks update bounds and conflicting clear/set flags.
func (r GitOpsSQLIntegrationUpdateRequest) Validate() error {
	if r.ExpectedVersion == 0 {
		return fmt.Errorf("expectedVersion must be positive")
	}
	if r.Name != nil {
		if _, err := ValidatePlainTextInput("name", *r.Name, 1, 128, false); err != nil {
			return err
		}
	}
	if r.RepoFullName != nil {
		if _, err := ValidateGitOpsRepoFullName(*r.RepoFullName); err != nil {
			return err
		}
	}
	if r.SQLPathPrefix != nil {
		if _, err := ValidateGitOpsSQLPrefix(*r.SQLPathPrefix); err != nil {
			return err
		}
	}
	if r.DefaultPipelineID != nil && r.ClearDefaultPipeline {
		return fmt.Errorf("cannot both set and clear defaultPipelineId")
	}
	if r.DefaultPipelineID != nil && *r.DefaultPipelineID == 0 {
		return fmt.Errorf("defaultPipelineId must be positive when provided")
	}
	if r.StatusToken != nil && r.ClearStatusToken {
		return fmt.Errorf("cannot both set and clear statusToken")
	}
	if r.StatusToken != nil && len(*r.StatusToken) > 4096 {
		return fmt.Errorf("statusToken exceeds maximum length")
	}
	if r.AllowedStatusAPIBaseURL != nil && r.ClearStatusAPIBaseURL {
		return fmt.Errorf("cannot both set and clear allowedStatusApiBaseUrl")
	}
	if r.AllowedStatusAPIBaseURL != nil {
		if _, err := ValidateGitOpsStatusAPIBaseURL(*r.AllowedStatusAPIBaseURL); err != nil {
			return err
		}
	}
	return nil
}

// GitOpsSQLIntegrationIssueResponse returns an integration plus its one-time plaintext secret.
type GitOpsSQLIntegrationIssueResponse struct {
	Integration   GitOpsSQLIntegration `json:"integration"`
	WebhookSecret string               `json:"webhookSecret"`
}

// GitOpsSQLRotateSecretRequest rotates the signing secret under version CAS.
type GitOpsSQLRotateSecretRequest struct {
	ExpectedVersion uint32 `json:"expectedVersion"`
}

// GitOpsSQLWebhookPayload is the signed CI/GitOps envelope ingested by
// POST /api/v1/gitops-sql-webhooks/{integrationKey}.
type GitOpsSQLWebhookPayload struct {
	RepoFullName string  `json:"repoFullName"`
	Branch       string  `json:"branch"`
	CommitSHA    string  `json:"commitSha"`
	PRNumber     *uint32 `json:"prNumber,omitempty"`
	PRURL        *string `json:"prUrl,omitempty"`
	FilePath     string  `json:"filePath"`
	SQLDialect   string  `json:"sqlDialect"` // mysql | postgresql
	SQL          string  `json:"sql"`
	SQLSHA256    string  `json:"sqlSha256,omitempty"`
}

// Validate validates the signed CI/GitOps envelope fields before persistence.
func (p GitOpsSQLWebhookPayload) Validate(expectedRepo, normalizedPrefix string) error {
	repo, err := ValidateGitOpsRepoFullName(p.RepoFullName)
	if err != nil {
		return err
	}
	if !strings.EqualFold(repo, strings.TrimSpace(expectedRepo)) {
		return fmt.Errorf("repoFullName does not match integration repository")
	}
	if _, err := ValidatePlainTextInput("branch", p.Branch, 1, 255, false); err != nil {
		return err
	}
	if _, err := ValidateGitCommitSHA(p.CommitSHA); err != nil {
		return err
	}
	if p.PRURL != nil && strings.TrimSpace(*p.PRURL) != "" {
		u, uErr := url.Parse(strings.TrimSpace(*p.PRURL))
		if uErr != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" || len(strings.TrimSpace(*p.PRURL)) > 512 {
			return fmt.Errorf("prUrl must be a valid https URL up to 512 characters")
		}
	}
	if _, err := ValidateGitOpsSQLFilePath(p.FilePath, normalizedPrefix); err != nil {
		return err
	}
	switch p.SQLDialect {
	case "mysql", "postgresql":
	default:
		return fmt.Errorf("sqlDialect must be mysql or postgresql")
	}
	if strings.TrimSpace(p.SQL) == "" {
		return fmt.Errorf("sql must not be empty")
	}
	if len(p.SQL) > MaxGitOpsSQLBytes {
		return fmt.Errorf("sql exceeds maximum size of %d bytes", MaxGitOpsSQLBytes)
	}
	if p.SQLSHA256 != "" && (len(p.SQLSHA256) != 64 || !IsLowerHex(strings.ToLower(p.SQLSHA256))) {
		return fmt.Errorf("sqlSha256 must be a 64-character hex SHA-256 digest when provided")
	}
	return nil
}

// GitOpsSQLLintFinding captures one bounded, sanitized static SQL lint finding
// preserved on a GitOps SQL revision summary for human reviewers.
type GitOpsSQLLintFinding struct {
	RuleCode       string `json:"ruleCode"`
	Severity       string `json:"severity"`
	StatementIndex int    `json:"statementIndex"`
	Message        string `json:"message"`
	Suggestion     string `json:"suggestion,omitempty"`
}

// GitOpsSQLLintSummary captures sanitized static lint metrics for a GitOps revision.
type GitOpsSQLLintSummary struct {
	Dialect        string                 `json:"dialect"`
	StatementCount int                    `json:"statementCount"`
	CriticalCount  int                    `json:"criticalCount"`
	WarningCount   int                    `json:"warningCount"`
	InfoCount      int                    `json:"infoCount"`
	HasErrors      bool                   `json:"hasErrors"`
	Findings       []GitOpsSQLLintFinding `json:"findings,omitempty"`
}

// GitOpsSQLRevision is an immutable verified SQL PR revision awaiting explicit human adoption.
type GitOpsSQLRevision struct {
	ID                   uint64                `json:"id"`
	RevisionKey          string                `json:"revisionKey"`
	IntegrationID        uint64                `json:"integrationId"`
	OwningTeamID         uint64                `json:"owningTeamId"`
	DefaultPipelineID    *uint64               `json:"defaultPipelineId,omitempty"`
	Status               string                `json:"status"`
	GitRepo              string                `json:"gitRepo"`
	GitBranch            string                `json:"gitBranch"`
	GitCommitSHA         string                `json:"gitCommitSha"`
	GitPRNumber          *uint32               `json:"gitPrNumber,omitempty"`
	GitPRURL             *string               `json:"gitPrUrl,omitempty"`
	GitFilePath          string                `json:"gitFilePath"`
	SQLDialect           string                `json:"sqlDialect"`
	SQLText              string                `json:"sqlText,omitempty"`
	SQLSHA256            string                `json:"sqlSha256"`
	LintSummary          GitOpsSQLLintSummary  `json:"lintSummary"`
	ExternalAudit        *SQLExecExternalAudit `json:"externalAudit,omitempty"`
	StatusWritebackState string                `json:"statusWritebackState"`
	AdoptedRolloutRunID  *uint64               `json:"adoptedRolloutRunId,omitempty"`
	AdoptedByUserID      *uint64               `json:"adoptedByUserId,omitempty"`
	AdoptedAt            *time.Time            `json:"adoptedAt,omitempty"`
	Version              uint32                `json:"version"`
	CreatedAt            time.Time             `json:"createdAt"`
	UpdatedAt            time.Time             `json:"updatedAt"`
}

// GitOpsSQLRevisionListResponse wraps scoped GitOps SQL revisions.
type GitOpsSQLRevisionListResponse struct {
	Items []GitOpsSQLRevision `json:"items"`
}

// GitOpsSQLWebhookReceiptResponse is returned to the CI/GitOps caller on intake.
type GitOpsSQLWebhookReceiptResponse struct {
	RevisionID           uint64               `json:"revisionId"`
	RevisionKey          string               `json:"revisionKey"`
	Duplicate            bool                 `json:"duplicate"`
	SQLSHA256            string               `json:"sqlSha256"`
	LintSummary          GitOpsSQLLintSummary `json:"lintSummary"`
	StatusWritebackState string               `json:"statusWritebackState"`
	ConsolePath          string               `json:"consolePath"`
}

// GitOpsSQLAdoptRequest explicitly adopts a verified GitOps revision into a progressive rollout run.
type GitOpsSQLAdoptRequest struct {
	PipelineID   *uint64 `json:"pipelineId,omitempty"`
	Title        string  `json:"title,omitempty"`
	Description  string  `json:"description,omitempty"`
	ChangeType   string  `json:"changeType"` // database_ddl | database_dml
	RiskLevel    string  `json:"riskLevel,omitempty"`
	RollbackPlan *string `json:"rollbackPlan,omitempty"`
}

// Validate checks bounds for GitOpsSQLAdoptRequest.
func (r GitOpsSQLAdoptRequest) Validate() error {
	if r.PipelineID != nil && *r.PipelineID == 0 {
		return fmt.Errorf("pipelineId must be positive when provided")
	}
	if r.ChangeType != "database_ddl" && r.ChangeType != "database_dml" {
		return fmt.Errorf("changeType must be database_ddl or database_dml")
	}
	if strings.TrimSpace(r.Title) != "" {
		if _, err := ValidatePlainTextInput("title", r.Title, 1, MaxSQLRolloutTitleRunes, false); err != nil {
			return err
		}
	}
	if strings.TrimSpace(r.Description) != "" {
		if _, err := ValidatePlainTextInput("description", r.Description, 1, MaxChangeDescriptionRunes, true); err != nil {
			return err
		}
	}
	if strings.TrimSpace(r.RiskLevel) != "" {
		if _, err := ValidateChangeRiskLevel(r.RiskLevel); err != nil {
			return err
		}
	}
	if r.RollbackPlan != nil && strings.TrimSpace(*r.RollbackPlan) != "" {
		if _, err := ValidatePlainTextInput("rollbackPlan", *r.RollbackPlan, 1, MaxChangeRollbackPlanRunes, true); err != nil {
			return err
		}
	}
	return nil
}
