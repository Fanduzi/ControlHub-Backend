package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// Domain errors for built-in HA scheduled jobs (ADR-4 / ADR-10).
var (
	ErrScheduledJobNotFound       = errors.New("scheduled job not found")
	ErrScheduledJobConflict       = errors.New("scheduled job conflict")
	ErrScheduledJobAlreadyRunning = errors.New("scheduled job is already running or in trigger cooldown")
)

// ScheduledJobRepository is the consumer-owned persistence contract for
// ops_scheduled_jobs and ops_scheduled_job_runs (ADR-3 / ADR-4).
type ScheduledJobRepository interface {
	ListScheduledJobs(ctx context.Context, actor AuthenticatedUser, q model.ScheduledJobListQuery) ([]model.ScheduledJob, int, error)
	GetScheduledJobByID(ctx context.Context, actor AuthenticatedUser, id uint64) (model.ScheduledJob, error)
	ListScheduledJobRuns(ctx context.Context, actor AuthenticatedUser, jobID uint64, q model.ScheduledJobRunListQuery) ([]model.ScheduledJobRun, int, error)
	CreateScheduledJobWithAudit(ctx context.Context, actor AuthenticatedUser, req model.ScheduledJobCreateRequest, canonicalConfig string, nextRunAt time.Time, now time.Time) (model.ScheduledJob, error)
	UpdateScheduledJobWithAudit(ctx context.Context, actor AuthenticatedUser, id uint64, req model.ScheduledJobPatchRequest, canonicalConfig *string, nextRunAt *time.Time, now time.Time) (model.ScheduledJob, error)
	DeleteScheduledJobWithAudit(ctx context.Context, actor AuthenticatedUser, id uint64, now time.Time) error
	TriggerScheduledJobWithAudit(ctx context.Context, actor AuthenticatedUser, id uint64, cooldown time.Duration, now time.Time) (model.ScheduledJobTriggerResponse, error)
	ClaimDueJobs(ctx context.Context, replicaID string, leaseTTL time.Duration, limit int) ([]model.ClaimedScheduledJob, error)
	ReapExpiredDisabledLeases(ctx context.Context, limit int) (int, error)
	CompleteJobRunWithFence(ctx context.Context, in ScheduledJobCompletionInput) (bool, error)
}

// ScheduledJobOutboxEvent describes an optional durable ops_event_outbox row
// inserted atomically inside CompleteJobRunWithFence only when the lease fence
// still matches, preventing duplicate or orphan outbox rows after failover.
type ScheduledJobOutboxEvent struct {
	AggregateType string
	EventType     string
	AggregateID   uint64
	EventVersion  uint64
	DedupeKey     string
	OwningTeamID  *uint64
	PayloadJSON   string
}

// ScheduledJobCompletionInput carries the fenced completion payload for one run.
type ScheduledJobCompletionInput struct {
	JobID        uint64
	RunID        uint64
	LeaseToken   string
	NextRunAt    time.Time
	RunStatus    string
	DurationMs   uint32
	SummaryJSON  string
	ErrorCode    string
	ErrorSummary string
	OutboxEvent  *ScheduledJobOutboxEvent
}

// ScheduledJobService validates cron schedules, cadence floors, closed job
// configs, and operator RBAC/MFA/scope rules for /ops/schedules*.
type ScheduledJobService struct {
	repo  ScheduledJobRepository
	clock Clock
}

// NewScheduledJobService constructs a ScheduledJobService.
func NewScheduledJobService(repo ScheduledJobRepository, clock Clock) *ScheduledJobService {
	if clock == nil {
		clock = realSystemClock{}
	}
	return &ScheduledJobService{repo: repo, clock: clock}
}

