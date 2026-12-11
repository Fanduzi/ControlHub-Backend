package service

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/fan/controlhub/internal/model"
)

var (
	// ErrOncallScheduleNotFound indicates the schedule ID does not exist or is outside caller scope.
	ErrOncallScheduleNotFound = errors.New("on-call schedule not found")
	// ErrOncallScheduleConflict indicates a duplicate schedule name within the same team.
	ErrOncallScheduleConflict = errors.New("on-call schedule name already exists for this team")
	// ErrOncallScheduleInUse indicates a schedule is referenced by escalation policy steps and cannot be deleted.
	ErrOncallScheduleInUse = errors.New("on-call schedule is referenced by an escalation policy and cannot be deleted")
	// ErrOncallOverrideConflict indicates an overlapping half-open override window [startsAt, endsAt).
	ErrOncallOverrideConflict = errors.New("on-call override overlaps an existing override")
	// ErrOncallOverrideNotFound indicates the override ID does not exist or belongs to another schedule.
	ErrOncallOverrideNotFound = errors.New("on-call override not found")
	// ErrEscalationPolicyNotFound indicates the escalation policy ID does not exist or is outside caller scope.
	ErrEscalationPolicyNotFound = errors.New("escalation policy not found")
	// ErrEscalationPolicyConflict indicates a duplicate policy name within the same team.
	ErrEscalationPolicyConflict = errors.New("escalation policy name already exists for this team")
	// ErrEscalationPolicyInUse indicates a policy is referenced by incident escalation state and cannot be deleted.
	ErrEscalationPolicyInUse = errors.New("escalation policy is referenced by incident escalation history and cannot be deleted; disable it instead")
)

// OncallScheduleSnapshot holds a schedule plus ALL versioned rotation members,
// effective-dated spec versions, and overrides for exact civil-time evaluation.
type OncallScheduleSnapshot struct {
	Schedule     model.OncallSchedule
	SpecVersions []model.OncallScheduleSpecVersion
	AllMembers   []model.OncallRotationMember
	Overrides    []model.OncallOverride
}

// OncallRepository persists team-owned on-call schedules, versioned rotation members,
// non-overlapping UTC overrides, and atomic operational audits.
type OncallRepository interface {
	ListOncallSchedules(ctx context.Context, teamID *uint64, now time.Time) ([]model.OncallSchedule, error)
	GetOncallScheduleSnapshot(ctx context.Context, id uint64) (*OncallScheduleSnapshot, error)
	CreateOncallScheduleWithAudit(ctx context.Context, actorUserID uint64, req model.OncallScheduleCreateRequest, initialEffectiveFrom, now time.Time) (model.OncallSchedule, error)
	UpdateOncallScheduleWithAudit(ctx context.Context, actorUserID, id uint64, req model.OncallScheduleUpdateRequest, cutoverAt *time.Time, now time.Time) (model.OncallSchedule, error)
	DeleteOncallScheduleWithAudit(ctx context.Context, actorUserID, id uint64) error
	CreateOncallOverrideWithAudit(ctx context.Context, actorUserID, scheduleID uint64, req model.OncallOverrideCreateRequest, now time.Time) (model.OncallOverride, error)
	DeleteOncallOverrideWithAudit(ctx context.Context, actorUserID, scheduleID, overrideID uint64) error
}

// EscalationPolicyRepository persists team-owned escalation policies and steps with atomic audits.
type EscalationPolicyRepository interface {
	ListEscalationPolicies(ctx context.Context, teamID *uint64) ([]model.EscalationPolicy, error)
	GetEscalationPolicyByID(ctx context.Context, id uint64) (*model.EscalationPolicy, error)
	CreateEscalationPolicyWithAudit(ctx context.Context, actorUserID uint64, req model.EscalationPolicyCreateRequest, now time.Time) (model.EscalationPolicy, error)
	UpdateEscalationPolicyWithAudit(ctx context.Context, actorUserID, id uint64, req model.EscalationPolicyUpdateRequest, now time.Time) (model.EscalationPolicy, error)
	DeleteEscalationPolicyWithAudit(ctx context.Context, actorUserID, id uint64) error
}

