package service

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/webhook"
)

// RunbookRepository persists governed runbooks, immutable version snapshots,
// and live-AccessScope-filtered incident Suggested SOP lookups.
type RunbookRepository interface {
	ListRunbooks(ctx context.Context, q model.RunbookListQuery) ([]model.Runbook, int, error)
	GetRunbookDetail(ctx context.Context, id uint64) (*model.RunbookDetail, error)
	GetRunbookVersion(ctx context.Context, runbookID uint64, version uint32) (*model.RunbookVersion, error)
	CreateRunbookWithAudit(ctx context.Context, actor AuthenticatedUser, req model.RunbookCreateRequest, requiresApproval bool, now time.Time) (model.RunbookDetail, error)
	CreateRunbookVersionWithAudit(ctx context.Context, actor AuthenticatedUser, runbookID uint64, req model.RunbookVersionCreateRequest, now time.Time) (model.RunbookVersion, error)
	PublishRunbookWithAudit(ctx context.Context, actor AuthenticatedUser, runbookID uint64, targetVersion *uint32, now time.Time) (model.Runbook, error)
	ArchiveRunbookWithAudit(ctx context.Context, actor AuthenticatedUser, runbookID uint64, now time.Time) (model.Runbook, error)
	ListSuggestedRunbooksForIncident(ctx context.Context, ruleKey *string, resourceType string, limit int) ([]model.SuggestedRunbookSummary, error)
}

// RunbookDryRunResourceLookup loads a live-AccessScope-filtered resource summary for dry-run previews.
type RunbookDryRunResourceLookup interface {
	GetIncidentResourceSummary(ctx context.Context, resourceID uint64) (*model.IncidentResourceSummary, error)
}

// RunbookService governs runbook/SOP authoring, immutable versioning,
// publication, and side-effect-free dry-run evaluation with Blast Radius + Freeze checks.
type RunbookService struct {
	repo        RunbookRepository
	targets     RunbookTargetRepository
	windows     GovernanceWindowRepository
	resources   RunbookDryRunResourceLookup
	blastRadius *BlastRadiusService
	clock       Clock
}

// NewRunbookService constructs a RunbookService.
func NewRunbookService(
	repo RunbookRepository,
	targets RunbookTargetRepository,
	windows GovernanceWindowRepository,
	resources RunbookDryRunResourceLookup,
	blastRadius *BlastRadiusService,
	clock Clock,
) *RunbookService {
	if clock == nil {
		clock = realSystemClock{}
	}
	return &RunbookService{
		repo:        repo,
		targets:     targets,
		windows:     windows,
		resources:   resources,
		blastRadius: blastRadius,
		clock:       clock,
	}
}

