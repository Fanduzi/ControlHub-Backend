package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// Controlled errors for progressive SQL rollout pipelines and runs.
var (
	ErrSQLRolloutPipelineNotFound = errors.New("sql rollout pipeline not found")
	ErrSQLRolloutPipelineConflict = errors.New("sql rollout pipeline name, target, or version conflict")
	ErrSQLRolloutPipelineInUse    = errors.New("sql rollout pipeline is referenced by rollout runs or GitOps integrations")
	ErrSQLRolloutRunNotFound      = errors.New("sql rollout run not found")
	ErrSQLRolloutInvalidState     = errors.New("sql rollout run or stage cannot perform this transition in its current state")
	ErrSQLRolloutStageDigestStale = errors.New("sql rollout stage plans digest changed; refresh stage details before approving or executing")
	ErrSQLRolloutStageGateBlocked = errors.New("sql rollout stage gate blocked by prior stage, fail-stop, paused state, or canary confirmation")
)

// SQLRolloutRepository persists normalized rollout pipelines, runs, and atomic stage transitions.
type SQLRolloutRepository interface {
	ListPipelines(ctx context.Context, owningTeamID uint64) ([]model.SQLRolloutPipeline, error)
	GetPipelineByID(ctx context.Context, id uint64) (*model.SQLRolloutPipeline, error)
	CreatePipelineWithAudit(ctx context.Context, actor AuthenticatedUser, req model.SQLRolloutPipelineCreateRequest, now time.Time) (model.SQLRolloutPipeline, error)
	UpdatePipelineWithAudit(ctx context.Context, actor AuthenticatedUser, id uint64, req model.SQLRolloutPipelineUpdateRequest, now time.Time) (model.SQLRolloutPipeline, error)
	DeletePipelineWithAudit(ctx context.Context, actor AuthenticatedUser, id uint64) error

	ListRuns(ctx context.Context, status string, pipelineID uint64, limit int) ([]model.SQLRolloutRun, error)
	GetRunDetail(ctx context.Context, id uint64) (*model.SQLRolloutRun, error)
	CreateRunWithChildrenTx(ctx context.Context, actor AuthenticatedUser, req model.SQLRolloutCreateRequest, sqlSHA256 string, now time.Time) (model.SQLRolloutRun, error)
	SubmitStageTx(ctx context.Context, actor AuthenticatedUser, runID uint64, stageOrdinal uint32, now time.Time) (model.SQLRolloutRun, error)
	ApproveStageTx(ctx context.Context, actor AuthenticatedUser, runID uint64, stageOrdinal uint32, req model.SQLRolloutStageApproveRequest, now time.Time) (model.SQLRolloutRun, error)
	PauseRunTx(ctx context.Context, actor AuthenticatedUser, runID uint64, reason string, now time.Time) (model.SQLRolloutRun, error)
	ResumeRunTx(ctx context.Context, actor AuthenticatedUser, runID uint64, now time.Time) (model.SQLRolloutRun, error)
	CancelRunTx(ctx context.Context, actor AuthenticatedUser, runID uint64, now time.Time) (model.SQLRolloutRun, error)
}

// SQLRolloutPlanCompiler is the narrow interface satisfied by *SQLExecPlanService.
type SQLRolloutPlanCompiler interface {
	CompileAndAttach(ctx context.Context, actor AuthenticatedUser, changeID uint64, req model.ChangeSQLExecutionPlanCreateRequest) (model.ChangeSQLExecutionPlan, error)
}

// SQLRolloutExecAdmitter is the narrow interface satisfied by *SQLExecService.
type SQLRolloutExecAdmitter interface {
	AdmitExecution(ctx context.Context, actor AuthenticatedUser, changeID uint64, req model.ChangeSQLExecutionAdmitRequest) (model.ChangeSQLExecution, error)
}

// RolloutCanaryConfirm carries explicit operator canary confirmation into the
// shared atomic SQL execution admission transaction so canary confirmation and
// target admission commit or roll back together (never leaving orphaned confirmation).
type RolloutCanaryConfirm struct {
	RunID          uint64
	StageOrdinal   uint32
	ExpectedDigest string
}