// OncallService governs team-scoped on-call schedule CRUD, civil-time resolution,
// versioned rotation updates, and non-overlapping half-open UTC overrides.
type OncallService struct {
	repo  OncallRepository
	clock Clock
}

// NewOncallService constructs an OncallService.
func NewOncallService(repo OncallRepository, clock Clock) *OncallService {
	if clock == nil {
		clock = realSystemClock{}
	}
	return &OncallService{repo: repo, clock: clock}
}

// ListSchedules lists schedules visible under the caller's live AccessScope.
func (s *OncallService) ListSchedules(ctx context.Context, teamID *uint64) ([]model.OncallSchedule, error) {
	if err := validateOptionalPositiveID("teamId", teamID); err != nil {
		return nil, err
	}
	if scope, ok := model.AccessScopeFromContext(ctx); ok && scope.IsRestricted() {
		if teamID != nil && !scope.HasTeam(*teamID) {
			return []model.OncallSchedule{}, nil
		}
	}
	items, err := s.repo.ListOncallSchedules(ctx, teamID, s.clock.Now().UTC().Truncate(time.Microsecond))
	if err != nil {
		return nil, err
	}
	if items == nil {
		return []model.OncallSchedule{}, nil
	}
	return items, nil
}

// GetSchedule returns one in-scope schedule with active and pending versioned members.
func (s *OncallService) GetSchedule(ctx context.Context, id uint64) (model.OncallSchedule, error) {
	if id == 0 {
		return model.OncallSchedule{}, fmt.Errorf("%w: schedule id must be positive", ErrValidationFailed)
	}
	snap, err := s.repo.GetOncallScheduleSnapshot(ctx, id)
	if err != nil {
		return model.OncallSchedule{}, err
	}
	now := s.clock.Now().UTC().Truncate(time.Microsecond)
	return hydrateScheduleMembers(snap, now), nil
}