func (s *RunbookService) List(ctx context.Context, q model.RunbookListQuery) (model.RunbookListResponse, error) {
	if q.PageSize > model.MaxRunbookListPageSize {
		q.PageSize = model.MaxRunbookListPageSize
	}
	page, pageSize := model.NormalizePagination(q.Page, q.PageSize)
	q.Page = page
	q.PageSize = pageSize

	if q.Status != "" {
		st, err := model.ValidateRunbookStatus(q.Status)
		if err != nil {
			return model.RunbookListResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		q.Status = st
	}
	if q.ActionKind != "" {
		ak, err := model.ValidateRunbookActionKind(q.ActionKind)
		if err != nil {
			return model.RunbookListResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		q.ActionKind = ak
	}
	if err := validateOptionalPositiveID("teamId", q.TeamID); err != nil {
		return model.RunbookListResponse{}, err
	}
	if err := validateOptionalPositiveID("environmentId", q.EnvironmentID); err != nil {
		return model.RunbookListResponse{}, err
	}
	if q.Query != "" {
		cleanQ, err := model.ValidateGovernanceText("q", q.Query, 0, 128, false)
		if err != nil {
			return model.RunbookListResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		q.Query = cleanQ
	}
	items, total, err := s.repo.ListRunbooks(ctx, q)
	if err != nil {
		return model.RunbookListResponse{}, err
	}
	if items == nil {
		items = []model.Runbook{}
	}
	return model.RunbookListResponse{
		Items:    items,
		PageInfo: model.NewPageInfo(page, pageSize, total),
	}, nil
}

func (s *RunbookService) GetDetail(ctx context.Context, id uint64) (model.RunbookDetail, error) {
	if id == 0 {
		return model.RunbookDetail{}, fmt.Errorf("%w: runbook id must be positive", ErrValidationFailed)
	}
	detail, err := s.repo.GetRunbookDetail(ctx, id)
	if err != nil {
		return model.RunbookDetail{}, err
	}
	if err := RequirePersonalMFAForProductionTier(ctx, detail.Runbook.EnvironmentTier); err != nil {
		return model.RunbookDetail{}, err
	}
	return *detail, nil
}

func (s *RunbookService) Create(ctx context.Context, actor AuthenticatedUser, req model.RunbookCreateRequest) (model.RunbookDetail, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.RunbookDetail{}, ErrQueryCredentialForbidden
	}
	slug, err := model.ValidateRunbookSlug(req.Slug)
	if err != nil {
		return model.RunbookDetail{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	name, err := model.ValidateGovernanceText("name", req.Name, 1, model.MaxRunbookNameRunes, false)
	if err != nil {
		return model.RunbookDetail{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	desc, err := model.ValidateGovernanceText("description", req.Description, 0, model.MaxRunbookDescRunes, true)
	if err != nil {
		return model.RunbookDetail{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	actionKind, err := model.ValidateRunbookActionKind(req.ActionKind)
	if err != nil {
		return model.RunbookDetail{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	if err := validateOptionalPositiveID("owningTeamId", req.OwningTeamID); err != nil {
		return model.RunbookDetail{}, err
	}
	if err := validateOptionalPositiveID("scopeEnvironmentId", req.ScopeEnvironmentID); err != nil {
		return model.RunbookDetail{}, err
	}
	if err := validateOptionalPositiveID("scopeOwnerId", req.ScopeOwnerID); err != nil {
		return model.RunbookDetail{}, err
	}
	if err := validateOptionalPositiveID("targetId", req.TargetID); err != nil {
		return model.RunbookDetail{}, err
	}
	if !utf8.ValidString(req.SOPMarkdown) || len(req.SOPMarkdown) == 0 || len(req.SOPMarkdown) > model.MaxRunbookSOPMarkdownBytes {
		return model.RunbookDetail{}, fmt.Errorf("%w: sopMarkdown must be valid UTF-8 between 1 and %d bytes", ErrValidationFailed, model.MaxRunbookSOPMarkdownBytes)
	}
	schema, err := ValidateRunbookParametersSchema(req.ParametersSchema)
	if err != nil {
		return model.RunbookDetail{}, err
	}
	if err := validateRunbookActionConfig(actionKind, req.ActionConfig); err != nil {
		return model.RunbookDetail{}, err
	}
	if req.RuleKey != nil {
		rk := strings.TrimSpace(*req.RuleKey)
		if len(rk) > 64 {
			return model.RunbookDetail{}, fmt.Errorf("%w: ruleKey cannot exceed 64 bytes", ErrValidationFailed)
		}
		if rk == "" {
			req.RuleKey = nil
		} else {
			req.RuleKey = &rk
		}
	}
	if req.ResourceType != nil {
		rt := strings.TrimSpace(*req.ResourceType)
		if len(rt) > 64 {
			return model.RunbookDetail{}, fmt.Errorf("%w: resourceType cannot exceed 64 bytes", ErrValidationFailed)
		}
		if rt == "" {
			req.ResourceType = nil
		} else {
			for i := 0; i < len(rt); i++ {
				c := rt[i]
				if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
					return model.RunbookDetail{}, fmt.Errorf("%w: resourceType must contain only lowercase ASCII letters, digits, '_' or '-'", ErrValidationFailed)
				}
			}
			req.ResourceType = &rt
		}
	}

	requiresApproval := true
	if req.RequiresApproval != nil {
		requiresApproval = *req.RequiresApproval
	}

	req.Slug = slug
	req.Name = name
	req.Description = desc
	req.ActionKind = actionKind
	req.ParametersSchema = schema
	return s.repo.CreateRunbookWithAudit(ctx, actor, req, requiresApproval, s.clock.Now().UTC().Truncate(time.Microsecond))
}

func (s *RunbookService) CreateVersion(ctx context.Context, actor AuthenticatedUser, runbookID uint64, req model.RunbookVersionCreateRequest) (model.RunbookVersion, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.RunbookVersion{}, ErrQueryCredentialForbidden
	}
	if runbookID == 0 {
		return model.RunbookVersion{}, fmt.Errorf("%w: runbook id must be positive", ErrValidationFailed)
	}
	if req.ActionKind != nil {
		ak, err := model.ValidateRunbookActionKind(*req.ActionKind)
		if err != nil {
			return model.RunbookVersion{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.ActionKind = &ak
	}
	if err := validateOptionalPositiveID("targetId", req.TargetID); err != nil {
		return model.RunbookVersion{}, err
	}
	if !utf8.ValidString(req.SOPMarkdown) || len(req.SOPMarkdown) == 0 || len(req.SOPMarkdown) > model.MaxRunbookSOPMarkdownBytes {
		return model.RunbookVersion{}, fmt.Errorf("%w: sopMarkdown must be valid UTF-8 between 1 and %d bytes", ErrValidationFailed, model.MaxRunbookSOPMarkdownBytes)
	}
	schema, err := ValidateRunbookParametersSchema(req.ParametersSchema)
	if err != nil {
		return model.RunbookVersion{}, err
	}
	detail, err := s.repo.GetRunbookDetail(ctx, runbookID)
	if err != nil {
		return model.RunbookVersion{}, err
	}
	effActionKind := detail.Runbook.ActionKind
	if req.ActionKind != nil {
		effActionKind = *req.ActionKind
	}
	if err := validateRunbookActionConfig(effActionKind, req.ActionConfig); err != nil {
		return model.RunbookVersion{}, err
	}
	req.ParametersSchema = schema
	return s.repo.CreateRunbookVersionWithAudit(ctx, actor, runbookID, req, s.clock.Now().UTC().Truncate(time.Microsecond))
}

func (s *RunbookService) Publish(ctx context.Context, actor AuthenticatedUser, runbookID uint64, req model.RunbookPublishRequest) (model.Runbook, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.Runbook{}, ErrQueryCredentialForbidden
	}
	if runbookID == 0 {
		return model.Runbook{}, fmt.Errorf("%w: runbook id must be positive", ErrValidationFailed)
	}
	if req.Version != nil && *req.Version == 0 {
		return model.Runbook{}, fmt.Errorf("%w: version must be positive", ErrValidationFailed)
	}
	return s.repo.PublishRunbookWithAudit(ctx, actor, runbookID, req.Version, s.clock.Now().UTC().Truncate(time.Microsecond))
}

func (s *RunbookService) Archive(ctx context.Context, actor AuthenticatedUser, runbookID uint64) (model.Runbook, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.Runbook{}, ErrQueryCredentialForbidden
	}
	if runbookID == 0 {
		return model.Runbook{}, fmt.Errorf("%w: runbook id must be positive", ErrValidationFailed)
	}
	return s.repo.ArchiveRunbookWithAudit(ctx, actor, runbookID, s.clock.Now().UTC().Truncate(time.Microsecond))
}

// DryRun evaluates parameter validation, resolves target CI & Blast Radius, checks
// active change_freeze windows, and returns the required approval/MFA policy
// with STRICT ZERO database writes and STRICT ZERO outbound HTTP side effects.
func (s *RunbookService) DryRun(ctx context.Context, runbookID uint64, req model.RunbookDryRunRequest) (model.RunbookDryRunResponse, error) {
	if runbookID == 0 {
		return model.RunbookDryRunResponse{}, fmt.Errorf("%w: runbook id must be positive", ErrValidationFailed)
	}
	if err := validateOptionalPositiveID("resourceId", req.ResourceID); err != nil {
		return model.RunbookDryRunResponse{}, err
	}
	if err := validateOptionalPositiveID("scopeEnvironmentId", req.ScopeEnvironmentID); err != nil {
		return model.RunbookDryRunResponse{}, err
	}
	if err := validateOptionalPositiveID("scopeOwnerId", req.ScopeOwnerID); err != nil {
		return model.RunbookDryRunResponse{}, err
	}
	if err := validateOptionalPositiveID("owningTeamId", req.OwningTeamID); err != nil {
		return model.RunbookDryRunResponse{}, err
	}

	detail, err := s.repo.GetRunbookDetail(ctx, runbookID)
	if err != nil {
		return model.RunbookDryRunResponse{}, err
	}
	rb := detail.Runbook
	// Fail closed on production or global (nil-tier) runbooks BEFORE any scope
	// override, parameter schema validation, or target lookup so unenrolled
	// personal tokens cannot bypass prod MFA or probe schemas ([P0-1] / ADR-2).
	if err := RequirePersonalMFAForProductionTier(ctx, rb.EnvironmentTier); err != nil {
		return model.RunbookDryRunResponse{}, err
	}

	// Reject overriding any scope dimension already pinned on the runbook ([BLOCK-P0-2]).
	if rb.ScopeEnvironmentID != nil && req.ScopeEnvironmentID != nil && *req.ScopeEnvironmentID != *rb.ScopeEnvironmentID {
		return model.RunbookDryRunResponse{}, fmt.Errorf("%w: scopeEnvironmentId cannot override runbook environment scope", ErrValidationFailed)
	}
	if rb.ScopeOwnerID != nil && req.ScopeOwnerID != nil && *req.ScopeOwnerID != *rb.ScopeOwnerID {
		return model.RunbookDryRunResponse{}, fmt.Errorf("%w: scopeOwnerId cannot override runbook owner scope", ErrValidationFailed)
	}
	if rb.OwningTeamID != nil && req.OwningTeamID != nil && *req.OwningTeamID != *rb.OwningTeamID {
		return model.RunbookDryRunResponse{}, fmt.Errorf("%w: owningTeamId cannot override runbook team scope", ErrValidationFailed)
	}

	// Validate caller-supplied scope dimensions against live AccessScope ([BLOCK-P0-3]).
	scope, hasScope := model.AccessScopeFromContext(ctx)
	restricted := hasScope && scope.IsRestricted()
	if restricted {
		if req.OwningTeamID != nil && !scope.HasTeam(*req.OwningTeamID) {
			return model.RunbookDryRunResponse{}, ErrRunbookNotFound
		}
		if req.ScopeEnvironmentID != nil || req.ScopeOwnerID != nil {
			if req.ResourceID == nil && req.OwningTeamID == nil && rb.OwningTeamID == nil && rb.ScopeOwnerID == nil {
				if !scope.AllowsExplicitScopeDimensions(req.ScopeEnvironmentID, req.ScopeOwnerID) {
					return model.RunbookDryRunResponse{}, ErrRunbookNotFound
				}
			} else if !scope.MayAllowScopeDimensions(req.ScopeEnvironmentID, req.ScopeOwnerID) {
				return model.RunbookDryRunResponse{}, ErrRunbookNotFound
			}
		}
	}

	verNum := rb.LatestVersion
	if req.Version != nil && *req.Version > 0 {
		verNum = *req.Version
	} else if rb.PublishedVersion != nil {
		verNum = *rb.PublishedVersion
	}
	ver, err := s.repo.GetRunbookVersion(ctx, rb.ID, verNum)
	if err != nil {
		return model.RunbookDryRunResponse{}, err
	}

	validatedParams, _, paramsSum, err := ValidateAndCanonicalizeRunbookParams(ver.ParametersSchema, req.Params)
	if err != nil {
		return model.RunbookDryRunResponse{}, err
	}

	resp := model.RunbookDryRunResponse{
		RunbookID:             rb.ID,
		RunbookSlug:           rb.Slug,
		RunbookVersion:        ver.Version,
		ActionKind:            ver.ActionKind,
		TargetID:              ver.TargetID,
		ValidatedParams:       validatedParams,
		ParamsSHA256:          hex.EncodeToString(paramsSum[:]),
		ActiveBlockingFreezes: []model.GovernanceWindowSummary{},
		ActionPreview:         map[string]any{"actionKind": ver.ActionKind},
	}

	var targetRec *model.RunbookTargetRecord
	var targetErr error
	if ver.TargetID != nil && s.targets != nil {
		rec, tErr := s.targets.GetRunbookTargetByID(ctx, *ver.TargetID)
		targetErr = tErr
		if tErr == nil && rec != nil {
			targetRec = rec
			nameCopy := rec.Name
			typeCopy := rec.TargetType
			verCopy := rec.Version
			resp.TargetName = &nameCopy
			resp.TargetType = &typeCopy
			resp.TargetVersion = &verCopy
		}
	}

	preview, err := buildSafeActionPreview(ver.ActionKind, ver.ActionConfig, targetRec, validatedParams)
	if err != nil {
		return model.RunbookDryRunResponse{}, err
	}
	resp.ActionPreview = preview

	effEnv := rb.ScopeEnvironmentID
	if effEnv == nil {
		effEnv = req.ScopeEnvironmentID
	}
	effOwner := rb.ScopeOwnerID
	if effOwner == nil {
		effOwner = req.ScopeOwnerID
	}
	effTeam := rb.OwningTeamID
	if effTeam == nil {
		effTeam = req.OwningTeamID
	}
	execIsProdOrGlobal := effEnv == nil || rb.EnvironmentTier == nil || *rb.EnvironmentTier == "" || *rb.EnvironmentTier == model.EnvironmentTierProduction
	if effEnv != nil && targetRec != nil && targetRec.ScopeEnvironmentID != nil && *effEnv == *targetRec.ScopeEnvironmentID && targetRec.EnvironmentTier != nil && *targetRec.EnvironmentTier != "" {
		execIsProdOrGlobal = *targetRec.EnvironmentTier == model.EnvironmentTierProduction
	}

	if req.ResourceID != nil && s.resources != nil {
		resSummary, resErr := s.resources.GetIncidentResourceSummary(ctx, *req.ResourceID)
		if resErr != nil {
			return model.RunbookDryRunResponse{}, resErr
		}
		if resSummary == nil {
			return model.RunbookDryRunResponse{}, ErrResourceNotFound
		}
		if effEnv != nil && resSummary.EnvironmentID != *effEnv {
			return model.RunbookDryRunResponse{}, fmt.Errorf("%w: resource environment does not match runbook or requested environment scope", ErrValidationFailed)
		}
		if effOwner != nil && resSummary.OwnerID > 0 && resSummary.OwnerID != *effOwner {
			return model.RunbookDryRunResponse{}, fmt.Errorf("%w: resource owner does not match runbook or requested owner scope", ErrValidationFailed)
		}
		resp.ResolvedResource = resSummary
		eID := resSummary.EnvironmentID
		effEnv = &eID
		if resSummary.OwnerID > 0 {
			oID := resSummary.OwnerID
			effOwner = &oID
		}
		execIsProdOrGlobal = resSummary.EnvironmentTier == model.EnvironmentTierProduction

		if s.blastRadius != nil {
			br, brErr := s.blastRadius.Analyze(ctx, resSummary.ID, 2)
			if errors.Is(brErr, ErrMFAEnrollmentRequired) {
				return model.RunbookDryRunResponse{}, brErr
			}
			if brErr == nil && br != nil {
				var hardCount, degradedCount, riskCount int
				envSet := make(map[uint64]struct{})
				hasProd := br.HighestTier != nil && *br.HighestTier == model.EnvironmentTierProduction
				for _, node := range br.Nodes {
					if node.EnvironmentID > 0 {
						envSet[node.EnvironmentID] = struct{}{}
					}
					if node.EnvironmentTier == model.EnvironmentTierProduction {
						hasProd = true
					}
					switch node.ImpactKind {
					case model.BlastRadiusImpactHard:
						hardCount++
					case model.BlastRadiusImpactDegraded:
						degradedCount++
					case model.BlastRadiusImpactRisk, model.BlastRadiusImpactFailover:
						riskCount++
					}
				}
				resp.BlastRadius = &model.RunbookDryRunBlastRadiusSummary{
					RootResourceID:         br.RootResourceID,
					HardImpactCount:        hardCount,
					DegradedImpactCount:    degradedCount,
					RiskImpactCount:        riskCount,
					AffectedEnvironments:   len(envSet),
					AffectedTeams:          len(br.ImpactedTeams),
					RestrictedCount:        br.RestrictedImpactedCount,
					HasProductionResources: hasProd,
				}
				if hasProd {
					execIsProdOrGlobal = true
				}
			}
		}
	}

	targetIsProdOrGlobal := ver.TargetID != nil && (targetRec == nil || targetRec.ScopeEnvironmentID == nil || targetRec.EnvironmentTier == nil || *targetRec.EnvironmentTier == "" || *targetRec.EnvironmentTier == model.EnvironmentTierProduction)
	isProdOrGlobal := execIsProdOrGlobal || targetIsProdOrGlobal
	if isProdOrGlobal {
		if err := RequirePersonalMFAForProductionTier(ctx, nil); err != nil {
			return model.RunbookDryRunResponse{}, err
		}
	}

	if ver.ActionKind != model.RunbookActionSOPOnly && ver.TargetID != nil && s.targets != nil {
		if targetErr != nil || targetRec == nil {
			return model.RunbookDryRunResponse{}, ErrRunbookTargetNotFound
		}
		if !targetRec.Enabled {
			return model.RunbookDryRunResponse{}, ErrRunbookTargetDisabled
		}
	}

	if ver.ActionKind != model.RunbookActionSOPOnly && s.windows != nil {
		now := s.clock.Now().UTC().Truncate(time.Microsecond)
		freezes, fErr := s.windows.ListActiveChangeFreezesAt(ctx, now)
		if fErr != nil {
			return model.RunbookDryRunResponse{}, fmt.Errorf("check active change freezes: %w", fErr)
		}
		execScope := model.ScopeTuple{
			EnvironmentID: effEnv,
			OwnerID:       effOwner,
			TeamID:        effTeam,
			ResourceID:    req.ResourceID,
		}
		for _, w := range freezes {
			blocked := model.FreezeBlocksScope(w.Scope(), execScope)
			if !blocked && targetRec != nil && effEnv != nil &&
				(targetRec.ScopeEnvironmentID == nil || *targetRec.ScopeEnvironmentID != *effEnv) {
				blocked = model.FreezeBlocksScope(w.Scope(), model.ScopeTuple{
					EnvironmentID: targetRec.ScopeEnvironmentID,
					OwnerID:       effOwner,
					TeamID:        effTeam,
				})
			}
			if !blocked {
				continue
			}
			resp.BlockedByFreeze = true
			if !restricted || w.IsGlobal() || scope.AllowsDenormalizedScope(w.ScopeEnvironmentID, w.ScopeOwnerID, w.TeamID) {
				resp.ActiveBlockingFreezes = append(resp.ActiveBlockingFreezes, model.GovernanceWindowSummary{
					ID:                     w.ID,
					WindowKind:             w.WindowKind,
					Name:                   w.Name,
					Reason:                 w.Reason,
					AllowEmergencyOverride: w.AllowEmergencyOverride,
					StartsAt:               w.StartsAt,
					EndsAt:                 w.EndsAt,
				})
			} else {
				resp.HiddenBlockingFreezeCount++
			}
		}
	}
	resp.RequiresProductionMFA = isProdOrGlobal
	if isProdOrGlobal {
		resp.RequiresApproval = true
		resp.ApprovalPolicy = "admin_two_person_required"
	} else if rb.RequiresApproval {
		resp.RequiresApproval = true
		resp.ApprovalPolicy = "editor_or_admin_two_person_required"
	} else {
		resp.RequiresApproval = false
		resp.ApprovalPolicy = "auto_approved_non_production"
	}
	return resp, nil
}

func validateRunbookActionConfig(actionKind string, cfg model.RunbookActionConfig) error {
	if cfg.DefaultNamespace != "" && !model.K8sDNSLabelRegexp.MatchString(cfg.DefaultNamespace) {
		return fmt.Errorf("%w: defaultNamespace must be a valid DNS-1123 label", ErrValidationFailed)
	}
	if cfg.DefaultDeployment != "" && !model.K8sDNSLabelRegexp.MatchString(cfg.DefaultDeployment) {
		return fmt.Errorf("%w: defaultDeployment must be a valid DNS-1123 label", ErrValidationFailed)
	}
	if cfg.DefaultNodeName != "" && !model.K8sDNSSubdomainRegexp.MatchString(cfg.DefaultNodeName) {
		return fmt.Errorf("%w: defaultNodeName must be a valid DNS subdomain", ErrValidationFailed)
	}
	if cfg.DefaultWorkflowID != "" && !validSafeSegment(cfg.DefaultWorkflowID) {
		return fmt.Errorf("%w: defaultWorkflowId must be a valid workflow identifier", ErrValidationFailed)
	}
	if cfg.DefaultRef != "" && !validGitRefValue(cfg.DefaultRef) {
		return fmt.Errorf("%w: defaultRef must be a valid git ref", ErrValidationFailed)
	}
	if len(cfg.StaticPayload) > 16 {
		return fmt.Errorf("%w: staticPayload cannot exceed 16 entries", ErrValidationFailed)
	}
	for k, v := range cfg.StaticPayload {
		if len(k) == 0 || len(k) > 64 || len(v) > 256 {
			return fmt.Errorf("%w: staticPayload keys/values exceed bounds", ErrValidationFailed)
		}
	}
	return nil
}

func buildSafeActionPreview(actionKind string, cfg model.RunbookActionConfig, target *model.RunbookTargetRecord, params map[string]any) (map[string]any, error) {
	preview := map[string]any{"actionKind": actionKind}
	switch actionKind {
	case model.RunbookActionSOPOnly:
		preview["mode"] = "manual_sop"
	case model.RunbookActionWebhookCall:
		if target != nil && target.Config.Webhook != nil {
			preview["method"] = target.Config.Webhook.Method
			preview["url"] = webhook.RedactURL(target.Config.Webhook.URL)
		}
	case model.RunbookActionK8sRolloutRestart, model.RunbookActionK8sScaleDeployment:
		ns := paramStringOrDefault(params, "namespace", cfg.DefaultNamespace)
		dep := paramStringOrDefault(params, "deployment", cfg.DefaultDeployment)
		if ns == "" || !model.K8sDNSLabelRegexp.MatchString(ns) {
			return nil, fmt.Errorf("%w: valid namespace parameter or defaultNamespace is required", ErrValidationFailed)
		}
		if dep == "" || !model.K8sDNSLabelRegexp.MatchString(dep) {
			return nil, fmt.Errorf("%w: valid deployment parameter or defaultDeployment is required", ErrValidationFailed)
		}
		if target != nil && target.Config.K8sAPI != nil && !slices.Contains(target.Config.K8sAPI.AllowedNamespaces, ns) {
			return nil, fmt.Errorf("%w: namespace %q is not in target allowedNamespaces", ErrValidationFailed, ns)
		}
		preview["namespace"] = ns
		preview["deployment"] = dep
		if actionKind == model.RunbookActionK8sScaleDeployment {
			replicas, ok := asStrictInt(params["replicas"])
			if !ok || replicas < 0 || replicas > model.MaxRunbookK8sScaleReplicas {
				return nil, fmt.Errorf("%w: replicas must be an integer between 0 and %d", ErrValidationFailed, model.MaxRunbookK8sScaleReplicas)
			}
			preview["replicas"] = replicas
		}
	case model.RunbookActionK8sCordonNode, model.RunbookActionK8sUncordonNode:
		node := paramStringOrDefault(params, "node", cfg.DefaultNodeName)
		if node == "" || !model.K8sDNSSubdomainRegexp.MatchString(node) || strings.Contains(node, "..") || strings.Contains(node, "/") {
			return nil, fmt.Errorf("%w: valid node parameter or defaultNodeName is required", ErrValidationFailed)
		}
		preview["node"] = node
		preview["unschedulable"] = actionKind == model.RunbookActionK8sCordonNode
	case model.RunbookActionCIDispatch:
		ref := paramStringOrDefault(params, "ref", cfg.DefaultRef)
		if ref == "" || !validGitRefValue(ref) {
			return nil, fmt.Errorf("%w: valid ref parameter or defaultRef is required", ErrValidationFailed)
		}
		preview["ref"] = ref
		if target != nil && target.Config.CIPipeline != nil {
			ci := target.Config.CIPipeline
			if len(ci.AllowedRefs) > 0 && !slices.Contains(ci.AllowedRefs, ref) {
				return nil, fmt.Errorf("%w: ref %q is not in target allowedRefs", ErrValidationFailed, ref)
			}
			preview["provider"] = ci.Provider
			if ci.Provider == model.RunbookCIProviderGitHubActions {
				wf := paramStringOrDefault(params, "workflowId", cfg.DefaultWorkflowID)
				if wf == "" || !validSafeSegment(wf) {
					return nil, fmt.Errorf("%w: valid workflowId parameter or defaultWorkflowId is required", ErrValidationFailed)
				}
				if len(ci.AllowedWorkflows) > 0 && !slices.Contains(ci.AllowedWorkflows, wf) {
					return nil, fmt.Errorf("%w: workflowId %q is not in target allowedWorkflows", ErrValidationFailed, wf)
				}
				preview["workflowId"] = wf
			}
		}
	}
	return preview, nil
}

func paramStringOrDefault(params map[string]any, key, fallback string) string {
	if raw, ok := params[key]; ok {
		if s, ok := raw.(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return strings.TrimSpace(fallback)
}