// List returns paginated scheduled jobs visible to actor under live AccessScope.
func (s *ScheduledJobService) List(ctx context.Context, actor AuthenticatedUser, q model.ScheduledJobListQuery) (model.ScheduledJobListResponse, error) {
	if actor.ID == 0 {
		return model.ScheduledJobListResponse{}, ErrQueryCredentialForbidden
	}
	if q.PageSize <= 0 {
		q.PageSize = model.DefaultScheduledJobListPageSize
	}
	if q.PageSize > model.MaxScheduledJobListPageSize {
		q.PageSize = model.MaxScheduledJobListPageSize
	}
	page, pageSize := model.NormalizePagination(q.Page, q.PageSize)
	q.Page = page
	q.PageSize = pageSize

	if q.JobKind != "" {
		kind, err := model.ValidateScheduledJobKind(q.JobKind)
		if err != nil {
			return model.ScheduledJobListResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		q.JobKind = kind
	}

	items, total, err := s.repo.ListScheduledJobs(ctx, actor, q)
	if err != nil {
		return model.ScheduledJobListResponse{}, err
	}
	if items == nil {
		items = []model.ScheduledJob{}
	}
	return model.ScheduledJobListResponse{
		Items:    items,
		PageInfo: model.NewPageInfo(page, pageSize, total),
	}, nil
}

// Get returns a single visible scheduled job (404 out-of-scope or missing).
func (s *ScheduledJobService) Get(ctx context.Context, actor AuthenticatedUser, id uint64) (model.ScheduledJob, error) {
	if actor.ID == 0 {
		return model.ScheduledJob{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.ScheduledJob{}, fmt.Errorf("%w: schedule id must be positive", ErrValidationFailed)
	}
	return s.repo.GetScheduledJobByID(ctx, actor, id)
}

// ListRuns returns paginated execution history for one visible scheduled job.
func (s *ScheduledJobService) ListRuns(ctx context.Context, actor AuthenticatedUser, jobID uint64, q model.ScheduledJobRunListQuery) (model.ScheduledJobRunListResponse, error) {
	if actor.ID == 0 {
		return model.ScheduledJobRunListResponse{}, ErrQueryCredentialForbidden
	}
	if jobID == 0 {
		return model.ScheduledJobRunListResponse{}, fmt.Errorf("%w: schedule id must be positive", ErrValidationFailed)
	}
	if q.PageSize <= 0 {
		q.PageSize = model.DefaultScheduledJobRunListPageSize
	}
	if q.PageSize > model.MaxScheduledJobRunListPageSize {
		q.PageSize = model.MaxScheduledJobRunListPageSize
	}
	page, pageSize := model.NormalizePagination(q.Page, q.PageSize)
	q.Page = page
	q.PageSize = pageSize

	items, total, err := s.repo.ListScheduledJobRuns(ctx, actor, jobID, q)
	if err != nil {
		return model.ScheduledJobRunListResponse{}, err
	}
	if items == nil {
		items = []model.ScheduledJobRun{}
	}
	return model.ScheduledJobRunListResponse{
		Items:    items,
		PageInfo: model.NewPageInfo(page, pageSize, total),
	}, nil
}

// Create validates cron cadence floors, timezone, closed jobKind/config, and
// scope/RBAC/MFA constraints, then persists the job atomically with audit.
func (s *ScheduledJobService) Create(ctx context.Context, actor AuthenticatedUser, req model.ScheduledJobCreateRequest) (model.ScheduledJob, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.ScheduledJob{}, ErrQueryCredentialForbidden
	}
	name, err := model.ValidateGovernanceText("name", req.Name, 1, model.MaxScheduledJobNameRunes, false)
	if err != nil {
		return model.ScheduledJob{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	desc, err := model.ValidateGovernanceText("description", req.Description, 0, model.MaxScheduledJobDescriptionRunes, true)
	if err != nil {
		return model.ScheduledJob{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	kind, err := model.ValidateScheduledJobKind(req.JobKind)
	if err != nil {
		return model.ScheduledJob{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}

	tzRaw := strings.TrimSpace(req.Timezone)
	if tzRaw == "" {
		tzRaw = "UTC"
	}
	tz, loc, err := model.ValidateIANAName(tzRaw)
	if err != nil {
		return model.ScheduledJob{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}

	cronSched, err := model.ParseCronSchedule(req.CronExpr)
	if err != nil {
		return model.ScheduledJob{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	nowUTC := s.clock.Now().UTC().Truncate(time.Microsecond)
	minCadence := model.MinCadenceForScheduledJobKind(kind)
	if err := cronSched.ValidateMinCadence(minCadence, loc, nowUTC); err != nil {
		return model.ScheduledJob{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	nextRunAt, err := cronSched.Next(nowUTC, loc)
	if err != nil {
		return model.ScheduledJob{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}

	if err := validateOptionalPositiveID("scopeEnvironmentId", req.ScopeEnvironmentID); err != nil {
		return model.ScheduledJob{}, err
	}
	if err := validateOptionalPositiveID("scopeOwnerId", req.ScopeOwnerID); err != nil {
		return model.ScheduledJob{}, err
	}
	if err := validateOptionalPositiveID("owningTeamId", req.OwningTeamID); err != nil {
		return model.ScheduledJob{}, err
	}

	if kind == model.ScheduledJobKindExpiryRadarSweep {
		if !req.IsGlobal || req.ScopeEnvironmentID != nil || req.ScopeOwnerID != nil || req.OwningTeamID != nil {
			return model.ScheduledJob{}, fmt.Errorf("%w: expiry_radar_sweep must be a global admin-only job with no scope bindings", ErrValidationFailed)
		}
	}
	if req.IsGlobal {
		if req.ScopeEnvironmentID != nil || req.ScopeOwnerID != nil || req.OwningTeamID != nil {
			return model.ScheduledJob{}, fmt.Errorf("%w: global scheduled jobs must not specify scopeEnvironmentId, scopeOwnerId, or owningTeamId", ErrValidationFailed)
		}
		if !isAdmin(actor) {
			return model.ScheduledJob{}, ErrQueryCredentialForbidden
		}
		if err := RequireMFAForProductionTier(ctx, nil); err != nil {
			return model.ScheduledJob{}, err
		}
	} else if req.ScopeEnvironmentID == nil && req.ScopeOwnerID == nil && req.OwningTeamID == nil {
		return model.ScheduledJob{}, fmt.Errorf("%w: non-global scheduled jobs require at least one scope binding (scopeEnvironmentId, scopeOwnerId, or owningTeamId)", ErrValidationFailed)
	}

	canonicalCfg, err := model.ValidateAndCanonicalizeScheduledJobConfig(kind, req.ConfigJSON)
	if err != nil {
		return model.ScheduledJob{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}

	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	req.Name = name
	req.Description = desc
	req.JobKind = kind
	req.CronExpr = cronSched.String()
	req.Timezone = tz
	req.Enabled = &enabled
	req.ConfigJSON = json.RawMessage(canonicalCfg)

	return s.repo.CreateScheduledJobWithAudit(ctx, actor, req, canonicalCfg, nextRunAt, nowUTC)
}

// Update validates partial mutable fields (name, description, cronExpr,
// timezone, enabled, configJson) with optimistic version fencing and atomic audit.
func (s *ScheduledJobService) Update(ctx context.Context, actor AuthenticatedUser, id uint64, req model.ScheduledJobPatchRequest) (model.ScheduledJob, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.ScheduledJob{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.ScheduledJob{}, fmt.Errorf("%w: schedule id must be positive", ErrValidationFailed)
	}
	if req.Version == 0 {
		return model.ScheduledJob{}, fmt.Errorf("%w: version must be a positive integer", ErrValidationFailed)
	}
	if req.Name == nil && req.Description == nil && req.CronExpr == nil &&
		req.Timezone == nil && req.Enabled == nil && len(req.ConfigJSON) == 0 {
		return model.ScheduledJob{}, fmt.Errorf("%w: at least one mutable field must be provided", ErrValidationFailed)
	}

	existing, err := s.repo.GetScheduledJobByID(ctx, actor, id)
	if err != nil {
		return model.ScheduledJob{}, err
	}
	if existing.IsGlobal && !isAdmin(actor) {
		return model.ScheduledJob{}, ErrQueryCredentialForbidden
	}

	if req.Name != nil {
		v, err := model.ValidateGovernanceText("name", *req.Name, 1, model.MaxScheduledJobNameRunes, false)
		if err != nil {
			return model.ScheduledJob{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.Name = &v
	}
	if req.Description != nil {
		v, err := model.ValidateGovernanceText("description", *req.Description, 0, model.MaxScheduledJobDescriptionRunes, true)
		if err != nil {
			return model.ScheduledJob{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.Description = &v
	}

	nowUTC := s.clock.Now().UTC().Truncate(time.Microsecond)
	effectiveCron := existing.CronExpr
	effectiveTZ := existing.Timezone
	recomputeNext := false

	if req.CronExpr != nil {
		effectiveCron = *req.CronExpr
		recomputeNext = true
	}
	if req.Timezone != nil {
		effectiveTZ = *req.Timezone
		recomputeNext = true
	}
	if req.Enabled != nil && *req.Enabled && !existing.Enabled {
		recomputeNext = true
	}

	var nextRunAt *time.Time
	if recomputeNext {
		tz, loc, err := model.ValidateIANAName(effectiveTZ)
		if err != nil {
			return model.ScheduledJob{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		if req.Timezone != nil {
			req.Timezone = &tz
		}
		sched, err := model.ParseCronSchedule(effectiveCron)
		if err != nil {
			return model.ScheduledJob{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		if req.CronExpr != nil {
			canon := sched.String()
			req.CronExpr = &canon
		}
		minCadence := model.MinCadenceForScheduledJobKind(existing.JobKind)
		if err := sched.ValidateMinCadence(minCadence, loc, nowUTC); err != nil {
			return model.ScheduledJob{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		next, err := sched.Next(nowUTC, loc)
		if err != nil {
			return model.ScheduledJob{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		nextRunAt = &next
	}

	var canonicalCfg *string
	if len(req.ConfigJSON) > 0 {
		canon, err := model.ValidateAndCanonicalizeScheduledJobConfig(existing.JobKind, req.ConfigJSON)
		if err != nil {
			return model.ScheduledJob{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		canonicalCfg = &canon
	}

	return s.repo.UpdateScheduledJobWithAudit(ctx, actor, id, req, canonicalCfg, nextRunAt, nowUTC)
}

// Delete removes one visible scheduled job with admin/prod-MFA enforcement and atomic audit.
func (s *ScheduledJobService) Delete(ctx context.Context, actor AuthenticatedUser, id uint64) error {
	if actor.ID == 0 || actor.Role == "viewer" {
		return ErrQueryCredentialForbidden
	}
	if id == 0 {
		return fmt.Errorf("%w: schedule id must be positive", ErrValidationFailed)
	}
	return s.repo.DeleteScheduledJobWithAudit(ctx, actor, id, s.clock.Now().UTC().Truncate(time.Microsecond))
}

// Trigger queues an immediate execution via the HA SKIP LOCKED claim pipeline,
// rejecting concurrent or cooldown (<15s) triggers with 409 scheduled_job_already_running.
func (s *ScheduledJobService) Trigger(ctx context.Context, actor AuthenticatedUser, id uint64) (model.ScheduledJobTriggerResponse, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.ScheduledJobTriggerResponse{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.ScheduledJobTriggerResponse{}, fmt.Errorf("%w: schedule id must be positive", ErrValidationFailed)
	}
	return s.repo.TriggerScheduledJobWithAudit(ctx, actor, id, model.ManualScheduledJobTriggerCooldown, s.clock.Now().UTC().Truncate(time.Microsecond))
}