type rolloutCanaryConfirmCtxKey struct{}

// WithRolloutCanaryConfirm attaches atomic canary confirmation metadata to ctx.
func WithRolloutCanaryConfirm(ctx context.Context, confirm RolloutCanaryConfirm) context.Context {
	return context.WithValue(ctx, rolloutCanaryConfirmCtxKey{}, confirm)
}

// RolloutCanaryConfirmFromContext returns attached atomic canary confirmation metadata.
func RolloutCanaryConfirmFromContext(ctx context.Context) (RolloutCanaryConfirm, bool) {
	v, ok := ctx.Value(rolloutCanaryConfirmCtxKey{}).(RolloutCanaryConfirm)
	return v, ok
}

// ComputeStagePlansDigest computes the canonical SHA-256 over all targets of a
// stage ordered by targetOrdinal. Returns empty string if any target lacks a compiled plan.
func ComputeStagePlansDigest(targets []model.SQLRolloutRunTargetView) string {
	if len(targets) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("v1")
	for _, t := range targets {
		if t.LatestPrecheckID == nil || t.LatestPlanID == nil || t.LatestPlanSHA256 == "" {
			return ""
		}
		fmt.Fprintf(&b, "|%d:%d:%d:%d:%s", t.TargetOrdinal, t.ChangeRequestID, *t.LatestPrecheckID, *t.LatestPlanID, strings.ToLower(t.LatestPlanSHA256))
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// SQLRolloutService orchestrates multi-stage progressive SQL rollouts strictly
// as a coordinator over first-class v1.9.0 child ChangeRequests and executions.
type SQLRolloutService struct {
	repo      SQLRolloutRepository
	planSvc   SQLRolloutPlanCompiler
	execSvc   SQLRolloutExecAdmitter
	clock     Clock
	onRollout func(outcome string)
}

// WithMetricsObserver attaches a zero-DB-scrape rollout lifecycle telemetry callback.
func (s *SQLRolloutService) WithMetricsObserver(fn func(outcome string)) *SQLRolloutService {
	if s != nil {
		s.onRollout = fn
	}
	return s
}

func (s *SQLRolloutService) observeRollout(outcome string) {
	if s != nil && s.onRollout != nil {
		s.onRollout(outcome)
	}
}

// NewSQLRolloutService constructs a SQLRolloutService.
func NewSQLRolloutService(
	repo SQLRolloutRepository,
	planSvc SQLRolloutPlanCompiler,
	execSvc SQLRolloutExecAdmitter,
	clock Clock,
) *SQLRolloutService {
	if clock == nil {
		clock = realSystemClock{}
	}
	return &SQLRolloutService{
		repo:    repo,
		planSvc: planSvc,
		execSvc: execSvc,
		clock:   clock,
	}
}

func (s *SQLRolloutService) ListPipelines(ctx context.Context, actor AuthenticatedUser, owningTeamID uint64) (model.SQLRolloutPipelineListResponse, error) {
	if actor.ID == 0 {
		return model.SQLRolloutPipelineListResponse{}, ErrQueryCredentialForbidden
	}
	items, err := s.repo.ListPipelines(ctx, owningTeamID)
	if err != nil {
		return model.SQLRolloutPipelineListResponse{}, err
	}
	if items == nil {
		items = []model.SQLRolloutPipeline{}
	}
	return model.SQLRolloutPipelineListResponse{Items: items}, nil
}

func (s *SQLRolloutService) GetPipeline(ctx context.Context, actor AuthenticatedUser, id uint64) (model.SQLRolloutPipeline, error) {
	if actor.ID == 0 {
		return model.SQLRolloutPipeline{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.SQLRolloutPipeline{}, fmt.Errorf("%w: id must be positive", ErrValidationFailed)
	}
	p, err := s.repo.GetPipelineByID(ctx, id)
	if err != nil {
		return model.SQLRolloutPipeline{}, err
	}
	return *p, nil
}

func (s *SQLRolloutService) CreatePipeline(ctx context.Context, actor AuthenticatedUser, req model.SQLRolloutPipelineCreateRequest) (model.SQLRolloutPipeline, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.SQLRolloutPipeline{}, ErrQueryCredentialForbidden
	}
	if err := req.Validate(); err != nil {
		return model.SQLRolloutPipeline{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	return s.repo.CreatePipelineWithAudit(ctx, actor, req, s.clock.Now().UTC().Truncate(time.Microsecond))
}

func (s *SQLRolloutService) UpdatePipeline(ctx context.Context, actor AuthenticatedUser, id uint64, req model.SQLRolloutPipelineUpdateRequest) (model.SQLRolloutPipeline, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.SQLRolloutPipeline{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.SQLRolloutPipeline{}, fmt.Errorf("%w: id must be positive", ErrValidationFailed)
	}
	if err := req.Validate(); err != nil {
		return model.SQLRolloutPipeline{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	return s.repo.UpdatePipelineWithAudit(ctx, actor, id, req, s.clock.Now().UTC().Truncate(time.Microsecond))
}

func (s *SQLRolloutService) DeletePipeline(ctx context.Context, actor AuthenticatedUser, id uint64) error {
	if actor.ID == 0 || actor.Role == "viewer" {
		return ErrQueryCredentialForbidden
	}
	if id == 0 {
		return fmt.Errorf("%w: id must be positive", ErrValidationFailed)
	}
	return s.repo.DeletePipelineWithAudit(ctx, actor, id)
}

func (s *SQLRolloutService) ListRuns(ctx context.Context, actor AuthenticatedUser, status string, pipelineID uint64, limit int) (model.SQLRolloutRunListResponse, error) {
	if actor.ID == 0 {
		return model.SQLRolloutRunListResponse{}, ErrQueryCredentialForbidden
	}
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	items, err := s.repo.ListRuns(ctx, strings.TrimSpace(status), pipelineID, limit)
	if err != nil {
		return model.SQLRolloutRunListResponse{}, err
	}
	if items == nil {
		items = []model.SQLRolloutRun{}
	}
	return model.SQLRolloutRunListResponse{Items: items}, nil
}

func (s *SQLRolloutService) GetRun(ctx context.Context, actor AuthenticatedUser, id uint64) (model.SQLRolloutRun, error) {
	if actor.ID == 0 {
		return model.SQLRolloutRun{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.SQLRolloutRun{}, fmt.Errorf("%w: id must be positive", ErrValidationFailed)
	}
	run, err := s.repo.GetRunDetail(ctx, id)
	if err != nil {
		return model.SQLRolloutRun{}, err
	}
	return *run, nil
}

func (s *SQLRolloutService) CreateRun(ctx context.Context, actor AuthenticatedUser, req model.SQLRolloutCreateRequest) (model.SQLRolloutRun, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.SQLRolloutRun{}, ErrQueryCredentialForbidden
	}
	if err := req.Validate(); err != nil {
		return model.SQLRolloutRun{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	sum := sha256.Sum256([]byte(req.SQL))
	sqlSHA := hex.EncodeToString(sum[:])
	created, err := s.repo.CreateRunWithChildrenTx(ctx, actor, req, sqlSHA, s.clock.Now().UTC().Truncate(time.Microsecond))
	if err != nil {
		return model.SQLRolloutRun{}, err
	}
	s.observeRollout("created")
	return created, nil
}

// CompileStage compiles immutable v1.9.0 execution plans for every draft target in stageOrdinal.
func (s *SQLRolloutService) CompileStage(
	ctx context.Context,
	actor AuthenticatedUser,
	runID uint64,
	stageOrdinal uint32,
	req model.SQLRolloutStageCompileRequest,
) (model.SQLRolloutRun, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.SQLRolloutRun{}, ErrQueryCredentialForbidden
	}
	if runID == 0 || stageOrdinal == 0 {
		return model.SQLRolloutRun{}, fmt.Errorf("%w: runId and stageOrdinal must be positive", ErrValidationFailed)
	}
	run, err := s.repo.GetRunDetail(ctx, runID)
	if err != nil {
		return model.SQLRolloutRun{}, err
	}
	if run.Status == model.SQLRolloutStatusCancelled || run.Status == model.SQLRolloutStatusCompleted || run.Status == model.SQLRolloutStatusFailed {
		return model.SQLRolloutRun{}, ErrSQLRolloutInvalidState
	}
	stage, ok := findRolloutStage(run.Stages, stageOrdinal)
	if !ok {
		return model.SQLRolloutRun{}, fmt.Errorf("%w: stage %d not found in rollout run", ErrValidationFailed, stageOrdinal)
	}
	for _, tgt := range stage.Targets {
		if tgt.ChangeStatus != model.ChangeStatusDraft {
			return model.SQLRolloutRun{}, fmt.Errorf("%w: target %d change %s is %s, not draft", ErrSQLRolloutInvalidState, tgt.TargetOrdinal, tgt.ChangeKey, tgt.ChangeStatus)
		}
		compileReq := model.ChangeSQLExecutionPlanCreateRequest{
			SQL:                 run.SQLText,
			ExecCredentialID:    tgt.ExecCredentialID,
			DatabaseName:        tgt.DatabaseName,
			SchemaName:          tgt.SchemaName,
			ExecutionMode:       tgt.ExecutionMode,
			MaxAffectedRows:     req.MaxAffectedRows,
			BatchSize:           req.BatchSize,
			EnableLocalRollback: req.EnableLocalRollback,
			RollbackTTLHours:    req.RollbackTTLHours,
		}
		if _, cErr := s.planSvc.CompileAndAttach(ctx, actor, tgt.ChangeRequestID, compileReq); cErr != nil {
			return model.SQLRolloutRun{}, cErr
		}
	}
	updated, err := s.repo.GetRunDetail(ctx, runID)
	if err != nil {
		return model.SQLRolloutRun{}, err
	}
	return *updated, nil
}

// SubmitStage atomically transitions all compiled draft child changes in stageOrdinal to pending_approval.
func (s *SQLRolloutService) SubmitStage(
	ctx context.Context,
	actor AuthenticatedUser,
	runID uint64,
	stageOrdinal uint32,
) (model.SQLRolloutRun, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.SQLRolloutRun{}, ErrQueryCredentialForbidden
	}
	if runID == 0 || stageOrdinal == 0 {
		return model.SQLRolloutRun{}, fmt.Errorf("%w: runId and stageOrdinal must be positive", ErrValidationFailed)
	}
	return s.repo.SubmitStageTx(ctx, actor, runID, stageOrdinal, s.clock.Now().UTC().Truncate(time.Microsecond))
}

// ApproveStage atomically approves all pending child changes in stageOrdinal under
// expectedStagePlansDigestSha256 + full SoD + critical risk verification.
func (s *SQLRolloutService) ApproveStage(
	ctx context.Context,
	actor AuthenticatedUser,
	runID uint64,
	stageOrdinal uint32,
	req model.SQLRolloutStageApproveRequest,
) (model.SQLRolloutRun, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.SQLRolloutRun{}, ErrQueryCredentialForbidden
	}
	if runID == 0 || stageOrdinal == 0 {
		return model.SQLRolloutRun{}, fmt.Errorf("%w: runId and stageOrdinal must be positive", ErrValidationFailed)
	}
	if err := req.Validate(); err != nil {
		return model.SQLRolloutRun{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	req.ExpectedStagePlansDigestSHA256 = strings.ToLower(strings.TrimSpace(req.ExpectedStagePlansDigestSHA256))
	return s.repo.ApproveStageTx(ctx, actor, runID, stageOrdinal, req, s.clock.Now().UTC().Truncate(time.Microsecond))
}

// ExecuteStage admits ONLY THE SINGLE NEXT eligible child target in stageOrdinal
// through SQLExecService.AdmitExecution (enforcing fresh production Step-Up TOTP,
// freezes, and shared InnoDB stage/canary/fail-stop gates).
func (s *SQLRolloutService) ExecuteStage(
	ctx context.Context,
	actor AuthenticatedUser,
	runID uint64,
	stageOrdinal uint32,
	req model.SQLRolloutStageExecuteRequest,
) (model.SQLRolloutStageExecuteResponse, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.SQLRolloutStageExecuteResponse{}, ErrQueryCredentialForbidden
	}
	if runID == 0 || stageOrdinal == 0 {
		return model.SQLRolloutStageExecuteResponse{}, fmt.Errorf("%w: runId and stageOrdinal must be positive", ErrValidationFailed)
	}
	if err := req.Validate(); err != nil {
		return model.SQLRolloutStageExecuteResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	req.ExpectedStagePlansDigestSHA256 = strings.ToLower(strings.TrimSpace(req.ExpectedStagePlansDigestSHA256))

	run, err := s.repo.GetRunDetail(ctx, runID)
	if err != nil {
		return model.SQLRolloutStageExecuteResponse{}, err
	}
	if run.Status == model.SQLRolloutStatusPaused || run.Status == model.SQLRolloutStatusFailed || run.Status == model.SQLRolloutStatusCancelled || run.Status == model.SQLRolloutStatusCompleted {
		return model.SQLRolloutStageExecuteResponse{}, ErrSQLRolloutStageGateBlocked
	}
	// Verify all earlier stages succeeded and no target across the entire run hit fail-stop.
	for _, st := range run.Stages {
		for _, t := range st.Targets {
			if isFailStopExecutionStatus(t.ExecutionStatus) {
				return model.SQLRolloutStageExecuteResponse{}, ErrSQLRolloutStageGateBlocked
			}
		}
		if st.StageOrdinal < stageOrdinal && !st.AllSucceeded {
			return model.SQLRolloutStageExecuteResponse{}, ErrSQLRolloutStageGateBlocked
		}
	}
	stage, ok := findRolloutStage(run.Stages, stageOrdinal)
	if !ok {
		return model.SQLRolloutStageExecuteResponse{}, fmt.Errorf("%w: stage %d not found", ErrValidationFailed, stageOrdinal)
	}
	if !stage.AllCompiled || !strings.EqualFold(stage.StagePlansDigestSHA256, req.ExpectedStagePlansDigestSHA256) {
		return model.SQLRolloutStageExecuteResponse{}, ErrSQLRolloutStageDigestStale
	}
	if !stage.AllApproved {
		return model.SQLRolloutStageExecuteResponse{}, ErrSQLRolloutInvalidState
	}

	// Select the SINGLE next eligible target strictly in targetOrdinal order.
	var nextTarget *model.SQLRolloutRunTargetView
	for i := range stage.Targets {
		t := &stage.Targets[i]
		switch t.ExecutionStatus {
		case model.SQLExecStatusSucceeded:
			continue
		case model.SQLExecStatusQueued, model.SQLExecStatusRunning, model.SQLExecStatusAwaitingCutover:
			return model.SQLRolloutStageExecuteResponse{}, ErrSQLRolloutStageGateBlocked
		case "":
			nextTarget = t
		default:
			return model.SQLRolloutStageExecuteResponse{}, ErrSQLRolloutStageGateBlocked
		}
		break
	}
	if nextTarget == nil {
		return model.SQLRolloutStageExecuteResponse{}, ErrSQLRolloutInvalidState
	}

	// Production stages/targets ALWAYS require a fresh Step-Up TOTP code before
	// mutating canary confirmation state or admitting execution.
	if (stage.TouchesProduction || (nextTarget.EnvironmentTier != nil && *nextTarget.EnvironmentTier == model.EnvironmentTierProduction)) &&
		strings.TrimSpace(req.TOTPCode) == "" {
		return model.SQLRolloutStageExecuteResponse{}, ErrSQLExecStepUpRequired
	}

	// Enforce explicit human canary confirmation before target #2+ in canary_then_rest stages.
	// Attach confirmation to the admission context so canary confirmation and child
	// execution admission commit or roll back atomically inside the same TX.
	admitCtx := ctx
	if stage.StageMode == model.SQLRolloutStageModeCanaryThenRest && nextTarget.TargetOrdinal > 1 {
		canary := stage.Targets[0]
		if canary.CanaryConfirmedAt == nil {
			if !req.ConfirmCanary {
				return model.SQLRolloutStageExecuteResponse{}, ErrSQLRolloutStageGateBlocked
			}
			admitCtx = WithRolloutCanaryConfirm(ctx, RolloutCanaryConfirm{
				RunID:          runID,
				StageOrdinal:   stageOrdinal,
				ExpectedDigest: req.ExpectedStagePlansDigestSHA256,
			})
		}
	}

	// Delegate admission to first-class v1.9.0 SQLExecService.AdmitExecution (fresh prod Step-Up TOTP + freeze + shared rollout gate).
	exec, err := s.execSvc.AdmitExecution(admitCtx, actor, nextTarget.ChangeRequestID, model.ChangeSQLExecutionAdmitRequest{
		ExpectedPlanSHA256:   nextTarget.LatestPlanSHA256,
		TOTPCode:             req.TOTPCode,
		FreezeOverride:       req.FreezeOverride,
		FreezeOverrideReason: req.FreezeOverrideReason,
	})
	if err != nil {
		return model.SQLRolloutStageExecuteResponse{}, err
	}
	refreshed, err := s.repo.GetRunDetail(ctx, runID)
	if err != nil {
		return model.SQLRolloutStageExecuteResponse{}, err
	}
	s.observeRollout("stage_executed")
	return model.SQLRolloutStageExecuteResponse{
		RolloutRun:      *refreshed,
		StageOrdinal:    stageOrdinal,
		TargetOrdinal:   nextTarget.TargetOrdinal,
		ChangeRequestID: nextTarget.ChangeRequestID,
		Execution:       exec,
	}, nil
}

func (s *SQLRolloutService) PauseRun(ctx context.Context, actor AuthenticatedUser, runID uint64, req model.SQLRolloutPauseRequest) (model.SQLRolloutRun, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.SQLRolloutRun{}, ErrQueryCredentialForbidden
	}
	if runID == 0 {
		return model.SQLRolloutRun{}, fmt.Errorf("%w: runId must be positive", ErrValidationFailed)
	}
	if err := req.Validate(); err != nil {
		return model.SQLRolloutRun{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	paused, err := s.repo.PauseRunTx(ctx, actor, runID, strings.TrimSpace(req.Reason), s.clock.Now().UTC().Truncate(time.Microsecond))
	if err != nil {
		return model.SQLRolloutRun{}, err
	}
	s.observeRollout("paused")
	return paused, nil
}

func (s *SQLRolloutService) ResumeRun(ctx context.Context, actor AuthenticatedUser, runID uint64) (model.SQLRolloutRun, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.SQLRolloutRun{}, ErrQueryCredentialForbidden
	}
	if runID == 0 {
		return model.SQLRolloutRun{}, fmt.Errorf("%w: runId must be positive", ErrValidationFailed)
	}
	resumed, err := s.repo.ResumeRunTx(ctx, actor, runID, s.clock.Now().UTC().Truncate(time.Microsecond))
	if err != nil {
		return model.SQLRolloutRun{}, err
	}
	if resumed.Status == model.SQLRolloutStatusCompleted {
		s.observeRollout("completed")
	} else {
		s.observeRollout("resumed")
	}
	return resumed, nil
}

func (s *SQLRolloutService) CancelRun(ctx context.Context, actor AuthenticatedUser, runID uint64) (model.SQLRolloutRun, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.SQLRolloutRun{}, ErrQueryCredentialForbidden
	}
	if runID == 0 {
		return model.SQLRolloutRun{}, fmt.Errorf("%w: runId must be positive", ErrValidationFailed)
	}
	cancelled, err := s.repo.CancelRunTx(ctx, actor, runID, s.clock.Now().UTC().Truncate(time.Microsecond))
	if err != nil {
		return model.SQLRolloutRun{}, err
	}
	s.observeRollout("cancelled")
	return cancelled, nil
}

func findRolloutStage(stages []model.SQLRolloutStageView, ordinal uint32) (model.SQLRolloutStageView, bool) {
	for _, st := range stages {
		if st.StageOrdinal == ordinal {
			return st, true
		}
	}
	return model.SQLRolloutStageView{}, false
}

func isFailStopExecutionStatus(status string) bool {
	switch status {
	case model.SQLExecStatusFailed, model.SQLExecStatusUnknown, model.SQLExecStatusCancelled, model.SQLExecStatusRolledBack:
		return true
	default:
		return false
	}
}