// CreateSchedule validates civil-time rotation parameters and creates a new schedule.
func (s *OncallService) CreateSchedule(ctx context.Context, actor AuthenticatedUser, req model.OncallScheduleCreateRequest) (model.OncallSchedule, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.OncallSchedule{}, ErrQueryCredentialForbidden
	}
	if req.TeamID == 0 {
		return model.OncallSchedule{}, fmt.Errorf("%w: teamId must be a positive integer", ErrValidationFailed)
	}
	if scope, ok := model.AccessScopeFromContext(ctx); ok && scope.IsRestricted() && !scope.HasTeam(req.TeamID) {
		return model.OncallSchedule{}, ErrOncallScheduleNotFound
	}
	name, err := model.ValidateOncallText("name", req.Name, 1, model.MaxOncallNameRunes)
	if err != nil {
		return model.OncallSchedule{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	spec, err := ParseOncallRotationSpec(req.Timezone, req.RotationStartDate, req.HandoffTime, req.ShiftLengthDays)
	if err != nil {
		return model.OncallSchedule{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	tz, _, _ := model.ValidateIANAName(req.Timezone)
	startDate, _, _, _, _ := model.ValidateRotationStartDate(req.RotationStartDate)
	handoff, _, _, _ := model.ValidateHandoffTime(req.HandoffTime)

	memberIDs, err := validateRotationMemberUserIDs(req.MemberUserIDs)
	if err != nil {
		return model.OncallSchedule{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}

	req.Name = name
	req.Timezone = tz
	req.RotationStartDate = startDate
	req.HandoffTime = handoff
	req.MemberUserIDs = memberIDs

	now := s.clock.Now().UTC().Truncate(time.Microsecond)
	initialEffective := spec.RotationStartUTC()
	if now.Before(initialEffective) {
		initialEffective = now
	}
	epoch := time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC)
	if epoch.Before(initialEffective) {
		initialEffective = epoch
	}
	return s.repo.CreateOncallScheduleWithAudit(ctx, actor.ID, req, initialEffective, now)
}

// UpdateSchedule updates schedule metadata and, when memberUserIds is supplied,
// versions the new roster starting at the NEXT scheduled civil handoff ([W2-P0-2]).
func (s *OncallService) UpdateSchedule(ctx context.Context, actor AuthenticatedUser, id uint64, req model.OncallScheduleUpdateRequest) (model.OncallSchedule, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.OncallSchedule{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.OncallSchedule{}, fmt.Errorf("%w: schedule id must be positive", ErrValidationFailed)
	}
	if req.Name == nil && req.Timezone == nil && req.RotationStartDate == nil && req.HandoffTime == nil && req.ShiftLengthDays == nil && req.Active == nil && req.MemberUserIDs == nil {
		return model.OncallSchedule{}, fmt.Errorf("%w: at least one field must be provided", ErrValidationFailed)
	}

	snap, err := s.repo.GetOncallScheduleSnapshot(ctx, id)
	if err != nil {
		return model.OncallSchedule{}, err
	}
	cur := snap.Schedule

	if req.Name != nil {
		name, vErr := model.ValidateOncallText("name", *req.Name, 1, model.MaxOncallNameRunes)
		if vErr != nil {
			return model.OncallSchedule{}, fmt.Errorf("%w: %v", ErrValidationFailed, vErr)
		}
		req.Name = &name
	}

	nextTZ := cur.Timezone
	if req.Timezone != nil {
		tz, _, vErr := model.ValidateIANAName(*req.Timezone)
		if vErr != nil {
			return model.OncallSchedule{}, fmt.Errorf("%w: %v", ErrValidationFailed, vErr)
		}
		req.Timezone = &tz
		nextTZ = tz
	}
	nextStart := cur.RotationStartDate
	if req.RotationStartDate != nil {
		sd, _, _, _, vErr := model.ValidateRotationStartDate(*req.RotationStartDate)
		if vErr != nil {
			return model.OncallSchedule{}, fmt.Errorf("%w: %v", ErrValidationFailed, vErr)
		}
		req.RotationStartDate = &sd
		nextStart = sd
	}
	nextHandoff := cur.HandoffTime
	if req.HandoffTime != nil {
		ht, _, _, vErr := model.ValidateHandoffTime(*req.HandoffTime)
		if vErr != nil {
			return model.OncallSchedule{}, fmt.Errorf("%w: %v", ErrValidationFailed, vErr)
		}
		req.HandoffTime = &ht
		nextHandoff = ht
	}
	nextShiftDays := cur.ShiftLengthDays
	if req.ShiftLengthDays != nil {
		if vErr := model.ValidateShiftLengthDays(*req.ShiftLengthDays); vErr != nil {
			return model.OncallSchedule{}, fmt.Errorf("%w: %v", ErrValidationFailed, vErr)
		}
		nextShiftDays = *req.ShiftLengthDays
	}

	if _, err := ParseOncallRotationSpec(nextTZ, nextStart, nextHandoff, nextShiftDays); err != nil {
		return model.OncallSchedule{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}

	now := s.clock.Now().UTC().Truncate(time.Microsecond)
	specChanged := req.Timezone != nil || req.RotationStartDate != nil || req.HandoffTime != nil || req.ShiftLengthDays != nil
	if req.MemberUserIDs != nil {
		memberIDs, vErr := validateRotationMemberUserIDs(*req.MemberUserIDs)
		if vErr != nil {
			return model.OncallSchedule{}, fmt.Errorf("%w: %v", ErrValidationFailed, vErr)
		}
		req.MemberUserIDs = &memberIDs
	}

	var cutoverAt *time.Time
	if req.MemberUserIDs != nil || specChanged {
		// [W1-P0-12]: Always compute the cutover boundary using the CURRENT active
		// pre-edit spec so editing handoff/timezone/shiftLength never retroactively
		// rewrites historical shifts or cuts the in-progress shift mid-flight.
		curSpec, _, curErr := ResolveEffectiveSpecVersion(snap.SpecVersions, cur, now)
		if curErr != nil {
			return model.OncallSchedule{}, fmt.Errorf("%w: %v", ErrValidationFailed, curErr)
		}
		nextCut := curSpec.NextHandoffAfter(now).UTC().Truncate(time.Microsecond)
		cutoverAt = &nextCut
	}
	return s.repo.UpdateOncallScheduleWithAudit(ctx, actor.ID, id, req, cutoverAt, now)
}

// DeleteSchedule deletes an in-scope schedule if no escalation policy step references it.
func (s *OncallService) DeleteSchedule(ctx context.Context, actor AuthenticatedUser, id uint64) error {
	if actor.ID == 0 || actor.Role == "viewer" {
		return ErrQueryCredentialForbidden
	}
	if id == 0 {
		return fmt.Errorf("%w: schedule id must be positive", ErrValidationFailed)
	}
	return s.repo.DeleteOncallScheduleWithAudit(ctx, actor.ID, id)
}

// GetCurrent evaluates who is currently on call at server UTC time.
func (s *OncallService) GetCurrent(ctx context.Context, id uint64, at *time.Time) (model.OncallCurrentResponse, error) {
	if id == 0 {
		return model.OncallCurrentResponse{}, fmt.Errorf("%w: schedule id must be positive", ErrValidationFailed)
	}
	snap, err := s.repo.GetOncallScheduleSnapshot(ctx, id)
	if err != nil {
		return model.OncallCurrentResponse{}, err
	}
	spec, err := ParseOncallRotationSpec(snap.Schedule.Timezone, snap.Schedule.RotationStartDate, snap.Schedule.HandoffTime, snap.Schedule.ShiftLengthDays)
	if err != nil {
		return model.OncallCurrentResponse{}, err
	}
	evalAt := s.clock.Now().UTC().Truncate(time.Microsecond)
	if at != nil && !at.IsZero() {
		evalAt = at.UTC().Truncate(time.Microsecond)
	}
	onCall, nextHandoff := ResolveVersionedCurrentOnCall(snap.SpecVersions, spec, snap.AllMembers, snap.Overrides, evalAt)
	return model.OncallCurrentResponse{
		ScheduleID:    snap.Schedule.ID,
		Timezone:      snap.Schedule.Timezone,
		EvaluatedAt:   evalAt,
		NextHandoffAt: nextHandoff,
		OnCall:        onCall,
	}, nil
}

// GetTimeline projects exact on-call segments over [from, to) capped strictly at <= 90 days.
func (s *OncallService) GetTimeline(ctx context.Context, id uint64, from, to *time.Time) (model.OncallTimelineResponse, error) {
	if id == 0 {
		return model.OncallTimelineResponse{}, fmt.Errorf("%w: schedule id must be positive", ErrValidationFailed)
	}
	now := s.clock.Now().UTC().Truncate(time.Microsecond)
	start := now
	if from != nil && !from.IsZero() {
		start = from.UTC().Truncate(time.Microsecond)
	}
	end := start.Add(7 * 24 * time.Hour)
	if to != nil && !to.IsZero() {
		end = to.UTC().Truncate(time.Microsecond)
	}
	if !end.After(start) {
		return model.OncallTimelineResponse{}, fmt.Errorf("%w: to must be after from", ErrValidationFailed)
	}
	if end.Sub(start) > model.MaxOncallTimelineRange {
		return model.OncallTimelineResponse{}, fmt.Errorf("%w: timeline range cannot exceed 90 days", ErrValidationFailed)
	}
	if start.Year() < 2000 || end.Year() > 2100 {
		return model.OncallTimelineResponse{}, fmt.Errorf("%w: timeline timestamps out of supported range", ErrValidationFailed)
	}

	snap, err := s.repo.GetOncallScheduleSnapshot(ctx, id)
	if err != nil {
		return model.OncallTimelineResponse{}, err
	}
	spec, err := ParseOncallRotationSpec(snap.Schedule.Timezone, snap.Schedule.RotationStartDate, snap.Schedule.HandoffTime, snap.Schedule.ShiftLengthDays)
	if err != nil {
		return model.OncallTimelineResponse{}, err
	}
	segs, err := BuildVersionedScheduleTimeline(snap.SpecVersions, spec, snap.AllMembers, snap.Overrides, start, end)
	if err != nil {
		return model.OncallTimelineResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	return model.OncallTimelineResponse{
		ScheduleID: snap.Schedule.ID,
		Timezone:   snap.Schedule.Timezone,
		From:       start,
		To:         end,
		Segments:   segs,
	}, nil
}

// CreateOverride validates a half-open UTC override window and delegates overlap locking to MySQL.
func (s *OncallService) CreateOverride(ctx context.Context, actor AuthenticatedUser, scheduleID uint64, req model.OncallOverrideCreateRequest) (model.OncallOverride, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.OncallOverride{}, ErrQueryCredentialForbidden
	}
	if scheduleID == 0 {
		return model.OncallOverride{}, fmt.Errorf("%w: schedule id must be positive", ErrValidationFailed)
	}
	if req.UserID == 0 {
		return model.OncallOverride{}, fmt.Errorf("%w: userId must be a positive integer", ErrValidationFailed)
	}
	if req.StartsAt.IsZero() || req.EndsAt.IsZero() {
		return model.OncallOverride{}, fmt.Errorf("%w: startsAt and endsAt are required", ErrValidationFailed)
	}
	startsAt := req.StartsAt.UTC().Truncate(time.Microsecond)
	endsAt := req.EndsAt.UTC().Truncate(time.Microsecond)
	if !endsAt.After(startsAt) {
		return model.OncallOverride{}, fmt.Errorf("%w: endsAt must be after startsAt", ErrValidationFailed)
	}
	if endsAt.Sub(startsAt) > model.MaxOncallOverrideDuration {
		return model.OncallOverride{}, fmt.Errorf("%w: override duration cannot exceed 90 days", ErrValidationFailed)
	}
	if startsAt.Year() < 2000 || endsAt.Year() > 2100 {
		return model.OncallOverride{}, fmt.Errorf("%w: override timestamps out of supported range", ErrValidationFailed)
	}
	reason, err := model.ValidateOncallText("reason", req.Reason, 0, model.MaxOncallReasonRunes)
	if err != nil {
		return model.OncallOverride{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	req.StartsAt = startsAt
	req.EndsAt = endsAt
	req.Reason = reason
	return s.repo.CreateOncallOverrideWithAudit(ctx, actor.ID, scheduleID, req, s.clock.Now().UTC().Truncate(time.Microsecond))
}

// DeleteOverride removes one override belonging to an in-scope schedule.
func (s *OncallService) DeleteOverride(ctx context.Context, actor AuthenticatedUser, scheduleID, overrideID uint64) error {
	if actor.ID == 0 || actor.Role == "viewer" {
		return ErrQueryCredentialForbidden
	}
	if scheduleID == 0 || overrideID == 0 {
		return fmt.Errorf("%w: schedule id and override id must be positive", ErrValidationFailed)
	}
	return s.repo.DeleteOncallOverrideWithAudit(ctx, actor.ID, scheduleID, overrideID)
}

// EscalationPolicyService governs team-scoped multi-tier escalation policies.
type EscalationPolicyService struct {
	repo  EscalationPolicyRepository
	clock Clock
}

// NewEscalationPolicyService constructs an EscalationPolicyService.
func NewEscalationPolicyService(repo EscalationPolicyRepository, clock Clock) *EscalationPolicyService {
	if clock == nil {
		clock = realSystemClock{}
	}
	return &EscalationPolicyService{repo: repo, clock: clock}
}

// ListPolicies lists escalation policies visible under the caller's live AccessScope.
func (s *EscalationPolicyService) ListPolicies(ctx context.Context, teamID *uint64) ([]model.EscalationPolicy, error) {
	if err := validateOptionalPositiveID("teamId", teamID); err != nil {
		return nil, err
	}
	if scope, ok := model.AccessScopeFromContext(ctx); ok && scope.IsRestricted() {
		if teamID != nil && !scope.HasTeam(*teamID) {
			return []model.EscalationPolicy{}, nil
		}
	}
	items, err := s.repo.ListEscalationPolicies(ctx, teamID)
	if err != nil {
		return nil, err
	}
	if items == nil {
		return []model.EscalationPolicy{}, nil
	}
	return items, nil
}

// GetPolicy returns one in-scope escalation policy with ordered steps.
func (s *EscalationPolicyService) GetPolicy(ctx context.Context, id uint64) (model.EscalationPolicy, error) {
	if id == 0 {
		return model.EscalationPolicy{}, fmt.Errorf("%w: policy id must be positive", ErrValidationFailed)
	}
	p, err := s.repo.GetEscalationPolicyByID(ctx, id)
	if err != nil {
		return model.EscalationPolicy{}, err
	}
	return *p, nil
}

// CreatePolicy validates and creates a team-scoped escalation policy.
func (s *EscalationPolicyService) CreatePolicy(ctx context.Context, actor AuthenticatedUser, req model.EscalationPolicyCreateRequest) (model.EscalationPolicy, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.EscalationPolicy{}, ErrQueryCredentialForbidden
	}
	if req.TeamID == 0 {
		return model.EscalationPolicy{}, fmt.Errorf("%w: teamId must be a positive integer", ErrValidationFailed)
	}
	if scope, ok := model.AccessScopeFromContext(ctx); ok && scope.IsRestricted() && !scope.HasTeam(req.TeamID) {
		return model.EscalationPolicy{}, ErrEscalationPolicyNotFound
	}
	name, err := model.ValidateOncallText("name", req.Name, 1, model.MaxOncallNameRunes)
	if err != nil {
		return model.EscalationPolicy{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	if req.RepeatCount > model.MaxEscalationRepeatCount {
		return model.EscalationPolicy{}, fmt.Errorf("%w: repeatCount must be between 0 and %d", ErrValidationFailed, model.MaxEscalationRepeatCount)
	}
	if err := validateOptionalPositiveID("fallbackWebhookId", req.FallbackWebhookID); err != nil {
		return model.EscalationPolicy{}, err
	}
	steps, err := validateEscalationSteps(req.Steps)
	if err != nil {
		return model.EscalationPolicy{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	req.Name = name
	req.Steps = steps
	return s.repo.CreateEscalationPolicyWithAudit(ctx, actor.ID, req, s.clock.Now().UTC().Truncate(time.Microsecond))
}

// UpdatePolicy validates and updates an in-scope escalation policy.
func (s *EscalationPolicyService) UpdatePolicy(ctx context.Context, actor AuthenticatedUser, id uint64, req model.EscalationPolicyUpdateRequest) (model.EscalationPolicy, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.EscalationPolicy{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.EscalationPolicy{}, fmt.Errorf("%w: policy id must be positive", ErrValidationFailed)
	}
	if req.Name == nil && req.RepeatCount == nil && req.IsDefault == nil && req.Active == nil && !req.FallbackWebhookIDSet && req.Steps == nil {
		return model.EscalationPolicy{}, fmt.Errorf("%w: at least one field must be provided", ErrValidationFailed)
	}
	if req.Name != nil {
		name, err := model.ValidateOncallText("name", *req.Name, 1, model.MaxOncallNameRunes)
		if err != nil {
			return model.EscalationPolicy{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.Name = &name
	}
	if req.RepeatCount != nil && *req.RepeatCount > model.MaxEscalationRepeatCount {
		return model.EscalationPolicy{}, fmt.Errorf("%w: repeatCount must be between 0 and %d", ErrValidationFailed, model.MaxEscalationRepeatCount)
	}
	if req.FallbackWebhookIDSet {
		if err := validateOptionalPositiveID("fallbackWebhookId", req.FallbackWebhookID); err != nil {
			return model.EscalationPolicy{}, err
		}
	}
	if req.Steps != nil {
		steps, err := validateEscalationSteps(*req.Steps)
		if err != nil {
			return model.EscalationPolicy{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.Steps = &steps
	}
	return s.repo.UpdateEscalationPolicyWithAudit(ctx, actor.ID, id, req, s.clock.Now().UTC().Truncate(time.Microsecond))
}

// DeletePolicy deletes an in-scope escalation policy if not referenced by incident escalation history.
func (s *EscalationPolicyService) DeletePolicy(ctx context.Context, actor AuthenticatedUser, id uint64) error {
	if actor.ID == 0 || actor.Role == "viewer" {
		return ErrQueryCredentialForbidden
	}
	if id == 0 {
		return fmt.Errorf("%w: policy id must be positive", ErrValidationFailed)
	}
	return s.repo.DeleteEscalationPolicyWithAudit(ctx, actor.ID, id)
}

func validateRotationMemberUserIDs(ids []uint64) ([]uint64, error) {
	if len(ids) == 0 || len(ids) > model.MaxOncallMembers {
		return nil, fmt.Errorf("memberUserIds must contain between 1 and %d users", model.MaxOncallMembers)
	}
	seen := make(map[uint64]struct{}, len(ids))
	clean := make([]uint64, 0, len(ids))
	for _, uid := range ids {
		if uid == 0 {
			return nil, fmt.Errorf("memberUserIds must contain only positive user IDs")
		}
		if _, dup := seen[uid]; dup {
			return nil, fmt.Errorf("memberUserIds must not contain duplicate user ID %d", uid)
		}
		seen[uid] = struct{}{}
		clean = append(clean, uid)
	}
	return clean, nil
}

func validateEscalationSteps(steps []model.EscalationStepInput) ([]model.EscalationStepInput, error) {
	if len(steps) == 0 || len(steps) > model.MaxEscalationSteps {
		return nil, fmt.Errorf("steps must contain between 1 and %d entries", model.MaxEscalationSteps)
	}
	clean := make([]model.EscalationStepInput, 0, len(steps))
	seenOrder := make(map[uint32]struct{}, len(steps))
	for i, st := range steps {
		order := st.StepOrder
		if order == 0 {
			order = uint32(i + 1)
		}
		if order < 1 || order > model.MaxEscalationSteps {
			return nil, fmt.Errorf("stepOrder must be between 1 and %d", model.MaxEscalationSteps)
		}
		if _, dup := seenOrder[order]; dup {
			return nil, fmt.Errorf("duplicate stepOrder %d", order)
		}
		seenOrder[order] = struct{}{}

		if st.DelayMinutes > model.MaxEscalationDelayMinutes {
			return nil, fmt.Errorf("delayMinutes must be between 0 and %d", model.MaxEscalationDelayMinutes)
		}
		targetType, err := model.ValidateEscalationTargetType(st.TargetType)
		if err != nil {
			return nil, err
		}
		switch targetType {
		case model.EscalationTargetOncallSchedule, model.EscalationTargetUser:
			if st.TargetID == nil || *st.TargetID == 0 {
				return nil, fmt.Errorf("targetId is required for targetType %s", targetType)
			}
		case model.EscalationTargetTeamWebhook:
			if st.TargetID != nil && *st.TargetID == 0 {
				return nil, fmt.Errorf("targetId must be positive when provided")
			}
		}
		clean = append(clean, model.EscalationStepInput{
			StepOrder:    order,
			DelayMinutes: st.DelayMinutes,
			TargetType:   targetType,
			TargetID:     st.TargetID,
		})
	}
	sort.Slice(clean, func(i, j int) bool {
		return clean[i].StepOrder < clean[j].StepOrder
	})
	return clean, nil
}

func hydrateScheduleMembers(snap *OncallScheduleSnapshot, now time.Time) model.OncallSchedule {
	sched := snap.Schedule
	sched.Members = MembersEffectiveAt(snap.AllMembers, now)
	if sched.Members == nil {
		sched.Members = []model.OncallRotationMember{}
	}
	pending := make([]model.OncallRotationMember, 0)
	for _, m := range snap.AllMembers {
		if m.EffectiveFrom.UTC().After(now) {
			pending = append(pending, m)
		}
	}
	sort.Slice(pending, func(i, j int) bool {
		if !pending[i].EffectiveFrom.Equal(pending[j].EffectiveFrom) {
			return pending[i].EffectiveFrom.Before(pending[j].EffectiveFrom)
		}
		return pending[i].Position < pending[j].Position
	})
	if len(pending) > 0 {
		sched.PendingMembers = pending
	}
	if snap.Overrides != nil {
		sched.Overrides = snap.Overrides
	} else {
		sched.Overrides = []model.OncallOverride{}
	}
	return sched
}
