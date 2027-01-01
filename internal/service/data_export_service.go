package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
)

// Controlled sentinel errors for v1.12.0 Governed Asynchronous Data Export Tickets.
var (
	ErrDataExportNotFound              = errors.New("data export ticket not found")
	ErrDataExportConflict              = errors.New("data export ticket state or spec conflict")
	ErrDataExportSelfApprovalForbidden = errors.New("requesters cannot approve or reject their own data export ticket")
	ErrDataExportStepUpRequired        = errors.New("fresh step-up TOTP verification is required to approve production data exports")
)

// DataExportMetricsObserver records low-cardinality Prometheus counters for data exports.
type DataExportMetricsObserver interface {
	RecordDataExport(engine, outcome string)
	RecordDataExportDownload(engine, format string)
}

// DataExportCreateRecord carries validated, preflight-verified fields for atomic persistence.
type DataExportCreateRecord struct {
	TargetResourceID uint64
	Engine           string
	DatabaseName     string
	SchemaName       string
	Statement        string
	StatementSHA256  string
	StatementPreview string
	SpecSHA256       string
	Format           string
	MaxRows          int
	MaskingMode      string
	TTLHours         int
	MaxDownloads     int
	Reason           string
	ProjectedColumns []string
	MaskedColumns    []string
	RequesterUserID  uint64
}

// DataExportArtifactDecryptFunc decrypts and verifies a sealed export archive
// inside the download lock before quota is consumed.
type DataExportArtifactDecryptFunc func(ctx context.Context, exportID uint64, artifactSHA256 string, ciphertext []byte) ([]byte, error)

// DataExportRepository persists governed data export tickets, ephemeral encrypted
// artifacts, HA worker leases, and atomic audit events.
type DataExportRepository interface {
	CreateWithAudit(ctx context.Context, rec DataExportCreateRecord, now time.Time) (model.DataExportTicket, error)
	List(ctx context.Context, q model.DataExportListQuery, actorUserID uint64, excludeProduction bool) ([]model.DataExportTicket, int, error)
	GetByID(ctx context.Context, id uint64) (model.DataExportTicket, error)
	ApproveWithAudit(ctx context.Context, actor AuthenticatedUser, id uint64, expectedSpecSHA256, note string, stepUpVerified bool, now time.Time) (model.DataExportTicket, error)
	RejectWithAudit(ctx context.Context, actor AuthenticatedUser, id uint64, note string, now time.Time) (model.DataExportTicket, error)
	CancelWithAudit(ctx context.Context, actor AuthenticatedUser, id uint64, note string, now time.Time) (model.DataExportTicket, error)
	RevokeWithAudit(ctx context.Context, actor AuthenticatedUser, id uint64, note string, now time.Time) (model.DataExportTicket, error)
	ConsumeDownloadWithAudit(ctx context.Context, actor AuthenticatedUser, id uint64, now time.Time, decryptFn DataExportArtifactDecryptFunc) (model.DataExportTicket, []byte, error)

	// HA worker operations (unscoped background execution).
	ClaimNextApproved(ctx context.Context, workerID string, leaseTTL time.Duration, now time.Time) (model.DataExportTicket, bool, error)
	RenewLease(ctx context.Context, id uint64, workerID string, leaseTTL time.Duration, now time.Time) (bool, error)
	CompleteWithArtifact(
		ctx context.Context,
		id uint64,
		workerID string,
		keyID string,
		ciphertext []byte,
		artifactSHA256 string,
		plaintextBytes int,
		rowCount uint64,
		truncated bool,
		projectedCols []string,
		maskedCols []string,
		now time.Time,
	) (bool, error)
	FailRunning(ctx context.Context, id uint64, workerID, errorCode, errorMessage string, now time.Time) (bool, error)
	SweepExpiredArtifacts(ctx context.Context, now time.Time) ([]string, error)
	SweepExpiredRunningLeases(ctx context.Context, now time.Time) ([]string, error)
}

// DataExportService orchestrates governed asynchronous data export tickets.
type DataExportService struct {
	repo    DataExportRepository
	runner  DataExportRunner
	keyring *credvault.Keyring
	stepUp  SQLExecStepUpVerifier
	clock   Clock
	metrics DataExportMetricsObserver
}

// NewDataExportService constructs a DataExportService.
func NewDataExportService(
	repo DataExportRepository,
	runner DataExportRunner,
	keyring *credvault.Keyring,
	stepUp SQLExecStepUpVerifier,
	clock Clock,
) *DataExportService {
	if clock == nil {
		clock = realSystemClock{}
	}
	return &DataExportService{
		repo:    repo,
		runner:  runner,
		keyring: keyring,
		stepUp:  stepUp,
		clock:   clock,
	}
}

// WithMetricsObserver wires zero-DB-scrape Prometheus counters.
func (s *DataExportService) WithMetricsObserver(obs DataExportMetricsObserver) *DataExportService {
	if s != nil {
		s.metrics = obs
	}
	return s
}

func (s *DataExportService) recordOutcome(engine, outcome string) {
	if s != nil && s.metrics != nil {
		s.metrics.RecordDataExport(engine, outcome)
	}
}

func (s *DataExportService) recordDownload(engine, format string) {
	if s != nil && s.metrics != nil {
		s.metrics.RecordDataExportDownload(engine, format)
	}
}

func dataExportArtifactAADRef(exportID uint64, artifactSHA256 string) string {
	return fmt.Sprintf("data_export_artifact:%d:%s", exportID, strings.ToLower(strings.TrimSpace(artifactSHA256)))
}

// Submit validates inputs, runs live SQL guard + disclosure preflight, and
// persists a pending_approval ticket with an immutable anti-TOCTOU spec SHA-256.
func (s *DataExportService) Submit(ctx context.Context, actor AuthenticatedUser, req model.DataExportCreateRequest) (model.DataExportTicket, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.DataExportTicket{}, ErrQueryCredentialForbidden
	}
	if s.repo == nil || s.runner == nil {
		return model.DataExportTicket{}, ErrQueryBackendFailure
	}
	if req.TargetResourceID == 0 {
		return model.DataExportTicket{}, fmt.Errorf("%w: targetResourceId must be positive", ErrValidationFailed)
	}
	if err := model.ValidateIdentifierShape("databaseName", req.DatabaseName, true); err != nil {
		return model.DataExportTicket{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	if err := model.ValidateIdentifierShape("schemaName", req.SchemaName, false); err != nil {
		return model.DataExportTicket{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	format := strings.ToLower(strings.TrimSpace(req.Format))
	if !model.IsValidDataExportFormat(format) {
		return model.DataExportTicket{}, fmt.Errorf("%w: format must be csv, json, or xlsx", ErrValidationFailed)
	}
	stmt := strings.TrimSpace(req.Statement)
	if stmt == "" {
		return model.DataExportTicket{}, fmt.Errorf("%w: statement is required", ErrValidationFailed)
	}
	if utf8.RuneCountInString(stmt) > model.MaxDataExportStatementRunes {
		return model.DataExportTicket{}, fmt.Errorf("%w: statement exceeds %d characters", ErrValidationFailed, model.MaxDataExportStatementRunes)
	}
	reason, err := model.ValidateGovernanceText("reason", req.Reason, model.MinDataExportReasonRunes, model.MaxDataExportReasonRunes, true)
	if err != nil {
		return model.DataExportTicket{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}

	ttlHours := model.DefaultDataExportTTLHours
	if req.TTLHours != nil {
		if *req.TTLHours < model.MinDataExportTTLHours || *req.TTLHours > model.MaxDataExportTTLHours {
			return model.DataExportTicket{}, fmt.Errorf("%w: ttlHours must be between %d and %d", ErrValidationFailed, model.MinDataExportTTLHours, model.MaxDataExportTTLHours)
		}
		ttlHours = *req.TTLHours
	}
	maxDownloads := model.DefaultDataExportMaxDownloads
	if req.MaxDownloads != nil {
		if *req.MaxDownloads < model.MinDataExportMaxDownloads || *req.MaxDownloads > model.MaxDataExportMaxDownloads {
			return model.DataExportTicket{}, fmt.Errorf("%w: maxDownloads must be between %d and %d", ErrValidationFailed, model.MinDataExportMaxDownloads, model.MaxDataExportMaxDownloads)
		}
		maxDownloads = *req.MaxDownloads
	}

	// Preliminary validation of maxRows upper bound before touching target DB.
	requestedMaxRows := 0
	if req.MaxRows != nil {
		if *req.MaxRows < 1 || *req.MaxRows > model.MaxDataExportMaxRowsNonProd {
			return model.DataExportTicket{}, fmt.Errorf("%w: maxRows must be between 1 and %d", ErrValidationFailed, model.MaxDataExportMaxRowsNonProd)
		}
		requestedMaxRows = *req.MaxRows
	}

	// Run live target resolution + SQL guard + disclosure preflight.
	preflightMaxRows := requestedMaxRows
	if preflightMaxRows == 0 {
		preflightMaxRows = model.DefaultDataExportMaxRowsNonProd
	}
	preflight, err := s.runner.Preflight(ctx, DataExportPreflightInput{
		ActorUserID:      actor.ID,
		TargetResourceID: req.TargetResourceID,
		DatabaseName:     req.DatabaseName,
		SchemaName:       req.SchemaName,
		Statement:        stmt,
		MaxRows:          preflightMaxRows,
	})
	if err != nil {
		return model.DataExportTicket{}, err
	}

	// Engine-conditional schema contract (matching QueryDisclosureService).
	if preflight.Engine == model.DataExportEnginePostgreSQL {
		if req.SchemaName == "" {
			return model.DataExportTicket{}, fmt.Errorf("%w: schemaName is required for postgresql data exports", ErrValidationFailed)
		}
	} else {
		if req.SchemaName != "" {
			return model.DataExportTicket{}, fmt.Errorf("%w: schemaName must be empty for %s data exports", ErrValidationFailed, preflight.Engine)
		}
		if err := model.ValidateLegacyScopeIdentifier("databaseName", req.DatabaseName); err != nil {
			return model.DataExportTicket{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
	}

	// Production MFA + tier-specific row caps.
	tier := preflight.Target.EnvironmentTier
	if err := RequireMFAForProductionTier(ctx, &tier); err != nil {
		return model.DataExportTicket{}, err
	}
	isProd := preflight.Target.IsProductionEnvironment()
	effectiveMaxRows := requestedMaxRows
	if isProd {
		if effectiveMaxRows == 0 {
			effectiveMaxRows = model.DefaultDataExportMaxRowsProd
		} else if effectiveMaxRows > model.MaxDataExportMaxRowsProd {
			return model.DataExportTicket{}, fmt.Errorf("%w: maxRows for production targets must be between 1 and %d", ErrValidationFailed, model.MaxDataExportMaxRowsProd)
		}
	} else if effectiveMaxRows == 0 {
		effectiveMaxRows = model.DefaultDataExportMaxRowsNonProd
	}

	specSHA := model.ComputeDataExportSpecSHA256(
		req.TargetResourceID,
		preflight.Engine,
		req.DatabaseName,
		req.SchemaName,
		preflight.StatementSHA256,
		format,
		effectiveMaxRows,
		model.DataExportMaskingModeRedactMasked,
		ttlHours,
		maxDownloads,
	)

	now := s.clock.Now().UTC()
	created, err := s.repo.CreateWithAudit(ctx, DataExportCreateRecord{
		TargetResourceID: req.TargetResourceID,
		Engine:           preflight.Engine,
		DatabaseName:     req.DatabaseName,
		SchemaName:       req.SchemaName,
		Statement:        preflight.CanonicalStatement,
		StatementSHA256:  preflight.StatementSHA256,
		StatementPreview: model.BuildDataExportStatementPreview(preflight.CanonicalStatement),
		SpecSHA256:       specSHA,
		Format:           format,
		MaxRows:          effectiveMaxRows,
		MaskingMode:      model.DataExportMaskingModeRedactMasked,
		TTLHours:         ttlHours,
		MaxDownloads:     maxDownloads,
		Reason:           reason,
		ProjectedColumns: preflight.ProjectedColumns,
		MaskedColumns:    preflight.MaskedColumns,
		RequesterUserID:  actor.ID,
	}, now)
	if err != nil {
		return model.DataExportTicket{}, err
	}
	s.recordOutcome(created.Engine, "submitted")
	return enrichDataExportTicket(actor, created, now, true), nil
}

// List returns scoped governed data export tickets. When production MFA is
// enforced and the actor has not enrolled MFA, production tickets are filtered
// out so staging operators remain unblocked without leaking production data.
func (s *DataExportService) List(ctx context.Context, actor AuthenticatedUser, q model.DataExportListQuery) (model.DataExportListResponse, error) {
	if q.Status != "" && !model.IsValidDataExportStatus(q.Status) {
		return model.DataExportListResponse{}, fmt.Errorf("%w: invalid status filter", ErrValidationFailed)
	}
	if q.Page <= 0 {
		q.Page = model.DefaultPage
	}
	if q.PageSize <= 0 {
		q.PageSize = model.DefaultPageSize
	}
	if q.PageSize > 100 {
		q.PageSize = 100
	}
	excludeProd := false
	if state, ok := ActorMFAStateFromContext(ctx); ok && state.RequireForProductionAccess && !state.Enrolled {
		excludeProd = true
	}
	items, total, err := s.repo.List(ctx, q, actor.ID, excludeProd)
	if err != nil {
		return model.DataExportListResponse{}, err
	}
	now := s.clock.Now().UTC()
	out := make([]model.DataExportTicket, len(items))
	for i, item := range items {
		out[i] = enrichDataExportTicket(actor, item, now, false)
	}
	return model.DataExportListResponse{
		Items:      out,
		Pagination: model.NewPageInfo(q.Page, q.PageSize, total),
	}, nil
}

// GetByID returns full metadata and SQL statement for one scoped export ticket.
func (s *DataExportService) GetByID(ctx context.Context, actor AuthenticatedUser, id uint64) (model.DataExportTicket, error) {
	if id == 0 {
		return model.DataExportTicket{}, fmt.Errorf("%w: export id must be positive", ErrValidationFailed)
	}
	ticket, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return model.DataExportTicket{}, err
	}
	tier := ticket.TargetTier
	if err := RequireMFAForProductionTier(ctx, &tier); err != nil {
		return model.DataExportTicket{}, err
	}
	return enrichDataExportTicket(actor, ticket, s.clock.Now().UTC(), true), nil
}

// Approve approves a pending export ticket (or advances the current approval
// workflow stage when a multi-stage policy applies), enforcing SoD,
// anti-TOCTOU expectedSpecSha256, and Step-Up TOTP on production targets.
func (s *DataExportService) Approve(ctx context.Context, actor AuthenticatedUser, id uint64, req model.DataExportApproveRequest) (model.DataExportTicket, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.DataExportTicket{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.DataExportTicket{}, fmt.Errorf("%w: export id must be positive", ErrValidationFailed)
	}
	expectedSpec := strings.ToLower(strings.TrimSpace(req.ExpectedSpecSHA256))
	if !model.IsValidLowerHex64(expectedSpec) {
		return model.DataExportTicket{}, fmt.Errorf("%w: expectedSpecSha256 must be a 64-character lowercase hex SHA-256 digest", ErrValidationFailed)
	}
	if req.ExpectedStageOrder != nil {
		if *req.ExpectedStageOrder < 1 || *req.ExpectedStageOrder > model.MaxApprovalWorkflowStages {
			return model.DataExportTicket{}, fmt.Errorf("%w: expectedStageOrder must be between 1 and %d", ErrValidationFailed, model.MaxApprovalWorkflowStages)
		}
		ctx = WithExpectedApprovalStageOrder(ctx, *req.ExpectedStageOrder)
	}
	if req.ExpectedWorkflowRound != nil {
		if *req.ExpectedWorkflowRound < 1 {
			return model.DataExportTicket{}, fmt.Errorf("%w: expectedWorkflowRound must be at least 1", ErrValidationFailed)
		}
		ctx = WithExpectedApprovalWorkflowRound(ctx, *req.ExpectedWorkflowRound)
	}
	note, err := validateOptionalDecisionNote(req.Note)
	if err != nil {
		return model.DataExportTicket{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}

	// Non-locking scoped preflight BEFORE consuming single-use Step-Up TOTP so
	// stale/invalid/self-approval requests never burn a 30s TOTP step.
	ctx = WithAuthenticatedActor(ctx, actor)
	ticket, err := s.repo.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, ErrDataExportNotFound) && actor.Role != "admin" {
			return model.DataExportTicket{}, ErrQueryCredentialForbidden
		}
		return model.DataExportTicket{}, err
	}
	hasActiveWF := ticket.ApprovalWorkflow != nil && ticket.ApprovalWorkflow.CurrentStageOrder != nil
	if !hasActiveWF {
		// Preserve legacy no-policy error ordering: admin role check precedes
		// self-approval and conflict checks.
		if actor.Role != "admin" {
			return model.DataExportTicket{}, ErrQueryCredentialForbidden
		}
		tier := ticket.TargetTier
		if err := RequireMFAForProductionTier(ctx, &tier); err != nil {
			return model.DataExportTicket{}, err
		}
		if ticket.RequesterUserID == actor.ID {
			return model.DataExportTicket{}, ErrDataExportSelfApprovalForbidden
		}
		if ticket.Status != model.DataExportStatusPendingApproval {
			return model.DataExportTicket{}, fmt.Errorf("%w: ticket is in %s status", ErrDataExportConflict, ticket.Status)
		}
		if ticket.SpecSHA256 != expectedSpec {
			return model.DataExportTicket{}, fmt.Errorf("%w: expectedSpecSha256 does not match ticket specification", ErrDataExportConflict)
		}
		if req.ExpectedStageOrder != nil || req.ExpectedWorkflowRound != nil {
			return model.DataExportTicket{}, ErrDataExportConflict
		}
	} else {
		tier := ticket.TargetTier
		if err := RequireMFAForProductionTier(ctx, &tier); err != nil {
			return model.DataExportTicket{}, err
		}
		if ticket.RequesterUserID == actor.ID {
			return model.DataExportTicket{}, ErrDataExportSelfApprovalForbidden
		}
		if ticket.Status != model.DataExportStatusPendingApproval {
			return model.DataExportTicket{}, fmt.Errorf("%w: ticket is in %s status", ErrDataExportConflict, ticket.Status)
		}
		if ticket.SpecSHA256 != expectedSpec {
			return model.DataExportTicket{}, fmt.Errorf("%w: expectedSpecSha256 does not match ticket specification", ErrDataExportConflict)
		}
		if req.ExpectedStageOrder != nil && *ticket.ApprovalWorkflow.CurrentStageOrder != *req.ExpectedStageOrder {
			return model.DataExportTicket{}, ErrDataExportConflict
		}
		if req.ExpectedWorkflowRound != nil && ticket.ApprovalWorkflow.WorkflowRound != uint32(*req.ExpectedWorkflowRound) {
			return model.DataExportTicket{}, ErrDataExportConflict
		}
		if !ticket.ApprovalWorkflow.CanApproveCurrentStage {
			switch ticket.ApprovalWorkflow.CannotApproveReason {
			case "self_approval_forbidden", "already_approved_prior_stage":
				return model.DataExportTicket{}, ErrDataExportSelfApprovalForbidden
			case "mfa_required":
				return model.DataExportTicket{}, ErrMFAEnrollmentRequired
			default:
				return model.DataExportTicket{}, ErrQueryCredentialForbidden
			}
		}
	}

	isProd := isProductionOrUnknownTier(nil, ticket.TargetTier)
	stepUpVerified := false
	if isProd || strings.TrimSpace(req.TOTPCode) != "" {
		if s.stepUp == nil {
			return model.DataExportTicket{}, ErrDataExportStepUpRequired
		}
		if _, err := s.stepUp.VerifyStepUpTOTP(ctx, actor.ID, req.TOTPCode); err != nil {
			if errors.Is(err, ErrDBRemediationStepUpRequired) {
				return model.DataExportTicket{}, ErrDataExportStepUpRequired
			}
			return model.DataExportTicket{}, err
		}
		stepUpVerified = true
	}

	now := s.clock.Now().UTC()
	updated, err := s.repo.ApproveWithAudit(ctx, actor, id, expectedSpec, note, stepUpVerified, now)
	if err != nil {
		return model.DataExportTicket{}, err
	}
	if updated.Status == model.DataExportStatusApproved {
		s.recordOutcome(updated.Engine, "approved")
	}
	return enrichDataExportTicket(actor, updated, now, true), nil
}

// Reject rejects a pending export ticket (eligible stage approver or admin, non-self).
func (s *DataExportService) Reject(ctx context.Context, actor AuthenticatedUser, id uint64, req model.DataExportDecisionRequest) (model.DataExportTicket, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.DataExportTicket{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.DataExportTicket{}, fmt.Errorf("%w: export id must be positive", ErrValidationFailed)
	}
	if req.ExpectedStageOrder != nil {
		if *req.ExpectedStageOrder < 1 || *req.ExpectedStageOrder > model.MaxApprovalWorkflowStages {
			return model.DataExportTicket{}, fmt.Errorf("%w: expectedStageOrder must be between 1 and %d", ErrValidationFailed, model.MaxApprovalWorkflowStages)
		}
		ctx = WithExpectedApprovalStageOrder(ctx, *req.ExpectedStageOrder)
	}
	if req.ExpectedWorkflowRound != nil {
		if *req.ExpectedWorkflowRound < 1 {
			return model.DataExportTicket{}, fmt.Errorf("%w: expectedWorkflowRound must be at least 1", ErrValidationFailed)
		}
		ctx = WithExpectedApprovalWorkflowRound(ctx, *req.ExpectedWorkflowRound)
	}
	note, err := validateOptionalDecisionNote(req.Note)
	if err != nil {
		return model.DataExportTicket{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	ctx = WithAuthenticatedActor(ctx, actor)
	ticket, err := s.repo.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, ErrDataExportNotFound) && actor.Role != "admin" {
			return model.DataExportTicket{}, ErrQueryCredentialForbidden
		}
		return model.DataExportTicket{}, err
	}
	hasActiveWF := ticket.ApprovalWorkflow != nil && ticket.ApprovalWorkflow.CurrentStageOrder != nil
	if !hasActiveWF {
		if actor.Role != "admin" {
			return model.DataExportTicket{}, ErrQueryCredentialForbidden
		}
		tier := ticket.TargetTier
		if err := RequireMFAForProductionTier(ctx, &tier); err != nil {
			return model.DataExportTicket{}, err
		}
		if ticket.RequesterUserID == actor.ID {
			return model.DataExportTicket{}, ErrDataExportSelfApprovalForbidden
		}
		if ticket.Status != model.DataExportStatusPendingApproval {
			return model.DataExportTicket{}, fmt.Errorf("%w: ticket is in %s status", ErrDataExportConflict, ticket.Status)
		}
		if req.ExpectedStageOrder != nil || req.ExpectedWorkflowRound != nil {
			return model.DataExportTicket{}, ErrDataExportConflict
		}
	} else {
		tier := ticket.TargetTier
		if err := RequireMFAForProductionTier(ctx, &tier); err != nil {
			return model.DataExportTicket{}, err
		}
		if ticket.RequesterUserID == actor.ID {
			return model.DataExportTicket{}, ErrDataExportSelfApprovalForbidden
		}
		if ticket.Status != model.DataExportStatusPendingApproval {
			return model.DataExportTicket{}, fmt.Errorf("%w: ticket is in %s status", ErrDataExportConflict, ticket.Status)
		}
		if req.ExpectedStageOrder != nil && *ticket.ApprovalWorkflow.CurrentStageOrder != *req.ExpectedStageOrder {
			return model.DataExportTicket{}, ErrDataExportConflict
		}
		if req.ExpectedWorkflowRound != nil && ticket.ApprovalWorkflow.WorkflowRound != uint32(*req.ExpectedWorkflowRound) {
			return model.DataExportTicket{}, ErrDataExportConflict
		}
		if !ticket.ApprovalWorkflow.CanApproveCurrentStage {
			switch ticket.ApprovalWorkflow.CannotApproveReason {
			case "self_approval_forbidden", "already_approved_prior_stage":
				return model.DataExportTicket{}, ErrDataExportSelfApprovalForbidden
			case "mfa_required":
				return model.DataExportTicket{}, ErrMFAEnrollmentRequired
			default:
				return model.DataExportTicket{}, ErrQueryCredentialForbidden
			}
		}
	}
	now := s.clock.Now().UTC()
	updated, err := s.repo.RejectWithAudit(ctx, actor, id, note, now)
	if err != nil {
		return model.DataExportTicket{}, err
	}
	s.recordOutcome(updated.Engine, "rejected")
	return enrichDataExportTicket(actor, updated, now, true), nil
}

// Cancel cancels a pending_approval or approved ticket (requester or admin).
func (s *DataExportService) Cancel(ctx context.Context, actor AuthenticatedUser, id uint64, req model.DataExportDecisionRequest) (model.DataExportTicket, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.DataExportTicket{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.DataExportTicket{}, fmt.Errorf("%w: export id must be positive", ErrValidationFailed)
	}
	note, err := validateOptionalDecisionNote(req.Note)
	if err != nil {
		return model.DataExportTicket{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	ticket, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return model.DataExportTicket{}, err
	}
	tier := ticket.TargetTier
	if err := RequireMFAForProductionTier(ctx, &tier); err != nil {
		return model.DataExportTicket{}, err
	}
	if actor.Role != "admin" && ticket.RequesterUserID != actor.ID {
		return model.DataExportTicket{}, ErrQueryCredentialForbidden
	}
	if ticket.Status != model.DataExportStatusPendingApproval && ticket.Status != model.DataExportStatusApproved {
		return model.DataExportTicket{}, fmt.Errorf("%w: only pending_approval or approved tickets can be cancelled", ErrDataExportConflict)
	}
	now := s.clock.Now().UTC()
	updated, err := s.repo.CancelWithAudit(ctx, actor, id, note, now)
	if err != nil {
		return model.DataExportTicket{}, err
	}
	s.recordOutcome(updated.Engine, "cancelled")
	return enrichDataExportTicket(actor, updated, now, true), nil
}

// Revoke revokes a ready export ticket and hard-deletes its encrypted artifact
// blob atomically (requester or admin).
func (s *DataExportService) Revoke(ctx context.Context, actor AuthenticatedUser, id uint64, req model.DataExportDecisionRequest) (model.DataExportTicket, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.DataExportTicket{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.DataExportTicket{}, fmt.Errorf("%w: export id must be positive", ErrValidationFailed)
	}
	note, err := validateOptionalDecisionNote(req.Note)
	if err != nil {
		return model.DataExportTicket{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	ticket, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return model.DataExportTicket{}, err
	}
	tier := ticket.TargetTier
	if err := RequireMFAForProductionTier(ctx, &tier); err != nil {
		return model.DataExportTicket{}, err
	}
	if actor.Role != "admin" && ticket.RequesterUserID != actor.ID {
		return model.DataExportTicket{}, ErrQueryCredentialForbidden
	}
	if ticket.Status != model.DataExportStatusReady {
		return model.DataExportTicket{}, fmt.Errorf("%w: only ready tickets can be revoked", ErrDataExportConflict)
	}
	now := s.clock.Now().UTC()
	updated, err := s.repo.RevokeWithAudit(ctx, actor, id, note, now)
	if err != nil {
		return model.DataExportTicket{}, err
	}
	s.recordOutcome(updated.Engine, "revoked")
	return enrichDataExportTicket(actor, updated, now, true), nil
}

// Download decrypts and returns the ready export ZIP strictly for the original
// requester, atomically incrementing download_count, writing data_export.downloaded
// audit evidence, and hard-deleting the artifact row once max_downloads is reached.
func (s *DataExportService) Download(ctx context.Context, actor AuthenticatedUser, id uint64) (model.DataExportDownloadPayload, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.DataExportDownloadPayload{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.DataExportDownloadPayload{}, fmt.Errorf("%w: export id must be positive", ErrValidationFailed)
	}
	if s.keyring == nil {
		return model.DataExportDownloadPayload{}, ErrQueryBackendFailure
	}
	ticket, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return model.DataExportDownloadPayload{}, err
	}
	tier := ticket.TargetTier
	if err := RequireMFAForProductionTier(ctx, &tier); err != nil {
		return model.DataExportDownloadPayload{}, err
	}
	if ticket.RequesterUserID != actor.ID {
		return model.DataExportDownloadPayload{}, ErrQueryCredentialForbidden
	}

	now := s.clock.Now().UTC()
	decryptFn := func(dCtx context.Context, exportID uint64, artifactSHA256 string, ciphertext []byte) ([]byte, error) {
		aadRef := dataExportArtifactAADRef(exportID, artifactSHA256)
		plain, err := s.keyring.DecryptBytesContext(dCtx, aadRef, ciphertext)
		if err != nil {
			return nil, ErrQueryBackendFailure
		}
		sum := sha256.Sum256(plain)
		if hex.EncodeToString(sum[:]) != strings.ToLower(strings.TrimSpace(artifactSHA256)) {
			return nil, ErrQueryBackendFailure
		}
		return plain, nil
	}
	updated, zipBytes, err := s.repo.ConsumeDownloadWithAudit(ctx, actor, id, now, decryptFn)
	if err != nil {
		return model.DataExportDownloadPayload{}, err
	}
	s.recordDownload(updated.Engine, updated.Format)
	if updated.Status == model.DataExportStatusConsumed {
		s.recordOutcome(updated.Engine, "consumed")
	}
	return model.DataExportDownloadPayload{
		Ticket:   enrichDataExportTicket(actor, updated, now, false),
		Filename: fmt.Sprintf("controlhub-export-%d.zip", updated.ID),
		ZipBytes: zipBytes,
	}, nil
}

func validateOptionalDecisionNote(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	return model.ValidateGovernanceText("note", trimmed, 1, model.MaxDataExportDecisionNoteRune, false)
}

func enrichDataExportTicket(actor AuthenticatedUser, t model.DataExportTicket, now time.Time, includeStatement bool) model.DataExportTicket {
	if !includeStatement {
		t.Statement = ""
	}
	if t.ProjectedColumns == nil {
		t.ProjectedColumns = []string{}
	}
	if t.MaskedColumns == nil {
		t.MaskedColumns = []string{}
	}
	t.RequiresStepUpTOTP = isProductionOrUnknownTier(nil, t.TargetTier)
	if t.ApprovalWorkflow != nil {
		t.CanApprove = t.ApprovalWorkflow.CanApproveCurrentStage
	} else {
		t.CanApprove = actor.Role == "admin" &&
			t.Status == model.DataExportStatusPendingApproval &&
			t.RequesterUserID != actor.ID
	}
	t.CanCancel = actor.Role != "viewer" &&
		(t.Status == model.DataExportStatusPendingApproval || t.Status == model.DataExportStatusApproved) &&
		(actor.Role == "admin" || t.RequesterUserID == actor.ID)
	t.CanRevoke = actor.Role != "viewer" &&
		t.Status == model.DataExportStatusReady &&
		(actor.Role == "admin" || t.RequesterUserID == actor.ID)
	t.CanDownload = actor.Role != "viewer" &&
		t.Status == model.DataExportStatusReady &&
		t.RequesterUserID == actor.ID &&
		t.DownloadCount < t.MaxDownloads &&
		(t.ExpiresAt == nil || t.ExpiresAt.After(now))
	return t
}

// --- HA Background Data Export Worker ---

const (
	defaultDataExportPollInterval  = 2 * time.Second
	defaultDataExportLeaseTTL      = 90 * time.Second
	defaultDataExportSweepInterval = 15 * time.Second
)

// DataExportWorkerOptions tunes background HA data export worker timing.
type DataExportWorkerOptions struct {
	WorkerID      string
	PollInterval  time.Duration
	LeaseTTL      time.Duration
	SweepInterval time.Duration
	Logger        *slog.Logger
}

// DataExportWorker runs in-process on every ControlHub replica, claiming approved
// data export tickets via FOR UPDATE SKIP LOCKED (max 1 concurrent export per
// target resource), executing read-only streaming exports, sealing ZIP artifacts
// via credvault.Keyring, and sweeping expired artifacts and stale worker leases.
type DataExportWorker struct {
	repo          DataExportRepository
	runner        DataExportRunner
	keyring       *credvault.Keyring
	clock         Clock
	metrics       DataExportMetricsObserver
	workerID      string
	pollInterval  time.Duration
	leaseTTL      time.Duration
	sweepInterval time.Duration
	renewInterval time.Duration
	logger        *slog.Logger

	mu      sync.Mutex
	started bool
	closed  bool
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

// NewDataExportWorker constructs an HA governed data export worker.
func NewDataExportWorker(
	repo DataExportRepository,
	runner DataExportRunner,
	keyring *credvault.Keyring,
	clock Clock,
	opts DataExportWorkerOptions,
) *DataExportWorker {
	if clock == nil {
		clock = realSystemClock{}
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = defaultDataExportPollInterval
	}
	if opts.LeaseTTL <= 0 {
		opts.LeaseTTL = defaultDataExportLeaseTTL
	}
	if opts.SweepInterval <= 0 {
		opts.SweepInterval = defaultDataExportSweepInterval
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	workerID := strings.TrimSpace(opts.WorkerID)
	if workerID == "" {
		workerID = defaultDataExportWorkerID()
	}
	return &DataExportWorker{
		repo:          repo,
		runner:        runner,
		keyring:       keyring,
		clock:         clock,
		workerID:      workerID,
		pollInterval:  opts.PollInterval,
		leaseTTL:      opts.LeaseTTL,
		sweepInterval: opts.SweepInterval,
		logger:        opts.Logger,
	}
}

// WithMetricsObserver wires Prometheus counters before Start().
func (w *DataExportWorker) WithMetricsObserver(obs DataExportMetricsObserver) *DataExportWorker {
	if w != nil {
		w.metrics = obs
	}
	return w
}

// Start launches the background claim and sweep goroutine.
func (w *DataExportWorker) Start() {
	if w == nil || w.repo == nil || w.runner == nil || w.keyring == nil {
		return
	}
	w.mu.Lock()
	if w.started || w.closed {
		w.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	w.cancel = cancel
	w.started = true
	w.wg.Add(2)
	w.mu.Unlock()

	go w.loop(ctx)
	go w.sweepLoop(ctx)
}

// Close stops claiming new exports and waits for any active export to finish cleanly.
func (w *DataExportWorker) Close() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true
	cancel := w.cancel
	w.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	w.wg.Wait()
	return nil
}

func (w *DataExportWorker) loop(ctx context.Context) {
	defer w.wg.Done()

	pollTicker := time.NewTicker(w.pollInterval)
	defer pollTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-pollTicker.C:
			for ctx.Err() == nil {
				claimed, err := w.RunOnce(ctx)
				if err != nil {
					if isClosedLeaseDBError(err) {
						return
					}
					if ctx.Err() == nil {
						w.logger.Warn("data export worker tick failed", "worker_id", w.workerID, "err", err)
					}
					break
				}
				if !claimed {
					break
				}
			}
		}
	}
}

func (w *DataExportWorker) sweepLoop(ctx context.Context) {
	defer w.wg.Done()

	sweepTicker := time.NewTicker(w.sweepInterval)
	defer sweepTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-sweepTicker.C:
			if _, err := w.SweepOnce(ctx); err != nil {
				if isClosedLeaseDBError(err) {
					return
				}
				if ctx.Err() == nil {
					w.logger.Warn("data export sweep failed", "worker_id", w.workerID, "err", err)
				}
			}
		}
	}
}

// SweepOnce purges expired ready artifacts and marks stale running worker leases failed.
func (w *DataExportWorker) SweepOnce(ctx context.Context) (int, error) {
	if w == nil || w.repo == nil {
		return 0, nil
	}
	now := w.clock.Now().UTC()
	expiredEngines, err := w.repo.SweepExpiredArtifacts(ctx, now)
	if err != nil {
		return 0, err
	}
	for _, eng := range expiredEngines {
		if w.metrics != nil {
			w.metrics.RecordDataExport(eng, "expired")
		}
	}
	staleEngines, err := w.repo.SweepExpiredRunningLeases(ctx, now)
	if err != nil {
		return len(expiredEngines), err
	}
	for _, eng := range staleEngines {
		if w.metrics != nil {
			w.metrics.RecordDataExport(eng, "failed")
		}
	}
	return len(expiredEngines) + len(staleEngines), nil
}

// RunOnce claims at most one approved ticket, executes it with lease renewal,
// seals the deterministic ZIP artifact, and transitions the ticket to ready or failed.
func (w *DataExportWorker) RunOnce(ctx context.Context) (bool, error) {
	if w == nil || w.repo == nil || w.runner == nil || w.keyring == nil {
		return false, nil
	}
	now := w.clock.Now().UTC()
	ticket, claimed, err := w.repo.ClaimNextApproved(ctx, w.workerID, w.leaseTTL, now)
	if err != nil || !claimed {
		return claimed, err
	}

	// Keep lease alive while streaming large tables. Derive renewCtx from ctx
	// with a per-call timeout so execution completion or worker Close cancels any
	// in-flight RenewLease promptly instead of stalling shutdown.
	execCtx, cancelExec := context.WithCancel(ctx)
	defer cancelExec()
	renewCtx, cancelRenew := context.WithCancel(ctx)
	defer cancelRenew()
	var renewWG sync.WaitGroup
	renewInterval := w.renewInterval
	if renewInterval <= 0 {
		renewInterval = w.leaseTTL / 3
		if renewInterval < 5*time.Second {
			renewInterval = 5 * time.Second
		}
	}
	renewWG.Add(1)
	go func() {
		defer renewWG.Done()
		t := time.NewTicker(renewInterval)
		defer t.Stop()
		for {
			select {
			case <-renewCtx.Done():
				return
			case <-execCtx.Done():
				return
			case <-t.C:
				callCtx, callCancel := context.WithTimeout(renewCtx, 5*time.Second)
				ok, rErr := w.repo.RenewLease(callCtx, ticket.ID, w.workerID, w.leaseTTL, w.clock.Now().UTC())
				callCancel()
				if renewCtx.Err() != nil {
					return
				}
				if rErr != nil || !ok {
					cancelExec()
					return
				}
			}
		}
	}()

	res, execErr := w.runner.Execute(execCtx, ticket, w.clock.Now().UTC())
	cancelRenew()
	renewWG.Wait()

	// Finalization uses a bounded detached context so graceful shutdown does not
	// strand an already-finished export in 'running'.
	finCtx, finCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer finCancel()

	if execErr != nil {
		code, msg := classifyWorkerExportFailure(execErr)
		if updated, fErr := w.repo.FailRunning(finCtx, ticket.ID, w.workerID, code, msg, w.clock.Now().UTC()); fErr != nil {
			return true, fErr
		} else if updated && w.metrics != nil {
			w.metrics.RecordDataExport(ticket.Engine, "failed")
		}
		return true, nil
	}

	aadRef := dataExportArtifactAADRef(ticket.ID, res.ArtifactSHA256)
	ciphertext, keyID, encErr := w.keyring.EncryptBytesContext(finCtx, aadRef, res.ZipBytes)
	if encErr != nil {
		if updated, fErr := w.repo.FailRunning(finCtx, ticket.ID, w.workerID, "internal_error", "failed to encrypt export archive", w.clock.Now().UTC()); fErr != nil {
			return true, fErr
		} else if updated && w.metrics != nil {
			w.metrics.RecordDataExport(ticket.Engine, "failed")
		}
		return true, nil
	}

	completed, cErr := w.repo.CompleteWithArtifact(
		finCtx,
		ticket.ID,
		w.workerID,
		keyID,
		ciphertext,
		res.ArtifactSHA256,
		len(res.ZipBytes),
		res.RowCount,
		res.Truncated,
		res.ProjectedColumns,
		res.MaskedColumns,
		w.clock.Now().UTC(),
	)
	if cErr != nil {
		return true, cErr
	}
	if completed && w.metrics != nil {
		w.metrics.RecordDataExport(ticket.Engine, "ready")
	}
	return true, nil
}

func classifyWorkerExportFailure(err error) (code string, msg string) {
	switch {
	case errors.Is(err, ErrDataExportTooLarge):
		return "data_export_too_large", "export archive exceeded 12 MiB limit; narrow filters or reduce maxRows"
	case errors.Is(err, ErrQueryDisclosureBlocked):
		return "query_result_disclosure_blocked", "export blocked by result disclosure policy"
	case errors.Is(err, ErrQueryResultTooLarge):
		return "validation_failed", "export exceeded column count limit"
	case errors.Is(err, ErrQueryTimeout), errors.Is(err, context.DeadlineExceeded):
		return "query_timeout", "export query exceeded execution timeout"
	case errors.Is(err, ErrQueryNotAllowed):
		return "query_not_allowed", "target credential or statement is no longer permitted for export"
	case errors.Is(err, ErrQueryTargetNotFound):
		return "query_target_not_found", "target database resource no longer exists"
	default:
		return "query_backend_error", "export execution failed on target database"
	}
}

func defaultDataExportWorkerID() string {
	var raw [6]byte
	_, _ = rand.Read(raw[:])
	suffix := hex.EncodeToString(raw[:])
	host, _ := os.Hostname()
	host = strings.TrimSpace(host)
	if host == "" {
		return "exp_" + suffix
	}
	if len(host) > 48 {
		host = host[:48]
	}
	return "exp-" + host + "-" + suffix
}
